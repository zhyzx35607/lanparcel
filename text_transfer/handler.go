// Package text_transfer stores and serves text notes shared between devices.
package text_transfer

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	storeDirectory = ".lanparcel"
	storeFilename  = "text-transfer.json"
	maxTextBytes   = 256 << 10
	maxDeviceBytes = 128
	maxNotes       = 100
)

// Note is a text note shared through the local network.
type Note struct {
	ID         string    `json:"id"`
	Text       string    `json:"text"`
	DeviceName string    `json:"deviceName"`
	CreatedAt  time.Time `json:"createdAt"`
}

type handler struct {
	mu    sync.Mutex
	path  string
	notes []Note
}

type createInput struct {
	Text       string `json:"text"`
	DeviceName string `json:"deviceName"`
}

// New loads saved notes from dir and returns an HTTP handler for the text API.
// The parent service should mount it behind its existing authentication.
func New(dir string) (http.Handler, error) {
	stateDir := filepath.Join(dir, storeDirectory)
	if err := os.MkdirAll(stateDir, 0700); err != nil {
		return nil, fmt.Errorf("创建文字便签目录失败：%w", err)
	}
	info, err := os.Lstat(stateDir)
	if err != nil {
		return nil, fmt.Errorf("读取文字便签目录失败：%w", err)
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return nil, errors.New("文字便签目录无效")
	}
	if err := os.Chmod(stateDir, 0700); err != nil {
		return nil, fmt.Errorf("设置文字便签目录权限失败：%w", err)
	}

	store := &handler{path: filepath.Join(stateDir, storeFilename), notes: []Note{}}
	storeInfo, err := os.Lstat(store.path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("检查文字便签文件失败：%w", err)
	}
	if err == nil && !storeInfo.Mode().IsRegular() {
		return nil, errors.New("文字便签文件必须是普通文件")
	}
	contents, err := os.ReadFile(store.path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("读取文字便签失败：%w", err)
	}
	if err == nil {
		if err := json.Unmarshal(contents, &store.notes); err != nil {
			return nil, fmt.Errorf("解析文字便签失败：%w", err)
		}
		if len(store.notes) > maxNotes {
			store.notes = store.notes[:maxNotes]
		}
		if store.notes == nil {
			store.notes = []Note{}
		}
	}
	return store, nil
}

func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	switch {
	case r.URL.Path == "/api/text-transfer":
		switch r.Method {
		case http.MethodGet:
			h.list(w)
		case http.MethodPost:
			h.create(w, r)
		default:
			methodNotAllowed(w)
		}
	case strings.HasPrefix(r.URL.Path, "/api/text-transfer/"):
		id := strings.TrimPrefix(r.URL.Path, "/api/text-transfer/")
		if !validID(id) {
			http.NotFound(w, r)
			return
		}
		if r.Method != http.MethodDelete {
			methodNotAllowed(w)
			return
		}
		h.delete(w, r, id)
	default:
		http.NotFound(w, r)
	}
}

func (h *handler) list(w http.ResponseWriter) {
	h.mu.Lock()
	notes := make([]Note, len(h.notes))
	copy(notes, h.notes)
	h.mu.Unlock()
	writeJSON(w, http.StatusOK, struct {
		Notes []Note `json:"notes"`
	}{Notes: notes})
}

func (h *handler) create(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxTextBytes+4096)
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	var input createInput
	if err := decoder.Decode(&input); err != nil {
		http.Error(w, "文字便签格式无效", http.StatusBadRequest)
		return
	}
	if err := decoder.Decode(new(any)); !errors.Is(err, io.EOF) {
		http.Error(w, "文字便签格式无效", http.StatusBadRequest)
		return
	}
	if !utf8.ValidString(input.Text) || len(input.Text) > maxTextBytes || strings.TrimSpace(input.Text) == "" {
		http.Error(w, "文字不能为空且不能超过 256 KiB", http.StatusBadRequest)
		return
	}
	input.DeviceName = strings.TrimSpace(input.DeviceName)
	if input.DeviceName == "" {
		input.DeviceName = "未命名设备"
	}
	if !utf8.ValidString(input.DeviceName) || len(input.DeviceName) > maxDeviceBytes || strings.ContainsAny(input.DeviceName, "\r\n\x00") {
		http.Error(w, "设备名称无效或过长", http.StatusBadRequest)
		return
	}
	id, err := newID()
	if err != nil {
		http.Error(w, "创建文字便签失败", http.StatusInternalServerError)
		return
	}
	note := Note{ID: id, Text: input.Text, DeviceName: input.DeviceName, CreatedAt: time.Now().UTC()}

	h.mu.Lock()
	notes := append([]Note{note}, h.notes...)
	if len(notes) > maxNotes {
		notes = notes[:maxNotes]
	}
	if err := h.save(notes); err != nil {
		h.mu.Unlock()
		http.Error(w, "保存文字便签失败", http.StatusInternalServerError)
		return
	}
	h.notes = notes
	h.mu.Unlock()

	writeJSON(w, http.StatusCreated, struct {
		Note Note `json:"note"`
	}{Note: note})
}

func (h *handler) delete(w http.ResponseWriter, r *http.Request, id string) {
	h.mu.Lock()
	notes := make([]Note, 0, len(h.notes))
	found := false
	for _, note := range h.notes {
		if note.ID == id {
			found = true
			continue
		}
		notes = append(notes, note)
	}
	if !found {
		h.mu.Unlock()
		http.NotFound(w, r)
		return
	}
	if err := h.save(notes); err != nil {
		h.mu.Unlock()
		http.Error(w, "删除文字便签失败", http.StatusInternalServerError)
		return
	}
	h.notes = notes
	h.mu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

func (h *handler) save(notes []Note) error {
	contents, err := json.Marshal(notes)
	if err != nil {
		return err
	}
	temporary, err := os.CreateTemp(filepath.Dir(h.path), ".text-transfer-*.tmp")
	if err != nil {
		return err
	}
	temporaryPath := temporary.Name()
	defer os.Remove(temporaryPath)
	if err := temporary.Chmod(0600); err != nil {
		temporary.Close()
		return err
	}
	if _, err := temporary.Write(contents); err != nil {
		temporary.Close()
		return err
	}
	if err := temporary.Sync(); err != nil {
		temporary.Close()
		return err
	}
	if err := temporary.Close(); err != nil {
		return err
	}
	return os.Rename(temporaryPath, h.path)
}

func validID(id string) bool {
	if len(id) != 22 {
		return false
	}
	for _, value := range id {
		if !(value >= 'a' && value <= 'z' || value >= 'A' && value <= 'Z' || value >= '0' && value <= '9' || value == '-' || value == '_') {
			return false
		}
	}
	return true
}

func newID() (string, error) {
	bytes := make([]byte, 16)
	if _, err := rand.Read(bytes); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(bytes), nil
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func methodNotAllowed(w http.ResponseWriter) {
	http.Error(w, "请求方法不支持", http.StatusMethodNotAllowed)
}
