// Package provider 是上游厂商适配层：把 IR 请求转成 OpenAI Chat Completions 请求，
// 并负责密钥选择、错误分类与健康信号（§4.1 / §5.6）。
package provider

import (
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/myhfw003/large-model-routing-gateway/internal/config"
)

// Upstream 是一次上游调用的目标。
type Upstream struct {
	Provider string
	BaseURL  string
	APIKey   string
	Model    string
}

// Registry 持有厂商配置与密钥解析器。密钥只在内存中，不落盘、不写日志。
// 配置快照可整体替换，支持 SIGHUP 热加载。
type Registry struct {
	cfg    atomic.Pointer[config.Config]
	getenv func(string) string
	client *http.Client
}

// NewRegistry 按配置创建注册表，并返回密钥缺失之类的启动告警。
func NewRegistry(cfg *config.Config, getenv func(string) string) (*Registry, []string) {
	r := &Registry{
		getenv: getenv,
		client: &http.Client{
			// 不设全局超时：SSE 长连接需要由 context 控制。
			Transport: &http.Transport{
				MaxIdleConns:        100,
				MaxIdleConnsPerHost: 20,
				IdleConnTimeout:     90 * time.Second,
			},
		},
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
		Provider: m.Provider,
		BaseURL:  strings.TrimRight(p.BaseURL, "/"),
		APIKey:   key,
		Model:    m.ID,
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
