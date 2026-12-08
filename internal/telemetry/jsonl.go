package telemetry

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
)

// JSONLWriter 串行追加 JSON Lines 文件。并发安全。
type JSONLWriter struct {
	mu   sync.Mutex
	f    *os.File
	path string
}

// NewJSONLWriter 打开（必要时创建）日志文件。
func NewJSONLWriter(path string) (*JSONLWriter, error) {
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, err
		}
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return nil, err
	}
	return &JSONLWriter{f: f, path: path}, nil
}

// Write 追加一行 JSON。nil writer 是合法的空操作，便于测试与未配置场景。
func (w *JSONLWriter) Write(v any) error {
	if w == nil {
		return nil
	}
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	data = append(data, '\n')

	w.mu.Lock()
	defer w.mu.Unlock()
	_, err = w.f.Write(data)
	return err
}

// Close 关闭文件。
func (w *JSONLWriter) Close() error {
	if w == nil {
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.f.Close()
}

// Path 返回日志文件路径。
func (w *JSONLWriter) Path() string {
	if w == nil {
		return ""
	}
	return w.path
}
