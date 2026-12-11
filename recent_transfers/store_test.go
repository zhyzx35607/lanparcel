package recent_transfers

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestRecordPersistsAndListsNewestFirstWithoutExposingPath(t *testing.T) {
	root := t.TempDir()
	store, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	firstTime := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	first, err := store.Record("docs/报告.pdf", "报告.pdf", 2048, firstTime)
	if err != nil {
		t.Fatal(err)
	}
	second, err := store.RecordItem("照片", "照片", 4096, true, firstTime.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if first.ID == second.ID {
		t.Fatal("每次分享应有独立稳定 ID")
	}

	store, err = Open(root)
	if err != nil {
		t.Fatal(err)
	}
	items := store.List()
	if len(items) != 2 || items[0].ID != second.ID || items[1].ID != first.ID {
		t.Fatalf("重启后记录未按时间倒序加载：%+v", items)
	}
	loaded, ok := store.Get(first.ID)
	if !ok || loaded.Path != "docs/报告.pdf" || loaded.Size != 2048 || loaded.IsDir || !loaded.SharedAt.Equal(firstTime) {
		t.Fatalf("重启后记录内容不正确：%+v exists=%t", loaded, ok)
	}
	loadedFolder, ok := store.Get(second.ID)
	if !ok || !loadedFolder.IsDir {
		t.Fatalf("目录类型未持久化：%+v exists=%t", loadedFolder, ok)
	}
	encoded, err := json.Marshal(loaded)
	if err != nil {
		t.Fatal(err)
	}
	var public map[string]any
	if err := json.Unmarshal(encoded, &public); err != nil {
		t.Fatal(err)
	}
	if _, exposed := public["path"]; exposed {
		t.Fatal("API 序列化记录时不应暴露本地相对路径")
	}
}

func TestRecordUpdatesPathAndKeepsOnlyRecentHundred(t *testing.T) {
	store, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	initial, err := store.Record("same.txt", "same.txt", 1, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	updated, err := store.Record("same.txt", "same.txt", 2, time.Now().Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if updated.ID != initial.ID || updated.Size != 2 || len(store.List()) != 1 {
		t.Fatalf("同路径重复分享应更新原记录：initial=%+v updated=%+v", initial, updated)
	}
	base := time.Now().Add(2 * time.Second)
	for i := 0; i < 101; i++ {
		if _, err := store.Record(filepath.Join("files", string(rune('a'+i))), "文件", int64(i), base.Add(time.Duration(i)*time.Second)); err != nil {
			t.Fatal(err)
		}
	}
	items := store.List()
	if len(items) != maxEntries || items[0].Name != "文件" {
		t.Fatalf("记录数量应限制为 %d，实际 %d", maxEntries, len(items))
	}
	if _, ok := store.Get(initial.ID); ok {
		t.Fatal("超出上限后最旧记录应被移除")
	}
}

func TestDeleteClearAndRejectPathEscape(t *testing.T) {
	root := t.TempDir()
	store, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Record("../outside.txt", "outside.txt", 1, time.Now()); err == nil {
		t.Fatal("不应记录逃逸分享目录的路径")
	}
	if _, err := store.Record("..", "上级目录", 1, time.Now()); err == nil {
		t.Fatal("不应记录上级目录路径")
	}
	one, err := store.Record("one.txt", "one.txt", 1, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Record("two.txt", "two.txt", 2, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := store.Delete(one.ID); err != nil {
		t.Fatal(err)
	}
	if len(store.List()) != 1 {
		t.Fatal("清除单条记录失败")
	}
	if err := store.Clear(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(reopened.List()) != 0 {
		t.Fatal("清空操作未持久化")
	}
	if _, err := os.Stat(filepath.Join(root, ".lanparcel", "recent-transfers.json")); err != nil {
		t.Fatalf("清空历史应保留可复用的持久化文件：%v", err)
	}
}
