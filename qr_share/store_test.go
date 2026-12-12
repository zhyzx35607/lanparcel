package qr_share

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func TestOpenRejectsSymlinkedStorePaths(t *testing.T) {
	t.Run("directory", func(t *testing.T) {
		root, target := t.TempDir(), t.TempDir()
		if err := os.Symlink(target, filepath.Join(root, ".lanparcel")); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		if _, err := Open(root); err == nil {
			t.Fatal("expected a symlinked store directory to be rejected")
		}
	})

	t.Run("manifest", func(t *testing.T) {
		root := t.TempDir()
		dir := filepath.Join(root, ".lanparcel")
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
		outside := filepath.Join(root, "outside.json")
		if err := os.WriteFile(outside, []byte(`{}`), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(dir, "qr-shares.json")); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		if _, err := Open(root); err == nil {
			t.Fatal("expected a symlinked manifest to be rejected")
		}
	})
}

func TestOpenRestrictsStorePermissions(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, ".lanparcel")
	if err := os.Mkdir(dir, 0755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "qr-shares.json")
	if err := os.WriteFile(path, []byte(`{}`), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(root); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]os.FileMode{dir: 0700, path: 0600} {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode().Perm(); got != want {
			t.Errorf("%s permissions = %04o, want %04o", path, got, want)
		}
	}
}

func TestOpenLegacyShareWithoutExpiration(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, ".lanparcel")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	legacy := `{"legacy-share-id":{"id":"legacy-share-id","name":"旧分享","files":[{"path":"docs/file.txt","name":"file.txt","size":4}],"createdAt":"2025-01-02T03:04:05Z"}}`
	if err := os.WriteFile(filepath.Join(dir, "qr-shares.json"), []byte(legacy), 0600); err != nil {
		t.Fatal(err)
	}

	store, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	share, ok := store.Get("legacy-share-id")
	if !ok {
		t.Fatal("未加载旧分享记录")
	}
	if share.ExpiresAt != nil || share.Closed {
		t.Fatalf("旧分享应继续保持不限期且未结束，得到 expiresAt=%v closed=%t", share.ExpiresAt, share.Closed)
	}
	if share.OwnerToken != "" || store.VerifyOwner(share.ID, "any-token") {
		t.Fatal("旧分享不应凭空获得管理凭据")
	}
}

func TestCleanupExpiredPersistsRedactedTombstoneAndIsIdempotent(t *testing.T) {
	root := t.TempDir()
	store, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	expiredAt := now.Add(-time.Second)
	activeExpiry := now.Add(time.Hour)
	expired := Share{
		ID: "expired-share", Name: "Private name", Type: "text", Text: "Legacy secret",
		Files:   []File{{Path: "private/path", Name: "private.txt", Size: 42}},
		Content: "Private content", OwnerToken: "private-owner-token", ExpiresAt: &expiredAt,
		Closed: true, CreatedAt: now.Add(-time.Hour),
	}
	active := Share{
		ID: "active-share", Name: "Active name", Type: "text", Text: "Active text",
		Files:   []File{{Path: "public/path", Name: "public.txt", Size: 7}},
		Content: "Active content", OwnerToken: "active-owner-token", ExpiresAt: &activeExpiry,
		CreatedAt: now.Add(-time.Minute),
	}
	if err := store.write(map[string]Share{expired.ID: expired, active.ID: active}); err != nil {
		t.Fatal(err)
	}

	if err := store.CleanupExpired(now); err != nil {
		t.Fatal(err)
	}
	gotExpired := store.entries[expired.ID]
	if gotExpired.ID != expired.ID || gotExpired.Name != "" || gotExpired.Type != "" ||
		gotExpired.Text != "" || gotExpired.Files != nil || gotExpired.Content != "" ||
		gotExpired.OwnerToken != "" || gotExpired.Closed || !gotExpired.CreatedAt.IsZero() ||
		gotExpired.ExpiresAt == nil || !gotExpired.ExpiresAt.Equal(expiredAt) {
		t.Fatalf("expired share was not reduced to an ID/expiry tombstone: %+v", gotExpired)
	}
	if !reflect.DeepEqual(store.entries[active.ID], active) {
		t.Fatalf("unexpired share changed during cleanup: got %+v, want %+v", store.entries[active.ID], active)
	}
	if store.VerifyOwner(expired.ID, expired.OwnerToken) {
		t.Fatal("expired share owner token still verifies")
	}
	public, ok := store.Get(expired.ID)
	if !ok || public.ID != expired.ID || public.ExpiresAt == nil || !public.ExpiresAt.Equal(expiredAt) ||
		public.Name != "" || public.Type != "" || public.Text != "" || len(public.Files) != 0 ||
		public.Content != "" || public.OwnerToken != "" || public.Closed || !public.CreatedAt.IsZero() {
		t.Fatalf("expired lookup did not return a redacted tombstone: share=%+v exists=%t", public, ok)
	}

	manifest := filepath.Join(root, ".lanparcel", "qr-shares.json")
	firstWrite, err := os.Stat(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.CleanupExpired(now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	secondWrite, err := os.Stat(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(firstWrite, secondWrite) {
		t.Fatal("repeated cleanup rewrote an already-redacted tombstone")
	}

	reopened, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(manifest)
	if err != nil {
		t.Fatal(err)
	}
	var persisted map[string]Share
	if err := json.Unmarshal(data, &persisted); err != nil {
		t.Fatal(err)
	}
	if got := persisted[expired.ID]; !isExpiredTombstone(expired.ID, got) || got.ExpiresAt == nil || !got.ExpiresAt.Equal(expiredAt) {
		t.Fatalf("manifest did not persist the expired tombstone: %+v", got)
	}
	if !reflect.DeepEqual(reopened.entries[active.ID], active) {
		t.Fatalf("reopening changed unexpired share: got %+v, want %+v", reopened.entries[active.ID], active)
	}
}

func TestExtendAndCloseShareLifecycle(t *testing.T) {
	root := t.TempDir()
	store, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	initialExpiry := now.Add(time.Hour)
	share, err := store.Create("临时分享", []File{{Path: "docs/file.txt", Name: "file.txt", Size: 4}}, &initialExpiry)
	if err != nil {
		t.Fatal(err)
	}
	ownerToken := share.OwnerToken
	if ownerToken == "" || !store.VerifyOwner(share.ID, ownerToken) || store.VerifyOwner(share.ID, "wrong-token") {
		t.Fatal("创建时应返回可验证的独立管理凭据")
	}
	fileExpiry := now.Add(90 * time.Minute)
	share, err = store.Extend(share.ID, 2*time.Hour, &fileExpiry, now)
	if err != nil {
		t.Fatal(err)
	}
	if share.ExpiresAt == nil || !share.ExpiresAt.Equal(fileExpiry) {
		t.Fatalf("延长后的分享未受文件有效期限制，得到 %v", share.ExpiresAt)
	}

	store, err = Open(root)
	if err != nil {
		t.Fatal(err)
	}
	share, ok := store.Get(share.ID)
	if !ok || share.ExpiresAt == nil || !share.ExpiresAt.Equal(fileExpiry) {
		t.Fatalf("延长结果未持久化：share=%+v exists=%t", share, ok)
	}
	if share.OwnerToken != "" || !store.VerifyOwner(share.ID, ownerToken) {
		t.Fatal("读取分享不得返回凭据，持久化的凭据仍应可验证")
	}
	share, err = store.Extend(share.ID, time.Minute, nil, now)
	if err != nil {
		t.Fatal(err)
	}
	if share.OwnerToken != "" {
		t.Fatal("延期操作不得再次返回管理凭据")
	}
	share, err = store.Close(share.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !share.Closed {
		t.Fatal("关闭分享后未设置 Closed")
	}
	if share.OwnerToken != "" {
		t.Fatal("关闭操作不得再次返回管理凭据")
	}
	store, err = Open(root)
	if err != nil {
		t.Fatal(err)
	}
	share, ok = store.Get(share.ID)
	if !ok || !share.Closed {
		t.Fatalf("结束状态未持久化：share=%+v exists=%t", share, ok)
	}
	if _, err := store.Extend(share.ID, time.Hour, nil, now); err == nil {
		t.Fatal("已结束的分享仍可延长")
	}
}

func TestExtendCannotReviveExpiredShare(t *testing.T) {
	root := t.TempDir()
	store, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	expiredAt := now.Add(-time.Second)
	share, err := store.Create("已到期分享", []File{{Path: "docs/file.txt", Name: "file.txt", Size: 4}}, &expiredAt)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Extend(share.ID, time.Hour, nil, now); err == nil {
		t.Fatal("已到期的分享被复活")
	}
}

func TestUnlimitedShareCannotBeExtended(t *testing.T) {
	store, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	share, err := store.Create("不限期分享", []File{{Path: "docs/file.txt", Name: "file.txt", Size: 4}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	if _, err := store.Extend(share.ID, 24*time.Hour, nil, now); err == nil {
		t.Fatal("不限期分享不应被修改为限时分享")
	}
	stored, ok := store.Get(share.ID)
	if !ok || stored.ExpiresAt != nil {
		t.Fatalf("不限期分享状态发生变化：share=%+v exists=%t", stored, ok)
	}
}
