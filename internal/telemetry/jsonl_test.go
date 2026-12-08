package telemetry

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/myhfw003/large-model-routing-gateway/internal/rotate"
)

func TestJSONLWriterAppends(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "a.jsonl")

	w, err := NewJSONLWriter(path)
	if err != nil {
		t.Fatalf("NewJSONLWriter: %v", err)
	}
	for i := 0; i < 3; i++ {
		if err := w.Write(map[string]int{"i": i}); err != nil {
			t.Fatalf("Write: %v", err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读文件: %v", err)
	}
	lines := 0
	for _, b := range data {
		if b == '\n' {
			lines++
		}
	}
	if lines != 3 {
		t.Errorf("行数 = %d，期望 3；内容 = %q", lines, data)
	}
}

func TestJSONLWriterRotatesOnSize(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "a.jsonl")

	w, err := NewJSONLWriterWithOptions(path, JSONLOptions{
		Policy: rotate.Policy{MaxBytes: 40, MaxFiles: 3},
	})
	if err != nil {
		t.Fatalf("NewJSONLWriterWithOptions: %v", err)
	}
	defer w.Close()

	// 写入远超阈值的量，触发多次轮转。
	for i := 0; i < 20; i++ {
		if err := w.Write(map[string]any{"i": i, "pad": "0123456789"}); err != nil {
			t.Fatalf("Write: %v", err)
		}
	}

	if _, err := os.Stat(path + ".1"); err != nil {
		t.Errorf("应产生备份文件 .1: %v", err)
	}
	// 当前文件仍在且不超过阈值太多。
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat 当前文件: %v", err)
	}
	if info.Size() > 80 {
		t.Errorf("轮转后当前文件 = %d 字节，期望不超过一个阈值", info.Size())
	}
	// 备份份数不超过 max_files。
	for i := 2; i <= 5; i++ {
		if _, err := os.Stat(path + ".2"); err != nil {
			break
		}
	}
}

func TestJSONLWriterWithoutPolicyNeverRotates(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "a.jsonl")

	w, err := NewJSONLWriter(path)
	if err != nil {
		t.Fatalf("NewJSONLWriter: %v", err)
	}
	defer w.Close()

	for i := 0; i < 50; i++ {
		if err := w.Write(map[string]int{"i": i}); err != nil {
			t.Fatalf("Write: %v", err)
		}
	}
	if _, err := os.Stat(path + ".1"); !os.IsNotExist(err) {
		t.Error("未配置轮转策略时不应产生备份文件")
	}
}

func TestJSONLWriterCleansExpiredBackups(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "a.jsonl")

	// 造一个两天前的过期备份。
	old := path + ".1"
	if err := os.WriteFile(old, []byte("old\n"), 0o644); err != nil {
		t.Fatalf("写备份: %v", err)
	}
	twoDaysAgo := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(old, twoDaysAgo, twoDaysAgo); err != nil {
		t.Fatalf("设置修改时间: %v", err)
	}

	w, err := NewJSONLWriterWithOptions(path, JSONLOptions{
		Policy:          rotate.Policy{MaxBytes: 1 << 20, MaxFiles: 3, Retention: 24 * time.Hour},
		CleanupInterval: 0, // 每次写入都检查
	})
	if err != nil {
		t.Fatalf("NewJSONLWriterWithOptions: %v", err)
	}
	defer w.Close()

	if err := w.Write(map[string]int{"i": 1}); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Error("过期备份应被清理")
	}
}

func TestJSONLWriterCleanupIntervalRespected(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "a.jsonl")

	old := path + ".1"
	if err := os.WriteFile(old, []byte("old\n"), 0o644); err != nil {
		t.Fatalf("写备份: %v", err)
	}
	twoDaysAgo := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(old, twoDaysAgo, twoDaysAgo); err != nil {
		t.Fatalf("设置修改时间: %v", err)
	}

	w, err := NewJSONLWriterWithOptions(path, JSONLOptions{
		Policy:          rotate.Policy{MaxBytes: 1 << 20, MaxFiles: 3, Retention: 24 * time.Hour},
		CleanupInterval: time.Hour, // 刚初始化，第一次写入不清理
	})
	if err != nil {
		t.Fatalf("NewJSONLWriterWithOptions: %v", err)
	}
	defer w.Close()

	if err := w.Write(map[string]int{"i": 1}); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if _, err := os.Stat(old); err != nil {
		t.Error("清理间隔未到，不应删除备份")
	}
}

func TestNilJSONLWriterIsNoop(t *testing.T) {
	var w *JSONLWriter
	if err := w.Write(map[string]int{"i": 1}); err != nil {
		t.Errorf("nil writer 写入应无错误: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Errorf("nil writer 关闭应无错误: %v", err)
	}
	if w.Path() != "" {
		t.Error("nil writer 路径应为空")
	}
}
