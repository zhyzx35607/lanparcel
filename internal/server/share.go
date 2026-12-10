package server

import (
	"archive/zip"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/skip2/go-qrcode"
)

var (
	errShareNotFound = errors.New("分享链接不存在")
	errShareExpired  = errors.New("分享链接已过期")
)

type shareStore struct {
	mu      sync.RWMutex
	path    string
	entries map[string]shareRecord
}

type shareRecord struct {
	ID        string    `json:"id"`
	Paths     []string  `json:"paths"`
	CreatedAt time.Time `json:"createdAt"`
}

func openShareStore(filename string) (*shareStore, error) {
	s := &shareStore{path: filename, entries: make(map[string]shareRecord)}
	data, err := os.ReadFile(filename)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(data, &s.entries); err != nil {
		return nil, err
	}
	if s.entries == nil {
		s.entries = make(map[string]shareRecord)
	}
	return s, nil
}

func (s *shareStore) create(paths []string) (shareRecord, error) {
	for attempts := 0; attempts < 5; attempts++ {
		buf := make([]byte, 9)
		if _, err := rand.Read(buf); err != nil {
			return shareRecord{}, err
		}
		record := shareRecord{ID: base64.RawURLEncoding.EncodeToString(buf), Paths: append([]string(nil), paths...), CreatedAt: time.Now().UTC()}
		s.mu.Lock()
		if _, exists := s.entries[record.ID]; exists {
			s.mu.Unlock()
			continue
		}
		entries := make(map[string]shareRecord, len(s.entries)+1)
		for id, value := range s.entries {
			entries[id] = value
		}
		entries[record.ID] = record
		if err := s.write(entries); err != nil {
			s.mu.Unlock()
			return shareRecord{}, err
		}
		s.mu.Unlock()
		return record, nil
	}
	return shareRecord{}, errors.New("无法生成唯一分享链接")
}

func (s *shareStore) get(id string) (shareRecord, bool) {
	s.mu.RLock()
	record, ok := s.entries[id]
	s.mu.RUnlock()
	return record, ok
}

func (s *shareStore) write(entries map[string]shareRecord) error {
	data, err := json.MarshalIndent(entries, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(s.path), ".shares-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(0600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, s.path); err != nil {
		return err
	}
	s.entries = entries
	return nil
}

func validShareID(id string) bool {
	if len(id) != 12 {
		return false
	}
	for _, c := range id {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

type createShareInput struct {
	Paths []string `json:"paths"`
}

type shareLinks struct {
	ShareID  string `json:"shareId"`
	ShareURL string `json:"shareURL"`
	ShortURL string `json:"shortURL"`
	QRURL    string `json:"qrURL"`
}

type shareFile struct {
	Name             string     `json:"name"`
	Path             string     `json:"path"`
	Size             int64      `json:"size"`
	ExpiresAt        *time.Time `json:"expiresAt,omitempty"`
	RemainingSeconds *int64     `json:"remainingSeconds,omitempty"`
	DownloadURL      string     `json:"downloadURL"`
	index            int
}

type shareDetails struct {
	shareLinks
	CreatedAt time.Time   `json:"createdAt"`
	ExpiresAt *time.Time  `json:"expiresAt,omitempty"`
	Files     []shareFile `json:"files"`
}

func (s *server) createShare(paths []string) (shareRecord, error) {
	if len(paths) == 0 || len(paths) > 1000 {
		return shareRecord{}, errors.New("请选择要分享的文件或文件夹")
	}
	files := make(map[string]bool)
	for _, raw := range paths {
		rel, err := cleanRel(raw)
		if err != nil || rel == "" {
			return shareRecord{}, errors.New("分享路径无效")
		}
		full, err := s.safePath(rel)
		if err != nil {
			return shareRecord{}, errors.New("无法访问所选文件")
		}
		info, err := os.Stat(full)
		if err != nil {
			return shareRecord{}, errors.New("所选文件不存在")
		}
		if info.IsDir() {
			err = filepath.WalkDir(full, func(current string, entry os.DirEntry, walkErr error) error {
				if walkErr != nil {
					return walkErr
				}
				if entry.IsDir() {
					if current != full && isPrivateStoreComponent(entry.Name()) {
						return filepath.SkipDir
					}
					return nil
				}
				if entry.Type()&os.ModeSymlink != 0 {
					return nil
				}
				fileInfo, err := entry.Info()
				if err != nil {
					return err
				}
				if !fileInfo.Mode().IsRegular() {
					return nil
				}
				inside, err := filepath.Rel(s.root, current)
				if err != nil {
					return err
				}
				files[filepath.ToSlash(inside)] = true
				return nil
			})
			if err != nil {
				return shareRecord{}, errors.New("读取所选文件夹失败")
			}
		} else if info.Mode().IsRegular() {
			files[rel] = true
		} else {
			return shareRecord{}, errors.New("仅支持分享普通文件和文件夹")
		}
	}
	selected := make([]string, 0, len(files))
	for rel := range files {
		if expiresAt, ok := s.expiration.Get(rel); ok && !expiresAt.After(time.Now()) {
			continue
		}
		selected = append(selected, rel)
	}
	sort.Strings(selected)
	if len(selected) == 0 {
		return shareRecord{}, errors.New("没有可分享的文件")
	}
	return s.shares.create(selected)
}

func (s *server) createUploadedShare(r *http.Request, paths []string) (shareLinks, error) {
	record, err := s.createShare(paths)
	if err != nil {
		return shareLinks{}, err
	}
	return s.shareLinksFor(r, record.ID), nil
}

func (s *server) shareLinksFor(r *http.Request, id string) shareLinks {
	scheme := "http"
	if r != nil && r.TLS != nil {
		scheme = "https"
	}
	base := ""
	if r != nil && r.Host != "" {
		base = (&url.URL{Scheme: scheme, Host: r.Host}).String()
	}
	shareURL := "/s/" + id
	qrURL := "/api/share/" + id + "/qr.png"
	if base != "" {
		shareURL = base + shareURL
		qrURL = base + qrURL
	}
	return shareLinks{ShareID: id, ShareURL: shareURL, ShortURL: shareURL, QRURL: qrURL}
}

func (s *server) resolveShare(id string) (shareDetails, error) {
	record, ok := s.shares.get(id)
	if !ok {
		return shareDetails{}, errShareNotFound
	}
	details := shareDetails{shareLinks: shareLinks{ShareID: id, ShareURL: "/s/" + id, ShortURL: "/s/" + id, QRURL: "/api/share/" + id + "/qr.png"}, CreatedAt: record.CreatedAt, Files: make([]shareFile, 0, len(record.Paths))}
	hadExpiredFile := false
	for index, rel := range record.Paths {
		full, err := s.safePath(rel)
		if err != nil {
			continue
		}
		info, err := os.Stat(full)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		expiresAt, hasExpiration := s.expiration.Get(rel)
		if hasExpiration && !expiresAt.After(time.Now()) {
			hadExpiredFile = true
			continue
		}
		remaining := int64(0)
		var fileExpiresAt *time.Time
		if hasExpiration {
			if details.ExpiresAt == nil || expiresAt.Before(*details.ExpiresAt) {
				copy := expiresAt
				details.ExpiresAt = &copy
			}
			fileExpiresAt = &expiresAt
			remaining = remainingSeconds(expiresAt, time.Now())
		}
		details.Files = append(details.Files, shareFile{
			Name: filepath.Base(filepath.FromSlash(rel)), Path: rel, Size: info.Size(),
			ExpiresAt: fileExpiresAt, RemainingSeconds: func() *int64 {
				if fileExpiresAt == nil {
					return nil
				}
				return &remaining
			}(),
			DownloadURL: fmt.Sprintf("/share-download/%s/%d", id, index), index: index,
		})
	}
	if len(details.Files) == 0 {
		if hadExpiredFile {
			return shareDetails{}, errShareExpired
		}
		return shareDetails{}, errShareNotFound
	}
	return details, nil
}

func (s *server) shareAPI(w http.ResponseWriter, r *http.Request, id string) {
	details, err := s.resolveShare(id)
	if err != nil {
		shareNotFound(w, r, err)
		return
	}
	details.shareLinks = s.shareLinksFor(r, id)
	writeJSON(w, http.StatusOK, details)
}

func (s *server) publicShareAPI(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		methodNotAllowed(w)
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, "/api/share/")
	parts := strings.Split(rest, "/")
	if len(parts) == 1 && validShareID(parts[0]) {
		s.shareAPI(w, r, parts[0])
		return
	}
	if len(parts) == 2 && validShareID(parts[0]) && parts[1] == "qr.png" {
		if _, err := s.resolveShare(parts[0]); err != nil {
			shareNotFound(w, r, err)
			return
		}
		link := s.shareLinksFor(r, parts[0]).ShareURL
		png, err := qrcode.Encode(link, qrcode.Medium, 256)
		if err != nil {
			http.Error(w, "生成二维码失败", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "image/png")
		w.Header().Set("Cache-Control", "public, max-age=300")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.WriteHeader(http.StatusOK)
		if r.Method == http.MethodGet {
			_, _ = w.Write(png)
		}
		return
	}
	http.NotFound(w, r)
}

func (s *server) publicShareDownload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		methodNotAllowed(w)
		return
	}
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/share-download/"), "/")
	if len(parts) < 1 || len(parts) > 2 || !validShareID(parts[0]) {
		http.NotFound(w, r)
		return
	}
	details, err := s.resolveShare(parts[0])
	if err != nil {
		shareNotFound(w, r, err)
		return
	}
	if len(parts) == 2 {
		index, err := strconv.Atoi(parts[1])
		if err != nil || index < 0 {
			http.NotFound(w, r)
			return
		}
		for _, file := range details.Files {
			if file.index == index {
				s.serveSharedFile(w, r, file)
				return
			}
		}
		http.NotFound(w, r)
		return
	}
	s.serveSharedZip(w, r, parts[0], details.Files)
}

func (s *server) serveSharedFile(w http.ResponseWriter, r *http.Request, file shareFile) {
	full, err := s.safePath(file.Path)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	f, err := os.Open(full)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		http.NotFound(w, r)
		return
	}
	if expiresAt, ok := s.expiration.Get(file.Path); ok && !expiresAt.After(time.Now()) {
		shareExpired(w)
		return
	}
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": info.Name()}))
	http.ServeContent(w, r, info.Name(), info.ModTime(), f)
}

func (s *server) serveSharedZip(w http.ResponseWriter, r *http.Request, id string, files []shareFile) {
	opened := make([]*os.File, 0, len(files))
	infos := make([]os.FileInfo, 0, len(files))
	for _, item := range files {
		full, err := s.safePath(item.Path)
		if err != nil {
			closeFiles(opened)
			http.NotFound(w, r)
			return
		}
		f, err := os.Open(full)
		if err != nil {
			closeFiles(opened)
			http.NotFound(w, r)
			return
		}
		info, err := f.Stat()
		if err != nil || !info.Mode().IsRegular() {
			_ = f.Close()
			closeFiles(opened)
			http.NotFound(w, r)
			return
		}
		if expiresAt, ok := s.expiration.Get(item.Path); ok && !expiresAt.After(time.Now()) {
			_ = f.Close()
			closeFiles(opened)
			shareExpired(w)
			return
		}
		opened = append(opened, f)
		infos = append(infos, info)
	}
	defer closeFiles(opened)
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=\"lanparcel-%s.zip\"", id))
	zw := zip.NewWriter(w)
	for i, file := range files {
		header, err := zip.FileInfoHeader(infos[i])
		if err == nil {
			header.Name = filepath.ToSlash(file.Path)
			header.Method = zip.Deflate
			var dst io.Writer
			dst, err = zw.CreateHeader(header)
			if err == nil {
				_, err = io.Copy(dst, opened[i])
			}
		}
		if err != nil {
			_ = zw.Close()
			return
		}
	}
	_ = zw.Close()
}

func shareNotFound(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, errShareExpired) {
		shareExpired(w)
		return
	}
	http.NotFound(w, r)
}

func (s *server) createShareEndpoint(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	var input createShareInput
	decoder := json.NewDecoder(r.Body)
	if err := decoder.Decode(&input); err != nil {
		http.Error(w, "分享请求格式无效", http.StatusBadRequest)
		return
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		http.Error(w, "分享请求格式无效", http.StatusBadRequest)
		return
	}
	record, err := s.createShare(input.Paths)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	details, err := s.resolveShare(record.ID)
	if err != nil {
		http.Error(w, "创建分享链接失败", http.StatusInternalServerError)
		return
	}
	details.shareLinks = s.shareLinksFor(r, record.ID)
	writeJSON(w, http.StatusCreated, details)
}
