package rotate

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("写文件 %s: %v", path, err)
	}
}

func TestRotateDisabledByZeroMaxBytes(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "a.jsonl")
	writeFile(t, path, "hello")

	rotated, err := Rotate(path, Policy{MaxBytes: 0, MaxFiles: 3})
	if err != nil {
		t.Fatalf("Rotate: %v", err)
	}
	if rotated {
		t.Error("max_bytes 为 0 时不应轮转")
	}
	if _, err := os.Stat(path + ".1"); !os.IsNotExist(err) {
		t.Error("不应产生备份文件")
	}
}

func TestRotateBelowThresholdDoesNothing(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "a.jsonl")
	writeFile(t, path, "hello")

	rotated, err := Rotate(path, Policy{MaxBytes: 100, MaxFiles: 3})
	if err != nil {
		t.Fatalf("Rotate: %v", err)
	}
	if rotated {
		t.Error("未达阈值不应轮转")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读文件: %v", err)
	}
	if string(data) != "hello" {
		t.Errorf("当前文件内容 = %q，期望 hello", data)
	}
}

func TestRotateMovesCurrentToBackup(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "a.jsonl")
	writeFile(t, path, "hello")

	rotated, err := Rotate(path, Policy{MaxBytes: 1, MaxFiles: 3})
	if err != nil {
		t.Fatalf("Rotate: %v", err)
	}
	if !rotated {
		t.Fatal("达到阈值应轮转")
	}
	if data, err := os.ReadFile(path + ".1"); err != nil || string(data) != "hello" {
		t.Errorf("备份内容 = %q err=%v，期望 hello", data, err)
	}
}

func TestRotateShiftsBackupsAndDropsOldest(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "a.jsonl")

	// 依次写入 4 代内容，每代轮转一次，max_files=3。
	for i, content := range []string{"gen1", "gen2", "gen3", "gen4"} {
		writeFile(t, path, content)
		if _, err := Rotate(path, Policy{MaxBytes: 1, MaxFiles: 3}); err != nil {
			t.Fatalf("第 %d 次轮转: %v", i+1, err)
		}
	}

	// .1 是最新一代，.3 是最旧一代，gen1 已被丢弃。
	if data, _ := os.ReadFile(path + ".1"); string(data) != "gen4" {
		t.Errorf(".1 = %q，期望 gen4", data)
	}
	if data, _ := os.ReadFile(path + ".2"); string(data) != "gen3" {
		t.Errorf(".2 = %q，期望 gen3", data)
	}
	if data, _ := os.ReadFile(path + ".3"); string(data) != "gen2" {
		t.Errorf(".3 = %q，期望 gen2", data)
	}
	if _, err := os.Stat(path + ".4"); !os.IsNotExist(err) {
		t.Error("超出 max_files 的备份应被删除")
	}
}

func TestRotateWithZeroMaxFilesTruncates(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "a.jsonl")
	writeFile(t, path, "hello")

	if _, err := Rotate(path, Policy{MaxBytes: 1, MaxFiles: 0}); err != nil {
		t.Fatalf("Rotate: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if info.Size() != 0 {
		t.Errorf("max_files=0 时当前文件应被清空，实际 %d 字节", info.Size())
	}
	if _, err := os.Stat(path + ".1"); !os.IsNotExist(err) {
		t.Error("max_files=0 时不应产生备份")
	}
}

func TestRotateMissingFileIsNoop(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "missing.jsonl")

	rotated, err := Rotate(path, Policy{MaxBytes: 1, MaxFiles: 3})
	if err != nil {
		t.Fatalf("文件不存在不应报错: %v", err)
	}
	if rotated {
		t.Error("文件不存在不应轮转")
	}
}

func TestCleanupRemovesExpiredBackups(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "a.jsonl")

	old := filepath.Join(dir, "a.jsonl.1")
	new := filepath.Join(dir, "a.jsonl.2")
	writeFile(t, path, "current")
	writeFile(t, old, "old")
	writeFile(t, new, "new")

	// 把 .1 的修改时间挪到两天前。
	twoDaysAgo := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(old, twoDaysAgo, twoDaysAgo); err != nil {
		t.Fatalf("设置修改时间: %v", err)
	}

	removed, err := Cleanup(path, Policy{MaxBytes: 1, MaxFiles: 3, Retention: 24 * time.Hour})
	if err != nil {
		t.Fatalf("Cleanup: %v", err)
	}
	if removed != 1 {
		t.Errorf("删除数量 = %d，期望 1", removed)
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Error("过期备份应被删除")
	}
	if _, err := os.Stat(new); err != nil {
		t.Error("未过期备份应保留")
	}
	if _, err := os.Stat(path); err != nil {
		t.Error("当前文件不应被清理")
	}
}

func TestCleanupZeroRetentionIsNoop(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "a.jsonl")
	writeFile(t, path, "current")
	writeFile(t, path+".1", "backup")

	removed, err := Cleanup(path, Policy{MaxBytes: 1, MaxFiles: 3, Retention: 0})
	if err != nil {
		t.Fatalf("Cleanup: %v", err)
	}
	if removed != 0 {
		t.Errorf("删除数量 = %d，期望 0", removed)
	}
	if _, err := os.Stat(path + ".1"); err != nil {
		t.Error("保留期为 0 时不应删除备份")
	}
}

func TestCleanupIgnoresUnrelatedFiles(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "a.jsonl")
	writeFile(t, path, "current")
	// 同目录下无关文件不应被当成备份清理掉。
	writeFile(t, filepath.Join(dir, "b.jsonl"), "other")
	writeFile(t, filepath.Join(dir, "a.jsonl.bak"), "not-a-numbered-backup")

	old := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(filepath.Join(dir, "b.jsonl"), old, old); err != nil {
		t.Fatalf("设置修改时间: %v", err)
	}

	if _, err := Cleanup(path, Policy{MaxBytes: 1, MaxFiles: 3, Retention: 24 * time.Hour}); err != nil {
		t.Fatalf("Cleanup: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "b.jsonl")); err != nil {
		t.Error("无关文件不应被清理")
	}
	if _, err := os.Stat(filepath.Join(dir, "a.jsonl.bak")); err != nil {
		t.Error("非编号后缀不应被当作备份清理")
	}
}
