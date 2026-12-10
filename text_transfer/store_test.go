package text_transfer

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestNotesPersistAndDelete(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".lanparcel", "texts.json")
	store, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	want := "你好\nfmt.Println(\"局域网\")\nhttps://example.com"
	saved, err := store.Save(want, "手机")
	if err != nil {
		t.Fatal(err)
	}

	reopened, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	notes := reopened.List()
	if len(notes) != 1 || notes[0].Text != want || notes[0].Device != "手机" || notes[0].ID != saved.ID {
		t.Fatalf("重启后便签不匹配: %+v", notes)
	}
	if err := reopened.Delete(saved.ID); err != nil {
		t.Fatal(err)
	}
	if err := reopened.Delete(saved.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("重复删除应返回 ErrNotFound，得到 %v", err)
	}
	final, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(final.List()) != 0 {
		t.Fatalf("删除后重启仍有便签: %+v", final.List())
	}
}

func TestSaveRejectsEmptyAndOversizedNotes(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "texts.json"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Save(" \n", "电脑"); !errors.Is(err, ErrEmptyText) {
		t.Fatalf("空文本应被拒绝，得到 %v", err)
	}
	if _, err := store.Save(string(make([]byte, MaxTextBytes+1)), "电脑"); !errors.Is(err, ErrTextTooLong) {
		t.Fatalf("超长文本应被拒绝，得到 %v", err)
	}
}

func TestOpenRejectsSymlinkedStorage(t *testing.T) {
	root := t.TempDir()
	outside := filepath.Join(t.TempDir(), "outside")
	if err := os.Mkdir(outside, 0700); err != nil {
		t.Fatal(err)
	}
	storageDir := filepath.Join(root, ".lanparcel")
	if err := os.Symlink(outside, storageDir); err != nil {
		t.Skipf("当前环境不支持创建符号链接: %v", err)
	}
	if _, err := Open(filepath.Join(storageDir, "texts.json")); err == nil {
		t.Fatal("便签存储不应跟随目录符号链接")
	}
	if _, err := os.Stat(filepath.Join(outside, "texts.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("外部目录不应创建便签文件，得到 %v", err)
	}
}
