// Package telemetry 写决策日志与运行指标（§8）。
package telemetry

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/yourorg/large-model-routing-gateway/internal/router"
)

// DecisionRecord 是一行决策日志。字段与 §8 的「决策日志字段」对应。
type DecisionRecord struct {
	TS             time.Time       `json:"ts"`
	RequestID      string          `json:"request_id"`
	Client         string          `json:"client"`
	Agent          string          `json:"agent"`
	Protocol       string          `json:"protocol"`
	RequestedModel string          `json:"requested_model"`
	Decision       router.Decision `json:"decision"`
	Attempts       int             `json:"attempts"`
	InputTokens    int             `json:"input_tokens"`
	OutputTokens   int             `json:"output_tokens"`
	CacheRead      int             `json:"cache_read_tokens"`
	TotalTokens    int             `json:"total_tokens"`
	UsageEstimated bool            `json:"usage_estimated"`
	TTFTMs         int64           `json:"ttft_ms"`
	DurationMs     int64           `json:"duration_ms"`
	Cost           float64         `json:"cost"`
	Status         string          `json:"status"` // ok | error | cancelled
	Error          string          `json:"error,omitempty"`
	PinConflict    bool            `json:"pin_conflict,omitempty"`
	CacheHit       bool            `json:"cache_hit,omitempty"`
	PrefixHash     string          `json:"prefix_hash,omitempty"`
	Absorbed       []string        `json:"absorbed,omitempty"`
}

// DecisionLogger 串行写入 JSON Lines 文件。并发安全。
type DecisionLogger struct {
	mu   sync.Mutex
	f    *os.File
	path string
}

// NewDecisionLogger 打开（必要时创建）决策日志文件。
func NewDecisionLogger(path string) (*DecisionLogger, error) {
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, err
		}
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return nil, err
	}
	return &DecisionLogger{f: f, path: path}, nil
}

// Log 追加一条记录。nil logger 是合法的空操作，便于测试与未配置场景。
func (l *DecisionLogger) Log(rec DecisionRecord) error {
	if l == nil {
		return nil
	}
	if rec.TS.IsZero() {
		rec.TS = time.Now()
	}
	data, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	data = append(data, '\n')

	l.mu.Lock()
	defer l.mu.Unlock()
	if _, err := l.f.Write(data); err != nil {
		return err
	}
	return nil
}

// Close 关闭文件。
func (l *DecisionLogger) Close() error {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.f.Close()
}

// Path 返回日志文件路径。
func (l *DecisionLogger) Path() string {
	if l == nil {
		return ""
	}
	return l.path
}
