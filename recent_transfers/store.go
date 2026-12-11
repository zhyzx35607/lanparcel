// Package recent_transfers stores successful local file-share history.
package recent_transfers

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const maxEntries = 100

// Entry is one successfully shared local item. Path is kept out of default
// JSON responses because it is an internal input to the re-share operation.
type Entry struct {
	ID       string    `json:"id"`
	Path     string    `json:"-"`
	Name     string    `json:"name"`
	Size     int64     `json:"size"`
	IsDir    bool      `json:"isDir"`
	SharedAt time.Time `json:"sharedAt"`
}

type storedEntry struct {
	ID       string    `json:"id"`
	Path     string    `json:"path"`
	Name     string    `json:"name"`
	Size     int64     `json:"size"`
	IsDir    bool      `json:"isDir"`
	SharedAt time.Time `json:"sharedAt"`
}

// Store persists recent transfers beneath the share root's private directory.
type Store struct {
	mu      sync.RWMutex
	path    string
	entries map[string]storedEntry
}

// Open loads history from root/.lanparcel/recent-transfers.json.
func Open(root string) (*Store, error) {
	dir := filepath.Join(root, ".lanparcel")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	s := &Store{path: filepath.Join(dir, "recent-transfers.json"), entries: make(map[string]storedEntry)}
	data, err := os.ReadFile(s.path)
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
		s.entries = make(map[string]storedEntry)
	}
	return s, nil
}

// Record adds an item after its share has been created successfully. Path must
// be relative to the share root; sharedAt should be the share creation time.
func (s *Store) Record(path, name string, size int64, sharedAt time.Time) (Entry, error) {
	return s.RecordItem(path, name, size, false, sharedAt)
}

// RecordItem adds or updates a file or directory after its share succeeds.
// Re-sharing the same relative path refreshes its metadata without changing
// its stable ID. History is bounded to the 100 most recently shared paths.
func (s *Store) RecordItem(path, name string, size int64, isDir bool, sharedAt time.Time) (Entry, error) {
	clean, err := cleanPath(path)
	if err != nil {
		return Entry{}, err
	}
	if size < 0 {
		return Entry{}, errors.New("文件大小不能为负数")
	}
	if strings.TrimSpace(name) == "" {
		name = filepath.Base(filepath.FromSlash(clean))
	}
	if sharedAt.IsZero() {
		sharedAt = time.Now()
	}
	sharedAt = sharedAt.UTC()
	s.mu.Lock()
	defer s.mu.Unlock()
	entries := clone(s.entries)
	var id string
	for key, existing := range entries {
		if existing.Path == clean {
			id = key
			break
		}
	}
	if id == "" {
		id, err = newID()
		if err != nil {
			return Entry{}, err
		}
	}
	item := storedEntry{ID: id, Path: clean, Name: name, Size: size, IsDir: isDir, SharedAt: sharedAt}
	entries[id] = item
	trim(entries, maxEntries)
	if err := s.write(entries); err != nil {
		return Entry{}, err
	}
	return toEntry(item), nil
}

// List returns newest records first.
func (s *Store) List() []Entry {
	s.mu.RLock()
	items := make([]storedEntry, 0, len(s.entries))
	for _, item := range s.entries {
		items = append(items, item)
	}
	s.mu.RUnlock()
	sort.Slice(items, func(i, j int) bool {
		if items[i].SharedAt.Equal(items[j].SharedAt) {
			return items[i].ID > items[j].ID
		}
		return items[i].SharedAt.After(items[j].SharedAt)
	})
	result := make([]Entry, len(items))
	for i, item := range items {
		result[i] = toEntry(item)
	}
	return result
}

// Get returns an entry, including its internal relative path, by stable ID.
func (s *Store) Get(id string) (Entry, bool) {
	s.mu.RLock()
	item, ok := s.entries[id]
	s.mu.RUnlock()
	if !ok {
		return Entry{}, false
	}
	return toEntry(item), true
}

// Delete removes one record. Deleting an unknown ID is a no-op.
func (s *Store) Delete(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.entries[id]; !ok {
		return nil
	}
	entries := clone(s.entries)
	delete(entries, id)
	return s.write(entries)
}

// Clear removes all history.
func (s *Store) Clear() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.entries) == 0 {
		return nil
	}
	return s.write(make(map[string]storedEntry))
}

func cleanPath(path string) (string, error) {
	path = filepath.ToSlash(filepath.Clean(filepath.FromSlash(path)))
	if path == "" || path == "." || path == ".." || filepath.IsAbs(path) || strings.HasPrefix(path, "../") || strings.ContainsRune(path, '\x00') {
		return "", errors.New("最近传输路径必须位于分享目录内")
	}
	return path, nil
}

func toEntry(item storedEntry) Entry {
	return Entry{ID: item.ID, Path: item.Path, Name: item.Name, Size: item.Size, IsDir: item.IsDir, SharedAt: item.SharedAt}
}

func trim(entries map[string]storedEntry, limit int) {
	if len(entries) <= limit {
		return
	}
	items := make([]storedEntry, 0, len(entries))
	for _, item := range entries {
		items = append(items, item)
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].SharedAt.Equal(items[j].SharedAt) {
			return items[i].ID > items[j].ID
		}
		return items[i].SharedAt.After(items[j].SharedAt)
	})
	for _, item := range items[limit:] {
		delete(entries, item.ID)
	}
}

func clone(entries map[string]storedEntry) map[string]storedEntry {
	result := make(map[string]storedEntry, len(entries)+1)
	for id, item := range entries {
		result[id] = item
	}
	return result
}

func newID() (string, error) {
	data := make([]byte, 18)
	if _, err := rand.Read(data); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(data), nil
}

func (s *Store) write(entries map[string]storedEntry) error {
	data, err := json.MarshalIndent(entries, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(s.path), ".recent-transfers-*.tmp")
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
