package config

import (
	"os"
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
	if got, want := cfg.Routing.MaxAttempts, 3; got != want {
		t.Errorf("max_attempts 默认值 = %d, 期望 %d", got, want)
	}
	if got, want := cfg.Routing.Sticky.Bonus, 0.02; got != want {
		t.Errorf("sticky.bonus 默认值 = %v, 期望 %v", got, want)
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

// 仓库里的 configs/config.example.yaml 必须随时可加载，否则网关起不来。
//
// 它是随仓库分发的示例配置；本地实际的 configs/config.yaml 含真实模型池
// 与定价，被 .gitignore 排除，干净克隆（CI）里不存在，因此不能作为断言对象。
func TestRepositoryConfigIsValid(t *testing.T) {
	path := filepath.Join("..", "..", "configs", "config.example.yaml")
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("加载 %s 失败: %v", path, err)
	}
	if len(cfg.Models) == 0 {
		t.Fatal("configs/config.example.yaml 里没有模型")
	}
	if cfg.Routing.Mode != ModeComplexity {
		t.Errorf("routing.mode 应为 %q，实际为 %q", ModeComplexity, cfg.Routing.Mode)
	}
	for _, m := range cfg.Models {
		if m.Plan == "" {
			if _, ok := cfg.Pricing.Models[m.ID]; !ok {
				t.Errorf("按量模型 %q 缺少定价", m.ID)
			}
		}
	}
}

// 本地实际的 configs/config.yaml 若存在也必须可加载。
//
// 该文件被 .gitignore 排除（里面有真实模型池与定价），干净克隆里没有；
// 因此存在才校验，不存在不算失败。
func TestLocalConfigIsValidIfPresent(t *testing.T) {
	path := filepath.Join("..", "..", "configs", "config.yaml")
	if _, err := os.Stat(path); os.IsNotExist(err) {
		t.Skip("configs/config.yaml 不存在（干净克隆或未生成），跳过")
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("加载 %s 失败: %v", path, err)
	}
	if len(cfg.Models) == 0 {
		t.Fatal("configs/config.yaml 里没有模型")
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
func TestValidateShadowTelemetry(t *testing.T) {
	strong := `  - id: deepseek-v4-pro
    provider: deepseek
    tier: strong
    quality: 0.95
    capabilities: [reasoning, code, tools, json]
    context_limit: 1000000
`
	// 把 strong 模型插到 models 列表末尾（fallback 之后、telemetry 之前）。
	base := strings.Replace(validConfig, "routing:\n", strong+"routing:\n", 1)
	base = strings.Replace(base,
		"    deepseek-flash: { peak: { in: 2.0, out: 8.0, cache_hit: 0.04 }, off: { in: 1.0, out: 4.0, cache_hit: 0.02 } }",
		"    deepseek-flash: { peak: { in: 2.0, out: 8.0, cache_hit: 0.04 }, off: { in: 1.0, out: 4.0, cache_hit: 0.02 } }\n"+
			"    deepseek-v4-pro: { peak: { in: 9.0, out: 27.0, cache_hit: 0.30 }, off: { in: 4.5, out: 13.5, cache_hit: 0.15 } }", 1)

	t.Run("比例大于 0 时必须配置日志路径", func(t *testing.T) {
		_, err := Parse([]byte(base + "  shadow_traffic_ratio: 0.02\n"))
		if err == nil || !strings.Contains(err.Error(), "shadow_log") {
			t.Fatalf("期望报缺少 shadow_log，实际: %v", err)
		}
	})

	t.Run("完整配置通过并应用默认值", func(t *testing.T) {
		cfg, err := Parse([]byte(base + "  shadow_traffic_ratio: 0.02\n  shadow_log: \"logs/shadow.jsonl\"\n"))
		if err != nil {
			t.Fatalf("Parse: %v", err)
		}
		if cfg.Telemetry.ShadowMaxConcurr != 2 || cfg.Telemetry.ShadowTimeout.Std() != 120*time.Second {
			t.Errorf("默认值 = %d / %v", cfg.Telemetry.ShadowMaxConcurr, cfg.Telemetry.ShadowTimeout.Std())
		}
	})

	t.Run("比例越界", func(t *testing.T) {
		_, err := Parse([]byte(base + "  shadow_traffic_ratio: 1.5\n  shadow_log: \"logs/shadow.jsonl\"\n"))
		if err == nil || !strings.Contains(err.Error(), "shadow_traffic_ratio") {
			t.Fatalf("期望报比例越界，实际: %v", err)
		}
	})

	t.Run("基线模型必须是 strong 档", func(t *testing.T) {
		_, err := Parse([]byte(base + "  shadow_model: \"deepseek/deepseek-flash\"\n"))
		if err == nil || !strings.Contains(err.Error(), "strong") {
			t.Fatalf("期望报基线档位错误，实际: %v", err)
		}
	})

	t.Run("基线模型必须存在", func(t *testing.T) {
		_, err := Parse([]byte(base + "  shadow_model: \"deepseek/nope\"\n"))
		if err == nil || !strings.Contains(err.Error(), "不在模型池里") {
			t.Fatalf("期望报模型不存在，实际: %v", err)
		}
	})

	t.Run("合法基线通过", func(t *testing.T) {
		cfg, err := Parse([]byte(base + "  shadow_model: \"deepseek/deepseek-v4-pro\"\n"))
		if err != nil {
			t.Fatalf("Parse: %v", err)
		}
		if cfg.Telemetry.ShadowModel != "deepseek/deepseek-v4-pro" {
			t.Errorf("shadow_model = %q", cfg.Telemetry.ShadowModel)
		}
	})
}

func TestValidateHealth(t *testing.T) {
	cases := []struct {
		name string
		yaml string
		want string
	}{
		{"失败率越界", "health:\n  failure_rate_threshold: 1.5\n", "failure_rate_threshold"},
		{"最小样本超过窗口", "health:\n  failure_rate_window: 10\n  failure_rate_min_samples: 20\n", "failure_rate_min_samples"},
		{"熔断时长为负", "health:\n  cooldown: -1s\n", "cooldown"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse([]byte(validConfig + tc.yaml))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("期望报 %s 相关错误，实际: %v", tc.want, err)
			}
		})
	}

	t.Run("默认值与合法配置", func(t *testing.T) {
		cfg := mustParse(t, validConfig+"health:\n  failure_rate_threshold: 0.5\n")
		if cfg.Health.FailureThreshold != 5 || cfg.Health.Cooldown.Std() != 30*time.Second {
			t.Errorf("默认值 = %+v", cfg.Health)
		}
		if cfg.Health.FailureRateThreshold != 0.5 || cfg.Health.FailureRateMinSamples != 20 {
			t.Errorf("失败率配置 = %+v", cfg.Health)
		}
	})
}

const paygBaseConfig = `
server:
  addr: "127.0.0.1:8080"
  api_keys:
    - { name: generic, env: GATEWAY_API_KEY }
providers:
  minimax:
    base_url: "https://api.minimax.cn/v1"
    subscription_key_env: MINIMAX_SUB_KEY
  deepseek:
    base_url: "https://api.deepseek.com"
    api_key_env: DEEPSEEK_API_KEY
plans:
  plan:
    sync: { enabled: true, url: "https://api.minimax.cn/remains", key_env: MINIMAX_SUB_KEY }
    window: { safety_pct: 3 }
pricing:
  peak_hours: "Mon-Fri 09:00-12:00 Asia/Shanghai"
  models:
    deepseek-flash: { peak: { in: 1, out: 2, cache_hit: 0.1 }, off: { in: 1, out: 2, cache_hit: 0.1 } }
models:
  - { id: M4, provider: minimax, tier: strong, plan: plan, quality: 0.9, context_limit: 1000 }
  - { id: deepseek-flash, provider: deepseek, tier: light, quality: 0.8, context_limit: 1000 }
routing:
  mode: strong_only
  complexity: { thresholds: { c0: 0.35, c1: 0.7 } }
  fallback: [deepseek-flash]
  on_subscription_exhausted: payg
telemetry:
  decision_log: "logs/decision.jsonl"
`

func TestValidateSubscriptionExhaustedPayg(t *testing.T) {
	// 缺 payg_key_env 与按量价格时，payg 策略必须被拒绝。
	_, err := Parse([]byte(paygBaseConfig))
	if err == nil {
		t.Fatal("缺按量 Key 与价格时应校验失败")
	}
	for _, want := range []string{"payg_key_env", "按量价格"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("错误信息缺少 %q: %v", want, err)
		}
	}

	// 补齐 payg_key_env 与 M4 的按量价格后应通过。
	fixed := strings.Replace(paygBaseConfig,
		`    subscription_key_env: MINIMAX_SUB_KEY`,
		"    subscription_key_env: MINIMAX_SUB_KEY\n    payg_key_env: MINIMAX_PAYG_KEY", 1)
	fixed = strings.Replace(fixed,
		`    deepseek-flash: { peak: { in: 1, out: 2, cache_hit: 0.1 }, off: { in: 1, out: 2, cache_hit: 0.1 } }`,
		"    deepseek-flash: { peak: { in: 1, out: 2, cache_hit: 0.1 }, off: { in: 1, out: 2, cache_hit: 0.1 } }\n"+
			"    M4: { peak: { in: 10, out: 30, cache_hit: 0.5 }, off: { in: 5, out: 15, cache_hit: 0.25 } }", 1)
	cfg := mustParse(t, fixed)
	if cfg.Routing.OnSubscriptionExhausted != SubscriptionExhaustedPayg {
		t.Errorf("策略 = %q", cfg.Routing.OnSubscriptionExhausted)
	}

	// 省略时默认 route。
	cfg = mustParse(t, strings.Replace(fixed, "  on_subscription_exhausted: payg\n", "", 1))
	if cfg.Routing.OnSubscriptionExhausted != SubscriptionExhaustedRoute {
		t.Errorf("默认策略 = %q，期望 route", cfg.Routing.OnSubscriptionExhausted)
	}

	// 非法取值。
	_, err = Parse([]byte(strings.Replace(fixed, "on_subscription_exhausted: payg", "on_subscription_exhausted: nope", 1)))
	if err == nil || !strings.Contains(err.Error(), "on_subscription_exhausted") {
		t.Errorf("非法取值应报错: %v", err)
	}
}

func TestModelThinkingValidation(t *testing.T) {
	// 省略与三个合法取值都应通过，并原样保留。
	for _, v := range []string{"", "auto", "enabled", "disabled"} {
		src := validConfig
		if v != "" {
			src = strings.Replace(src, "    context_limit: 1000000\n",
				"    context_limit: 1000000\n    thinking: "+v+"\n", 1)
		}
		cfg := mustParse(t, src)
		if got := cfg.Models[0].Thinking; got != v {
			t.Errorf("thinking = %q，期望 %q", got, v)
		}
	}

	// 拼错的值必须启动即报错：写错一个字母就静默退回「不干预」，
	// 省钱的想法会落空，而且看不出原因。
	src := strings.Replace(validConfig, "    context_limit: 1000000\n",
		"    context_limit: 1000000\n    thinking: off\n", 1)
	_, err := Parse([]byte(src))
	if err == nil || !strings.Contains(err.Error(), "thinking") {
		t.Errorf("非法 thinking 取值应报错: %v", err)
	}
}

func TestModelThinkingEffortValidation(t *testing.T) {
	// 合法取值应通过并保留。
	src := strings.Replace(validConfig, "    context_limit: 1000000\n",
		"    context_limit: 1000000\n    thinking: adaptive\n    thinking_effort: {c1: off, c2: medium}\n", 1)
	cfg := mustParse(t, src)
	if got := cfg.Models[0].Thinking; got != ThinkingAdaptive {
		t.Errorf("thinking = %q，期望 %q", got, ThinkingAdaptive)
	}
	if got := cfg.Models[0].ThinkingEffort["c2"]; got != ThinkingEffortMedium {
		t.Errorf("thinking_effort[c2] = %q，期望 %q", got, ThinkingEffortMedium)
	}

	// 非法的键与值都必须报错。
	for _, bad := range []string{"{c3: low}", "{c1: ultra}"} {
		src := strings.Replace(validConfig, "    context_limit: 1000000\n",
			"    context_limit: 1000000\n    thinking_effort: "+bad+"\n", 1)
		if _, err := Parse([]byte(src)); err == nil || !strings.Contains(err.Error(), "thinking_effort") {
			t.Errorf("thinking_effort %s 应报错: %v", bad, err)
		}
	}
}

func TestValidateTPMScope(t *testing.T) {
	for _, v := range []string{"", TPMScopeAgent, TPMScopeSession} {
		src := validConfig + "\nisolation:\n  limits:\n    per_agent:\n      tpm: 1000\n      tpm_scope: " + v + "\n"
		if v == "" {
			src = validConfig + "\nisolation:\n  limits:\n    per_agent:\n      tpm: 1000\n"
		}
		mustParse(t, src)
	}
	_, err := Parse([]byte(validConfig + "\nisolation:\n  limits:\n    per_agent:\n      tpm_scope: user\n"))
	if err == nil || !strings.Contains(err.Error(), "tpm_scope") {
		t.Errorf("非法 tpm_scope 应报错: %v", err)
	}
}

// 按模型预算：匹配写法（provider/model、provider/*、纯 id）与校验。
func TestValidatePerModelLimits(t *testing.T) {
	mustParse(t, validConfig+`
isolation:
  limits:
    per_agent:
      daily_cost: 5
      weekly_cost: 30
    per_model:
      - { model: "deepseek/deepseek-flash", daily_tokens: 1000 }
      - { model: "deepseek/*", daily_cost: 1.5 }
      - { model: "deepseek-flash", weekly_tokens: 1000 }
`)
	for _, tc := range []struct {
		src, want string
	}{
		{"    per_model:\n      - { model: \"deepseek/nope\", daily_tokens: 1 }\n", "没有匹配"},
		{"    per_model:\n      - { model: \"deepseek-flash\" }\n", "至少配置一项"},
		{"    per_model:\n      - { model: \"\", daily_tokens: 1 }\n", "model 不能为空"},
		{"    per_model:\n      - { model: \"deepseek-flash\", daily_tokens: -1 }\n", "不能为负"},
	} {
		_, err := Parse([]byte(validConfig + "\nisolation:\n  limits:\n" + tc.src))
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("期望报错含 %q，实际 %v", tc.want, err)
		}
	}
	_, err := Parse([]byte(validConfig + "\nisolation:\n  limits:\n    per_agent:\n      daily_cost: -1\n"))
	if err == nil || !strings.Contains(err.Error(), "daily_cost") {
		t.Errorf("负的 daily_cost 应报错: %v", err)
	}

	r := ModelLimitsConfig{Model: "deepseek/*"}
	m := ModelConfig{ID: "deepseek-flash", Provider: "deepseek"}
	if !r.Matches(m) || r.Matches(ModelConfig{ID: "deepseek-flash", Provider: "other"}) {
		t.Error("provider/* 应只匹配该 provider 下的模型")
	}
	if !(ModelLimitsConfig{Model: "deepseek-flash"}).Matches(m) {
		t.Error("纯模型 ID 应匹配")
	}
	if !(ModelLimitsConfig{Model: "deepseek/deepseek-flash"}).Matches(m) {
		t.Error("provider/model 应精确匹配")
	}
}

func TestValidatePauseRules(t *testing.T) {
	mustParse(t, validConfig+`
isolation:
  limits:
    per_model:
      - { model: "deepseek-flash", pause_hours: "Mon-Fri 08:30-17:30 Asia/Shanghai" }
      - { model: "deepseek-flash", pause_hours: "daily 08:30-17:30", pause_after_tokens: 1000 }
`)
	for _, tc := range []struct {
		src, want string
	}{
		{"    per_model:\n      - { model: \"deepseek-flash\", pause_after_tokens: 1 }\n", "需要同时配置 pause_hours"},
		{"    per_model:\n      - { model: \"deepseek-flash\", pause_hours: \"nonsense\" }\n", "pause_hours 无法解析"},
		{"    per_model:\n      - { model: \"deepseek-flash\", pause_hours: \"daily 08:00-09:00\", pause_after_tokens: -1 }\n", "pause_after_tokens 不能为负"},
	} {
		_, err := Parse([]byte(validConfig + "\nisolation:\n  limits:\n" + tc.src))
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("期望报错含 %q，实际 %v", tc.want, err)
		}
	}
}

func TestValidateUsageAliases(t *testing.T) {
	mustParse(t, validConfig+`
usage_aliases:
  deepseek-flash: DeepSeek-Flash
`)
	for _, tc := range []struct {
		src, want string
	}{
		{"usage_aliases:\n  nope: X\n", "不是模型池里的模型 ID"},
		{"usage_aliases:\n  deepseek-flash: deepseek-flash\n", "不能指向自己"},
		{"usage_aliases:\n  deepseek-flash: \"\"\n", "不能为空"},
	} {
		_, err := Parse([]byte(validConfig + "\n" + tc.src))
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("期望报错含 %q，实际 %v", tc.want, err)
		}
	}
}

// 报表显示名：厂商前缀 + 显示名（默认模型 ID）；只改展示不改模型 ID。
func TestModelDisplayName(t *testing.T) {
	c := &Config{
		Providers: map[string]ProviderConfig{
			"opencode": {DisplayPrefix: "oc"},
			"minimax":  {DisplayPrefix: " mm "},
			"deepseek": {},
		},
		Models: []ModelConfig{
			{ID: "deepseek-v4.1-flash", Provider: "opencode"},
			{ID: "deepseek-v4-pro-oc", Provider: "opencode", UpstreamModel: "deepseek-v4-pro", DisplayName: "deepseek-v4-pro"},
			{ID: "MiniMax-M4", Provider: "minimax"},
			{ID: "deepseek-v4-pro", Provider: "deepseek"},
		},
	}
	for id, want := range map[string]string{
		"deepseek-v4.1-flash": "oc-deepseek-v4.1-flash",
		"deepseek-v4-pro-oc":  "oc-deepseek-v4-pro",
		"MiniMax-M4":          "mm-MiniMax-M4",
		"deepseek-v4-pro":     "deepseek-v4-pro",
		"unknown-model":       "unknown-model",
		"":                    "",
	} {
		if got := c.ModelDisplayName(id); got != want {
			t.Errorf("ModelDisplayName(%q) = %q，期望 %q", id, got, want)
		}
	}
	if c.Models[1].ID != "deepseek-v4-pro-oc" || c.Models[1].UpstreamModel != "deepseek-v4-pro" {
		t.Error("显示名不应改变模型 ID 与上游模型名")
	}
}
