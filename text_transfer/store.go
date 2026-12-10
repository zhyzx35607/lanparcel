// Package text_transfer persists short notes shared by the Lanparcel devices.
package text_transfer

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	// MaxTextBytes limits a note to 256 KiB, enough for code snippets while
	// keeping requests and the persistent index small.
	MaxTextBytes   = 256 << 10
	MaxNotes       = 50
	maxDeviceRunes = 80
)

var (
	ErrEmptyText   = errors.New("便签内容不能为空")
	ErrTextTooLong = errors.New("便签内容不能超过 256 KiB")
	ErrInvalidText = errors.New("便签内容必须是有效的 UTF-8 文本")
	ErrNotFound    = errors.New("便签不存在")
)

// Note is a saved text, code snippet, or link.
type Note struct {
	ID         string    `json:"id"`
	Text       string    `json:"text"`
	Device     string    `json:"device,omitempty"`
	DeviceName string    `json:"deviceName,omitempty"`
	CreatedAt  time.Time `json:"createdAt"`
}

// Store keeps notes in a JSON file and atomically replaces it after changes.
// The caller should put the file in a private application-data directory.
type Store struct {
	mu    sync.Mutex
	path  string
	notes []Note
}

// Open loads a store from path, creating an empty store when the file is new.
func Open(path string) (*Store, error) {
	if path == "" {
		return nil, errors.New("便签存储路径不能为空")
	}
	dir := filepath.Dir(path)
	if _, err := os.Lstat(dir); errors.Is(err, os.ErrNotExist) {
		if err := os.Mkdir(dir, 0700); err != nil && !errors.Is(err, os.ErrExist) {
			return nil, fmt.Errorf("创建便签存储目录失败: %w", err)
		}
	} else if err != nil {
		return nil, fmt.Errorf("检查便签存储目录失败: %w", err)
	}
	dirInfo, err := os.Lstat(dir)
	if err != nil {
		return nil, fmt.Errorf("检查便签存储目录失败: %w", err)
	}
	if !dirInfo.IsDir() || dirInfo.Mode()&os.ModeSymlink != 0 {
		return nil, errors.New("便签存储目录不能是符号链接或普通文件")
	}
	if err := os.Chmod(dir, 0700); err != nil {
		return nil, fmt.Errorf("设置便签存储目录权限失败: %w", err)
	}
	s := &Store{path: path, notes: []Note{}}
	fileInfo, err := os.Lstat(path)
	if err == nil {
		if !fileInfo.Mode().IsRegular() || fileInfo.Mode()&os.ModeSymlink != 0 {
			return nil, errors.New("便签存储文件必须是普通文件")
		}
		if err := os.Chmod(path, 0600); err != nil {
			return nil, fmt.Errorf("设置便签文件权限失败: %w", err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("检查便签文件失败: %w", err)
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, fmt.Errorf("读取便签失败: %w", err)
	}
	if err := json.Unmarshal(data, &s.notes); err != nil {
		return nil, fmt.Errorf("解析便签数据失败: %w", err)
	}
	if s.notes == nil {
		s.notes = []Note{}
	}
	if len(s.notes) > MaxNotes {
		return nil, fmt.Errorf("便签数据超过最多 %d 条", MaxNotes)
	}
	seen := make(map[string]bool, len(s.notes))
	for _, note := range s.notes {
		if !validID(note.ID) || seen[note.ID] || note.CreatedAt.IsZero() || !utf8.ValidString(note.Text) || strings.TrimSpace(note.Text) == "" || len(note.Text) > MaxTextBytes || note.Device == "" {
			return nil, errors.New("便签数据格式无效")
		}
		seen[note.ID] = true
	}
	sort.Slice(s.notes, func(i, j int) bool { return s.notes[i].CreatedAt.After(s.notes[j].CreatedAt) })
	return s, nil
}

// Save adds a note and returns the saved record.
func (s *Store) Save(text, device string) (Note, error) {
	if !utf8.ValidString(text) {
		return Note{}, ErrInvalidText
	}
	if strings.TrimSpace(text) == "" {
		return Note{}, ErrEmptyText
	}
	if len(text) > MaxTextBytes {
		return Note{}, ErrTextTooLong
	}
	id, err := newID()
	if err != nil {
		return Note{}, fmt.Errorf("生成便签编号失败: %w", err)
	}
	device = strings.TrimSpace(device)
	if device == "" {
		device = "未知设备"
	}
	if runes := []rune(device); len(runes) > maxDeviceRunes {
		device = string(runes[:maxDeviceRunes])
	}
	note := Note{ID: id, Text: text, Device: device, CreatedAt: time.Now().UTC()}

	s.mu.Lock()
	defer s.mu.Unlock()
	next := make([]Note, 0, len(s.notes)+1)
	next = append(next, note)
	if len(s.notes) < MaxNotes {
		next = append(next, s.notes...)
	} else {
		next = append(next, s.notes[:MaxNotes-1]...)
	}
	if err := s.write(next); err != nil {
		return Note{}, err
	}
	s.notes = next
	return note, nil
}

// List returns a snapshot ordered from newest to oldest.
func (s *Store) List() []Note {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Note{}, s.notes...)
}

// Delete removes one note and persists the updated list.
func (s *Store) Delete(id string) error {
	if !validID(id) {
		return ErrNotFound
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	index := -1
	for i := range s.notes {
		if s.notes[i].ID == id {
			index = i
			break
		}
	}
	if index < 0 {
		return ErrNotFound
	}
	next := append([]Note{}, s.notes[:index]...)
	next = append(next, s.notes[index+1:]...)
	if err := s.write(next); err != nil {
		return err
	}
	s.notes = next
	return nil
}

func (s *Store) write(notes []Note) error {
	data, err := json.Marshal(notes)
	if err != nil {
		return fmt.Errorf("编码便签失败: %w", err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(s.path), ".texts-*.tmp")
	if err != nil {
		return fmt.Errorf("创建便签临时文件失败: %w", err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(0600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("设置便签文件权限失败: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("写入便签失败: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("保存便签失败: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("关闭便签文件失败: %w", err)
	}
	if err := os.Rename(tmpName, s.path); err != nil {
		return fmt.Errorf("更新便签失败: %w", err)
	}
	return nil
}

func newID() (string, error) {
	buf := make([]byte, 18)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

func validID(id string) bool {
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
