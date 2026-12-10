// Package qr_share stores public share manifests and encodes their short URLs
// as downloadable QR code images.
package qr_share

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/skip2/go-qrcode"
)

// File is one immutable path in a public share. Paths are relative to the
// configured share root and are revalidated by the HTTP server on access.
type File struct {
	Path string `json:"path"`
	Name string `json:"name"`
	Size int64  `json:"size"`
}

// Share is the persistent manifest behind a short link.
type Share struct {
	ID        string     `json:"id"`
	Name      string     `json:"name"`
	Files     []File     `json:"files"`
	ExpiresAt *time.Time `json:"expiresAt,omitempty"`
	CreatedAt time.Time  `json:"createdAt"`
}

// Store reads and writes share manifests in the application's private data
// directory.
type Store struct {
	mu      sync.RWMutex
	path    string
	entries map[string]Share
}

// Open loads a store under root/.lanparcel.
func Open(root string) (*Store, error) {
	dir := filepath.Join(root, ".lanparcel")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	s := &Store{path: filepath.Join(dir, "qr-shares.json"), entries: make(map[string]Share)}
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
		s.entries = make(map[string]Share)
	}
	return s, nil
}

// Create persists a share and returns its opaque, unguessable ID.
func (s *Store) Create(name string, files []File, expiresAt *time.Time) (Share, error) {
	if len(files) == 0 {
		return Share{}, errors.New("分享内容不能为空")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var id string
	for {
		candidate, err := newID()
		if err != nil {
			return Share{}, err
		}
		if _, exists := s.entries[candidate]; !exists {
			id = candidate
			break
		}
	}
	share := Share{ID: id, Name: name, Files: append([]File(nil), files...), CreatedAt: time.Now().UTC()}
	if expiresAt != nil {
		expires := expiresAt.UTC()
		share.ExpiresAt = &expires
	}
	entries := make(map[string]Share, len(s.entries)+1)
	for key, value := range s.entries {
		entries[key] = value
	}
	entries[id] = share
	if err := s.write(entries); err != nil {
		return Share{}, err
	}
	return share, nil
}

// Get returns a stored share by its public ID.
func (s *Store) Get(id string) (Share, bool) {
	s.mu.RLock()
	share, ok := s.entries[id]
	s.mu.RUnlock()
	if !ok {
		return Share{}, false
	}
	share.Files = append([]File(nil), share.Files...)
	if share.ExpiresAt != nil {
		expires := *share.ExpiresAt
		share.ExpiresAt = &expires
	}
	return share, true
}

// PNG encodes content as a scannable QR code.
func PNG(content string) ([]byte, error) {
	return qrcode.Encode(content, qrcode.Medium, 256)
}

func newID() (string, error) {
	data := make([]byte, 24)
	if _, err := rand.Read(data); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(data), nil
}

func (s *Store) write(entries map[string]Share) error {
	data, err := json.MarshalIndent(entries, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(s.path), ".qr-shares-*.tmp")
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
