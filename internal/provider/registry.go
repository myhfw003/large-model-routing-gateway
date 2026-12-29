// Package provider 是上游厂商适配层：把 IR 请求转成 OpenAI Chat Completions 请求，
// 并负责密钥选择、错误分类与健康信号（§4.1 / §5.6）。
package provider

import (
	"crypto/tls"
	"fmt"
	"log"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/myhfw003/large-model-routing-gateway/internal/config"
	"github.com/myhfw003/large-model-routing-gateway/internal/telemetry"
)

// Upstream 是一次上游调用的目标。
type Upstream struct {
	Provider string
	BaseURL  string
	APIKey   string
	Model    string
	// Timeout 是 providers.<name>.timeout，非流式调用整次受它约束；
	// 流式调用只在「等响应头」阶段受约束，长连接本身不设上限。
	// 0 表示不设超时（保持旧行为）。
	Timeout time.Duration
	// TextToolCall 打开后，上游把工具调用吐成正文文本时由网关转成结构化工具调用
	// （providers.<name>.text_tool_call）。默认关闭。
	TextToolCall bool
	// Thinking 是模型级思考开关（models[].thinking）：auto / enabled / disabled /
	// adaptive，空表示不干预。见 upstreamThinking。
	Thinking string
	// SessionHeader 是上游要求的会话标识头名（providers.<name>.session_header）。
	SessionHeader string
	// Effort 是本次调用的思考强度（low / medium / high），非空时覆盖客户端给的
	// reasoning_effort。adaptive 模式由网关按任务复杂度定档，见 server.resolveThinking。
	Effort string
}

// 连接与响应头超时。上游黑洞（TCP 连上但不回响应头）会永久占住并发槽，
// 必须有一层兜底；这些值只影响「还没开始传数据」的阶段，不影响长连接。
const (
	streamHeaderWait = 60 * time.Second // 流式：等响应头的上限
	maxResponseBytes = 32 << 20         // 非流式响应体上限 32 MiB
)

// Registry 持有厂商配置与密钥解析器。密钥只在内存中，不落盘、不写日志。
// 配置快照可整体替换，支持 SIGHUP 热加载。
type Registry struct {
	cfg          atomic.Pointer[config.Config]
	getenv       func(string) string
	client       *http.Client
	streamClient *http.Client
	// rawMu 保护原始上游流落盘文件的打开与切换。
	rawMu sync.Mutex
	// raw 是原始上游流的写入器；nil 表示还没打开过。
	raw *telemetry.JSONLWriter
	// rawPath 是 raw 对应的文件路径；配置改了路径就重新打开。
	rawPath string
}

// newBaseTransport 基于 DefaultTransport 复制一份，保留它自带的拨号超时
// （30s）与 TLS 握手超时（10s）。零值 Transport 这两个超时都是 0（永不超时）。
func newBaseTransport() *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	// 走 HTTP/1.1：Clone 自 DefaultTransport（默认开 h2）后只把 ForceAttemptHTTP2
	// 置 false 并不够——TLS 的 ALPN 仍会通告 h2，服务端据此回 h2 帧，而客户端按
	// HTTP/1.1 解析，报 "malformed HTTP response"（MiniMax 余量接口
	// www.minimax.cn/v1/token_plan/remains 因此同步一直失败、订阅模型被额度闸门挡住）。
	// 显式把 ALPN 限定为 http/1.1，才是真正退回 HTTP/1.1。
	t.ForceAttemptHTTP2 = false
	t.TLSClientConfig = &tls.Config{NextProtos: []string{"http/1.1"}}
	t.MaxIdleConns = 128
	// 与 isolation.limits.global.concurrent 同量级：空闲连接槽少于并发上限时，
	// 超出部分的请求每次都要重新 TCP+TLS 握手。
	t.MaxIdleConnsPerHost = 64
	t.IdleConnTimeout = 90 * time.Second
	return t
}

// rawWriter 返回原始上游流的落盘写入器；开关没打开时返回 nil。
//
// 排查「模型把工具调用吐成正文文本」这类问题时用：决策日志与用量明细都不含正文，
// 只看它们分不清乱码来自上游还是网关。这个文件含完整的模型输出，按敏感文件对待
// （0600，且按影子日志的短保留期轮转）。
func (r *Registry) rawWriter() *telemetry.JSONLWriter {
	cfg := r.cfg.Load()
	if !cfg.Telemetry.RawUpstream {
		return nil
	}
	path := cfg.Telemetry.RawUpstreamPath
	if path == "" {
		path = "logs/upstream-raw.jsonl"
	}
	r.rawMu.Lock()
	defer r.rawMu.Unlock()
	if r.raw != nil && r.rawPath == path {
		return r.raw
	}
	w, err := telemetry.NewJSONLWriterWithOptions(path, telemetry.RawUpstreamOptions(cfg.Telemetry.LogRotation))
	if err != nil {
		log.Printf("原始上游流落盘失败（%s）: %v", path, err)
		return nil
	}
	r.raw = w
	r.rawPath = path
	return w
}

// NewRegistry 按配置创建注册表，并返回密钥缺失之类的启动告警。
func NewRegistry(cfg *config.Config, getenv func(string) string) (*Registry, []string) {
	base := newBaseTransport()
	stream := base.Clone()
	// 流式只在响应头阶段设上限：拿到响应头即开始推送，长连接不受影响。
	stream.ResponseHeaderTimeout = streamHeaderWait
	r := &Registry{
		getenv: getenv,
		// 不设 Client.Timeout：SSE 长连接需要由 context 控制。
		client:       &http.Client{Transport: base},
		streamClient: &http.Client{Transport: stream},
	}
	r.cfg.Store(cfg)
	return r, warningsFor(cfg, getenv)
}

// SetConfig 整体替换配置快照（热加载）。
func (r *Registry) SetConfig(cfg *config.Config) { r.cfg.Store(cfg) }

func warningsFor(cfg *config.Config, getenv func(string) string) []string {
	var warnings []string
	for provider, p := range cfg.Providers {
		for _, env := range []string{p.APIKeyEnv, p.SubscriptionKeyEnv, p.PaygKeyEnv} {
			if env != "" && getenv(env) == "" {
				warnings = append(warnings, fmt.Sprintf("providers.%s 引用的环境变量 %s 未设置", provider, env))
			}
		}
	}
	return warnings
}

// upstreamModel 返回发给上游的模型名：优先 models[].upstream_model，空则用模型 ID。
func upstreamModel(m config.ModelConfig) string {
	if s := strings.TrimSpace(m.UpstreamModel); s != "" {
		return s
	}
	return m.ID
}

// UpstreamFor 为模型选择上游地址与密钥。
//
// preferSubscription 为 true 且模型属于订阅套餐时使用订阅 Key；
// 额度耗尽转按量调用时传 false，改用按量 Key。两者不可互换（§9 providers.minimax）。
func (r *Registry) UpstreamFor(m config.ModelConfig, preferSubscription bool) (*Upstream, error) {
	cfg := r.cfg.Load()
	p, ok := cfg.Providers[m.Provider]
	if !ok {
		return nil, fmt.Errorf("厂商 %q 未配置", m.Provider)
	}
	key, err := r.keyFor(m.Provider, p, preferSubscription)
	if err != nil {
		return nil, err
	}
	return &Upstream{
		Provider:      m.Provider,
		BaseURL:       strings.TrimRight(p.BaseURL, "/"),
		APIKey:        key,
		Model:         upstreamModel(m),
		Timeout:       p.Timeout.Std(),
		TextToolCall:  p.TextToolCall,
		SessionHeader: p.SessionHeader,
		Thinking:      m.Thinking,
	}, nil
}

func (r *Registry) keyFor(name string, p config.ProviderConfig, preferSubscription bool) (string, error) {
	// 订阅 Key 与按量 Key 不可互换：订阅模型必须用订阅 Key，
	// 额度耗尽后改走按量时必须显式配置按量 Key（§9）。
	if preferSubscription && p.SubscriptionKeyEnv != "" {
		if v := r.getenv(p.SubscriptionKeyEnv); v != "" {
			return v, nil
		}
		return "", fmt.Errorf("厂商 %q 的订阅 Key 环境变量 %s 未设置", name, p.SubscriptionKeyEnv)
	}

	candidates := make([]string, 0, 2)
	if p.APIKeyEnv != "" {
		candidates = append(candidates, p.APIKeyEnv)
	}
	if p.PaygKeyEnv != "" {
		candidates = append(candidates, p.PaygKeyEnv)
	}
	for _, env := range candidates {
		if v := r.getenv(env); v != "" {
			return v, nil
		}
	}
	if len(candidates) == 0 {
		return "", fmt.Errorf("厂商 %q 没有配置任何密钥环境变量", name)
	}
	return "", fmt.Errorf("厂商 %q 的密钥环境变量均未设置（%s）", name, strings.Join(candidates, ", "))
}

// HTTPClient 返回共享的 HTTP 客户端，供额度同步等复用。
func (r *Registry) HTTPClient() *http.Client { return r.client }

// Config 返回当前配置快照。
func (r *Registry) Config() *config.Config { return r.cfg.Load() }
