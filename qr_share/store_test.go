package qr_share

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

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

func TestExtendAndCloseShareLifecycle(t *testing.T) {
	root := t.TempDir()
	store, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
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
