// Package server implements the authenticated file-transfer HTTP interface.
package server

import (
	"archive/zip"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const tokenCookie = "lanparcel_token"

type server struct {
	root  string
	token string
	files http.Handler
}

// New creates a file-transfer handler rooted at dir. assets must contain the
// web interface at its filesystem root (including index.html).
func New(dir, token string, assets fs.FS) (http.Handler, error) {
	if token == "" {
		return nil, errors.New("访问口令不能为空")
	}
	if err := os.MkdirAll(dir, 0755); err != nil {
		return nil, fmt.Errorf("创建分享目录: %w", err)
	}
	root, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		return nil, err
	}
	s := &server{root: root, token: token}
	if assets != nil {
		s.files = http.FileServer(http.FS(assets))
	}
	return s, nil
}

func (s *server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !s.authorize(w, r) {
		http.Error(w, "访问口令无效或已失效", http.StatusUnauthorized)
		return
	}

	if strings.HasPrefix(r.URL.Path, "/api/") {
		s.api(w, r)
		return
	}
	if r.URL.Path == "/" {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			methodNotAllowed(w)
			return
		}
		if s.files == nil {
			http.Error(w, "网页资源不可用", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Cache-Control", "no-cache")
		s.files.ServeHTTP(w, r)
		return
	}
	if s.files == nil {
		http.NotFound(w, r)
		return
	}
	s.files.ServeHTTP(w, r)
}

func (s *server) authorize(w http.ResponseWriter, r *http.Request) bool {
	valid := func(value string) bool {
		return value != "" && subtle.ConstantTimeCompare([]byte(value), []byte(s.token)) == 1
	}
	if valid(r.URL.Query().Get("token")) || valid(r.Header.Get("X-Lanparcel-Token")) {
		http.SetCookie(w, &http.Cookie{Name: tokenCookie, Value: s.token, Path: "/", HttpOnly: true, SameSite: http.SameSiteLaxMode})
		return true
	}
	cookie, err := r.Cookie(tokenCookie)
	return err == nil && valid(cookie.Value)
}

func (s *server) api(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/api/list":
		if r.Method != http.MethodGet {
			methodNotAllowed(w)
			return
		}
		s.list(w, r)
	case "/api/upload":
		if r.Method != http.MethodPost {
			methodNotAllowed(w)
			return
		}
		s.upload(w, r)
	case "/api/download":
		if r.Method != http.MethodGet {
			methodNotAllowed(w)
			return
		}
		s.download(w, r)
	case "/api/zip":
		if r.Method != http.MethodPost && r.Method != http.MethodGet {
			methodNotAllowed(w)
			return
		}
		s.zipFiles(w, r)
	default:
		http.NotFound(w, r)
	}
}

func (s *server) list(w http.ResponseWriter, r *http.Request) {
	rel, err := cleanRel(r.URL.Query().Get("path"))
	if err != nil {
		http.Error(w, "目录路径无效", http.StatusBadRequest)
		return
	}
	dir, err := s.safePath(rel)
	if err != nil {
		http.Error(w, "无法访问该目录", http.StatusBadRequest)
		return
	}
	info, err := os.Stat(dir)
	if err != nil || !info.IsDir() {
		http.Error(w, "目录不存在", http.StatusNotFound)
		return
	}
	items, err := os.ReadDir(dir)
	if err != nil {
		http.Error(w, "读取目录失败", http.StatusInternalServerError)
		return
	}
	query := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("q")))
	entries := make([]entry, 0, len(items))
	for _, item := range items {
		if query != "" && !strings.Contains(strings.ToLower(item.Name()), query) {
			continue
		}
		fi, err := item.Info()
		if err != nil || fi.Mode()&os.ModeSymlink != 0 {
			continue
		}
		entryPath := item.Name()
		if rel != "" {
			entryPath = path.Join(rel, item.Name())
		}
		entries = append(entries, entry{Name: item.Name(), Path: entryPath, IsDir: fi.IsDir(), Size: fi.Size(), ModTime: fi.ModTime().Format(time.RFC3339)})
	}
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].IsDir != entries[j].IsDir {
			return entries[i].IsDir
		}
		return strings.ToLower(entries[i].Name) < strings.ToLower(entries[j].Name)
	})
	writeJSON(w, http.StatusOK, listResponse{Path: rel, Entries: entries})
}

type entry struct {
	Name    string `json:"name"`
	Path    string `json:"path"`
	IsDir   bool   `json:"isDir"`
	Size    int64  `json:"size"`
	ModTime string `json:"modTime"`
}

type listResponse struct {
	Path    string  `json:"path"`
	Entries []entry `json:"entries"`
}

func (s *server) upload(w http.ResponseWriter, r *http.Request) {
	rel, err := cleanRel(r.URL.Query().Get("path"))
	if err != nil {
		http.Error(w, "目录路径无效", http.StatusBadRequest)
		return
	}
	dir, err := s.safePath(rel)
	if err != nil {
		http.Error(w, "无法访问该目录", http.StatusBadRequest)
		return
	}
	info, err := os.Stat(dir)
	if err != nil || !info.IsDir() {
		http.Error(w, "目录不存在", http.StatusNotFound)
		return
	}
	mr, err := r.MultipartReader()
	if err != nil {
		http.Error(w, "请使用 multipart/form-data 上传文件", http.StatusBadRequest)
		return
	}
	var uploaded []uploadedFile
	for {
		part, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			http.Error(w, "读取上传内容失败", http.StatusBadRequest)
			return
		}
		if part.FormName() != "files" {
			_ = part.Close()
			continue
		}
		name := part.FileName()
		if !validFilename(name) {
			_ = part.Close()
			http.Error(w, "文件名无效", http.StatusBadRequest)
			return
		}
		filePath, finalName, err := createUniqueFile(dir, name)
		if err != nil {
			_ = part.Close()
			http.Error(w, "无法创建上传文件", http.StatusInternalServerError)
			return
		}
		written, copyErr := io.Copy(filePath, part)
		closeErr := filePath.Close()
		partErr := part.Close()
		if copyErr != nil || closeErr != nil || partErr != nil {
			_ = os.Remove(finalName)
			http.Error(w, "写入上传文件失败", http.StatusInternalServerError)
			return
		}
		uploaded = append(uploaded, uploadedFile{Name: filepath.Base(finalName), Size: written})
	}
	if len(uploaded) == 0 {
		http.Error(w, "没有收到文件", http.StatusBadRequest)
		return
	}
	writeJSON(w, http.StatusCreated, uploadResponse{Files: uploaded})
}

type uploadedFile struct {
	Name string `json:"name"`
	Size int64  `json:"size"`
}

type uploadResponse struct {
	Files []uploadedFile `json:"files"`
}

func validFilename(name string) bool {
	return name != "" && name != "." && name != ".." && !strings.ContainsAny(name, "/\\\x00\r\n") && filepath.Base(name) == name
}

func createUniqueFile(dir, name string) (*os.File, string, error) {
	ext := filepath.Ext(name)
	base := strings.TrimSuffix(name, ext)
	for i := 0; ; i++ {
		candidate := name
		if i > 0 {
			candidate = fmt.Sprintf("%s (%d)%s", base, i, ext)
		}
		full := filepath.Join(dir, candidate)
		file, err := os.OpenFile(full, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0644)
		if err == nil {
			return file, full, nil
		}
		if !errors.Is(err, os.ErrExist) {
			return nil, "", err
		}
	}
}

func (s *server) download(w http.ResponseWriter, r *http.Request) {
	rel, err := cleanRel(r.URL.Query().Get("path"))
	if err != nil || rel == "" {
		http.Error(w, "文件路径无效", http.StatusBadRequest)
		return
	}
	full, err := s.safePath(rel)
	if err != nil {
		http.Error(w, "无法访问该文件", http.StatusBadRequest)
		return
	}
	f, err := os.Open(full)
	if err != nil {
		http.Error(w, "文件不存在", http.StatusNotFound)
		return
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		http.Error(w, "仅支持下载普通文件", http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": info.Name()}))
	http.ServeContent(w, r, info.Name(), info.ModTime(), f)
}

func (s *server) zipFiles(w http.ResponseWriter, r *http.Request) {
	var paths []string
	switch r.Method {
	case http.MethodGet:
		paths = r.URL.Query()["path"]
	case http.MethodPost:
		contentType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if contentType == "application/x-www-form-urlencoded" {
			r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
			if err := r.ParseForm(); err != nil {
				http.Error(w, "打包请求格式无效", http.StatusBadRequest)
				return
			}
			paths = r.PostForm["path"]
		} else {
			var request struct {
				Paths []string `json:"paths"`
			}
			r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				http.Error(w, "打包请求格式无效", http.StatusBadRequest)
				return
			}
			paths = request.Paths
		}
	default:
		methodNotAllowed(w)
		return
	}
	if len(paths) < 2 {
		http.Error(w, "请选择至少两个文件", http.StatusBadRequest)
		return
	}
	files := make([]zipInput, 0, len(paths))
	for _, raw := range paths {
		rel, err := cleanRel(raw)
		if err != nil || rel == "" {
			http.Error(w, "文件路径无效", http.StatusBadRequest)
			return
		}
		full, err := s.safePath(rel)
		if err != nil {
			http.Error(w, "无法访问所选文件", http.StatusBadRequest)
			return
		}
		info, err := os.Stat(full)
		if err != nil {
			http.Error(w, "所选文件不存在", http.StatusNotFound)
			return
		}
		if info.IsDir() {
			if err := s.collectDir(full, rel, &files); err != nil {
				http.Error(w, "读取所选目录失败", http.StatusBadRequest)
				return
			}
		} else if info.Mode().IsRegular() {
			files = append(files, zipInput{diskPath: full, zipPath: filepath.ToSlash(rel), info: info})
		} else {
			http.Error(w, "压缩包仅支持普通文件和目录", http.StatusBadRequest)
			return
		}
	}
	if len(files) == 0 {
		http.Error(w, "所选内容为空", http.StatusBadRequest)
		return
	}
	opened := make([]*os.File, 0, len(files))
	for i := range files {
		f, err := os.Open(files[i].diskPath)
		if err != nil {
			closeFiles(opened)
			http.Error(w, "读取所选文件失败", http.StatusBadRequest)
			return
		}
		info, err := f.Stat()
		if err != nil || !info.Mode().IsRegular() {
			_ = f.Close()
			closeFiles(opened)
			http.Error(w, "仅支持普通文件", http.StatusBadRequest)
			return
		}
		files[i].info = info
		opened = append(opened, f)
	}
	defer closeFiles(opened)
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", `attachment; filename="lanparcel.zip"`)
	zw := zip.NewWriter(w)
	for i, item := range files {
		f := opened[i]
		header, err := zip.FileInfoHeader(item.info)
		if err == nil {
			header.Name = item.zipPath
			header.Method = zip.Deflate
			var dst io.Writer
			dst, err = zw.CreateHeader(header)
			if err == nil {
				_, err = io.Copy(dst, f)
			}
		}
		if err != nil {
			_ = zw.Close()
			return
		}
	}
	_ = zw.Close()
}

func closeFiles(files []*os.File) {
	for _, file := range files {
		_ = file.Close()
	}
}

type zipInput struct {
	diskPath string
	zipPath  string
	info     os.FileInfo
}

func (s *server) collectDir(full, rel string, files *[]zipInput) error {
	return filepath.WalkDir(full, func(current string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.Type()&os.ModeSymlink != 0 {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		inside, err := filepath.Rel(s.root, current)
		if err != nil {
			return err
		}
		*files = append(*files, zipInput{diskPath: current, zipPath: filepath.ToSlash(inside), info: info})
		return nil
	})
}

func cleanRel(raw string) (string, error) {
	localPath := filepath.FromSlash(raw)
	if strings.ContainsAny(raw, "\\\x00") || strings.HasPrefix(raw, "/") || filepath.IsAbs(localPath) || filepath.VolumeName(localPath) != "" {
		return "", errors.New("invalid relative path")
	}
	clean := path.Clean(raw)
	if clean == "." {
		return "", nil
	}
	if clean == ".." || strings.HasPrefix(clean, "../") || path.IsAbs(clean) {
		return "", errors.New("path escapes share directory")
	}
	return clean, nil
}

// safePath checks every existing component without following symlinks.
func (s *server) safePath(rel string) (string, error) {
	full := s.root
	if rel != "" {
		full = filepath.Join(s.root, filepath.FromSlash(rel))
	}
	inside, err := filepath.Rel(s.root, full)
	if err != nil || inside == ".." || strings.HasPrefix(inside, ".."+string(filepath.Separator)) || filepath.IsAbs(inside) {
		return "", errors.New("path escapes share directory")
	}
	current := s.root
	if rel == "" {
		return full, nil
	}
	for _, component := range strings.Split(filepath.FromSlash(rel), string(filepath.Separator)) {
		current = filepath.Join(current, component)
		info, err := os.Lstat(current)
		if errors.Is(err, os.ErrNotExist) {
			break
		}
		if err != nil {
			return "", err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return "", errors.New("symbolic links are not allowed")
		}
	}
	return full, nil
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func methodNotAllowed(w http.ResponseWriter) {
	http.Error(w, "请求方法不支持", http.StatusMethodNotAllowed)
}
