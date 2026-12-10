// Package file_expiration stores expiration times for uploaded share files.
package file_expiration

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Store keeps expiration metadata outside the user-visible share tree.
type Store struct {
	mu      sync.RWMutex
	path    string
	entries map[string]time.Time
}

// Open loads expiration metadata from the share root's private directory.
func Open(root string) (*Store, error) {
	dir := filepath.Join(root, ".lanparcel")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	s := &Store{path: filepath.Join(dir, "file-expiration.json"), entries: make(map[string]time.Time)}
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
		s.entries = make(map[string]time.Time)
	}
	return s, nil
}

// Get returns the expiration time recorded for a share-relative file path.
func (s *Store) Get(rel string) (time.Time, bool) {
	s.mu.RLock()
	expiresAt, ok := s.entries[filepath.ToSlash(rel)]
	s.mu.RUnlock()
	return expiresAt, ok
}

// Set assigns the same expiration time to each uploaded relative file path.
func (s *Store) Set(paths []string, expiresAt time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	entries := make(map[string]time.Time, len(s.entries)+len(paths))
	for rel, value := range s.entries {
		entries[rel] = value
	}
	for _, rel := range paths {
		clean, err := cleanPath(rel)
		if err != nil {
			return err
		}
		entries[clean] = expiresAt
	}
	return s.write(entries)
}

// Clear removes expiration metadata for newly created files at reused paths.
func (s *Store) Clear(paths []string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	entries := make(map[string]time.Time, len(s.entries))
	for rel, value := range s.entries {
		entries[rel] = value
	}
	changed := false
	for _, rel := range paths {
		clean, err := cleanPath(rel)
		if err != nil {
			return err
		}
		if _, ok := entries[clean]; ok {
			delete(entries, clean)
			changed = true
		}
	}
	if !changed {
		return nil
	}
	return s.write(entries)
}

func cleanPath(rel string) (string, error) {
	rel = filepath.ToSlash(filepath.Clean(filepath.FromSlash(rel)))
	if rel == "." || rel == "" || strings.HasPrefix(rel, "../") || filepath.IsAbs(rel) {
		return "", errors.New("invalid share-relative file path")
	}
	return rel, nil
}

func (s *Store) write(entries map[string]time.Time) error {
	data, err := json.MarshalIndent(entries, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(s.path), ".expiration-*.tmp")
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
