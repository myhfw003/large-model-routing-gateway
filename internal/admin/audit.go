package admin

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"time"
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
}

func newAuditLogger(path string) (*auditLogger, error) {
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
	return &auditLogger{f: f}, nil
}

func (l *auditLogger) write(e auditEntry) {
	if l == nil {
		return
	}
	if e.TS.IsZero() {
		e.TS = time.Now()
	}
	data, err := json.Marshal(e)
	if err != nil {
		return
	}
	data = append(data, '\n')
	l.mu.Lock()
	defer l.mu.Unlock()
	_, _ = l.f.Write(data)
}

func (l *auditLogger) Close() error {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.f.Close()
}
