// Package qr_share stores public share manifests and encodes their short URLs
// as downloadable QR code images.
package qr_share

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/skip2/go-qrcode"
)

const (
	passwordHashAlgorithm  = "pbkdf2-sha256"
	passwordHashIterations = 120000
	passwordHashSaltBytes  = 16
	passwordHashKeyBytes   = 32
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
	ID           string     `json:"id"`
	Name         string     `json:"name"`
	Type         string     `json:"type,omitempty"`
	Text         string     `json:"text,omitempty"`
	Files        []File     `json:"files"`
	Content      string     `json:"content,omitempty"`
	OwnerToken   string     `json:"ownerToken,omitempty"`
	PasswordHash string     `json:"passwordHash,omitempty"`
	ExpiresAt    *time.Time `json:"expiresAt,omitempty"`
	Closed       bool       `json:"closed,omitempty"`
	CreatedAt    time.Time  `json:"createdAt"`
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
	dirInfo, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	if !dirInfo.IsDir() || dirInfo.Mode()&os.ModeSymlink != 0 {
		return nil, errors.New("分享存储目录不能是符号链接或普通文件")
	}
	if err := os.Chmod(dir, 0700); err != nil {
		return nil, err
	}
	s := &Store{path: filepath.Join(dir, "qr-shares.json"), entries: make(map[string]Share)}
	fileInfo, err := os.Lstat(s.path)
	if err == nil {
		if !fileInfo.Mode().IsRegular() || fileInfo.Mode()&os.ModeSymlink != 0 {
			return nil, errors.New("分享存储文件必须是普通文件")
		}
		if err := os.Chmod(s.path, 0600); err != nil {
			return nil, err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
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

// Create persists a share and returns its ID and one-time owner token.
func (s *Store) Create(name string, files []File, expiresAt *time.Time, passwords ...string) (Share, error) {
	if len(files) == 0 {
		return Share{}, errors.New("分享内容不能为空")
	}
	return s.create(Share{Name: name, Type: "files", Files: append([]File(nil), files...)}, expiresAt, passwords...)
}

// CreateText persists text as a public share and returns its ID and one-time owner token.
func (s *Store) CreateText(name, kind, content string, expiresAt *time.Time, passwords ...string) (Share, error) {
	if !utf8.ValidString(content) || strings.TrimSpace(content) == "" {
		return Share{}, errors.New("文字分享内容不能为空且必须是有效文本")
	}
	if kind != "text" && kind != "link" && kind != "code" {
		return Share{}, errors.New("文字分享类型无效")
	}
	return s.create(Share{Name: name, Type: kind, Content: content}, expiresAt, passwords...)
}

func (s *Store) create(share Share, expiresAt *time.Time, passwords ...string) (Share, error) {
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
	ownerToken, err := newOwnerToken()
	if err != nil {
		return Share{}, err
	}
	share.ID = id
	share.OwnerToken = ownerToken
	if len(passwords) > 0 && passwords[0] != "" {
		passwordHash, err := hashPassword(passwords[0])
		if err != nil {
			return Share{}, err
		}
		share.PasswordHash = passwordHash
	}
	share.CreatedAt = time.Now().UTC()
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

// RecentText returns the newest available text shares without owner tokens.
func (s *Store) RecentText(now time.Time, limit int) []Share {
	s.mu.RLock()
	shares := make([]Share, 0, len(s.entries))
	for _, share := range s.entries {
		if share.Type == "" || share.Closed || (share.ExpiresAt != nil && !share.ExpiresAt.After(now)) {
			continue
		}
		share.OwnerToken = ""
		shares = append(shares, share)
	}
	s.mu.RUnlock()
	sort.Slice(shares, func(i, j int) bool { return shares[i].CreatedAt.After(shares[j].CreatedAt) })
	if limit > 0 && len(shares) > limit {
		shares = shares[:limit]
	}
	return shares
}

// Get returns a stored share by its public ID.
func (s *Store) Get(id string) (Share, bool) {
	s.mu.RLock()
	share, ok := s.entries[id]
	s.mu.RUnlock()
	if !ok {
		return Share{}, false
	}
	share.OwnerToken = ""
	share.Files = append([]File(nil), share.Files...)
	if share.ExpiresAt != nil {
		expires := *share.ExpiresAt
		share.ExpiresAt = &expires
	}
	return share, true
}

// VerifyOwner reports whether token is the creation credential for id.
func (s *Store) VerifyOwner(id, token string) bool {
	s.mu.RLock()
	share, ok := s.entries[id]
	s.mu.RUnlock()
	return ok && token != "" && subtle.ConstantTimeCompare([]byte(share.OwnerToken), []byte(token)) == 1
}

// VerifyPassword reports whether password unlocks the protected share.
func (s *Store) VerifyPassword(id, password string) bool {
	s.mu.RLock()
	share, ok := s.entries[id]
	s.mu.RUnlock()
	return ok && share.PasswordHash != "" && verifyPassword(share.PasswordHash, password)
}

func hashPassword(password string) (string, error) {
	salt := make([]byte, passwordHashSaltBytes)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	key := pbkdf2SHA256([]byte(password), salt, passwordHashIterations, passwordHashKeyBytes)
	return strings.Join([]string{
		passwordHashAlgorithm,
		strconv.Itoa(passwordHashIterations),
		base64.RawURLEncoding.EncodeToString(salt),
		base64.RawURLEncoding.EncodeToString(key),
	}, "$"), nil
}

func verifyPassword(encoded, password string) bool {
	parts := strings.Split(encoded, "$")
	if len(parts) != 4 || parts[0] != passwordHashAlgorithm {
		return false
	}
	iterations, err := strconv.Atoi(parts[1])
	if err != nil || iterations < 1 || iterations > 1_000_000 {
		return false
	}
	salt, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil || len(salt) == 0 || len(salt) > 1024 {
		return false
	}
	want, err := base64.RawURLEncoding.DecodeString(parts[3])
	if err != nil || len(want) != passwordHashKeyBytes {
		return false
	}
	got := pbkdf2SHA256([]byte(password), salt, iterations, len(want))
	return subtle.ConstantTimeCompare(got, want) == 1
}

func pbkdf2SHA256(password, salt []byte, iterations, keyLength int) []byte {
	key := make([]byte, keyLength)
	block := make([]byte, len(salt)+4)
	copy(block, salt)
	var blockIndex uint32 = 1
	for offset := 0; offset < keyLength; offset += sha256.Size {
		block[len(salt)] = byte(blockIndex >> 24)
		block[len(salt)+1] = byte(blockIndex >> 16)
		block[len(salt)+2] = byte(blockIndex >> 8)
		block[len(salt)+3] = byte(blockIndex)
		mac := hmac.New(sha256.New, password)
		_, _ = mac.Write(block)
		u := mac.Sum(nil)
		t := append([]byte(nil), u...)
		for count := 1; count < iterations; count++ {
			mac = hmac.New(sha256.New, password)
			_, _ = mac.Write(u)
			u = mac.Sum(nil)
			for i := range t {
				t[i] ^= u[i]
			}
		}
		copy(key[offset:], t)
		blockIndex++
	}
	return key
}

// Extend moves a share's expiration forward, bounded by the earliest file
// expiration when one is present.
func (s *Store) Extend(id string, duration time.Duration, latest *time.Time, now time.Time) (Share, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	share, ok := s.entries[id]
	if !ok {
		return Share{}, errors.New("分享不存在")
	}
	if share.Closed {
		return Share{}, errors.New("分享已结束")
	}
	if share.ExpiresAt == nil {
		return Share{}, errors.New("不限期分享无需延长")
	}
	if !share.ExpiresAt.After(now) {
		return Share{}, errors.New("分享已失效")
	}
	expiresAt := share.ExpiresAt.Add(duration)
	if latest != nil && expiresAt.After(*latest) {
		expiresAt = *latest
	}
	if !expiresAt.After(now) {
		return Share{}, errors.New("文件有效期已结束，无法延长分享")
	}
	if share.ExpiresAt != nil && !expiresAt.After(*share.ExpiresAt) {
		return Share{}, errors.New("文件有效期限制了分享延长")
	}
	expiresAt = expiresAt.UTC()
	share.ExpiresAt = &expiresAt
	entries := cloneEntries(s.entries)
	entries[id] = share
	if err := s.write(entries); err != nil {
		return Share{}, err
	}
	share.Files = append([]File(nil), share.Files...)
	share.OwnerToken = ""
	share.ExpiresAt = copyTime(share.ExpiresAt)
	return share, nil
}

// Close immediately disables a share while retaining its manifest for an
// accurate expired response at the existing public URL.
func (s *Store) Close(id string) (Share, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	share, ok := s.entries[id]
	if !ok {
		return Share{}, errors.New("分享不存在")
	}
	if !share.Closed {
		share.Closed = true
		entries := cloneEntries(s.entries)
		entries[id] = share
		if err := s.write(entries); err != nil {
			return Share{}, err
		}
	}
	share.Files = append([]File(nil), share.Files...)
	share.OwnerToken = ""
	share.ExpiresAt = copyTime(share.ExpiresAt)
	return share, nil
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

func newOwnerToken() (string, error) {
	data := make([]byte, 32)
	if _, err := rand.Read(data); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(data), nil
}

func cloneEntries(entries map[string]Share) map[string]Share {
	cloned := make(map[string]Share, len(entries))
	for key, value := range entries {
		cloned[key] = value
	}
	return cloned
}

func copyTime(value *time.Time) *time.Time {
	if value == nil {
		return nil
	}
	copy := *value
	return &copy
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
