package router

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/myhfw003/large-model-routing-gateway/internal/config"
	"github.com/myhfw003/large-model-routing-gateway/internal/protocol/ir"
	"github.com/myhfw003/large-model-routing-gateway/internal/token"
)

func testConfig() *config.Config {
	return &config.Config{
		Providers: map[string]config.ProviderConfig{
			"deepseek": {BaseURL: "https://api.deepseek.com"},
			"minimax":  {BaseURL: "https://api.minimax.cn/v1"},
		},
		Pricing: config.PricingConfig{
			Models: map[string]config.ModelPricing{
				"deepseek-v4-pro": {Peak: config.Price{In: 9, Out: 27, CacheHit: 0.3}, Off: config.Price{In: 4.5, Out: 13.5, CacheHit: 0.15}},
				"deepseek-flash":  {Peak: config.Price{In: 2, Out: 8, CacheHit: 0.04}, Off: config.Price{In: 1, Out: 4, CacheHit: 0.02}},
			},
		},
		Plans: map[string]config.PlanConfig{
			"minimax_tokenplan_max": {},
		},
		Models: []config.ModelConfig{
			{ID: "MiniMax-M4", Provider: "minimax", Tier: config.TierStrong, Plan: "minimax_tokenplan_max",
				Quality: 0.92, Capabilities: []string{"reasoning", "code", "tools", "json"},
				ContextLimit: 1_000_000, MaxOutput: 262_144},
			{ID: "MiniMax-M3.1-Flash", Provider: "minimax", Tier: config.TierLight, Plan: "minimax_tokenplan_max",
				Quality: 0.78, Capabilities: []string{"tools", "json"},
				ContextLimit: 1_000_000, MaxOutput: 262_144},
			{ID: "deepseek-v4-pro", Provider: "deepseek", Tier: config.TierStrong,
				Quality: 0.95, Capabilities: []string{"reasoning", "code", "tools", "json"},
				ContextLimit: 1_000_000, MaxOutput: 384_000},
			{ID: "deepseek-flash", Provider: "deepseek", Tier: config.TierLight,
				Quality: 0.80, Capabilities: []string{"vision", "tools", "json"},
				ContextLimit: 1_000_000, MaxOutput: 384_000},
		},
		ModelAliases: map[string]string{
			"claude-sonnet-4-6": ir.AliasAutoStrong,
			"claude-haiku-4-5":  ir.AliasAutoCheap,
			"MiniMax-M4[1m]":    "MiniMax-M4",
		},
		Agents: config.AgentsConfig{UnknownModel: config.UnknownRoute},
		Routing: config.RoutingConfig{
			Mode:       config.ModeStrongOnly,
			Complexity: config.ComplexityConfig{Thresholds: config.Thresholds{C0: 0.35, C1: 0.70}},
			MinQuality: config.MinQualityConfig{C0: 0, C1: 0.75, C2: 0.90},
			Weights: config.ScoreWeights{
				Quality: 0.45, Cost: 0.25, Subscription: 0.20, Latency: 0.07, Risk: 0.03,
			},
			Fallback:    []string{"MiniMax-M4", "deepseek-v4-pro"},
			MaxAttempts: 2,
			// 这套夹具按「允许自动按量兜底」配置，方便验证路由机制本身；
			// 默认关闭按量兜底的行为由 TestPaygFallback* 单独覆盖。
			AllowPaygFallback: true,
		},
	}
}

func TestResolvePrecedence(t *testing.T) {
	cfg := testConfig()
	cfg.Agents.Profiles = []config.AgentProfile{{Name: "claude-code", Pin: "minimax/MiniMax-M4"}}
	cfg.Server.APIKeys = []config.APIKey{{Name: "codex", Pin: "deepseek/deepseek-v4-pro"}}
	cfg.Routing.Pin.Model = "deepseek/deepseek-v4-pro"

	tests := []struct {
		name       string
		in         ResolveInput
		wantTarget string
		wantPin    string // provider/model 或空
		wantSource string
		wantErr    string
	}{
		{
			name:       "auto 无 pin 时落到全局 pin",
			in:         ResolveInput{BodyModel: "auto"},
			wantSource: PinSourceGlobal, wantPin: "deepseek/deepseek-v4-pro",
		},
		{
			name:    "Agent pin 优先于 Key 与全局",
			in:      ResolveInput{BodyModel: "auto", AgentPin: "minimax/MiniMax-M4"},
			wantPin: "minimax/MiniMax-M4", wantSource: PinSourceAgent,
		},
		{
			name:    "Key pin 优先于全局",
			in:      ResolveInput{BodyModel: "auto", ClientPin: "deepseek/deepseek-v4-pro"},
			wantPin: "deepseek/deepseek-v4-pro", wantSource: PinSourceClient,
		},
		{
			name:    "请求体 provider/model 优先于所有持久 pin",
			in:      ResolveInput{BodyModel: "minimax/MiniMax-M4", AgentPin: "deepseek/deepseek-v4-pro"},
			wantPin: "minimax/MiniMax-M4", wantSource: PinSourceRequest,
		},
		{
			name:    "请求头优先于请求体并记录冲突",
			in:      ResolveInput{HeaderModel: "minimax/MiniMax-M4", BodyModel: "deepseek/deepseek-v4-pro"},
			wantPin: "minimax/MiniMax-M4", wantSource: PinSourceHeader,
		},
		{
			name:       "X-GW-Pin off 跳过持久 pin",
			in:         ResolveInput{BodyModel: "auto", AgentPin: "minimax/MiniMax-M4", PinOff: true},
			wantTarget: ir.AliasAuto,
		},
		{
			name:       "auto:cheap 不被全局 pin 接管",
			in:         ResolveInput{BodyModel: "auto:cheap"},
			wantTarget: ir.AliasAutoCheap,
		},
		{
			name:       "别名映射到档位",
			in:         ResolveInput{BodyModel: "claude-sonnet-4-6", PinOff: true},
			wantTarget: ir.AliasAutoStrong,
		},
		{
			name:    "别名映射到模型 ID 视为固定",
			in:      ResolveInput{BodyModel: "MiniMax-M4[1m]"},
			wantPin: "minimax/MiniMax-M4", wantSource: PinSourceAlias,
		},
		{
			name:       "未知模型默认按 auto 路由",
			in:         ResolveInput{BodyModel: "some-new-agent-model", PinOff: true},
			wantTarget: ir.AliasAuto,
		},
		{
			name:    "请求头不是 provider/model 时 400",
			in:      ResolveInput{HeaderModel: "auto", BodyModel: "auto"},
			wantErr: CodeInvalidPin,
		},
		{
			name:       "未配置厂商的 provider/model 按未知模型处理",
			in:         ResolveInput{BodyModel: "openrouter/some-model", PinOff: true},
			wantTarget: ir.AliasAuto,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			res, err := Resolve(cfg, tc.in)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("Resolve() 错误 = %v，期望包含 %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("Resolve() 报错: %v", err)
			}
			if tc.wantPin == "" {
				if res.Pin != nil {
					t.Fatalf("不应固定模型，实际 pin=%+v", res.Pin)
				}
				if res.Target != tc.wantTarget {
					t.Errorf("Target = %q，期望 %q", res.Target, tc.wantTarget)
				}
				return
			}
			if res.Pin == nil {
				t.Fatalf("应固定到 %s，实际未固定（target=%q）", tc.wantPin, res.Target)
			}
			got := res.Pin.Provider + "/" + res.Pin.Model
			if got != tc.wantPin {
				t.Errorf("Pin = %s，期望 %s", got, tc.wantPin)
			}
			if res.Pin.Source != tc.wantSource {
				t.Errorf("Pin.Source = %s，期望 %s", res.Pin.Source, tc.wantSource)
			}
		})
	}
}

func TestResolveGlobalPinApplyToCheap(t *testing.T) {
	cfg := testConfig()
	cfg.Routing.Pin = config.PinConfig{Model: "deepseek/deepseek-v4-pro", ApplyToCheap: true}

	res, err := Resolve(cfg, ResolveInput{BodyModel: "auto:cheap"})
	if err != nil {
		t.Fatalf("Resolve() 报错: %v", err)
	}
	if res.Pin == nil || res.Pin.Source != PinSourceGlobal {
		t.Fatalf("apply_to_cheap=true 时全局 pin 应接管 auto:cheap，实际 pin=%+v", res.Pin)
	}
}

type staticHealth struct {
	unhealthy map[string]bool
	latency   map[string]time.Duration
}

func (h staticHealth) Healthy(model string, _ time.Time) bool { return !h.unhealthy[model] }
func (h staticHealth) LatencyP95(model string) time.Duration  { return h.latency[model] }

func simpleRequest(model string) *ir.Request {
	return &ir.Request{
		Model:       model,
		ClientModel: model,
		Protocol:    "chat",
		Messages: []ir.Message{{
			Role:  ir.RoleUser,
			Parts: []ir.Part{{Kind: ir.PartText, Text: "只回复 OK"}},
		}},
	}
}

func decide(t *testing.T, cfg *config.Config, req *ir.Request, h Health) *Decision {
	t.Helper()
	d, err := NewEngine().Decide(req, cfg, h, nil, time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC), token.EstimateRequest(req))
	if err != nil {
		t.Fatalf("Decide() 报错: %v", err)
	}
	return d
}

func TestEngineStrongOnlyPrefersSubscription(t *testing.T) {
	cfg := testConfig()
	d := decide(t, cfg, simpleRequest(ir.AliasAuto), nil)

	if d.Mode != config.ModeStrongOnly {
		t.Errorf("Mode = %q，期望 %q", d.Mode, config.ModeStrongOnly)
	}
	if d.Model != "MiniMax-M4" {
		t.Errorf("strong_only 下 auto 应选订阅模型 MiniMax-M4，实际 %s（理由：%s）", d.Model, d.Reason)
	}
	if d.EstimatedCost != 0 {
		t.Errorf("订阅模型预估成本应为 0，实际 %v", d.EstimatedCost)
	}
	if len(d.Fallback) == 0 || d.Fallback[0] != "deepseek/deepseek-v4-pro" {
		t.Errorf("兜底链 = %v，期望首个为 deepseek/deepseek-v4-pro", d.Fallback)
	}
	if len(d.Scores) == 0 {
		t.Error("决策应包含候选打分明细")
	}
}

func TestEngineAutoCheapUsesLightTier(t *testing.T) {
	cfg := testConfig()
	d := decide(t, cfg, simpleRequest(ir.AliasAutoCheap), nil)

	if d.Tier != config.TierLight {
		t.Fatalf("auto:cheap 应走 light 档，实际 tier=%s model=%s", d.Tier, d.Model)
	}
	if d.Model != "MiniMax-M3.1-Flash" && d.Model != "deepseek-flash" {
		t.Errorf("auto:cheap 选到了非 light 模型 %s", d.Model)
	}
}

func TestEngineHighQualityForcesStrong(t *testing.T) {
	cfg := testConfig()
	req := simpleRequest(ir.AliasAutoCheap)
	req.Hints.Quality = "high"

	d := decide(t, cfg, req, nil)
	if d.Tier != config.TierStrong {
		t.Errorf("X-GW-Quality: high 应强制 strong 档，实际 %s", d.Tier)
	}
}

func TestEngineSkipsUnhealthy(t *testing.T) {
	cfg := testConfig()
	h := staticHealth{unhealthy: map[string]bool{"MiniMax-M4": true}}

	d := decide(t, cfg, simpleRequest(ir.AliasAuto), h)
	if d.Model != "deepseek-v4-pro" {
		t.Errorf("MiniMax-M4 熔断时应回落到 deepseek-v4-pro，实际 %s", d.Model)
	}
}

func TestEngineVisionFiltersCapability(t *testing.T) {
	cfg := testConfig()
	req := simpleRequest(ir.AliasAutoCheap)
	req.Messages[0].Parts = []ir.Part{
		{Kind: ir.PartText, Text: "这张图是什么"},
		{Kind: ir.PartImage, MediaType: "image/png", Data: []byte{1, 2, 3}},
	}

	d := decide(t, cfg, req, nil)
	if d.Tier != config.TierLight || d.Model != "deepseek-flash" {
		t.Errorf("带图像时应只剩支持 vision 的 deepseek-flash，实际 tier=%s model=%s", d.Tier, d.Model)
	}
}

func TestEngineStrongOnlyRejectsVisionWhenNoStrongVisionModel(t *testing.T) {
	cfg := testConfig()
	req := simpleRequest(ir.AliasAuto)
	req.Messages[0].Parts = []ir.Part{
		{Kind: ir.PartText, Text: "这张图是什么"},
		{Kind: ir.PartImage, MediaType: "image/png", Data: []byte{1, 2, 3}},
	}

	_, err := NewEngine().Decide(req, cfg, nil, nil, time.Now(), token.EstimateRequest(req))
	if err == nil || !strings.Contains(err.Error(), CodeNoCandidate) {
		t.Fatalf("strong 档没有 vision 模型时不应降级到 light，实际 err=%v", err)
	}
}

func TestEnginePinBypassesRouting(t *testing.T) {
	cfg := testConfig()
	req := simpleRequest(ir.AliasAuto)
	req.Pin = &ir.Pin{Provider: "deepseek", Model: "deepseek-v4-pro", Source: PinSourceHeader}

	d := decide(t, cfg, req, nil)
	if d.Mode != "pinned" || d.Model != "deepseek-v4-pro" || d.PinSource != PinSourceHeader {
		t.Errorf("固定模型决策错误: %+v", d)
	}
	if len(d.Scores) != 0 {
		t.Errorf("pin 模式不应有候选打分明细，实际 %d 条", len(d.Scores))
	}
	if len(d.Fallback) != 0 {
		t.Errorf("pin 默认不应有兜底链，实际 %v", d.Fallback)
	}
}

func TestEnginePinUnhealthyFailsByDefault(t *testing.T) {
	cfg := testConfig()
	h := staticHealth{unhealthy: map[string]bool{"deepseek-v4-pro": true}}
	req := simpleRequest(ir.AliasAuto)
	req.Pin = &ir.Pin{Provider: "deepseek", Model: "deepseek-v4-pro", Source: PinSourceHeader}

	_, err := NewEngine().Decide(req, cfg, h, nil, time.Now(), token.EstimateRequest(req))
	if err == nil || !strings.Contains(err.Error(), CodeModelUnavailable) {
		t.Fatalf("固定模型熔断时应返回 %s，实际 %v", CodeModelUnavailable, err)
	}
}

func TestEnginePinUnhealthyFallback(t *testing.T) {
	cfg := testConfig()
	cfg.Routing.Pin.OnUnhealthy = "fallback"
	h := staticHealth{unhealthy: map[string]bool{"deepseek-v4-pro": true}}
	req := simpleRequest(ir.AliasAuto)
	req.Pin = &ir.Pin{Provider: "deepseek", Model: "deepseek-v4-pro", Source: PinSourceHeader}

	d := decide(t, cfg, req, h)
	if d.Mode != "pinned" || d.Model == "deepseek-v4-pro" {
		t.Errorf("fallback 策略应切到同档位其他模型，实际 %+v", d)
	}
	if d.Tier != config.TierStrong {
		t.Errorf("fallback 只允许同档位，实际 tier=%s", d.Tier)
	}
}

func TestEnginePinModelNotFound(t *testing.T) {
	cfg := testConfig()
	req := simpleRequest(ir.AliasAuto)
	req.Pin = &ir.Pin{Provider: "minimax", Model: "MiniMax-Nope", Source: PinSourceHeader}

	_, err := NewEngine().Decide(req, cfg, nil, nil, time.Now(), token.EstimateRequest(req))
	if err == nil || !strings.Contains(err.Error(), CodeModelNotFound) {
		t.Fatalf("不存在的固定模型应返回 %s，实际 %v", CodeModelNotFound, err)
	}
}

func TestEngineComplexityMode(t *testing.T) {
	cfg := testConfig()
	cfg.Routing.Mode = config.ModeComplexity
	cfg.Routing.Complexity.Weights = map[string]float64{
		FeaturePromptTokens: 0.20, FeatureCodeMathKW: 0.20, FeatureHasTools: 0.15,
		FeatureMultiStepKW: 0.15, FeatureTurns: 0.10, FeatureReasoningEffort: 0.10,
		FeatureLongOutput: 0.10,
	}

	req := simpleRequest(ir.AliasAuto)
	req.Messages[0].Parts[0].Text = "请先分析这个算法的时间复杂度，然后设计重构方案并给出完整证明"
	req.Params.MaxOutputTokens = 8192
	req.Params.ReasoningEffort = "high"
	req.Tools = []ir.Tool{{Name: "read_file", Description: "读取文件"}}

	d := decide(t, cfg, req, nil)
	if d.Mode != config.ModeComplexity {
		t.Errorf("Mode = %s，期望 complexity", d.Mode)
	}
	if d.Bucket != BucketC2 {
		t.Fatalf("复杂任务应分到 C2，实际 %.2f → %s", d.Complexity, d.Bucket)
	}
	if d.Tier != config.TierStrong {
		t.Errorf("C2 只能走 strong 档，实际 %s", d.Tier)
	}
}

func TestEngineNoCandidate(t *testing.T) {
	cfg := testConfig()
	req := simpleRequest(ir.AliasAuto)
	req.Params.JSONMode = true
	for i := range cfg.Models {
		cfg.Models[i].Capabilities = []string{"text"}
	}

	d, err := NewEngine().Decide(req, cfg, nil, nil, time.Now(), token.EstimateRequest(req))
	if err == nil || !strings.Contains(err.Error(), CodeNoCandidate) {
		t.Fatalf("没有候选时应返回 %s，实际 %v", CodeNoCandidate, err)
	}
	if d == nil || len(d.Scores) == 0 {
		t.Error("失败决策也应带上落选原因，便于排查")
	}
}

func TestEngineBudgetFilter(t *testing.T) {
	cfg := testConfig()
	req := simpleRequest(ir.AliasAuto)
	req.Hints.MaxCost = 0.000001
	req.Params.MaxOutputTokens = 4096

	// MiniMax 模型缺少按量定价，这里只保留有定价的 DeepSeek 模型。
	cfg.Models = []config.ModelConfig{cfg.Models[2], cfg.Models[3]}

	d, err := NewEngine().Decide(req, cfg, nil, nil, time.Now(), token.EstimateRequest(req))
	if err == nil || !strings.Contains(err.Error(), CodeNoCandidate) {
		t.Fatalf("预算过小时应无候选，实际 decision=%+v err=%v", d, err)
	}
}

// denySubscriptionQuota 模拟订阅额度闸门拒绝：所有带 Plan 的模型都不可用。
type denySubscriptionQuota struct{}

func (denySubscriptionQuota) Allowed(m config.ModelConfig, _ int, _ time.Time) (bool, string) {
	if m.Plan != "" {
		return false, "尚无官方余量快照"
	}
	return true, ""
}

// paygTestConfig 只保留一个订阅模型，并配置按量 Key 与按量价格。
func paygTestConfig() *config.Config {
	cfg := testConfig()
	cfg.Models = []config.ModelConfig{{
		ID: "MiniMax-M4", Provider: "minimax", Tier: config.TierStrong,
		Plan: "minimax_tokenplan_max", Quality: 0.92,
		Capabilities: []string{"reasoning", "code", "tools", "json"},
		ContextLimit: 1_000_000, MaxOutput: 262_144,
	}}
	cfg.Providers["minimax"] = config.ProviderConfig{
		BaseURL:            "https://api.minimax.cn/v1",
		SubscriptionKeyEnv: "MINIMAX_SUB_KEY",
		PaygKeyEnv:         "MINIMAX_PAYG_KEY",
	}
	cfg.Pricing.Models["MiniMax-M4"] = config.ModelPricing{
		Peak: config.Price{In: 10, Out: 30, CacheHit: 0.5},
		Off:  config.Price{In: 5, Out: 15, CacheHit: 0.25},
	}
	cfg.Routing.Fallback = nil
	return cfg
}

func TestSubscriptionExhaustedPayg(t *testing.T) {
	cfg := paygTestConfig()
	cfg.Routing.OnSubscriptionExhausted = config.SubscriptionExhaustedPayg

	req := simpleRequest(ir.AliasAutoStrong)
	d, err := NewEngine().Decide(req, cfg, nil, denySubscriptionQuota{}, time.Now(), token.EstimateRequest(req))
	if err != nil {
		t.Fatalf("Decide: %v", err)
	}
	if d.Model != "MiniMax-M4" || d.Provider != "minimax" {
		t.Errorf("应保持模型不变，实际 %s/%s", d.Provider, d.Model)
	}
	if !d.Payg {
		t.Error("应标记 Payg")
	}
	if d.EstimatedCost <= 0 {
		t.Errorf("按量兜底应产生成本，实际 %v", d.EstimatedCost)
	}
	if !strings.Contains(d.Reason, "按量 Key") {
		t.Errorf("决策原因应说明按量切换: %s", d.Reason)
	}
	for _, s := range d.Scores {
		if s.Model == "MiniMax-M4" && !s.Payg {
			t.Error("候选得分应标记 Payg")
		}
	}
}

func TestSubscriptionExhaustedRouteByDefault(t *testing.T) {
	cfg := paygTestConfig()
	cfg.Routing.OnSubscriptionExhausted = config.SubscriptionExhaustedRoute

	_, err := NewEngine().Decide(simpleRequest(ir.AliasAutoStrong), cfg, nil, denySubscriptionQuota{}, time.Now(), token.EstimateRequest(simpleRequest(ir.AliasAutoStrong)))
	if err == nil {
		t.Fatal("订阅额度耗尽且没有别的候选时应报错")
	}
	var re *Error
	if !errors.As(err, &re) || re.Code != CodeQuotaExhausted {
		t.Fatalf("错误 = %v，期望 %s", err, CodeQuotaExhausted)
	}
}

// TestPaygFallbackDisabledByDefault 验证默认不自动用按量模型。
//
// 2026-12-15 实测：MiniMax 的 5 小时窗口一用完，网关就把流量自动切到
// DeepSeek 的按量端点，十来天花掉七十多元，用户完全不知情。
func TestPaygFallbackDisabledByDefault(t *testing.T) {
	cfg := testConfig()
	cfg.Routing.AllowPaygFallback = false
	cfg.Routing.OnSubscriptionExhausted = config.SubscriptionExhaustedRoute

	_, err := NewEngine().Decide(simpleRequest(ir.AliasAutoStrong), cfg, nil, denySubscriptionQuota{}, time.Now(), token.EstimateRequest(simpleRequest(ir.AliasAutoStrong)))
	if err == nil {
		t.Fatal("默认关闭按量兜底时，订阅额度耗尽不应选到按量模型")
	}
	var re *Error
	if !errors.As(err, &re) || re.Code != CodeQuotaExhausted {
		t.Fatalf("错误 = %v，期望 %s", err, CodeQuotaExhausted)
	}
	if !strings.Contains(re.Message, "allow_payg_fallback") {
		t.Errorf("错误信息应说明按量兜底已关闭，实际 %s", re.Message)
	}
}

// TestPaygFallbackEnabledUsesPaygModel 验证打开开关后恢复「额度用尽自动切按量」。
func TestPaygFallbackEnabledUsesPaygModel(t *testing.T) {
	cfg := testConfig()
	cfg.Routing.AllowPaygFallback = true
	cfg.Routing.OnSubscriptionExhausted = config.SubscriptionExhaustedRoute

	d, err := NewEngine().Decide(simpleRequest(ir.AliasAutoStrong), cfg, nil, denySubscriptionQuota{}, time.Now(), token.EstimateRequest(simpleRequest(ir.AliasAutoStrong)))
	if err != nil {
		t.Fatalf("Decide: %v", err)
	}
	if d.Model != "deepseek-v4-pro" {
		t.Errorf("打开按量兜底后应改选 deepseek-v4-pro，实际 %s（理由：%s）", d.Model, d.Reason)
	}
}

// denyQuotaGate 模拟订阅额度耗尽：所有带 Plan 的模型都被闸门拒绝。
type denyQuotaGate struct{}

func (denyQuotaGate) Allowed(m config.ModelConfig, _ int, _ time.Time) (bool, string) {
	if m.Plan != "" {
		return false, "尚无官方余量快照"
	}
	return true, ""
}

// TestPaygFallbackOnlyWhenSubscriptionUnavailable 验证按量模型只在订阅接不了时进候选集。
//
// 开着开关时额度充足也不该选按量模型：订阅是每月付过钱的，边际成本为零，
// 按量模型每 token 都掏钱（§6.5）。
func TestPaygFallbackOnlyWhenSubscriptionUnavailable(t *testing.T) {
	cfg := testConfig()
	cfg.Routing.AllowPaygFallback = false
	req := simpleRequest(ir.AliasAutoStrong)
	req.AllowPaygFallback = true

	d, err := NewEngine().Decide(req, cfg, nil, nil, time.Now(), token.EstimateRequest(req))
	if err != nil {
		t.Fatalf("Decide: %v", err)
	}
	if d.Provider != "minimax" {
		t.Errorf("额度充足时应选订阅模型，实际 %s/%s", d.Provider, d.Model)
	}
	for _, s := range d.Scores {
		if strings.HasPrefix(s.Model, "deepseek") && s.RejectReason == "" {
			t.Errorf("按量模型 %s 不该进候选集", s.Model)
		}
	}
}

// TestPaygFallbackUsedWhenSubscriptionExhausted 验证订阅额度耗尽时按量模型顶上。
func TestPaygFallbackUsedWhenSubscriptionExhausted(t *testing.T) {
	cfg := testConfig()
	cfg.Routing.AllowPaygFallback = false
	req := simpleRequest(ir.AliasAutoStrong)
	req.AllowPaygFallback = true

	d, err := NewEngine().Decide(req, cfg, nil, denyQuotaGate{}, time.Now(), token.EstimateRequest(req))
	if err != nil {
		t.Fatalf("Decide: %v", err)
	}
	if d.Model != "deepseek-v4-pro" {
		t.Errorf("订阅额度耗尽且放行按量时应选 deepseek-v4-pro，实际 %s/%s（理由：%s）",
			d.Provider, d.Model, d.Reason)
	}
}

// TestPaygFallbackDisabledFailsWhenExhausted 验证没放行时额度耗尽直接报额度不足。
func TestPaygFallbackDisabledFailsWhenExhausted(t *testing.T) {
	cfg := testConfig()
	cfg.Routing.AllowPaygFallback = false
	req := simpleRequest(ir.AliasAutoStrong)

	_, err := NewEngine().Decide(req, cfg, nil, denyQuotaGate{}, time.Now(), token.EstimateRequest(req))
	if err == nil {
		t.Fatal("没放行按量时，订阅额度耗尽应报错")
	}
	var re *Error
	if !errors.As(err, &re) || re.Code != CodeQuotaExhausted {
		t.Fatalf("错误 = %v，期望 %s", err, CodeQuotaExhausted)
	}
}

// TestFreeModelsNotAffectedByPaygSwitch 验证免费模型池不受开关影响。
//
// 免费模型同样没有订阅套餐，但价格在 pricing 里是 0：不花钱的东西不该被拦。
func TestFreeModelsNotAffectedByPaygSwitch(t *testing.T) {
	cfg := testConfig()
	cfg.Routing.AllowPaygFallback = false
	cfg.Pricing.Models["deepseek-v4-pro"] = config.ModelPricing{
		Peak: config.Price{}, Off: config.Price{},
	}
	cfg.Models = []config.ModelConfig{{
		ID: "deepseek-v4-pro", Provider: "deepseek", Tier: config.TierStrong,
		Quality: 0.95, Capabilities: []string{"tools"},
		ContextLimit: 1_000_000,
	}}

	d, err := NewEngine().Decide(simpleRequest(ir.AliasAutoStrong), cfg, nil, nil, time.Now(), token.EstimateRequest(simpleRequest(ir.AliasAutoStrong)))
	if err != nil {
		t.Fatalf("Decide: %v", err)
	}
	if d.Model != "deepseek-v4-pro" {
		t.Errorf("价格为 0 的模型不该被按量开关拦掉，实际 %s", d.Model)
	}
}

func TestSubscriptionExhaustedPaygNeedsPricing(t *testing.T) {
	cfg := paygTestConfig()
	cfg.Routing.OnSubscriptionExhausted = config.SubscriptionExhaustedPayg
	delete(cfg.Pricing.Models, "MiniMax-M4") // 缺按量价格时不得兜底

	_, err := NewEngine().Decide(simpleRequest(ir.AliasAutoStrong), cfg, nil, denySubscriptionQuota{}, time.Now(), token.EstimateRequest(simpleRequest(ir.AliasAutoStrong)))
	if err == nil {
		t.Fatal("缺少按量价格时不应接受 payg 候选")
	}
}
