package admin

import (
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/myhfw003/large-model-routing-gateway/internal/telemetry"
)

type auditEntry struct {
	TS      time.Time `json:"ts"`
	Remote  string    `json:"remote"`
	Command string    `json:"command"`
	Path    string    `json:"path,omitempty"`
	Old     any       `json:"old,omitempty"`
	New     any       `json:"new,omitempty"`
	Result  string    `json:"result"`
	Error   string    `json:"error,omitempty"`
}

type auditLogger struct {
	mu sync.Mutex
	f  *os.File
	// w 是底层的轮转写入器，审计日志同样需要按大小轮转与保留期。
	w *telemetry.JSONLWriter
}

func newAuditLogger(path string) (*auditLogger, error) {
	return newAuditLoggerWithOptions(path, telemetry.JSONLOptions{})
}

func newAuditLoggerWithOptions(path string, opts telemetry.JSONLOptions) (*auditLogger, error) {
	dir := filepath.Dir(path)
	if dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, err
		}
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return nil, err
	}
	w, err := telemetry.NewJSONLWriterWithOptions(path, opts)
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	// 复用轮转写入器；上面单独开的句柄只用于确认目录可写，随后关闭。
	_ = f.Close()
	return &auditLogger{w: w}, nil
}

func (l *auditLogger) write(e auditEntry) {
	if l == nil {
		return
	}
	if e.TS.IsZero() {
		e.TS = time.Now()
	}
	// 审计日志不因写入失败而中断请求，写入错误忽略。
	_ = l.w.Write(e)
}

func (l *auditLogger) Close() error {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Close()
}
