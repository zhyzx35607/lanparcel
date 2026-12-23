// Package server implements the authenticated file-transfer HTTP interface.
package server

import (
	"archive/zip"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"mime"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/zhyzx35607/lanparcel/file_expiration"
	"github.com/zhyzx35607/lanparcel/qr_share"
	"github.com/zhyzx35607/lanparcel/recent_transfers"
	"github.com/zhyzx35607/lanparcel/text_transfer"
)

const tokenCookie = "lanparcel_token"

const shareUnlockCookiePrefix = "lanparcel_share_unlock_"

type server struct {
	root           string
	token          string
	receiveURL     string
	files          http.Handler
	texts          *text_transfer.Store
	expiration     *file_expiration.Store
	shares         *qr_share.Store
	shareUnlockKey []byte
	recent         *recent_transfers.Store
	textTransfer   http.Handler
	requestMu      sync.Mutex
	requests       map[string]*uploadRequestState
	uploadMu       sync.RWMutex
	uploads        map[string]*resumableUpload
}

// Config supplies runtime information that is only available after the
// listener has been created.
type Config struct {
	ReceiveURL string
}

const (
	resumableUploadLifetime = 24 * time.Hour
	resumableChunkLimit     = 4 << 20
	shareTextPreviewLimit   = 256 << 10
)

// resumableUpload is persisted in .lanparcel/uploads.json. The mutex is
// process-local and serializes PATCH and complete for one session.
type resumableUpload struct {
	mu             sync.Mutex `json:"-"`
	ID             string     `json:"id"`
	Name           string     `json:"name"`
	Path           string     `json:"path"`
	Size           int64      `json:"size"`
	Offset         int64      `json:"offset"`
	SHA256         string     `json:"sha256,omitempty"`
	FileExpiresIn  string     `json:"fileExpiresIn,omitempty"`
	ShareExpiresIn string     `json:"shareExpiresIn,omitempty"`
	ShareExpiresAt string     `json:"shareExpiresAt,omitempty"`
	ExpiresAt      time.Time  `json:"expiresAt"`
}

type resumableUploadInput struct {
	Name           string `json:"name"`
	Size           int64  `json:"size"`
	SHA256         string `json:"sha256"`
	Path           string `json:"path"`
	ExpiresIn      string `json:"expiresIn"`
	ShareExpiresIn string `json:"shareExpiresIn"`
	ShareExpiresAt string `json:"shareExpiresAt"`
}

type resumableUploadResponse struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	Path      string    `json:"path"`
	Size      int64     `json:"size"`
	Offset    int64     `json:"offset"`
	ChunkSize int64     `json:"chunkSize"`
	ExpiresAt time.Time `json:"expiresAt"`
}

type resumableUploadListItem struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	Path      string    `json:"path"`
	Size      int64     `json:"size"`
	Offset    int64     `json:"offset"`
	ExpiresAt time.Time `json:"expiresAt"`
}

// New creates a file-transfer handler rooted at dir. assets must contain the
// web interface at its filesystem root (including index.html).
func New(dir, token string, assets fs.FS) (http.Handler, error) {
	return NewWithConfig(dir, token, assets, Config{})
}

// NewWithConfig creates a file-transfer handler with optional runtime
// information such as the authenticated LAN receive URL.
func NewWithConfig(dir, token string, assets fs.FS, config Config) (http.Handler, error) {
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
	texts, err := text_transfer.Open(filepath.Join(root, ".lanparcel", "texts.json"))
	if err != nil {
		return nil, fmt.Errorf("初始化文字便签: %w", err)
	}
	textTransfer, err := text_transfer.New(root)
	if err != nil {
		return nil, fmt.Errorf("初始化文字收发: %w", err)
	}
	expiration, err := file_expiration.Open(root)
	if err != nil {
		return nil, fmt.Errorf("初始化文件有效期: %w", err)
	}
	shares, err := qr_share.Open(root)
	if err != nil {
		return nil, fmt.Errorf("初始化二维码分享: %w", err)
	}
	recent, err := recent_transfers.Open(root)
	if err != nil {
		return nil, fmt.Errorf("初始化最近传输: %w", err)
	}
	shareUnlockKey := make([]byte, 32)
	if _, err := rand.Read(shareUnlockKey); err != nil {
		return nil, fmt.Errorf("初始化分享解锁凭据: %w", err)
	}
	s := &server{root: root, token: token, receiveURL: config.ReceiveURL, requests: make(map[string]*uploadRequestState), uploads: make(map[string]*resumableUpload), texts: texts, expiration: expiration, shares: shares, shareUnlockKey: shareUnlockKey, recent: recent, textTransfer: textTransfer}
	if err := s.loadResumableUploads(); err != nil {
		return nil, fmt.Errorf("初始化断点上传: %w", err)
	}
	if assets != nil {
		s.files = http.FileServer(http.FS(assets))
	}
	return s, nil
}

func (s *server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, "/s/") {
		s.publicShortLink(w, r)
		return
	}
	if strings.HasPrefix(r.URL.Path, "/api/public-share/") {
		s.publicShareAPI(w, r)
		return
	}
	if strings.HasPrefix(r.URL.Path, "/api/share/") {
		s.publicShareAlias(w, r)
		return
	}
	if r.URL.Path == "/share.js" || r.URL.Path == "/share.css" || r.URL.Path == "/share-download.js" {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			methodNotAllowed(w)
			return
		}
		s.serveStatic(w, r, r.URL.Path)
		return
	}
	if r.URL.Path == "/favicon.ico" {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			methodNotAllowed(w)
			return
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if strings.HasPrefix(r.URL.Path, "/api/request/") {
		id := strings.TrimPrefix(r.URL.Path, "/api/request/")
		if !validRequestID(id) {
			http.NotFound(w, r)
			return
		}
		if r.Method != http.MethodGet {
			methodNotAllowed(w)
			return
		}
		s.requestStatus(w, r, id)
		return
	}
	if strings.HasPrefix(r.URL.Path, "/api/request-upload/") {
		id := strings.TrimPrefix(r.URL.Path, "/api/request-upload/")
		if !validRequestID(id) {
			http.NotFound(w, r)
			return
		}
		if r.Method != http.MethodPost {
			methodNotAllowed(w)
			return
		}
		s.requestUpload(w, r, id)
		return
	}
	if strings.HasPrefix(r.URL.Path, "/request/") {
		id := strings.TrimPrefix(r.URL.Path, "/request/")
		if !validRequestID(id) {
			http.NotFound(w, r)
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			methodNotAllowed(w)
			return
		}
		s.visitorPage(w, r)
		return
	}
	if !s.authorize(w, r) {
		if r.Method == http.MethodGet || r.Method == http.MethodHead {
			if r.URL.Path == "/app.js" || r.URL.Path == "/request.js" || r.URL.Path == "/style.css" || r.URL.Path == "/share.js" || r.URL.Path == "/share.css" || r.URL.Path == "/share-download.js" {
				s.serveStatic(w, r, r.URL.Path)
				return
			}
		}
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

func (s *server) visitorPage(w http.ResponseWriter, r *http.Request) {
	if s.files == nil {
		http.Error(w, "网页资源不可用", http.StatusInternalServerError)
		return
	}
	id := strings.TrimPrefix(r.URL.Path, "/request/")
	request := s.getRequest(id)
	if request == nil {
		http.NotFound(w, r)
		return
	}
	request.mu.Lock()
	closed, expired := request.closed, !request.expiresAt.After(time.Now())
	request.mu.Unlock()
	if expired {
		s.removeRequest(id)
		http.Error(w, "上传请求已过期", http.StatusGone)
		return
	}
	if closed {
		http.Error(w, "上传请求已关闭", http.StatusGone)
		return
	}
	s.serveStatic(w, r, "/request.html")
}

func (s *server) serveStatic(w http.ResponseWriter, r *http.Request, staticPath string) {
	if s.files == nil {
		http.NotFound(w, r)
		return
	}
	clone := r.Clone(r.Context())
	urlCopy := *r.URL
	urlCopy.Path = staticPath
	urlCopy.RawPath = ""
	clone.URL = &urlCopy
	s.files.ServeHTTP(w, clone)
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
	if r.URL.Path == "/api/uploads" {
		s.resumableUploads(w, r)
		return
	}
	if strings.HasPrefix(r.URL.Path, "/api/uploads/") {
		s.resumableUploadByID(w, r, strings.TrimPrefix(r.URL.Path, "/api/uploads/"))
		return
	}
	if r.URL.Path == "/api/text-transfer" || strings.HasPrefix(r.URL.Path, "/api/text-transfer/") {
		s.textTransfer.ServeHTTP(w, r)
		return
	}
	switch r.URL.Path {
	case "/api/receive-address":
		s.receiveAddress(w, r)
	case "/api/receive-address/qr.png":
		s.receiveQR(w, r)
	case "/api/recent-transfers":
		s.recentTransfers(w, r)
	case "/api/share-links":
		if r.Method != http.MethodPost {
			methodNotAllowed(w)
			return
		}
		s.createShareLink(w, r)
	case "/api/text-shares":
		s.textShares(w, r)
	case "/api/requests":
		switch r.Method {
		case http.MethodGet:
			s.listRequests(w, r)
		case http.MethodPost:
			s.createRequest(w, r)
		default:
			methodNotAllowed(w)
		}
	case "/api/shares":
		s.createShareLink(w, r)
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
	case "/api/folder-upload":
		if r.Method != http.MethodPost {
			methodNotAllowed(w)
			return
		}
		s.folderUpload(w, r)
	case "/api/download":
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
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
	case "/api/text-notes":
		s.textNotes(w, r)
	default:
		if strings.HasPrefix(r.URL.Path, "/api/recent-transfers/") {
			s.manageRecentTransfer(w, r, strings.TrimPrefix(r.URL.Path, "/api/recent-transfers/"))
			return
		}
		if strings.HasPrefix(r.URL.Path, "/api/share-links/") {
			id := strings.TrimPrefix(r.URL.Path, "/api/share-links/")
			if !validRequestID(id) {
				http.NotFound(w, r)
				return
			}
			s.manageShareLink(w, r, id)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/api/text-notes/") {
			id := strings.TrimPrefix(r.URL.Path, "/api/text-notes/")
			if !validTextNoteID(id) {
				http.NotFound(w, r)
				return
			}
			if r.Method != http.MethodDelete {
				methodNotAllowed(w)
				return
			}
			if err := s.texts.Delete(id); err != nil {
				if errors.Is(err, text_transfer.ErrNotFound) {
					http.NotFound(w, r)
					return
				}
				http.Error(w, "删除便签失败", http.StatusInternalServerError)
				return
			}
			writeJSON(w, http.StatusOK, map[string]bool{"deleted": true})
			return
		}
		if strings.HasPrefix(r.URL.Path, "/api/requests/") {
			id := strings.TrimPrefix(r.URL.Path, "/api/requests/")
			if !validRequestID(id) {
				http.NotFound(w, r)
				return
			}
			s.manageRequest(w, r, id)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/api/request-file/") {
			id := strings.TrimPrefix(r.URL.Path, "/api/request-file/")
			if !validRequestID(id) {
				http.NotFound(w, r)
				return
			}
			if r.Method != http.MethodGet {
				methodNotAllowed(w)
				return
			}
			s.downloadRequestFile(w, r, id)
			return
		}
		http.NotFound(w, r)
	}
}

func (s *server) receiveAddress(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w)
		return
	}
	if s.receiveURL == "" {
		http.Error(w, "接收地址不可用", http.StatusServiceUnavailable)
		return
	}

	receiveURL, err := url.Parse(s.receiveURL)
	if err != nil || !receiveURL.IsAbs() || receiveURL.Host == "" {
		http.Error(w, "接收地址配置无效", http.StatusInternalServerError)
		return
	}
	qrURL := *receiveURL
	qrURL.Path = "/api/receive-address/qr.png"
	qrURL.RawPath = ""
	query := qrURL.Query()
	query.Set("token", s.token)
	qrURL.RawQuery = query.Encode()

	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, struct {
		URL   string `json:"url"`
		QRURL string `json:"qrURL"`
	}{URL: s.receiveURL, QRURL: qrURL.String()})
}

func (s *server) receiveQR(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		methodNotAllowed(w)
		return
	}
	if s.receiveURL == "" {
		http.Error(w, "接收地址不可用", http.StatusServiceUnavailable)
		return
	}
	image, err := qr_share.PNG(s.receiveURL)
	if err != nil {
		http.Error(w, "生成二维码失败", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Content-Disposition", `inline; filename="lanparcel-receive-qr.png"`)
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodGet {
		_, _ = w.Write(image)
	}
}

func (s *server) resumableUploadPath() string {
	return filepath.Join(s.root, ".lanparcel", "uploads.json")
}

func (s *server) loadResumableUploads() error {
	data, err := os.ReadFile(s.resumableUploadPath())
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var stored map[string]*resumableUpload
	if err := json.Unmarshal(data, &stored); err != nil {
		return err
	}
	now := time.Now()
	for id, up := range stored {
		if up == nil || !validRequestID(id) || up.ID != id || !up.ExpiresAt.After(now) || up.Size < 0 || up.Offset < 0 || up.Offset > up.Size || !validFilename(up.Name) {
			if up != nil {
				_ = os.Remove(filepath.Join(s.root, ".lanparcel", "uploads", id+".part"))
			}
			delete(stored, id)
			continue
		}
		part := filepath.Join(s.root, ".lanparcel", "uploads", id+".part")
		info, statErr := os.Stat(part)
		if statErr != nil || !info.Mode().IsRegular() {
			delete(stored, id)
			continue
		}
		if info.Size() < up.Offset {
			up.Offset = info.Size()
		}
		if info.Size() > up.Offset {
			if err := os.Truncate(part, up.Offset); err != nil {
				delete(stored, id)
				_ = os.Remove(part)
			}
		}
		up.mu = sync.Mutex{}
	}
	s.uploadMu.Lock()
	s.uploads = stored
	s.uploadMu.Unlock()
	return s.writeResumableUploads()
}

func (s *server) writeResumableUploads() error {
	return s.writeResumableUploadsSkipping(nil)
}

func (s *server) writeResumableUploadsSkipping(skip *resumableUpload) error {
	s.uploadMu.RLock()
	stored := make(map[string]*resumableUpload, len(s.uploads))
	for id, up := range s.uploads {
		if up != skip {
			up.mu.Lock()
		}
		copy := &resumableUpload{
			ID:             up.ID,
			Name:           up.Name,
			Path:           up.Path,
			Size:           up.Size,
			Offset:         up.Offset,
			SHA256:         up.SHA256,
			FileExpiresIn:  up.FileExpiresIn,
			ShareExpiresIn: up.ShareExpiresIn,
			ShareExpiresAt: up.ShareExpiresAt,
			ExpiresAt:      up.ExpiresAt,
		}
		if up != skip {
			up.mu.Unlock()
		}
		stored[id] = copy
	}
	s.uploadMu.RUnlock()
	data, err := json.MarshalIndent(stored, "", "  ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(s.resumableUploadPath())
	tmp, err := os.CreateTemp(dir, ".uploads-*.tmp")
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
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, s.resumableUploadPath())
}

func (s *server) getResumableUpload(id string) *resumableUpload {
	s.uploadMu.RLock()
	up := s.uploads[id]
	s.uploadMu.RUnlock()
	return up
}

func (s *server) removeResumableUpload(id string, up *resumableUpload) error {
	s.uploadMu.Lock()
	if current := s.uploads[id]; current == up {
		delete(s.uploads, id)
	}
	s.uploadMu.Unlock()
	_ = os.Remove(filepath.Join(s.root, ".lanparcel", "uploads", id+".part"))
	return s.writeResumableUploads()
}

func (s *server) resumableUploadResponse(up *resumableUpload) resumableUploadResponse {
	return resumableUploadResponse{ID: up.ID, Name: up.Name, Path: up.Path, Size: up.Size, Offset: up.Offset, ChunkSize: resumableChunkLimit, ExpiresAt: up.ExpiresAt}
}

func (s *server) resumableUploads(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		var list []resumableUploadListItem
		now := time.Now()
		s.uploadMu.RLock()
		items := make([]*resumableUpload, 0, len(s.uploads))
		for _, up := range s.uploads {
			items = append(items, up)
		}
		s.uploadMu.RUnlock()
		for _, up := range items {
			up.mu.Lock()
			if !up.ExpiresAt.After(now) {
				up.mu.Unlock()
				continue
			}
			list = append(list, resumableUploadListItem{ID: up.ID, Name: up.Name, Path: up.Path, Size: up.Size, Offset: up.Offset, ExpiresAt: up.ExpiresAt})
			up.mu.Unlock()
		}
		if list == nil {
			list = []resumableUploadListItem{}
		}
		writeJSON(w, http.StatusOK, list)
	case http.MethodPost:
		var input resumableUploadInput
		decoder := json.NewDecoder(io.LimitReader(r.Body, 1<<20))
		if err := decoder.Decode(&input); err != nil {
			http.Error(w, "请求格式无效", http.StatusBadRequest)
			return
		}
		if !validFilename(input.Name) || input.Size < 0 || input.Size > 1<<50 {
			http.Error(w, "文件名或大小无效", http.StatusBadRequest)
			return
		}
		if input.SHA256 != "" {
			if len(input.SHA256) != sha256.Size*2 {
				http.Error(w, "SHA-256 格式无效", http.StatusBadRequest)
				return
			}
			if _, err := hex.DecodeString(input.SHA256); err != nil {
				http.Error(w, "SHA-256 格式无效", http.StatusBadRequest)
				return
			}
			input.SHA256 = strings.ToLower(input.SHA256)
		}
		rel, err := cleanRel(input.Path)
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
		if input.ExpiresIn != "" {
			d, parseErr := time.ParseDuration(input.ExpiresIn)
			if parseErr != nil || d <= 0 {
				http.Error(w, "有效期格式无效，请使用 1h、24h 等写法", http.StatusBadRequest)
				return
			}
		}
		if _, _, err := parseShareExpiration(input.ShareExpiresIn, input.ShareExpiresAt, time.Now()); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		id, err := newRequestID()
		if err != nil {
			http.Error(w, "创建上传会话失败", http.StatusInternalServerError)
			return
		}
		uploadDir := filepath.Join(s.root, ".lanparcel", "uploads")
		if err := os.MkdirAll(uploadDir, 0700); err != nil {
			http.Error(w, "创建上传会话失败", http.StatusInternalServerError)
			return
		}
		part := filepath.Join(uploadDir, id+".part")
		f, err := os.OpenFile(part, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if err != nil {
			http.Error(w, "创建上传会话失败", http.StatusInternalServerError)
			return
		}
		if err := f.Close(); err != nil {
			_ = os.Remove(part)
			http.Error(w, "创建上传会话失败", http.StatusInternalServerError)
			return
		}
		up := &resumableUpload{ID: id, Name: input.Name, Path: rel, Size: input.Size, SHA256: input.SHA256, FileExpiresIn: input.ExpiresIn, ShareExpiresIn: input.ShareExpiresIn, ShareExpiresAt: input.ShareExpiresAt, ExpiresAt: time.Now().Add(resumableUploadLifetime)}
		s.uploadMu.Lock()
		s.uploads[id] = up
		s.uploadMu.Unlock()
		if err := s.writeResumableUploads(); err != nil {
			_ = s.removeResumableUpload(id, up)
			http.Error(w, "保存上传会话失败", http.StatusInternalServerError)
			return
		}
		writeJSON(w, http.StatusCreated, s.resumableUploadResponse(up))
	default:
		methodNotAllowed(w)
	}
}

func (s *server) resumableUploadByID(w http.ResponseWriter, r *http.Request, id string) {
	parts := strings.Split(id, "/")
	if len(parts) == 2 && parts[1] == "complete" {
		id = parts[0]
		if r.Method != http.MethodPost {
			methodNotAllowed(w)
			return
		}
		s.completeResumableUpload(w, r, id)
		return
	}
	if len(parts) != 1 || !validRequestID(id) {
		http.NotFound(w, r)
		return
	}
	up := s.getResumableUpload(id)
	if up == nil {
		http.NotFound(w, r)
		return
	}
	up.mu.Lock()
	if !up.ExpiresAt.After(time.Now()) {
		up.mu.Unlock()
		go s.removeResumableUpload(id, up)
		http.Error(w, "上传会话已过期", http.StatusGone)
		return
	}
	switch r.Method {
	case http.MethodHead:
		w.Header().Set("Upload-Offset", strconv.FormatInt(up.Offset, 10))
		w.Header().Set("Upload-Length", strconv.FormatInt(up.Size, 10))
		w.Header().Set("Upload-Expires-At", up.ExpiresAt.UTC().Format(time.RFC3339))
		up.mu.Unlock()
		w.WriteHeader(http.StatusOK)
	case http.MethodPatch:
		s.patchResumableUpload(w, r, up)
		up.mu.Unlock()
	case http.MethodDelete:
		up.mu.Unlock()
		if err := s.removeResumableUpload(id, up); err != nil {
			http.Error(w, "取消上传失败", http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusNoContent)
		return
	default:
		methodNotAllowed(w)
	}
}

func (s *server) patchResumableUpload(w http.ResponseWriter, r *http.Request, up *resumableUpload) {
	if r.Header.Get("Content-Type") != "application/offset+octet-stream" {
		http.Error(w, "Content-Type 必须为 application/offset+octet-stream", http.StatusUnsupportedMediaType)
		return
	}
	offsetText := r.Header.Get("Upload-Offset")
	offset, err := strconv.ParseInt(offsetText, 10, 64)
	if err != nil || offset < 0 || offset != up.Offset {
		w.Header().Set("Upload-Offset", strconv.FormatInt(up.Offset, 10))
		w.WriteHeader(http.StatusConflict)
		return
	}
	if offset > up.Size {
		http.Error(w, "偏移超出文件大小", http.StatusConflict)
		return
	}
	body := io.LimitReader(r.Body, resumableChunkLimit+1)
	chunk, err := io.ReadAll(body)
	if err != nil {
		http.Error(w, "读取上传分块失败", http.StatusBadRequest)
		return
	}
	if len(chunk) > resumableChunkLimit || int64(len(chunk)) > up.Size-offset {
		http.Error(w, "上传分块大小无效", http.StatusRequestEntityTooLarge)
		return
	}
	part := filepath.Join(s.root, ".lanparcel", "uploads", up.ID+".part")
	f, err := os.OpenFile(part, os.O_WRONLY, 0600)
	if err != nil {
		http.Error(w, "打开上传分块失败", http.StatusInternalServerError)
		return
	}
	if _, err := f.Seek(offset, io.SeekStart); err == nil {
		_, err = f.Write(chunk)
	}
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil || closeErr != nil {
		_ = os.Truncate(part, offset)
		http.Error(w, "写入上传分块失败", http.StatusInternalServerError)
		return
	}
	up.Offset += int64(len(chunk))
	if err := s.writeResumableUploadsSkipping(up); err != nil {
		up.Offset -= int64(len(chunk))
		_ = os.Truncate(part, up.Offset)
		http.Error(w, "保存上传进度失败", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Upload-Offset", strconv.FormatInt(up.Offset, 10))
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) completeResumableUpload(w http.ResponseWriter, r *http.Request, id string) {
	up := s.getResumableUpload(id)
	if up == nil {
		http.NotFound(w, r)
		return
	}
	up.mu.Lock()
	defer up.mu.Unlock()
	if !up.ExpiresAt.After(time.Now()) {
		go s.removeResumableUpload(id, up)
		http.Error(w, "上传会话已过期", http.StatusGone)
		return
	}
	if up.Offset != up.Size {
		http.Error(w, "文件尚未上传完成", http.StatusConflict)
		return
	}
	part := filepath.Join(s.root, ".lanparcel", "uploads", id+".part")
	f, err := os.Open(part)
	if err != nil {
		http.Error(w, "上传临时文件不存在", http.StatusGone)
		return
	}
	hash := sha256.New()
	_, copyErr := io.Copy(hash, io.LimitReader(f, up.Size+1))
	closeErr := f.Close()
	if copyErr != nil || closeErr != nil {
		http.Error(w, "计算文件摘要失败", http.StatusInternalServerError)
		return
	}
	if digest := hex.EncodeToString(hash.Sum(nil)); up.SHA256 != "" && !strings.EqualFold(digest, up.SHA256) {
		http.Error(w, "文件 SHA-256 校验失败", http.StatusUnprocessableEntity)
		return
	}
	digest := hex.EncodeToString(hash.Sum(nil))
	dir, err := s.safePath(up.Path)
	if err != nil {
		http.Error(w, "无法访问目标目录", http.StatusBadRequest)
		return
	}
	if info, statErr := os.Stat(dir); statErr != nil || !info.IsDir() {
		http.Error(w, "目标目录不存在", http.StatusNotFound)
		return
	}
	destination, finalPath, err := createUniqueFile(dir, up.Name)
	if err != nil {
		http.Error(w, "无法创建目标文件", http.StatusInternalServerError)
		return
	}
	_ = destination.Close()
	_ = os.Remove(finalPath)
	if err := os.Rename(part, finalPath); err != nil {
		_ = os.Remove(finalPath)
		http.Error(w, "保存目标文件失败", http.StatusInternalServerError)
		return
	}
	relative := filepath.ToSlash(filepath.Join(filepath.FromSlash(up.Path), filepath.Base(finalPath)))
	uploaded := uploadedFile{Name: filepath.Base(finalPath), Path: relative, Size: up.Size}
	var expiresAt *time.Time
	var remaining *int64
	if up.FileExpiresIn != "" {
		duration, parseErr := time.ParseDuration(up.FileExpiresIn)
		if parseErr != nil || duration <= 0 {
			_ = os.Remove(finalPath)
			http.Error(w, "有效期格式无效", http.StatusBadRequest)
			return
		}
		expirationTime := time.Now().Add(duration)
		if err := s.expiration.Set([]string{relative}, expirationTime); err != nil {
			_ = os.Remove(finalPath)
			http.Error(w, "保存文件有效期失败", http.StatusInternalServerError)
			return
		}
		remainingValue := remainingSeconds(expirationTime, time.Now())
		remaining = &remainingValue
		expiresAt = &expirationTime
		uploaded.ExpiresAt = expiresAt
	} else if err := s.expiration.Clear([]string{relative}); err != nil {
		_ = os.Remove(finalPath)
		http.Error(w, "清除文件有效期失败", http.StatusInternalServerError)
		return
	}
	share, err := s.createShareResponseWithExpiration(r, []string{relative}, up.ShareExpiresIn, up.ShareExpiresAt)
	if err != nil {
		_ = s.expiration.Clear([]string{relative})
		_ = os.Remove(finalPath)
		http.Error(w, "生成分享链接失败", http.StatusInternalServerError)
		return
	}
	setUploadedShare(&uploaded, share)
	s.uploadMu.Lock()
	if current := s.uploads[id]; current == up {
		delete(s.uploads, id)
	}
	s.uploadMu.Unlock()
	if err := s.writeResumableUploadsSkipping(up); err != nil {
		log.Printf("清理断点上传会话失败（%s）: %v", id, err)
	}
	writeJSON(w, http.StatusCreated, uploadResponse{
		Files: []uploadedFile{uploaded}, OwnerToken: share.OwnerToken, CreatedAt: share.CreatedAt, ExpiresAt: expiresAt,
		ShareExpiresAt: share.ExpiresAt, RemainingSeconds: remaining, ShareID: share.ID,
		ShareURL: share.URL, ShortURL: share.ShortURL, QRURL: share.QRURL, ZipURL: share.ZipURL, SHA256: digest,
	})
}

type publicShareFile struct {
	Name         string `json:"name"`
	RelativePath string `json:"relativePath,omitempty"`
	Size         int64  `json:"size"`
	DownloadURL  string `json:"downloadURL"`
	PreviewURL   string `json:"previewURL,omitempty"`
}

type publicShareResponse struct {
	ID               string            `json:"id"`
	ShareID          string            `json:"shareId"`
	OwnerToken       string            `json:"ownerToken,omitempty"`
	CreatedAt        time.Time         `json:"createdAt"`
	Name             string            `json:"name"`
	Type             string            `json:"type"`
	Text             string            `json:"text,omitempty"`
	Content          string            `json:"content,omitempty"`
	URL              string            `json:"url"`
	ShareURL         string            `json:"shareURL"`
	ShortURL         string            `json:"shortURL"`
	QRURL            string            `json:"qrURL"`
	ZipURL           string            `json:"zipURL"`
	ExpiresAt        *time.Time        `json:"expiresAt,omitempty"`
	Closed           bool              `json:"closed,omitempty"`
	Expired          bool              `json:"expired"`
	Locked           bool              `json:"locked,omitempty"`
	PasswordRequired bool              `json:"passwordRequired,omitempty"`
	ItemCount        int               `json:"itemCount"`
	Files            []publicShareFile `json:"files"`
}

func (s *server) publicShareAlias(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/api/share/")
	if strings.HasSuffix(rest, "/qr.png") {
		id := strings.TrimSuffix(rest, "/qr.png")
		if !validRequestID(id) {
			http.NotFound(w, r)
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			methodNotAllowed(w)
			return
		}
		s.publicShareQR(w, r, id)
		return
	}
	if strings.Contains(rest, "/") || !validRequestID(rest) {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		methodNotAllowed(w)
		return
	}
	share, ok := s.shares.Get(rest)
	if !ok {
		http.NotFound(w, r)
		return
	}
	if r.Method == http.MethodHead {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		return
	}
	writeJSON(w, http.StatusOK, s.publicShareResponse(r, share))
}

func (s *server) publicShortLink(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		methodNotAllowed(w)
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, "/s/")
	if strings.HasSuffix(rest, "/qr.png") {
		id := strings.TrimSuffix(rest, "/qr.png")
		if !validRequestID(id) {
			http.NotFound(w, r)
			return
		}
		s.publicShareQR(w, r, id)
		return
	}
	if strings.HasSuffix(rest, "/zip") {
		id := strings.TrimSuffix(rest, "/zip")
		if !validRequestID(id) {
			http.NotFound(w, r)
			return
		}
		if r.Method != http.MethodGet {
			methodNotAllowed(w)
			return
		}
		s.publicShareZIP(w, r, id)
		return
	}
	if strings.Contains(rest, "/") || !validRequestID(rest) {
		http.NotFound(w, r)
		return
	}
	_, ok := s.shares.Get(rest)
	if !ok {
		http.NotFound(w, r)
		return
	}
	if s.files == nil {
		http.Error(w, "网页资源不可用", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	s.serveStatic(w, r, "/share.html")
}

func (s *server) publicShareAPI(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead && r.Method != http.MethodPost {
		methodNotAllowed(w)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	rest := strings.TrimPrefix(r.URL.Path, "/api/public-share/")
	parts := strings.Split(rest, "/")
	if len(parts) == 1 && validRequestID(parts[0]) {
		if r.Method != http.MethodGet {
			methodNotAllowed(w)
			return
		}
		share, ok := s.shares.Get(parts[0])
		if !ok {
			http.NotFound(w, r)
			return
		}
		writeJSON(w, http.StatusOK, s.publicShareResponse(r, share))
		return
	}
	if len(parts) == 2 && parts[1] == "unlock" && validRequestID(parts[0]) {
		if r.Method != http.MethodPost {
			methodNotAllowed(w)
			return
		}
		s.publicShareUnlock(w, r, parts[0])
		return
	}
	if len(parts) == 3 && parts[1] == "download" && validRequestID(parts[0]) {
		if r.Method != http.MethodGet {
			methodNotAllowed(w)
			return
		}
		index, err := strconv.Atoi(parts[2])
		if err != nil || index < 0 {
			http.NotFound(w, r)
			return
		}
		s.publicShareDownload(w, r, parts[0], index)
		return
	}
	if len(parts) == 3 && parts[1] == "preview" && validRequestID(parts[0]) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			methodNotAllowed(w)
			return
		}
		index, err := strconv.Atoi(parts[2])
		if err != nil || index < 0 {
			http.NotFound(w, r)
			return
		}
		s.publicSharePreview(w, r, parts[0], index)
		return
	}
	if len(parts) == 2 && parts[1] == "checksums" && validRequestID(parts[0]) {
		if r.Method != http.MethodPost {
			methodNotAllowed(w)
			return
		}
		s.publicShareChecksums(w, r, parts[0])
		return
	}
	if len(parts) == 2 && parts[1] == "zip" && validRequestID(parts[0]) {
		if r.Method != http.MethodGet && r.Method != http.MethodPost {
			methodNotAllowed(w)
			return
		}
		s.publicShareZIP(w, r, parts[0])
		return
	}
	http.NotFound(w, r)
}

func (s *server) publicShareUnlock(w http.ResponseWriter, r *http.Request, id string) {
	share, ok := s.shares.Get(id)
	if !ok {
		http.NotFound(w, r)
		return
	}
	if !s.shareAvailable(share, time.Now()) {
		shareExpired(w)
		return
	}
	if share.PasswordHash == "" {
		writeJSON(w, http.StatusOK, s.publicShareResponse(r, share))
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	decoder := json.NewDecoder(r.Body)
	var input struct {
		Password string `json:"password"`
	}
	if err := decoder.Decode(&input); err != nil {
		http.Error(w, "分享密码请求格式无效", http.StatusBadRequest)
		return
	}
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		http.Error(w, "分享密码请求格式无效", http.StatusBadRequest)
		return
	}
	if !s.shares.VerifyPassword(id, input.Password) {
		http.Error(w, "分享密码错误", http.StatusUnauthorized)
		return
	}

	http.SetCookie(w, s.newShareUnlockCookie(r, share))
	writeJSON(w, http.StatusOK, s.shareResponse(r, share))
}

func (s *server) requireShareUnlocked(w http.ResponseWriter, r *http.Request, share qr_share.Share) bool {
	if s.shareUnlocked(r, share) {
		return true
	}
	http.Error(w, "请先输入密码解锁分享", http.StatusUnauthorized)
	return false
}

func (s *server) shareUnlocked(r *http.Request, share qr_share.Share) bool {
	if share.PasswordHash == "" {
		return true
	}
	cookie, err := r.Cookie(shareUnlockCookiePrefix + share.ID)
	if err != nil {
		return false
	}
	want := s.shareUnlockCookieValue(share.ID)
	return hmac.Equal([]byte(cookie.Value), []byte(want))
}

func (s *server) newShareUnlockCookie(r *http.Request, share qr_share.Share) *http.Cookie {
	cookie := &http.Cookie{
		Name:     shareUnlockCookiePrefix + share.ID,
		Value:    s.shareUnlockCookieValue(share.ID),
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	}
	if r.TLS != nil || strings.TrimSpace(strings.Split(r.Header.Get("X-Forwarded-Proto"), ",")[0]) == "https" {
		cookie.Secure = true
	}
	if share.ExpiresAt != nil {
		cookie.Expires = *share.ExpiresAt
	}
	return cookie
}

func (s *server) shareUnlockCookieValue(id string) string {
	mac := hmac.New(sha256.New, s.shareUnlockKey)
	_, _ = mac.Write([]byte(id))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func (s *server) publicShareQR(w http.ResponseWriter, r *http.Request, id string) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		methodNotAllowed(w)
		return
	}
	share, ok := s.shares.Get(id)
	if !ok {
		http.NotFound(w, r)
		return
	}
	if !s.shareAvailable(share, time.Now()) {
		shareExpired(w)
		return
	}
	content := s.shareURL(r, id)
	image, err := qr_share.PNG(content)
	if err != nil {
		http.Error(w, "生成二维码失败", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Content-Disposition", `attachment; filename="lanparcel-qr.png"`)
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodGet {
		_, _ = w.Write(image)
	}
}

func (s *server) publicShareDownload(w http.ResponseWriter, r *http.Request, id string, index int) {
	share, ok := s.shares.Get(id)
	if !ok {
		http.NotFound(w, r)
		return
	}
	if !s.requireShareUnlocked(w, r, share) {
		return
	}
	if !s.shareAvailable(share, time.Now()) {
		shareExpired(w)
		return
	}
	if index >= len(share.Files) {
		http.NotFound(w, r)
		return
	}
	file, err := s.openShareFile(share.Files[index])
	if err != nil {
		if errors.Is(err, errShareExpired) {
			shareExpired(w)
		} else {
			http.NotFound(w, r)
		}
		return
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		http.Error(w, "读取文件信息失败", http.StatusInternalServerError)
		return
	}
	etag, err := s.fileETag(file, info)
	if err != nil {
		http.Error(w, "读取文件摘要失败", http.StatusInternalServerError)
		return
	}
	w.Header().Set("ETag", etag)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": info.Name()}))
	response := expiringResponseWriter{ResponseWriter: w, available: func() bool { return s.shareAvailableNow(id) }}
	http.ServeContent(response, r, info.Name(), info.ModTime(), file)
}

func (s *server) publicSharePreview(w http.ResponseWriter, r *http.Request, id string, index int) {
	share, ok := s.shares.Get(id)
	if !ok {
		http.NotFound(w, r)
		return
	}
	if !s.requireShareUnlocked(w, r, share) {
		return
	}
	if !s.shareAvailable(share, time.Now()) {
		shareExpired(w)
		return
	}
	if index >= len(share.Files) {
		http.NotFound(w, r)
		return
	}
	contentType, supported := sharePreviewContentType(share.Files[index].Name)
	if !supported {
		http.NotFound(w, r)
		return
	}
	file, err := s.openShareFile(share.Files[index])
	if err != nil {
		if errors.Is(err, errShareExpired) {
			shareExpired(w)
		} else {
			w.Header().Set("X-Preview-Error", "unavailable")
			w.WriteHeader(http.StatusNoContent)
		}
		return
	}
	defer file.Close()
	info, _ := file.Stat()
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Disposition", mime.FormatMediaType("inline", map[string]string{"filename": info.Name()}))
	if isShareTextPreview(share.Files[index].Name) {
		contents, err := io.ReadAll(io.LimitReader(file, shareTextPreviewLimit+1))
		if err != nil {
			http.Error(w, "读取预览文件失败", http.StatusInternalServerError)
			return
		}
		truncated := len(contents) > shareTextPreviewLimit
		if truncated {
			contents = trimIncompleteUTF8Suffix(contents[:shareTextPreviewLimit])
			w.Header().Set("X-Preview-Truncated", "true")
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(contents)))
		w.WriteHeader(http.StatusOK)
		if r.Method == http.MethodGet {
			response := expiringResponseWriter{ResponseWriter: w, available: func() bool { return s.shareAvailableNow(id) }}
			_, _ = response.Write(contents)
		}
		return
	}
	response := expiringResponseWriter{ResponseWriter: w, available: func() bool { return s.shareAvailableNow(id) }}
	http.ServeContent(response, r, info.Name(), info.ModTime(), file)
}

func sharePreviewContentType(name string) (string, bool) {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".txt", ".md", ".json", ".csv", ".log":
		return "text/plain; charset=utf-8", true
	case ".jpg", ".jpeg":
		return "image/jpeg", true
	case ".png":
		return "image/png", true
	case ".webp":
		return "image/webp", true
	case ".mp3":
		return "audio/mpeg", true
	default:
		return "", false
	}
}

func isShareTextPreview(name string) bool {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".txt", ".md", ".json", ".csv", ".log":
		return true
	default:
		return false
	}
}

func trimIncompleteUTF8Suffix(contents []byte) []byte {
	for start := len(contents) - 1; start >= 0 && start >= len(contents)-utf8.UTFMax; start-- {
		if utf8.Valid(contents[:start]) && !utf8.FullRune(contents[start:]) {
			return contents[:start]
		}
	}
	return contents
}

func (s *server) publicShareZIP(w http.ResponseWriter, r *http.Request, id string) {
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		methodNotAllowed(w)
		return
	}
	share, ok := s.shares.Get(id)
	if !ok {
		http.NotFound(w, r)
		return
	}
	if !s.requireShareUnlocked(w, r, share) {
		return
	}
	indices := make([]int, 0, len(share.Files))
	archiveName := "lanparcel.zip"
	if r.Method == http.MethodGet {
		for i := range share.Files {
			indices = append(indices, i)
		}
	} else {
		var request struct {
			Indices []int  `json:"indices"`
			Name    string `json:"name"`
		}
		r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
		decoder := json.NewDecoder(r.Body)
		if err := decoder.Decode(&request); err != nil {
			http.Error(w, "打包请求格式无效", http.StatusBadRequest)
			return
		}
		var extra any
		if err := decoder.Decode(&extra); err != io.EOF {
			http.Error(w, "打包请求格式无效", http.StatusBadRequest)
			return
		}
		if len(request.Indices) == 0 {
			http.Error(w, "请选择至少一个分享文件", http.StatusBadRequest)
			return
		}
		seen := make(map[int]bool, len(request.Indices))
		for _, index := range request.Indices {
			if index < 0 || index >= len(share.Files) || seen[index] {
				http.Error(w, "所选分享文件无效", http.StatusBadRequest)
				return
			}
			seen[index] = true
			indices = append(indices, index)
		}
		name, err := zipArchiveName(request.Name)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		archiveName = name
	}
	if !s.shareAvailable(share, time.Now()) {
		shareExpired(w)
		return
	}
	archiveNames := make([]string, len(indices))
	for i, index := range indices {
		member := share.Files[index]
		name, err := cleanRel(member.Name)
		if err != nil || name == "" || name != member.Name {
			http.NotFound(w, r)
			return
		}
		archiveNames[i] = name
	}
	files := make([]*os.File, 0, len(indices))
	infos := make([]os.FileInfo, 0, len(indices))
	cleanup := func() {
		for _, file := range files {
			_ = file.Close()
		}
	}
	for _, index := range indices {
		member := share.Files[index]
		file, err := s.openShareFile(member)
		if err != nil {
			cleanup()
			if errors.Is(err, errShareExpired) {
				shareExpired(w)
			} else {
				http.NotFound(w, r)
			}
			return
		}
		info, err := file.Stat()
		if err != nil || !info.Mode().IsRegular() {
			_ = file.Close()
			cleanup()
			http.NotFound(w, r)
			return
		}
		files = append(files, file)
		infos = append(infos, info)
	}
	defer cleanup()
	if !s.shareAvailable(share, time.Now()) {
		shareExpired(w)
		return
	}
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": archiveName}))
	response := expiringResponseWriter{ResponseWriter: w, available: func() bool { return s.shareAvailableNow(id) }}
	archive := zip.NewWriter(response)
	for i := range indices {
		header, err := zip.FileInfoHeader(infos[i])
		if err == nil {
			header.Name = archiveNames[i]
			header.Method = zip.Deflate
			var dst io.Writer
			dst, err = archive.CreateHeader(header)
			if err == nil {
				_, err = io.Copy(dst, files[i])
			}
		}
		if err != nil {
			closeErr := archive.Close()
			if !errors.Is(err, errShareExpired) {
				if closeErr != nil {
					err = errors.Join(err, fmt.Errorf("finalize ZIP archive: %w", closeErr))
				}
				log.Printf("创建分享压缩包失败（%s）: 写入 %q: %v", id, archiveNames[i], err)
			} else if closeErr != nil && !errors.Is(closeErr, errShareExpired) {
				log.Printf("创建分享压缩包失败（%s）: 完成压缩包: %v", id, closeErr)
			}
			return
		}
	}
	if err := archive.Close(); err != nil && !errors.Is(err, errShareExpired) {
		log.Printf("创建分享压缩包失败（%s）: 完成压缩包: %v", id, err)
	}
}

func (s *server) publicShareChecksums(w http.ResponseWriter, r *http.Request, id string) {
	share, ok := s.shares.Get(id)
	if !ok {
		http.NotFound(w, r)
		return
	}
	if !s.requireShareUnlocked(w, r, share) {
		return
	}
	var request struct {
		Indices []int `json:"indices"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	decoder := json.NewDecoder(r.Body)
	if err := decoder.Decode(&request); err != nil {
		http.Error(w, "校验和请求格式无效", http.StatusBadRequest)
		return
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		http.Error(w, "校验和请求格式无效", http.StatusBadRequest)
		return
	}
	if len(request.Indices) == 0 {
		http.Error(w, "请选择至少一个分享文件", http.StatusBadRequest)
		return
	}
	seen := make(map[int]bool, len(request.Indices))
	for _, index := range request.Indices {
		if index < 0 || index >= len(share.Files) || seen[index] {
			http.Error(w, "所选分享文件无效", http.StatusBadRequest)
			return
		}
		seen[index] = true
	}
	if !s.shareAvailableNow(id) {
		shareExpired(w)
		return
	}

	var manifest strings.Builder
	for _, index := range request.Indices {
		member := share.Files[index]
		name, err := cleanRel(member.Name)
		if err != nil || name == "" || name != member.Name {
			http.Error(w, "校验清单生成失败，请确认分享文件仍可访问后重试", http.StatusNotFound)
			return
		}
		file, err := s.openShareFile(member)
		if err != nil {
			if errors.Is(err, errShareExpired) {
				shareExpired(w)
			} else {
				http.Error(w, "校验清单生成失败，请确认分享文件仍可访问后重试", http.StatusNotFound)
			}
			return
		}
		info, err := file.Stat()
		if err != nil || !info.Mode().IsRegular() {
			_ = file.Close()
			http.Error(w, "校验清单生成失败，请确认分享文件仍可访问后重试", http.StatusNotFound)
			return
		}
		hash := sha256.New()
		_, readErr := io.Copy(hash, file)
		closeErr := file.Close()
		if readErr != nil || closeErr != nil {
			http.Error(w, "校验清单生成失败，请稍后重试", http.StatusInternalServerError)
			return
		}
		if len(request.Indices) == 1 {
			name = info.Name()
		}
		writeSHA256SUMSEntry(&manifest, hex.EncodeToString(hash.Sum(nil)), name)
	}
	if !s.shareAvailableNow(id) {
		shareExpired(w)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": "SHA256SUMS"}))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	_, _ = io.WriteString(w, manifest.String())
}

func writeSHA256SUMSEntry(output *strings.Builder, digest, name string) {
	escapedName := strings.NewReplacer("\\", "\\\\", "\n", "\\n").Replace(name)
	if escapedName != name {
		output.WriteByte('\\')
	}
	output.WriteString(digest)
	output.WriteString("  ")
	output.WriteString(escapedName)
	output.WriteByte('\n')
}

var errShareExpired = errors.New("分享已到期")

type expiringResponseWriter struct {
	http.ResponseWriter
	available func() bool
}

func (w expiringResponseWriter) Write(contents []byte) (int, error) {
	if !w.available() {
		return 0, errShareExpired
	}
	return w.ResponseWriter.Write(contents)
}

func (s *server) shareAvailableNow(id string) bool {
	share, ok := s.shares.Get(id)
	return ok && s.shareAvailable(share, time.Now())
}

func (s *server) openShareFile(member qr_share.File) (*os.File, error) {
	rel, err := cleanRel(member.Path)
	if err != nil || rel == "" || rel != member.Path {
		return nil, errors.New("分享文件路径无效")
	}
	if expiresAt, ok := s.expiration.Get(rel); ok && !expiresAt.After(time.Now()) {
		return nil, errShareExpired
	}
	full, err := s.safePath(rel)
	if err != nil {
		return nil, err
	}
	file, err := os.Open(full)
	if err != nil {
		return nil, err
	}
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		_ = file.Close()
		return nil, errors.New("分享内容不是普通文件")
	}
	if expiresAt, ok := s.expiration.Get(rel); ok && !expiresAt.After(time.Now()) {
		_ = file.Close()
		return nil, errShareExpired
	}
	return file, nil
}

func (s *server) shareAvailable(share qr_share.Share, now time.Time) bool {
	if share.Closed || (share.ExpiresAt != nil && !share.ExpiresAt.After(now)) {
		return false
	}
	for _, member := range share.Files {
		if expiresAt, ok := s.expiration.Get(member.Path); ok && !expiresAt.After(now) {
			return false
		}
	}
	return len(share.Files) > 0 || isTextShareType(share.Type) && shareContent(share) != ""
}

func isTextShareType(kind string) bool {
	return kind == "text" || kind == "link" || kind == "code"
}

func shareContent(share qr_share.Share) string {
	if share.Content != "" {
		return share.Content
	}
	return share.Text
}

func (s *server) shareResponse(r *http.Request, share qr_share.Share) publicShareResponse {
	shareURL := s.shareURL(r, share.ID)
	available := s.shareAvailable(share, time.Now())
	typeName := share.Type
	if typeName == "" {
		if shareContent(share) != "" {
			typeName = "text"
		} else {
			typeName = "files"
		}
	}
	itemCount := len(share.Files)
	if isTextShareType(typeName) && shareContent(share) != "" {
		itemCount = 1
	}
	response := publicShareResponse{
		ID: share.ID, ShareID: share.ID, CreatedAt: share.CreatedAt, Name: share.Name, Type: typeName, URL: shareURL, ShareURL: shareURL, ShortURL: shareURL, QRURL: s.shareQRURL(r, share.ID),
		ZipURL:    s.absoluteURL(r, "/s/"+share.ID+"/zip"),
		ExpiresAt: share.ExpiresAt, Closed: share.Closed, Expired: !available, ItemCount: itemCount, Files: make([]publicShareFile, 0, len(share.Files)),
	}
	if !available {
		response.Name = ""
		response.Type = ""
		response.QRURL = ""
		response.ZipURL = ""
		response.ItemCount = 0
	}
	if isTextShareType(typeName) && available {
		content := shareContent(share)
		response.Text = content
		response.Content = content
	}
	if available {
		for i, file := range share.Files {
			relativePath, err := cleanRel(file.Path)
			if err != nil {
				relativePath = ""
			}
			entry := publicShareFile{
				Name: file.Name, RelativePath: relativePath, Size: file.Size,
				DownloadURL: "/api/public-share/" + share.ID + "/download/" + strconv.Itoa(i),
			}
			if _, supported := sharePreviewContentType(file.Name); supported {
				entry.PreviewURL = "/api/public-share/" + share.ID + "/preview/" + strconv.Itoa(i)
			}
			response.Files = append(response.Files, entry)
		}
	}
	return response
}

func (s *server) publicShareResponse(r *http.Request, share qr_share.Share) publicShareResponse {
	response := s.shareResponse(r, share)
	if share.PasswordHash == "" || response.Expired || s.shareUnlocked(r, share) {
		return response
	}
	response.Name = ""
	response.Type = ""
	response.Text = ""
	response.Content = ""
	response.Locked = true
	response.PasswordRequired = true
	response.ItemCount = 0
	response.Files = make([]publicShareFile, 0)
	return response
}

func (s *server) shareURL(r *http.Request, id string) string {
	return s.absoluteURL(r, "/s/"+id)
}

func (s *server) shareQRURL(r *http.Request, id string) string {
	return s.absoluteURL(r, "/api/share/"+id+"/qr.png")
}

func (s *server) absoluteURL(r *http.Request, route string) string {
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	} else if forwarded := strings.TrimSpace(strings.Split(r.Header.Get("X-Forwarded-Proto"), ",")[0]); forwarded == "http" || forwarded == "https" {
		scheme = forwarded
	}
	host := strings.TrimSpace(strings.Split(r.Header.Get("X-Forwarded-Host"), ",")[0])
	if host == "" {
		host = r.Host
	}
	if host == "" {
		host = r.URL.Host
	}
	return (&url.URL{Scheme: scheme, Host: host, Path: route}).String()
}

type shareLinksInput struct {
	Paths          []string `json:"paths"`
	Text           string   `json:"text"`
	Password       string   `json:"password"`
	ShareExpiresIn string   `json:"shareExpiresIn"`
	ShareExpiresAt string   `json:"shareExpiresAt"`
}

type textShareInput struct {
	Text           string `json:"text"`
	Kind           string `json:"kind"`
	Name           string `json:"name"`
	Password       string `json:"password"`
	ShareExpiresIn string `json:"shareExpiresIn"`
	ShareExpiresAt string `json:"shareExpiresAt"`
}

func (s *server) textShares(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		shares := s.shares.RecentText(time.Now(), 10)
		results := make([]publicShareResponse, 0, len(shares))
		for _, share := range shares {
			response := s.shareResponse(r, share)
			response.Content = ""
			response.Text = ""
			results = append(results, response)
		}
		writeJSON(w, http.StatusOK, map[string]any{"shares": results})
	case http.MethodPost:
		s.createTextShare(w, r)
	default:
		methodNotAllowed(w)
	}
}

func (s *server) createTextShare(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 8<<20)
	decoder := json.NewDecoder(r.Body)
	var input textShareInput
	if err := decoder.Decode(&input); err != nil {
		http.Error(w, "文字分享内容格式无效", http.StatusBadRequest)
		return
	}
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		http.Error(w, "文字分享内容格式无效", http.StatusBadRequest)
		return
	}
	if len(input.Text) == 0 || len(input.Text) > 1<<20 || !utf8.ValidString(input.Text) {
		http.Error(w, "文字内容不能为空且不能超过 1 MiB", http.StatusBadRequest)
		return
	}
	if strings.TrimSpace(input.Text) == "" {
		http.Error(w, "文字内容不能为空", http.StatusBadRequest)
		return
	}
	if input.Kind == "" {
		input.Kind = "text"
	}
	if input.Name == "" {
		switch input.Kind {
		case "link":
			input.Name = "链接分享"
		case "code":
			input.Name = "代码片段"
		default:
			input.Name = "文字分享"
		}
	}
	if input.ShareExpiresIn == "" && input.ShareExpiresAt == "" {
		input.ShareExpiresIn = "24h"
	}
	expiresAt, _, err := parseShareExpiration(input.ShareExpiresIn, input.ShareExpiresAt, time.Now())
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	share, err := s.shares.CreateText(input.Name, input.Kind, input.Text, expiresAt, input.Password)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	response := s.shareResponse(r, share)
	response.OwnerToken = share.OwnerToken
	writeJSON(w, http.StatusCreated, response)
}

func (s *server) createShareLink(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	decoder := json.NewDecoder(r.Body)
	var input shareLinksInput
	if err := decoder.Decode(&input); err != nil {
		http.Error(w, "分享内容格式无效", http.StatusBadRequest)
		return
	}
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		http.Error(w, "分享内容格式无效", http.StatusBadRequest)
		return
	}
	if len(input.Paths) > 0 && input.Text != "" {
		http.Error(w, "一次只能分享文件或文字", http.StatusBadRequest)
		return
	}
	var response publicShareResponse
	var err error
	if input.Text != "" {
		response, err = s.createTextShareResponseWithExpiration(r, input.Text, input.ShareExpiresIn, input.ShareExpiresAt, input.Password)
	} else {
		response, err = s.createShareResponseWithExpiration(r, input.Paths, input.ShareExpiresIn, input.ShareExpiresAt, input.Password)
	}
	if err != nil {
		if errors.Is(err, errShareExpired) {
			shareExpired(w)
		} else {
			http.Error(w, err.Error(), http.StatusBadRequest)
		}
		return
	}
	writeJSON(w, http.StatusCreated, response)
}

func (s *server) createShareResponse(r *http.Request, paths []string) (publicShareResponse, error) {
	choice, customAt, err := shareExpirationFromQuery(r)
	if err != nil {
		return publicShareResponse{}, err
	}
	return s.createShareResponseWithExpiration(r, paths, choice, customAt)
}

func (s *server) createShareResponseWithExpiration(r *http.Request, paths []string, choice, customAt string, passwords ...string) (publicShareResponse, error) {
	files, name, expiresAt, err := s.resolveSharePaths(paths)
	if err != nil {
		return publicShareResponse{}, err
	}
	requestedExpiry, specified, err := parseShareExpiration(choice, customAt, time.Now())
	if err != nil {
		return publicShareResponse{}, err
	}
	if specified && requestedExpiry != nil && (expiresAt == nil || requestedExpiry.Before(*expiresAt)) {
		expiresAt = requestedExpiry
	}
	share, err := s.shares.Create(name, files, expiresAt, passwords...)
	if err != nil {
		return publicShareResponse{}, fmt.Errorf("保存分享链接失败: %w", err)
	}
	s.recordRecentTransfers(paths, files, share.CreatedAt)
	response := s.shareResponse(r, share)
	response.OwnerToken = share.OwnerToken
	return response, nil
}

func (s *server) createTextShareResponseWithExpiration(r *http.Request, text, choice, customAt string, passwords ...string) (publicShareResponse, error) {
	if !utf8.ValidString(text) || strings.TrimSpace(text) == "" || len(text) > text_transfer.MaxTextBytes {
		return publicShareResponse{}, errors.New("文字分享不能为空且不能超过 256 KiB")
	}
	requestedExpiry, _, err := parseShareExpiration(choice, customAt, time.Now())
	if err != nil {
		return publicShareResponse{}, err
	}
	share, err := s.shares.CreateText("文字分享", "text", text, requestedExpiry, passwords...)
	if err != nil {
		return publicShareResponse{}, fmt.Errorf("保存分享链接失败: %w", err)
	}
	response := s.shareResponse(r, share)
	response.OwnerToken = share.OwnerToken
	return response, nil
}

func (s *server) manageShareLink(w http.ResponseWriter, r *http.Request, id string) {
	authorization := strings.Fields(r.Header.Get("Authorization"))
	if len(authorization) != 2 || !strings.EqualFold(authorization[0], "Bearer") || !s.shares.VerifyOwner(id, authorization[1]) {
		w.Header().Set("WWW-Authenticate", "Bearer")
		http.Error(w, "需要分享创建者凭据", http.StatusUnauthorized)
		return
	}
	switch r.Method {
	case http.MethodGet:
		share, ok := s.shares.Get(id)
		if !ok {
			http.NotFound(w, r)
			return
		}
		writeJSON(w, http.StatusOK, s.shareResponse(r, share))
	case http.MethodPatch:
		r.Body = http.MaxBytesReader(w, r.Body, 1<<10)
		var input struct {
			ExtendBy string `json:"extendBy"`
		}
		decoder := json.NewDecoder(r.Body)
		if err := decoder.Decode(&input); err != nil {
			http.Error(w, "延期请求格式无效", http.StatusBadRequest)
			return
		}
		var extra any
		if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) || input.ExtendBy != "24h" {
			http.Error(w, "目前只支持延长 24 小时", http.StatusBadRequest)
			return
		}
		share, ok := s.shares.Get(id)
		if !ok {
			http.NotFound(w, r)
			return
		}
		latest := s.shareFileExpiration(share.Files)
		updated, err := s.shares.Extend(id, 24*time.Hour, latest, time.Now())
		if err != nil {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		writeJSON(w, http.StatusOK, s.shareResponse(r, updated))
	case http.MethodDelete:
		share, err := s.shares.Close(id)
		if err != nil {
			if err.Error() == "分享不存在" {
				http.NotFound(w, r)
			} else {
				http.Error(w, "结束分享失败", http.StatusInternalServerError)
			}
			return
		}
		writeJSON(w, http.StatusOK, s.shareResponse(r, share))
	default:
		methodNotAllowed(w)
	}
}

func (s *server) shareFileExpiration(files []qr_share.File) *time.Time {
	var latest *time.Time
	for _, file := range files {
		if expiresAt, ok := s.expiration.Get(file.Path); ok && (latest == nil || expiresAt.Before(*latest)) {
			copy := expiresAt
			latest = &copy
		}
	}
	return latest
}

func shareExpirationFromQuery(r *http.Request) (string, string, error) {
	choices, hasChoice := r.URL.Query()["shareExpiresIn"]
	times, hasTime := r.URL.Query()["shareExpiresAt"]
	if len(choices) > 1 || len(times) > 1 {
		return "", "", errors.New("分享有效期参数重复")
	}
	choice, customAt := "", ""
	if hasChoice {
		choice = choices[0]
	}
	if hasTime {
		customAt = times[0]
	}
	return choice, customAt, nil
}

func parseShareExpiration(choice, customAt string, now time.Time) (*time.Time, bool, error) {
	if choice == "" && customAt == "" {
		return nil, false, nil
	}
	var expiresAt time.Time
	switch choice {
	case "10m":
		expiresAt = now.Add(10 * time.Minute)
	case "1h":
		expiresAt = now.Add(time.Hour)
	case "today":
		localNow := now.In(time.Local)
		year, month, day := localNow.Date()
		expiresAt = time.Date(year, month, day+1, 0, 0, 0, 0, time.Local)
	case "24h":
		expiresAt = now.Add(24 * time.Hour)
	case "never":
		if customAt != "" {
			return nil, false, errors.New("不限期分享不能同时设置自定义到期时间")
		}
		return nil, true, nil
	case "custom", "":
		parsed, err := time.Parse(time.RFC3339, customAt)
		if err != nil || !parsed.After(now) {
			return nil, false, errors.New("自定义到期时间无效，请选择未来时间")
		}
		expiresAt = parsed
	default:
		return nil, false, errors.New("分享有效期选项无效")
	}
	if customAt != "" && choice != "custom" {
		return nil, false, errors.New("自定义到期时间与有效期选项不匹配")
	}
	if !expiresAt.After(now) {
		return nil, false, errors.New("分享有效期必须晚于当前时间")
	}
	expiresAt = expiresAt.UTC()
	return &expiresAt, true, nil
}

func (s *server) resolveSharePaths(paths []string) ([]qr_share.File, string, *time.Time, error) {
	if len(paths) == 0 {
		return nil, "", nil, errors.New("请选择要分享的文件或文件夹")
	}
	var files []qr_share.File
	seen := make(map[string]bool)
	for _, raw := range paths {
		rel, err := cleanRel(raw)
		if err != nil || rel == "" {
			return nil, "", nil, errors.New("文件路径无效")
		}
		full, err := s.safePath(rel)
		if err != nil {
			return nil, "", nil, errors.New("无法访问所选内容")
		}
		info, err := os.Stat(full)
		if err != nil {
			return nil, "", nil, errors.New("所选内容不存在")
		}
		if info.IsDir() {
			var collected []zipInput
			if err := s.collectDir(full, rel, &collected); err != nil {
				return nil, "", nil, errors.New("读取所选文件夹失败")
			}
			for _, item := range collected {
				if seen[item.zipPath] {
					continue
				}
				seen[item.zipPath] = true
				files = append(files, qr_share.File{Path: item.zipPath, Name: item.zipPath, Size: item.info.Size()})
			}
		} else if info.Mode().IsRegular() {
			if seen[rel] {
				continue
			}
			seen[rel] = true
			name := path.Base(rel)
			if len(paths) > 1 {
				name = rel
			}
			files = append(files, qr_share.File{Path: rel, Name: name, Size: info.Size()})
		} else {
			return nil, "", nil, errors.New("只支持分享普通文件或文件夹")
		}
	}
	if len(files) == 0 {
		return nil, "", nil, errors.New("所选文件夹为空")
	}
	var expiresAt *time.Time
	for _, file := range files {
		if value, ok := s.expiration.Get(file.Path); ok {
			if !value.After(time.Now()) {
				return nil, "", nil, errShareExpired
			}
			if expiresAt == nil || value.Before(*expiresAt) {
				copy := value
				expiresAt = &copy
			}
		}
	}
	name := "全部文件"
	if len(paths) == 1 {
		clean, _ := cleanRel(paths[0])
		if clean != "" {
			name = path.Base(clean)
		} else {
			name = "分享文件夹"
		}
	} else {
		name = fmt.Sprintf("%d 个文件", len(files))
	}
	return files, name, expiresAt, nil
}

type textNoteInput struct {
	Text   string `json:"text"`
	Device string `json:"device"`
}

func (s *server) textNotes(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, http.StatusOK, map[string]any{"notes": s.texts.List()})
	case http.MethodPost:
		r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
		var input textNoteInput
		decoder := json.NewDecoder(r.Body)
		if err := decoder.Decode(&input); err != nil {
			http.Error(w, "便签内容格式无效", http.StatusBadRequest)
			return
		}
		var extra any
		if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
			http.Error(w, "便签内容格式无效", http.StatusBadRequest)
			return
		}
		note, err := s.texts.Save(input.Text, input.Device)
		if err != nil {
			status := http.StatusBadRequest
			if errors.Is(err, text_transfer.ErrTextTooLong) {
				status = http.StatusRequestEntityTooLarge
			}
			http.Error(w, err.Error(), status)
			return
		}
		writeJSON(w, http.StatusCreated, map[string]any{"note": note})
	default:
		methodNotAllowed(w)
	}
}

func validTextNoteID(id string) bool {
	if len(id) != 24 {
		return false
	}
	for _, c := range id {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

type uploadRequestState struct {
	mu        sync.Mutex
	id        string
	expiresAt time.Time
	dir       string
	files     []requestFile
	closed    bool
}

type requestFile struct {
	Name       string    `json:"name"`
	Size       int64     `json:"size"`
	UploadedAt time.Time `json:"uploadedAt"`
}

type uploadRequestResponse struct {
	ID         string        `json:"id"`
	ExpiresAt  time.Time     `json:"expiresAt"`
	VisitorURL string        `json:"visitorURL"`
	Dir        string        `json:"dir"`
	Files      []requestFile `json:"files"`
	Closed     bool          `json:"closed"`
}

type createRequestInput struct {
	ExpiresIn string `json:"expiresIn"`
	Dir       string `json:"dir"`
}

func validRequestID(id string) bool {
	if len(id) != 32 {
		return false
	}
	for _, c := range id {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

func newRequestID() (string, error) {
	buf := make([]byte, 24)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

func (s *server) createRequest(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	var input createRequestInput
	if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
		http.Error(w, "上传请求格式无效", http.StatusBadRequest)
		return
	}
	duration, err := time.ParseDuration(input.ExpiresIn)
	if err != nil || duration <= 0 {
		http.Error(w, "有效期格式无效，请使用 1h、24h 等写法", http.StatusBadRequest)
		return
	}
	rel, err := cleanRel(input.Dir)
	if err != nil {
		http.Error(w, "接收目录路径无效", http.StatusBadRequest)
		return
	}
	dir, err := s.safePath(rel)
	if err != nil {
		http.Error(w, "无法访问接收目录", http.StatusBadRequest)
		return
	}
	if err := os.MkdirAll(dir, 0755); err != nil {
		http.Error(w, "创建接收目录失败", http.StatusInternalServerError)
		return
	}
	dir, err = s.safePath(rel)
	if err != nil {
		http.Error(w, "无法访问接收目录", http.StatusBadRequest)
		return
	}
	info, err := os.Stat(dir)
	if err != nil || !info.IsDir() {
		http.Error(w, "接收目录无效", http.StatusBadRequest)
		return
	}
	id, err := newRequestID()
	if err != nil {
		http.Error(w, "生成上传链接失败", http.StatusInternalServerError)
		return
	}
	state := &uploadRequestState{id: id, expiresAt: time.Now().Add(duration), dir: rel, files: []requestFile{}}
	s.requestMu.Lock()
	s.requests[id] = state
	s.requestMu.Unlock()
	writeJSON(w, http.StatusCreated, s.requestResponse(r, state))
}

func (s *server) listRequests(w http.ResponseWriter, r *http.Request) {
	s.requestMu.Lock()
	now := time.Now()
	for id, request := range s.requests {
		if !request.expiresAt.After(now) {
			delete(s.requests, id)
		}
	}
	requests := make([]*uploadRequestState, 0, len(s.requests))
	for _, request := range s.requests {
		requests = append(requests, request)
	}
	s.requestMu.Unlock()

	response := make([]uploadRequestResponse, 0, len(requests))
	for _, request := range requests {
		if request.expiresAt.After(time.Now()) {
			response = append(response, s.requestResponse(r, request))
		}
	}
	sort.Slice(response, func(i, j int) bool { return response[i].ExpiresAt.Before(response[j].ExpiresAt) })
	writeJSON(w, http.StatusOK, response)
}

func (s *server) manageRequest(w http.ResponseWriter, r *http.Request, id string) {
	request := s.getRequest(id)
	if request == nil || !request.expiresAt.After(time.Now()) {
		s.removeRequest(id)
		http.NotFound(w, r)
		return
	}
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, http.StatusOK, s.requestResponse(r, request))
	case http.MethodDelete:
		request.mu.Lock()
		request.closed = true
		request.mu.Unlock()
		writeJSON(w, http.StatusOK, s.requestResponse(r, request))
	default:
		methodNotAllowed(w)
	}
}

func (s *server) requestResponse(r *http.Request, request *uploadRequestState) uploadRequestResponse {
	request.mu.Lock()
	response := uploadRequestResponse{
		ID: request.id, ExpiresAt: request.expiresAt, Dir: request.dir,
		Files: append([]requestFile{}, request.files...), Closed: request.closed,
	}
	request.mu.Unlock()
	if r != nil {
		scheme := "http"
		if r.TLS != nil {
			scheme = "https"
		}
		response.VisitorURL = (&url.URL{Scheme: scheme, Host: r.Host, Path: "/request/" + request.id}).String()
	}
	return response
}

func (s *server) getRequest(id string) *uploadRequestState {
	s.requestMu.Lock()
	request := s.requests[id]
	s.requestMu.Unlock()
	return request
}

func (s *server) requestStatus(w http.ResponseWriter, r *http.Request, id string) {
	request := s.getRequest(id)
	if request == nil {
		http.NotFound(w, r)
		return
	}
	request.mu.Lock()
	status := "active"
	if request.closed {
		status = "closed"
	} else if !request.expiresAt.After(time.Now()) {
		status = "expired"
	}
	expiresAt := request.expiresAt
	request.mu.Unlock()
	if status == "expired" {
		s.removeRequest(id)
	}
	writeJSON(w, http.StatusOK, struct {
		ID        string    `json:"id"`
		Status    string    `json:"status"`
		ExpiresAt time.Time `json:"expiresAt"`
	}{ID: id, Status: status, ExpiresAt: expiresAt})
}

func (s *server) removeRequest(id string) {
	s.requestMu.Lock()
	delete(s.requests, id)
	s.requestMu.Unlock()
}

func (s *server) requestUpload(w http.ResponseWriter, r *http.Request, id string) {
	request := s.getRequest(id)
	if request == nil {
		http.NotFound(w, r)
		return
	}
	request.mu.Lock()
	expired := !request.expiresAt.After(time.Now())
	closed := request.closed
	rel := request.dir
	request.mu.Unlock()
	if expired {
		s.removeRequest(id)
		http.Error(w, "上传请求已过期", http.StatusGone)
		return
	}
	if closed {
		http.Error(w, "上传请求已关闭", http.StatusGone)
		return
	}
	dir, err := s.safePath(rel)
	if err != nil {
		http.Error(w, "无法访问接收目录", http.StatusBadRequest)
		return
	}
	mr, err := r.MultipartReader()
	if err != nil {
		http.Error(w, "请使用 multipart/form-data 上传文件", http.StatusBadRequest)
		return
	}
	var uploaded []requestFile
	var created []string
	cleanup := func() {
		for _, filename := range created {
			_ = os.Remove(filename)
		}
	}
	for {
		part, nextErr := mr.NextPart()
		if errors.Is(nextErr, io.EOF) {
			break
		}
		if nextErr != nil {
			cleanup()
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
			cleanup()
			http.Error(w, "文件名无效", http.StatusBadRequest)
			return
		}
		file, fullName, createErr := createUniqueFile(dir, name)
		if createErr != nil {
			_ = part.Close()
			cleanup()
			http.Error(w, "无法创建上传文件", http.StatusInternalServerError)
			return
		}
		created = append(created, fullName)
		written, copyErr := io.Copy(file, part)
		closeErr := file.Close()
		partErr := part.Close()
		if copyErr != nil || closeErr != nil || partErr != nil {
			cleanup()
			http.Error(w, "写入上传文件失败", http.StatusInternalServerError)
			return
		}
		uploaded = append(uploaded, requestFile{Name: filepath.Base(fullName), Size: written, UploadedAt: time.Now()})
	}
	if len(uploaded) == 0 {
		http.Error(w, "没有收到文件", http.StatusBadRequest)
		return
	}
	uploadedPaths := make([]string, len(uploaded))
	for i := range uploaded {
		uploadedPaths[i] = path.Join(rel, uploaded[i].Name)
	}
	request.mu.Lock()
	expired = !request.expiresAt.After(time.Now())
	closed = request.closed
	if expired || closed {
		request.mu.Unlock()
		cleanup()
		if expired {
			s.removeRequest(id)
			http.Error(w, "上传请求已过期", http.StatusGone)
		} else {
			http.Error(w, "上传请求已关闭", http.StatusGone)
		}
		return
	}
	if err := s.expiration.Clear(uploadedPaths); err != nil {
		request.mu.Unlock()
		cleanup()
		http.Error(w, "清除文件有效期失败", http.StatusInternalServerError)
		return
	}
	request.files = append(request.files, uploaded...)
	sort.Slice(request.files, func(i, j int) bool { return request.files[i].UploadedAt.After(request.files[j].UploadedAt) })
	request.mu.Unlock()
	writeJSON(w, http.StatusCreated, struct {
		Files []requestFile `json:"files"`
	}{Files: uploaded})
}

func (s *server) downloadRequestFile(w http.ResponseWriter, r *http.Request, id string) {
	request := s.getRequest(id)
	if request == nil {
		http.NotFound(w, r)
		return
	}
	request.mu.Lock()
	if !request.expiresAt.After(time.Now()) {
		request.mu.Unlock()
		s.removeRequest(id)
		http.NotFound(w, r)
		return
	}
	name := r.URL.Query().Get("name")
	var found bool
	for _, file := range request.files {
		if file.Name == name {
			found = true
			break
		}
	}
	if !found || !validFilename(name) {
		request.mu.Unlock()
		http.NotFound(w, r)
		return
	}
	dir := request.dir
	request.mu.Unlock()
	rel := name
	if dir != "" {
		rel = path.Join(dir, name)
	}
	full, err := s.safePath(rel)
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
	disposition := "attachment"
	if r.URL.Query().Get("inline") == "1" {
		disposition = "inline"
		w.Header().Set("Content-Security-Policy", "sandbox; default-src 'self' data: blob:")
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Disposition", mime.FormatMediaType(disposition, map[string]string{"filename": info.Name()}))
	http.ServeContent(w, r, info.Name(), info.ModTime(), f)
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
		if rel == "" && item.Name() == ".lanparcel" {
			continue
		}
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
		listed := entry{Name: item.Name(), Path: entryPath, IsDir: fi.IsDir(), Size: fi.Size(), ModTime: fi.ModTime().Format(time.RFC3339)}
		if !fi.IsDir() {
			if expiresAt, ok := s.expiration.Get(entryPath); ok {
				listed.ExpiresAt = &expiresAt
				remaining := remainingSeconds(expiresAt, time.Now())
				listed.RemainingSeconds = &remaining
			}
		}
		entries = append(entries, listed)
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
	Name             string     `json:"name"`
	Path             string     `json:"path"`
	IsDir            bool       `json:"isDir"`
	Size             int64      `json:"size"`
	ModTime          string     `json:"modTime"`
	ExpiresAt        *time.Time `json:"expiresAt,omitempty"`
	RemainingSeconds *int64     `json:"remainingSeconds,omitempty"`
}

type listResponse struct {
	Path    string  `json:"path"`
	Entries []entry `json:"entries"`
}

func (s *server) upload(w http.ResponseWriter, r *http.Request) {
	expirationDuration, hasExpiration, err := requestedExpiration(r)
	if err != nil {
		http.Error(w, "有效期格式无效，请使用 1h、24h 等写法", http.StatusBadRequest)
		return
	}
	shareChoice, shareCustomAt, err := shareExpirationFromQuery(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	queryHasShareExpiration := r.URL.Query().Has("shareExpiresIn") || r.URL.Query().Has("shareExpiresAt")
	if _, _, err := parseShareExpiration(shareChoice, shareCustomAt, time.Now()); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	queryHasExpiration := r.URL.Query().Has("expiresIn")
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
	var uploadedPaths []string
	var createdFiles []string
	var sharePassword string
	var sharePasswordSeen bool
	shareChoiceSeen, shareCustomAtSeen := false, false
	completed := false
	defer func() {
		if !completed {
			removeFiles(createdFiles)
		}
	}()
	for {
		part, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			http.Error(w, "读取上传内容失败", http.StatusBadRequest)
			return
		}
		if part.FormName() == "expiresIn" {
			if queryHasExpiration {
				_ = part.Close()
				continue
			}
			value, readErr := io.ReadAll(io.LimitReader(part, 65))
			closeErr := part.Close()
			if readErr != nil || closeErr != nil || len(value) > 64 || hasExpiration {
				removeFiles(createdFiles)
				http.Error(w, "有效期格式无效，请使用 1h、24h 等写法", http.StatusBadRequest)
				return
			}
			hasExpiration = true
			if len(value) > 0 {
				expirationDuration, err = time.ParseDuration(string(value))
				if err != nil || expirationDuration <= 0 {
					removeFiles(createdFiles)
					http.Error(w, "有效期格式无效，请使用 1h、24h 等写法", http.StatusBadRequest)
					return
				}
			}
			continue
		}
		if part.FormName() == "shareExpiresIn" || part.FormName() == "shareExpiresAt" {
			fieldName := part.FormName()
			if queryHasShareExpiration {
				_ = part.Close()
				continue
			}
			value, readErr := io.ReadAll(io.LimitReader(part, 65))
			closeErr := part.Close()
			duplicate := (fieldName == "shareExpiresIn" && shareChoiceSeen) || (fieldName == "shareExpiresAt" && shareCustomAtSeen)
			if readErr != nil || closeErr != nil || len(value) > 64 || duplicate {
				http.Error(w, "分享有效期格式无效", http.StatusBadRequest)
				return
			}
			if fieldName == "shareExpiresIn" {
				shareChoiceSeen = true
				shareChoice = string(value)
			} else {
				shareCustomAtSeen = true
				shareCustomAt = string(value)
			}
			continue
		}
		if part.FormName() == "password" {
			value, readErr := io.ReadAll(io.LimitReader(part, (1<<20)+1))
			closeErr := part.Close()
			if readErr != nil || closeErr != nil || len(value) > 1<<20 || sharePasswordSeen {
				http.Error(w, "分享密码格式无效", http.StatusBadRequest)
				return
			}
			sharePasswordSeen = true
			sharePassword = string(value)
			continue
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
		createdFiles = append(createdFiles, finalName)
		written, copyErr := io.Copy(filePath, part)
		closeErr := filePath.Close()
		partErr := part.Close()
		if copyErr != nil || closeErr != nil || partErr != nil {
			_ = os.Remove(finalName)
			createdFiles = createdFiles[:len(createdFiles)-1]
			http.Error(w, "写入上传文件失败", http.StatusInternalServerError)
			return
		}
		relative := filepath.ToSlash(filepath.Join(filepath.FromSlash(rel), filepath.Base(finalName)))
		uploadedPaths = append(uploadedPaths, relative)
		uploaded = append(uploaded, uploadedFile{Name: filepath.Base(finalName), Path: relative, Size: written})
	}
	if len(uploaded) == 0 {
		http.Error(w, "没有收到文件", http.StatusBadRequest)
		return
	}
	var expiresAt *time.Time
	var remaining *int64
	if hasExpiration && expirationDuration > 0 {
		expirationTime := time.Now().Add(expirationDuration)
		if err := s.expiration.Set(uploadedPaths, expirationTime); err != nil {
			removeFiles(createdFiles)
			http.Error(w, "保存文件有效期失败", http.StatusInternalServerError)
			return
		}
		remainingValue := remainingSeconds(expirationTime, time.Now())
		remaining = &remainingValue
		for i := range uploaded {
			uploaded[i].ExpiresAt = &expirationTime
			uploaded[i].RemainingSeconds = remaining
		}
		expiresAt = &expirationTime
	} else {
		if err := s.expiration.Clear(uploadedPaths); err != nil {
			removeFiles(createdFiles)
			http.Error(w, "清除文件有效期失败", http.StatusInternalServerError)
			return
		}
		share, err := s.createShareResponseWithExpiration(r, uploadedPaths, shareChoice, shareCustomAt, sharePassword)
		if err != nil {
			_ = s.expiration.Clear(uploadedPaths)
			http.Error(w, "生成分享链接失败", http.StatusInternalServerError)
			return
		}
		for i := range uploaded {
			setUploadedShare(&uploaded[i], share)
		}
		completed = true
		writeJSON(w, http.StatusCreated, uploadResponse{
			Files: uploaded, CreatedAt: share.CreatedAt, ExpiresAt: expiresAt, ShareExpiresAt: share.ExpiresAt, RemainingSeconds: remaining,
			ShareID: share.ID, OwnerToken: share.OwnerToken, ShareURL: share.URL, ShortURL: share.ShortURL, QRURL: share.QRURL, ZipURL: share.ZipURL,
		})
		return
	}
	share, err := s.createShareResponseWithExpiration(r, uploadedPaths, shareChoice, shareCustomAt, sharePassword)
	if err != nil {
		http.Error(w, "生成分享链接失败", http.StatusInternalServerError)
		return
	}
	for i := range uploaded {
		setUploadedShare(&uploaded[i], share)
	}
	completed = true
	writeJSON(w, http.StatusCreated, uploadResponse{
		Files: uploaded, CreatedAt: share.CreatedAt, ExpiresAt: expiresAt, ShareExpiresAt: share.ExpiresAt, RemainingSeconds: remaining,
		ShareID: share.ID, OwnerToken: share.OwnerToken, ShareURL: share.URL, ShortURL: share.ShortURL, QRURL: share.QRURL, ZipURL: share.ZipURL,
	})
}

func (s *server) folderUpload(w http.ResponseWriter, r *http.Request) {
	expirationDuration, hasExpiration, err := requestedExpiration(r)
	if err != nil {
		http.Error(w, "有效期格式无效，请使用 1h、24h 等写法", http.StatusBadRequest)
		return
	}
	shareChoice, shareCustomAt, err := shareExpirationFromQuery(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	queryHasShareExpiration := r.URL.Query().Has("shareExpiresIn") || r.URL.Query().Has("shareExpiresAt")
	if _, _, err := parseShareExpiration(shareChoice, shareCustomAt, time.Now()); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	destination, err := cleanRel(r.URL.Query().Get("path"))
	if err != nil {
		http.Error(w, "目录路径无效", http.StatusBadRequest)
		return
	}
	destinationPath, err := s.safePath(destination)
	if err != nil {
		http.Error(w, "无法访问该目录", http.StatusBadRequest)
		return
	}
	info, err := os.Stat(destinationPath)
	if err != nil || !info.IsDir() {
		http.Error(w, "目录不存在", http.StatusNotFound)
		return
	}
	conflict := r.URL.Query().Get("conflict")
	if conflict != "skip" && conflict != "rename" {
		http.Error(w, "重名处理方式无效", http.StatusBadRequest)
		return
	}
	mr, err := r.MultipartReader()
	if err != nil {
		http.Error(w, "请使用 multipart/form-data 上传文件夹", http.StatusBadRequest)
		return
	}

	var results []folderUploadFile
	var createdFiles []string
	completed := false
	defer func() {
		if !completed {
			removeFiles(createdFiles)
		}
	}()
	var relativePath string
	hasPath := false
	var sharePassword string
	var sharePasswordSeen bool
	shareChoiceSeen, shareCustomAtSeen := false, false
	for {
		part, nextErr := mr.NextPart()
		if errors.Is(nextErr, io.EOF) {
			break
		}
		if nextErr != nil {
			http.Error(w, "读取上传内容失败", http.StatusBadRequest)
			return
		}
		switch part.FormName() {
		case "password":
			value, readErr := io.ReadAll(io.LimitReader(part, (1<<20)+1))
			closeErr := part.Close()
			if readErr != nil || closeErr != nil || len(value) > 1<<20 || sharePasswordSeen {
				http.Error(w, "分享密码格式无效", http.StatusBadRequest)
				return
			}
			sharePasswordSeen = true
			sharePassword = string(value)
		case "shareExpiresIn", "shareExpiresAt":
			if queryHasShareExpiration {
				_ = part.Close()
				continue
			}
			fieldName := part.FormName()
			value, readErr := io.ReadAll(io.LimitReader(part, 65))
			closeErr := part.Close()
			duplicate := (fieldName == "shareExpiresIn" && shareChoiceSeen) || (fieldName == "shareExpiresAt" && shareCustomAtSeen)
			if readErr != nil || closeErr != nil || len(value) > 64 || duplicate {
				http.Error(w, "分享有效期格式无效", http.StatusBadRequest)
				return
			}
			if fieldName == "shareExpiresIn" {
				shareChoiceSeen = true
				shareChoice = string(value)
			} else {
				shareCustomAtSeen = true
				shareCustomAt = string(value)
			}
		case "paths":
			if hasPath {
				_ = part.Close()
				http.Error(w, "文件路径与文件内容未成对提交", http.StatusBadRequest)
				return
			}
			value, readErr := io.ReadAll(io.LimitReader(part, 4097))
			closeErr := part.Close()
			if readErr != nil || closeErr != nil || len(value) > 4096 {
				http.Error(w, "文件相对路径无效", http.StatusBadRequest)
				return
			}
			relativePath = string(value)
			hasPath = true
		case "files":
			if !hasPath {
				_ = part.Close()
				http.Error(w, "文件缺少相对路径", http.StatusBadRequest)
				return
			}
			result := s.saveFolderFile(destination, relativePath, conflict, part)
			_ = part.Close()
			results = append(results, result)
			if result.Status == "uploaded" {
				createdFiles = append(createdFiles, result.diskPath)
			}
			hasPath = false
			relativePath = ""
		default:
			_ = part.Close()
		}
	}
	if hasPath {
		http.Error(w, "文件路径缺少对应文件内容", http.StatusBadRequest)
		return
	}
	if len(results) == 0 {
		http.Error(w, "没有收到文件", http.StatusBadRequest)
		return
	}
	response := folderUploadResponse{Files: results}
	if hasExpiration && expirationDuration > 0 {
		var savedPaths []string
		for i := range results {
			if results[i].Status == "uploaded" && results[i].expirationPath != "" {
				savedPaths = append(savedPaths, results[i].expirationPath)
			}
		}
		if len(savedPaths) > 0 {
			expiresAt := time.Now().Add(expirationDuration)
			if err := s.expiration.Set(savedPaths, expiresAt); err != nil {
				removeFiles(createdFiles)
				for i := range results {
					if results[i].Status == "uploaded" {
						results[i].Status = "error"
						results[i].Error = "保存文件有效期失败"
						results[i].Size = 0
						results[i].Name = ""
					}
				}
			} else {
				remaining := remainingSeconds(expiresAt, time.Now())
				response.ExpiresAt = &expiresAt
				response.RemainingSeconds = &remaining
				for i := range results {
					if results[i].Status == "uploaded" {
						results[i].ExpiresAt = &expiresAt
						results[i].RemainingSeconds = &remaining
					}
				}
			}
		}
	} else {
		var savedPaths []string
		for i := range results {
			if results[i].Status == "uploaded" && results[i].expirationPath != "" {
				savedPaths = append(savedPaths, results[i].expirationPath)
			}
		}
		if len(savedPaths) > 0 {
			if err := s.expiration.Clear(savedPaths); err != nil {
				removeFiles(createdFiles)
				for i := range results {
					if results[i].Status == "uploaded" {
						results[i].Status = "error"
						results[i].Error = "清除文件有效期失败"
						results[i].Size = 0
						results[i].Name = ""
					}
				}
			}
		}
	}
	var sharePaths []string
	for i := range results {
		if results[i].Status == "uploaded" && results[i].expirationPath != "" {
			sharePaths = append(sharePaths, results[i].expirationPath)
		}
	}
	if len(sharePaths) > 0 {
		share, err := s.createShareResponseWithExpiration(r, sharePaths, shareChoice, shareCustomAt, sharePassword)
		if err != nil {
			_ = s.expiration.Clear(sharePaths)
			http.Error(w, "生成分享链接失败", http.StatusInternalServerError)
			return
		}
		response.ShareID, response.ShareURL, response.ShortURL, response.QRURL, response.ZipURL, response.ShareExpiresAt = share.ID, share.URL, share.ShortURL, share.QRURL, share.ZipURL, share.ExpiresAt
		response.OwnerToken, response.CreatedAt = share.OwnerToken, share.CreatedAt
		s.recordRecentFolderUpload(destination, results, share.ID)
		for i := range results {
			if results[i].Status == "uploaded" {
				setFolderFileShare(&results[i], share)
			}
		}
	}
	completed = true
	writeJSON(w, http.StatusOK, response)
}

func (s *server) recordRecentFolderUpload(destination string, results []folderUploadFile, shareID string) {
	destination, err := cleanRel(destination)
	if err != nil {
		return
	}
	var root string
	for _, result := range results {
		if result.Status != "uploaded" || result.expirationPath == "" {
			continue
		}
		rel, err := cleanRel(result.expirationPath)
		if err != nil || rel != result.expirationPath {
			return
		}
		relative := rel
		if destination != "" {
			prefix := destination + "/"
			if !strings.HasPrefix(rel, prefix) {
				return
			}
			relative = strings.TrimPrefix(rel, prefix)
		}
		parts := strings.Split(relative, "/")
		if len(parts) < 2 {
			return
		}
		candidate := path.Join(destination, parts[0])
		if root != "" && root != candidate {
			return
		}
		root = candidate
	}
	if root == "" {
		return
	}
	full, err := s.safePath(root)
	if err != nil {
		return
	}
	info, err := os.Stat(full)
	if err != nil || !info.IsDir() {
		return
	}
	share, ok := s.shares.Get(shareID)
	if !ok {
		return
	}
	var size int64
	prefix := root + "/"
	for _, file := range share.Files {
		if strings.HasPrefix(file.Path, prefix) {
			size += file.Size
		}
	}
	if _, err := s.recent.RecordItem(root, info.Name(), size, true, share.CreatedAt); err != nil {
		log.Printf("记录最近文件夹传输失败（%s）: %v", root, err)
	}
}

type recentTransferResponse struct {
	ID       string    `json:"id"`
	Name     string    `json:"name"`
	Size     int64     `json:"size"`
	IsDir    bool      `json:"isDir"`
	SharedAt time.Time `json:"sharedAt"`
	Exists   bool      `json:"exists"`
}

func (s *server) recentTransfers(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		items := s.recent.List()
		response := make([]recentTransferResponse, 0, len(items))
		for _, item := range items {
			response = append(response, recentTransferResponse{
				ID: item.ID, Name: item.Name, Size: item.Size, IsDir: item.IsDir,
				SharedAt: item.SharedAt, Exists: s.recentTransferExists(item),
			})
		}
		writeJSON(w, http.StatusOK, map[string]any{"items": response})
	case http.MethodDelete:
		if err := s.recent.Clear(); err != nil {
			http.Error(w, "清除最近传输失败", http.StatusInternalServerError)
			return
		}
		writeJSON(w, http.StatusOK, map[string]bool{"deleted": true})
	default:
		methodNotAllowed(w)
	}
}

func (s *server) manageRecentTransfer(w http.ResponseWriter, r *http.Request, rest string) {
	if strings.HasSuffix(rest, "/share") {
		id := strings.TrimSuffix(rest, "/share")
		if !validRecentTransferID(id) {
			http.NotFound(w, r)
			return
		}
		if r.Method != http.MethodPost {
			methodNotAllowed(w)
			return
		}
		item, ok := s.recent.Get(id)
		if !ok {
			http.NotFound(w, r)
			return
		}
		if !s.recentTransferExists(item) {
			http.Error(w, "源文件或文件夹已移动或删除，无法重新分享", http.StatusGone)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
		decoder := json.NewDecoder(r.Body)
		var input shareLinksInput
		if err := decoder.Decode(&input); err != nil && !errors.Is(err, io.EOF) {
			http.Error(w, "分享内容格式无效", http.StatusBadRequest)
			return
		}
		var extra any
		if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
			http.Error(w, "分享内容格式无效", http.StatusBadRequest)
			return
		}
		response, err := s.createShareResponseWithExpiration(r, []string{item.Path}, input.ShareExpiresIn, input.ShareExpiresAt)
		if err != nil {
			if errors.Is(err, errShareExpired) {
				shareExpired(w)
			} else {
				http.Error(w, err.Error(), http.StatusBadRequest)
			}
			return
		}
		writeJSON(w, http.StatusCreated, response)
		return
	}
	if !validRecentTransferID(rest) {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodDelete {
		methodNotAllowed(w)
		return
	}
	if _, ok := s.recent.Get(rest); !ok {
		http.NotFound(w, r)
		return
	}
	if err := s.recent.Delete(rest); err != nil {
		http.Error(w, "删除最近传输失败", http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"deleted": true})
}

func validRecentTransferID(id string) bool {
	if len(id) != 24 {
		return false
	}
	for _, c := range id {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

func (s *server) recentTransferExists(item recent_transfers.Entry) bool {
	rel, err := cleanRel(item.Path)
	if err != nil || rel == "" || rel != item.Path {
		return false
	}
	full, err := s.safePath(rel)
	if err != nil {
		return false
	}
	info, err := os.Stat(full)
	if err != nil || info.Mode()&os.ModeSymlink != 0 {
		return false
	}
	return info.IsDir() == item.IsDir && (info.IsDir() || info.Mode().IsRegular())
}

func (s *server) recordRecentTransfers(paths []string, files []qr_share.File, sharedAt time.Time) {
	fileSizes := make(map[string]int64, len(files))
	for _, file := range files {
		fileSizes[file.Path] = file.Size
	}
	seen := make(map[string]bool, len(paths))
	for _, raw := range paths {
		rel, err := cleanRel(raw)
		if err != nil || rel == "" || seen[rel] {
			continue
		}
		seen[rel] = true
		full, err := s.safePath(rel)
		if err != nil {
			continue
		}
		info, err := os.Stat(full)
		if err != nil || info.Mode()&os.ModeSymlink != 0 {
			continue
		}
		if !info.IsDir() && !info.Mode().IsRegular() {
			continue
		}
		size := info.Size()
		if info.IsDir() {
			size = 0
			prefix := rel + "/"
			for memberPath, memberSize := range fileSizes {
				if strings.HasPrefix(memberPath, prefix) {
					size += memberSize
				}
			}
		} else if sharedSize, ok := fileSizes[rel]; ok {
			size = sharedSize
		}
		if _, err := s.recent.RecordItem(rel, info.Name(), size, info.IsDir(), sharedAt); err != nil {
			log.Printf("记录最近传输失败（%s）: %v", rel, err)
		}
	}
}

func (s *server) saveFolderFile(destination, relativePath, conflict string, part *multipart.Part) folderUploadFile {
	result := folderUploadFile{RelativePath: relativePath, Status: "error"}
	cleanPath, err := cleanFolderFilePath(relativePath)
	if err != nil {
		_, _ = io.Copy(io.Discard, part)
		result.Error = "文件相对路径无效"
		return result
	}
	fullRelative := path.Join(destination, cleanPath)
	parentRelative := path.Dir(fullRelative)
	if parentRelative == "." {
		parentRelative = ""
	}
	parent, err := s.safePath(parentRelative)
	if err != nil {
		_, _ = io.Copy(io.Discard, part)
		result.Error = "无法创建目标目录"
		return result
	}
	if err := os.MkdirAll(parent, 0755); err != nil {
		_, _ = io.Copy(io.Discard, part)
		result.Error = "无法创建目标目录"
		return result
	}
	parent, err = s.safePath(parentRelative)
	if err != nil {
		_, _ = io.Copy(io.Discard, part)
		result.Error = "目标目录路径无效"
		return result
	}

	name := path.Base(cleanPath)
	file, fullName, actualName, skipped, err := createFolderFile(parent, name, conflict)
	if err != nil {
		_, _ = io.Copy(io.Discard, part)
		result.Error = "无法创建上传文件"
		return result
	}
	if skipped {
		_, _ = io.Copy(io.Discard, part)
		result.Status = "skipped"
		return result
	}
	written, copyErr := io.Copy(file, part)
	closeErr := file.Close()
	if copyErr != nil || closeErr != nil {
		_ = os.Remove(fullName)
		result.Error = "写入上传文件失败"
		return result
	}
	result.Status = "uploaded"
	result.Size = written
	result.expirationPath = path.Join(destination, path.Dir(cleanPath), actualName)
	result.diskPath = fullName
	if actualName != name {
		result.Name = actualName
	}
	return result
}

func cleanFolderFilePath(raw string) (string, error) {
	clean, err := cleanRel(raw)
	if err != nil || clean == "" || clean != raw || strings.HasSuffix(raw, "/") || (len(raw) >= 2 && raw[1] == ':') {
		return "", errors.New("invalid folder file path")
	}
	for _, component := range strings.Split(clean, "/") {
		if !validFilename(component) {
			return "", errors.New("invalid folder path component")
		}
	}
	return clean, nil
}

func createFolderFile(dir, name, conflict string) (*os.File, string, string, bool, error) {
	ext := filepath.Ext(name)
	base := strings.TrimSuffix(name, ext)
	for index := 0; ; index++ {
		candidate := name
		if index > 0 {
			if conflict == "skip" {
				return nil, "", "", true, nil
			}
			candidate = fmt.Sprintf("%s (%d)%s", base, index, ext)
		}
		full := filepath.Join(dir, candidate)
		file, err := os.OpenFile(full, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0644)
		if err == nil {
			return file, full, candidate, false, nil
		}
		if !errors.Is(err, os.ErrExist) {
			return nil, "", "", false, err
		}
	}
}

type folderUploadFile struct {
	RelativePath     string     `json:"relativePath"`
	Size             int64      `json:"size"`
	Status           string     `json:"status"`
	Name             string     `json:"name,omitempty"`
	Error            string     `json:"error,omitempty"`
	ExpiresAt        *time.Time `json:"expiresAt,omitempty"`
	ShareExpiresAt   *time.Time `json:"shareExpiresAt,omitempty"`
	RemainingSeconds *int64     `json:"remainingSeconds,omitempty"`
	ShareID          string     `json:"shareId,omitempty"`
	ShareURL         string     `json:"shareURL,omitempty"`
	QRURL            string     `json:"qrURL,omitempty"`
	ZipURL           string     `json:"zipURL,omitempty"`
	expirationPath   string
	diskPath         string
}

type folderUploadResponse struct {
	Files            []folderUploadFile `json:"files"`
	OwnerToken       string             `json:"ownerToken,omitempty"`
	CreatedAt        time.Time          `json:"createdAt"`
	ExpiresAt        *time.Time         `json:"expiresAt,omitempty"`
	ShareExpiresAt   *time.Time         `json:"shareExpiresAt,omitempty"`
	RemainingSeconds *int64             `json:"remainingSeconds,omitempty"`
	ShareID          string             `json:"shareId,omitempty"`
	ShareURL         string             `json:"shareURL,omitempty"`
	ShortURL         string             `json:"shortURL,omitempty"`
	QRURL            string             `json:"qrURL,omitempty"`
	ZipURL           string             `json:"zipURL,omitempty"`
}

type uploadedFile struct {
	Name             string     `json:"name"`
	Path             string     `json:"path"`
	Size             int64      `json:"size"`
	ExpiresAt        *time.Time `json:"expiresAt,omitempty"`
	ShareExpiresAt   *time.Time `json:"shareExpiresAt,omitempty"`
	RemainingSeconds *int64     `json:"remainingSeconds,omitempty"`
	ShareID          string     `json:"shareId"`
	ShareURL         string     `json:"shareURL"`
	QRURL            string     `json:"qrURL"`
	ZipURL           string     `json:"zipURL"`
}

type uploadResponse struct {
	Files            []uploadedFile `json:"files"`
	SHA256           string         `json:"sha256,omitempty"`
	OwnerToken       string         `json:"ownerToken,omitempty"`
	CreatedAt        time.Time      `json:"createdAt"`
	ExpiresAt        *time.Time     `json:"expiresAt,omitempty"`
	ShareExpiresAt   *time.Time     `json:"shareExpiresAt,omitempty"`
	RemainingSeconds *int64         `json:"remainingSeconds,omitempty"`
	ShareID          string         `json:"shareId"`
	ShareURL         string         `json:"shareURL"`
	ShortURL         string         `json:"shortURL"`
	QRURL            string         `json:"qrURL"`
	ZipURL           string         `json:"zipURL"`
}

func setUploadedShare(file *uploadedFile, share publicShareResponse) {
	file.ShareID, file.ShareURL, file.QRURL, file.ZipURL = share.ID, share.URL, share.QRURL, share.ZipURL
	file.ShareExpiresAt = share.ExpiresAt
}

func setFolderFileShare(file *folderUploadFile, share publicShareResponse) {
	file.ShareID, file.ShareURL, file.QRURL, file.ZipURL = share.ID, share.URL, share.QRURL, share.ZipURL
	file.ShareExpiresAt = share.ExpiresAt
}

func requestedExpiration(r *http.Request) (time.Duration, bool, error) {
	values, present := r.URL.Query()["expiresIn"]
	if !present {
		return 0, false, nil
	}
	if len(values) != 1 || len(values[0]) > 64 {
		return 0, false, errors.New("invalid expiration")
	}
	if values[0] == "" {
		return 0, false, nil
	}
	duration, err := time.ParseDuration(values[0])
	if err != nil || duration <= 0 {
		return 0, false, errors.New("invalid expiration")
	}
	return duration, true, nil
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
	if expiresAt, ok := s.expiration.Get(rel); ok && !expiresAt.After(time.Now()) {
		shareExpired(w)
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
	etag, err := s.fileETag(f, info)
	if err != nil {
		http.Error(w, "读取文件摘要失败", http.StatusInternalServerError)
		return
	}
	w.Header().Set("ETag", etag)
	if match := r.Header.Get("If-None-Match"); match != "" {
		for _, candidate := range strings.Split(match, ",") {
			candidate = strings.TrimSpace(candidate)
			if candidate == etag || candidate == "*" {
				w.WriteHeader(http.StatusNotModified)
				return
			}
		}
	}
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": info.Name()}))
	http.ServeContent(w, r, info.Name(), info.ModTime(), f)
}

func (s *server) fileETag(file *os.File, info os.FileInfo) (string, error) {
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return "", err
	}
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return "", err
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return "", err
	}
	current, err := file.Stat()
	if err != nil {
		return "", err
	}
	if !sameFileVersion(info, current) {
		return "", errors.New("file changed while hashing")
	}
	etag := `"` + hex.EncodeToString(hash.Sum(nil)) + `"`
	return etag, nil
}

func sameFileVersion(first, second os.FileInfo) bool {
	return os.SameFile(first, second) && first.Size() == second.Size() && first.ModTime().Equal(second.ModTime())
}

func remainingSeconds(expiresAt, now time.Time) int64 {
	remaining := int64(expiresAt.Sub(now).Seconds())
	if remaining < 0 {
		return 0
	}
	return remaining
}

func shareExpired(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusGone)
	_, _ = io.WriteString(w, `<!doctype html><html lang="zh-CN"><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>分享已到期</title><main><h1>文件已到期</h1><p>此分享链接已失效，无法下载文件。</p></main></html>`)
}

func removeFiles(paths []string) {
	for _, filename := range paths {
		_ = os.Remove(filename)
	}
}

func (s *server) zipFiles(w http.ResponseWriter, r *http.Request) {
	var paths []string
	archiveName := "lanparcel.zip"
	switch r.Method {
	case http.MethodGet:
		paths = r.URL.Query()["path"]
		if name, err := zipArchiveName(r.URL.Query().Get("name")); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		} else {
			archiveName = name
		}
	case http.MethodPost:
		contentType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if contentType == "application/x-www-form-urlencoded" {
			r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
			if err := r.ParseForm(); err != nil {
				http.Error(w, "打包请求格式无效", http.StatusBadRequest)
				return
			}
			paths = r.PostForm["path"]
			if name, err := zipArchiveName(r.PostForm.Get("name")); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			} else {
				archiveName = name
			}
		} else {
			var request struct {
				Paths []string `json:"paths"`
				Name  string   `json:"name"`
			}
			r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				http.Error(w, "打包请求格式无效", http.StatusBadRequest)
				return
			}
			paths = request.Paths
			if name, err := zipArchiveName(request.Name); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			} else {
				archiveName = name
			}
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
	for _, item := range files {
		if expiresAt, ok := s.expiration.Get(item.zipPath); ok && !expiresAt.After(time.Now()) {
			shareExpired(w)
			return
		}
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
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": archiveName}))
	w.Header().Set("X-Content-Type-Options", "nosniff")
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
			if closeErr := zw.Close(); closeErr != nil {
				err = errors.Join(err, fmt.Errorf("finalize ZIP archive: %w", closeErr))
			}
			log.Printf("创建压缩包失败: 写入 %q: %v", item.zipPath, err)
			return
		}
	}
	if err := zw.Close(); err != nil {
		log.Printf("创建压缩包失败: 完成压缩包: %v", err)
	}
}

func zipArchiveName(raw string) (string, error) {
	name := strings.TrimSpace(raw)
	if name == "" {
		return "lanparcel.zip", nil
	}
	if len(name) > 180 || !utf8.ValidString(name) || !validFilename(name) {
		return "", errors.New("压缩包名称无效")
	}
	if !strings.EqualFold(filepath.Ext(name), ".zip") {
		name += ".zip"
	}
	return name, nil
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
		if isPrivateStoreComponent(d.Name()) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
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
	for _, component := range strings.Split(filepath.FromSlash(rel), string(filepath.Separator)) {
		if isPrivateStoreComponent(component) {
			return "", errors.New("private service data is not accessible")
		}
	}
	full := s.root
	if rel != "" {
		if strings.Split(filepath.ToSlash(rel), "/")[0] == ".lanparcel" {
			return "", errors.New("保留目录不可访问")
		}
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

func isPrivateStoreComponent(component string) bool {
	return strings.EqualFold(component, ".lanparcel")
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func methodNotAllowed(w http.ResponseWriter) {
	http.Error(w, "请求方法不支持", http.StatusMethodNotAllowed)
}
