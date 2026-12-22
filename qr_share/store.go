// Package qr_share stores public share manifests and encodes their short URLs
// as downloadable QR code images.
package qr_share

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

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
	ID           string     `json:"id"`
	Name         string     `json:"name"`
	Type         string     `json:"type,omitempty"`
	Text         string     `json:"text,omitempty"`
	Files        []File     `json:"files"`
	Content      string     `json:"content,omitempty"`
	OwnerToken   string     `json:"ownerToken,omitempty"`
	ExpiresAt    *time.Time `json:"expiresAt,omitempty"`
	Closed       bool       `json:"closed,omitempty"`
	CreatedAt    time.Time  `json:"createdAt"`
	passwordSalt []byte
	passwordHash []byte
}

type persistedShare struct {
	Share
	PasswordSalt []byte `json:"passwordSalt,omitempty"`
	PasswordHash []byte `json:"passwordHash,omitempty"`
}

const passwordHashIterations = 120_000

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
	var persisted map[string]persistedShare
	if err := json.Unmarshal(data, &persisted); err != nil {
		return nil, err
	}
	if persisted == nil {
		return s, nil
	}
	for id, record := range persisted {
		share := record.Share
		share.passwordSalt = record.PasswordSalt
		share.passwordHash = record.PasswordHash
		s.entries[id] = share
	}
	return s, nil
}

// Create persists a share and returns its ID and one-time owner token.
func (s *Store) Create(name string, files []File, expiresAt *time.Time) (Share, error) {
	if len(files) == 0 {
		return Share{}, errors.New("分享内容不能为空")
	}
	return s.create(Share{Name: name, Type: "files", Files: append([]File(nil), files...)}, expiresAt, "")
}

// CreateWithPassword persists a file share with optional password protection.
func (s *Store) CreateWithPassword(name string, files []File, expiresAt *time.Time, password string) (Share, error) {
	if len(files) == 0 {
		return Share{}, errors.New("分享内容不能为空")
	}
	return s.create(Share{Name: name, Type: "files", Files: append([]File(nil), files...)}, expiresAt, password)
}

// CreateText persists text as a public share and returns its ID and one-time owner token.
func (s *Store) CreateText(name, kind, content string, expiresAt *time.Time) (Share, error) {
	if !utf8.ValidString(content) || strings.TrimSpace(content) == "" {
		return Share{}, errors.New("文字分享内容不能为空且必须是有效文本")
	}
	if kind != "text" && kind != "link" && kind != "code" {
		return Share{}, errors.New("文字分享类型无效")
	}
	return s.create(Share{Name: name, Type: kind, Content: content}, expiresAt, "")
}

// CreateTextWithPassword persists text as a password-protected public share.
func (s *Store) CreateTextWithPassword(name, kind, content string, expiresAt *time.Time, password string) (Share, error) {
	if !utf8.ValidString(content) || strings.TrimSpace(content) == "" {
		return Share{}, errors.New("文字分享内容不能为空且必须是有效文本")
	}
	if kind != "text" && kind != "link" && kind != "code" {
		return Share{}, errors.New("文字分享类型无效")
	}
	return s.create(Share{Name: name, Type: kind, Content: content}, expiresAt, password)
}

func (s *Store) create(share Share, expiresAt *time.Time, password string) (Share, error) {
	if err := setPassword(&share, password); err != nil {
		return Share{}, err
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
	ownerToken, err := newOwnerToken()
	if err != nil {
		return Share{}, err
	}
	share.ID = id
	share.OwnerToken = ownerToken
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
	return withoutPasswordMaterial(share), nil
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
		share = withoutPasswordMaterial(share)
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
	share = withoutPasswordMaterial(share)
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

// HasPassword reports whether id has password verification material.
func (s *Store) HasPassword(id string) bool {
	s.mu.RLock()
	share, ok := s.entries[id]
	s.mu.RUnlock()
	return ok && len(share.passwordSalt) == 16 && len(share.passwordHash) == sha256.Size
}

// VerifyPassword reports whether password matches the protection on id.
func (s *Store) VerifyPassword(id, password string) bool {
	s.mu.RLock()
	share, ok := s.entries[id]
	s.mu.RUnlock()
	if !ok || len(share.passwordSalt) != 16 || len(share.passwordHash) != sha256.Size {
		return false
	}
	derived := passwordHash([]byte(password), share.passwordSalt)
	return subtle.ConstantTimeCompare(share.passwordHash, derived) == 1
}

// SetPassword replaces or removes a share's password protection. An empty
// password removes protection.
func (s *Store) SetPassword(id, password string) (Share, error) {
	var salt, hash []byte
	if password != "" {
		var err error
		salt, hash, err = newPasswordMaterial(password)
		if err != nil {
			return Share{}, err
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	share, ok := s.entries[id]
	if !ok {
		return Share{}, errors.New("分享不存在")
	}
	share.passwordSalt = salt
	share.passwordHash = hash
	entries := cloneEntries(s.entries)
	entries[id] = share
	if err := s.write(entries); err != nil {
		return Share{}, err
	}
	share.Files = append([]File(nil), share.Files...)
	share.ExpiresAt = copyTime(share.ExpiresAt)
	return withoutPasswordMaterial(share), nil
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
	return withoutPasswordMaterial(share), nil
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
	return withoutPasswordMaterial(share), nil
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

func setPassword(share *Share, password string) error {
	if password == "" {
		return nil
	}
	salt, hash, err := newPasswordMaterial(password)
	if err != nil {
		return err
	}
	share.passwordSalt = salt
	share.passwordHash = hash
	return nil
}

func newPasswordMaterial(password string) ([]byte, []byte, error) {
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return nil, nil, err
	}
	return salt, passwordHash([]byte(password), salt), nil
}

func passwordHash(password, salt []byte) []byte {
	mac := hmac.New(sha256.New, password)
	var block [4]byte
	binary.BigEndian.PutUint32(block[:], 1)
	_, _ = mac.Write(salt)
	_, _ = mac.Write(block[:])
	previous := mac.Sum(nil)
	derived := append([]byte(nil), previous...)
	for iteration := 1; iteration < passwordHashIterations; iteration++ {
		mac.Reset()
		_, _ = mac.Write(previous)
		previous = mac.Sum(nil)
		for index := range derived {
			derived[index] ^= previous[index]
		}
	}
	return derived
}

func withoutPasswordMaterial(share Share) Share {
	share.passwordSalt = nil
	share.passwordHash = nil
	return share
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
	persisted := make(map[string]persistedShare, len(entries))
	for id, share := range entries {
		persisted[id] = persistedShare{Share: share, PasswordSalt: share.passwordSalt, PasswordHash: share.passwordHash}
	}
	data, err := json.MarshalIndent(persisted, "", "  ")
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
