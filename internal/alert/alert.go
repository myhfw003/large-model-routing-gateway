// Package alert 实现轻量的 webhook 告警：额度低/耗尽、预算超限时向外部
// 推送 JSON。webhook_url 为空时不启用，不产生任何网络请求。
//
// 发送是异步的（不阻塞业务请求），同一 key 在 alerts.min_interval 内只发一次，
// 避免请求高峰时把告警通道打爆。
package alert

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"sync"
	"time"

	"github.com/myhfw003/large-model-routing-gateway/internal/config"
)

// Event 是一条告警。Text 是给聊天机器人直接展示的一行摘要。
type Event struct {
	Event    string         `json:"event"`
	Severity string         `json:"severity"`
	Message  string         `json:"message"`
	Text     string         `json:"text"`
	Time     string         `json:"time"`
	Plan     string         `json:"plan,omitempty"`
	Model    string         `json:"model,omitempty"`
	Client   string         `json:"client,omitempty"`
	Agent    string         `json:"agent,omitempty"`
	Data     map[string]any `json:"data,omitempty"`
}

// Notifier 按当前配置异步发送告警。
type Notifier struct {
	getCfg func() config.AlertsConfig
	client *http.Client
	now    func() time.Time

	mu   sync.Mutex
	last map[string]time.Time
	wg   sync.WaitGroup
}

// New 创建告警器。getCfg 每次发送前读取，热加载后的 webhook/间隔即时生效。
func New(getCfg func() config.AlertsConfig) *Notifier {
	if getCfg == nil {
		getCfg = func() config.AlertsConfig { return config.AlertsConfig{} }
	}
	return &Notifier{
		getCfg: getCfg,
		client: &http.Client{},
		now:    time.Now,
		last:   make(map[string]time.Time),
	}
}

// Notify 尝试发送一条告警；配置未启用、被去重或队列满时返回 false。
func (n *Notifier) Notify(ev Event) bool {
	if n == nil {
		return false
	}
	cfg := n.getCfg()
	if cfg.WebhookURL == "" {
		return false
	}
	key := ev.Event
	for _, part := range []string{ev.Plan, ev.Model, ev.Client, ev.Agent} {
		if part != "" {
			key += "|" + part
		}
	}
	now := n.now()
	minInterval := cfg.MinInterval.Std()
	if minInterval < 0 {
		minInterval = 0
	}
	n.mu.Lock()
	if prev, ok := n.last[key]; ok && minInterval > 0 && now.Sub(prev) < minInterval {
		n.mu.Unlock()
		return false
	}
	n.last[key] = now
	n.mu.Unlock()

	if ev.Time == "" {
		ev.Time = now.Format(time.RFC3339)
	}
	if ev.Severity == "" {
		ev.Severity = "warning"
	}
	if ev.Text == "" {
		ev.Text = fmt.Sprintf("[llmgw] %s: %s", ev.Event, ev.Message)
	}
	n.wg.Add(1)
	go func() {
		defer n.wg.Done()
		n.send(cfg, ev)
	}()
	return true
}

func (n *Notifier) send(cfg config.AlertsConfig, ev Event) {
	body, err := json.Marshal(ev)
	if err != nil {
		log.Printf("告警序列化失败: %v", err)
		return
	}
	timeout := cfg.Timeout.Std()
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, cfg.WebhookURL, bytes.NewReader(body))
	if err != nil {
		log.Printf("告警请求构造失败: %v", err)
		return
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "llmgw-alert/1")
	resp, err := n.client.Do(req)
	if err != nil {
		log.Printf("告警发送失败: %v", err)
		return
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		log.Printf("告警接收方返回 HTTP %d", resp.StatusCode)
	}
}

// Wait 等待已触发的告警发送完成（测试与优雅退出用）。
func (n *Notifier) Wait() {
	if n == nil {
		return
	}
	n.wg.Wait()
}
