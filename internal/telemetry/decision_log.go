// Package telemetry 写决策日志、影子对比日志与运行指标（§8）。
package telemetry

import (
	"time"

	"github.com/myhfw003/large-model-routing-gateway/internal/router"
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
	// ListCost 是按挂牌价估算的成本（含订阅模型；cost 对订阅模型记 0）。
	ListCost float64 `json:"list_cost,omitempty"`
	Status   string  `json:"status"` // ok | error | cancelled
	Error    string  `json:"error,omitempty"`
	// AttemptErrors 记录每一次上游尝试的失败原因（模型名 + 错误摘要）。
	//
	// 兜底成功时最终错误为空，光看它无法判断第一跳错在哪：
	// 「MiniMax-M3.1-Flash 失败、兜底到 MiniMax-M4 成功」这类记录
	// 到底是 429、5xx 还是超时，只有这里能说清。
	AttemptErrors []string `json:"attempt_errors,omitempty"`
	PinConflict   bool     `json:"pin_conflict,omitempty"`
	CacheHit      bool     `json:"cache_hit,omitempty"`
	PrefixHash    string   `json:"prefix_hash,omitempty"`
	// Session 是会话键的短哈希（不含消息正文与会话标识原文），用于按会话汇总成本。
	Session string `json:"session,omitempty"`
	// Kind 标记网关自身发起的旁路调用或识别出的辅助请求（如 classifier、
	// agent_summary），普通请求留空。
	Kind string `json:"kind,omitempty"`
	// Unpriced 标记该次成功调用所用的模型在 pricing 里没有价格（费用按未知处理，
	// 汇总里单列「未计价」次数，不当成免费）。
	Unpriced bool     `json:"unpriced,omitempty"`
	Absorbed []string `json:"absorbed,omitempty"`
}

// DecisionLogger 串行写入 JSON Lines 文件。并发安全。
type DecisionLogger struct {
	*JSONLWriter
}

// NewDecisionLogger 打开（必要时创建）决策日志文件。
func NewDecisionLogger(path string) (*DecisionLogger, error) {
	return NewDecisionLoggerWithOptions(path, JSONLOptions{})
}

// NewDecisionLoggerWithOptions 按给定策略打开决策日志文件（支持轮转与保留期）。
func NewDecisionLoggerWithOptions(path string, opts JSONLOptions) (*DecisionLogger, error) {
	w, err := NewJSONLWriterWithOptions(path, opts)
	if err != nil {
		return nil, err
	}
	return &DecisionLogger{JSONLWriter: w}, nil
}

// Log 追加一条记录。nil logger 是合法的空操作，便于测试与未配置场景。
func (l *DecisionLogger) Log(rec DecisionRecord) error {
	if l == nil {
		return nil
	}
	if rec.TS.IsZero() {
		rec.TS = time.Now()
	}
	return l.Write(rec)
}

// Close 关闭文件。
func (l *DecisionLogger) Close() error {
	if l == nil {
		return nil
	}
	return l.JSONLWriter.Close()
}

// Path 返回日志文件路径。
func (l *DecisionLogger) Path() string {
	if l == nil {
		return ""
	}
	return l.JSONLWriter.Path()
}
