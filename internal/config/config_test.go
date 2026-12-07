package config

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// validConfig 是一份最小可用配置，测试里按需改坏其中一处。
const validConfig = `
server:
  addr: "127.0.0.1:8080"
  api_keys:
    - { name: generic, env: GATEWAY_API_KEY }
providers:
  deepseek:
    base_url: "https://api.deepseek.com"
    api_key_env: DEEPSEEK_API_KEY
pricing:
  peak_hours: "Mon-Fri 09:00-12:00,14:00-18:00 Asia/Shanghai"
  models:
    deepseek-flash: { peak: { in: 2.0, out: 8.0, cache_hit: 0.04 }, off: { in: 1.0, out: 4.0, cache_hit: 0.02 } }
models:
  - id: deepseek-flash
    provider: deepseek
    tier: light
    quality: 0.8
    capabilities: [vision, tools, json]
    context_limit: 1000000
routing:
  mode: strong_only
  complexity:
    thresholds: { c0: 0.35, c1: 0.70 }
  fallback: [deepseek-flash]
telemetry:
  decision_log: "logs/decision.jsonl"
`

func mustParse(t *testing.T, src string) *Config {
	t.Helper()
	cfg, err := Parse([]byte(src))
	if err != nil {
		t.Fatalf("Parse() 意外报错: %v", err)
	}
	return cfg
}

func TestParseAppliesDefaults(t *testing.T) {
	cfg := mustParse(t, validConfig)

	if got, want := cfg.Server.ReadTimeout.Std(), 30*time.Second; got != want {
		t.Errorf("read_timeout 默认值 = %v, 期望 %v", got, want)
	}
	if got, want := cfg.Server.FirstByteTimeout.Std(), 30*time.Second; got != want {
		t.Errorf("first_byte_timeout 默认值 = %v, 期望 %v", got, want)
	}
	if got, want := cfg.Server.MaxBodyBytes, int64(10<<20); got != want {
		t.Errorf("max_body_bytes 默认值 = %d, 期望 %d", got, want)
	}
	// write_timeout 省略时必须保持 0：SSE 长连接不能有全局写超时。
	if cfg.Server.WriteTimeout != 0 {
		t.Errorf("write_timeout 默认值 = %v, 期望 0", cfg.Server.WriteTimeout.Std())
	}
	if got, want := cfg.Routing.MaxAttempts, 2; got != want {
		t.Errorf("max_attempts 默认值 = %d, 期望 %d", got, want)
	}
	if got, want := cfg.Agents.UnknownModel, UnknownRoute; got != want {
		t.Errorf("unknown_model 默认值 = %q, 期望 %q", got, want)
	}
}

func TestParseDuration(t *testing.T) {
	cfg := mustParse(t, strings.Replace(validConfig,
		`addr: "127.0.0.1:8080"`, `addr: "127.0.0.1:8080"
  first_byte_timeout: 1m30s`, 1))

	if got, want := cfg.Server.FirstByteTimeout.Std(), 90*time.Second; got != want {
		t.Errorf("first_byte_timeout = %v, 期望 %v", got, want)
	}
}

func TestParseRejects(t *testing.T) {
	tests := []struct {
		name    string
		mutate  func(string) string
		wantMsg string
	}{
		{
			name:    "未知字段",
			mutate:  func(s string) string { return s + "\nunknown_key: 1\n" },
			wantMsg: "field unknown_key not found",
		},
		{
			name:    "模型引用了不存在的 provider",
			mutate:  func(s string) string { return strings.Replace(s, "provider: deepseek", "provider: openai", 1) },
			wantMsg: `provider "openai" 未在 providers 中声明`,
		},
		{
			name: "fallback 引用了不存在的模型",
			mutate: func(s string) string {
				return strings.Replace(s, "fallback: [deepseek-flash]", "fallback: [gpt-4o]", 1)
			},
			wantMsg: `routing.fallback 中的 "gpt-4o" 不在模型池里`,
		},
		{
			name:    "路由模式非法",
			mutate:  func(s string) string { return strings.Replace(s, "mode: strong_only", "mode: cheapest", 1) },
			wantMsg: "routing.mode 必须是",
		},
		{
			name: "阈值顺序错误",
			mutate: func(s string) string {
				return strings.Replace(s, "{ c0: 0.35, c1: 0.70 }", "{ c0: 0.80, c1: 0.70 }", 1)
			},
			wantMsg: "0 < c0 < c1 <= 1",
		},
		{
			name: "按量模型缺少定价",
			mutate: func(s string) string {
				return strings.Replace(s, "    deepseek-flash: { peak:", "    other-model: { peak:", 1)
			},
			wantMsg: "按量模型必须在 pricing 下配置价格",
		},
		{
			name:    "tier 非法",
			mutate:  func(s string) string { return strings.Replace(s, "tier: light", "tier: medium", 1) },
			wantMsg: "tier 必须是",
		},
		{
			name: "时长无法解析",
			mutate: func(s string) string {
				return strings.Replace(s, `addr: "127.0.0.1:8080"`, "addr: \"127.0.0.1:8080\"\n  read_timeout: 30 seconds", 1)
			},
			wantMsg: "无法解析时长",
		},
		{
			name:    "监听地址为空",
			mutate:  func(s string) string { return strings.Replace(s, `addr: "127.0.0.1:8080"`, `addr: ""`, 1) },
			wantMsg: "server.addr 不能为空",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse([]byte(tc.mutate(validConfig)))
			if err == nil {
				t.Fatalf("Parse() 应当报错，但没有")
			}
			if !strings.Contains(err.Error(), tc.wantMsg) {
				t.Errorf("错误信息 = %q, 期望包含 %q", err.Error(), tc.wantMsg)
			}
		})
	}
}

func TestValidateReportsAllProblemsAtOnce(t *testing.T) {
	src := strings.Replace(validConfig, "mode: strong_only", "mode: cheapest", 1)
	src = strings.Replace(src, "fallback: [deepseek-flash]", "fallback: [gpt-4o]", 1)

	_, err := Parse([]byte(src))
	if err == nil {
		t.Fatal("Parse() 应当报错，但没有")
	}
	for _, want := range []string{"routing.mode", "routing.fallback"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("错误信息应同时包含 %q，实际为 %q", want, err.Error())
		}
	}
}

func TestAliasTargetValidation(t *testing.T) {
	src := validConfig + `
model_aliases:
  claude-sonnet-4-6: auto:strong
  gpt-5-codex: auto:strong
  MiniMax-M4: deepseek-flash
  bogus: no-such-model
`
	_, err := Parse([]byte(src))
	if err == nil {
		t.Fatal("Parse() 应当报错，但没有")
	}
	if !strings.Contains(err.Error(), `model_aliases.bogus`) {
		t.Errorf("错误信息应指向 model_aliases.bogus，实际为 %q", err.Error())
	}
	if strings.Contains(err.Error(), "claude-sonnet-4-6") || strings.Contains(err.Error(), "MiniMax-M4") {
		t.Errorf("合法别名不应报错，实际为 %q", err.Error())
	}
}

// 仓库里的 configs/config.yaml 必须随时可加载，否则网关起不来。
func TestRepositoryConfigIsValid(t *testing.T) {
	path := filepath.Join("..", "..", "configs", "config.yaml")
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("加载 %s 失败: %v", path, err)
	}
	if len(cfg.Models) == 0 {
		t.Fatal("configs/config.yaml 里没有模型")
	}
	if cfg.Routing.Mode != ModeStrongOnly {
		t.Errorf("P0 阶段 routing.mode 应为 %q，实际为 %q", ModeStrongOnly, cfg.Routing.Mode)
	}
	for _, m := range cfg.Models {
		if m.Plan == "" {
			if _, ok := cfg.Pricing.Models[m.ID]; !ok {
				t.Errorf("按量模型 %q 缺少定价", m.ID)
			}
		}
	}
}

func TestStoreSnapshot(t *testing.T) {
	first := mustParse(t, validConfig)
	store := NewStore(first)

	if got := store.Get(); got != first {
		t.Fatal("Get() 应返回初始快照")
	}

	second := mustParse(t, strings.Replace(validConfig, "quality: 0.8", "quality: 0.9", 1))
	store.Set(second)

	if got := store.Get(); got != second {
		t.Fatal("Set() 后 Get() 应返回新快照")
	}
	if first.Models[0].Quality != 0.8 {
		t.Error("替换快照不应修改旧快照")
	}
}

func TestModelByID(t *testing.T) {
	cfg := mustParse(t, validConfig)

	if m, ok := cfg.ModelByID("deepseek-flash"); !ok || m.Tier != TierLight {
		t.Fatalf("ModelByID(deepseek-flash) = %+v, %v", m, ok)
	}
	if _, ok := cfg.ModelByID("nope"); ok {
		t.Fatal("ModelByID(nope) 不应命中")
	}
}
