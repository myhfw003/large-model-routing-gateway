package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"sync"
	"time"

	"github.com/myhfw003/large-model-routing-gateway/internal/config"
	"github.com/myhfw003/large-model-routing-gateway/internal/protocol/ir"
	"github.com/myhfw003/large-model-routing-gateway/internal/router"
	"github.com/myhfw003/large-model-routing-gateway/internal/token"
)

// 意图分类器（§5.2，参考 magpie 的 intent classifier）：启用后由一个小模型读当前
// 任务文本给档位（simple / standard / complex），取代关键词打分。
//
// 同一条任务文本在 agent 循环里会重复出现几十轮，所以按文本哈希缓存判档结果，
// 一个任务只调一次模型；指令过期（agent 在执行旧指令）时不调用，直接判 standard。

const intentPrompt = `你是任务复杂度分类器。读下面这条用户任务，只回答一个英文词，不要解释：
simple：简单问答、解释概念、翻译、改写、例行内容生成
standard：需要读改代码或多步操作，但不涉及复杂设计或系统性问题
complex：需要架构设计、算法推导、系统性排查（调试/性能/并发）、大规模重构
用户任务：
`

type intentEntry struct {
	hint string
	at   time.Time
}

const (
	intentCacheTTL = time.Hour
	intentCacheMax = 2000
)

// intentCache 是进程内的判档缓存（文本哈希 → 档位）。
type intentCache struct {
	mu sync.Mutex
	m  map[string]intentEntry
}

func (c *intentCache) get(key string, now time.Time) (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.m[key]
	if !ok || now.Sub(e.at) > intentCacheTTL {
		return "", false
	}
	return e.hint, true
}

func (c *intentCache) put(key, hint string, now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.m == nil {
		c.m = make(map[string]intentEntry)
	}
	if len(c.m) >= intentCacheMax {
		// 简单淘汰：清掉一半（过期优先），进程内小缓存够用。
		n := 0
		for k, e := range c.m {
			if now.Sub(e.at) > intentCacheTTL {
				delete(c.m, k)
				continue
			}
			n++
			if n%2 == 0 {
				delete(c.m, k)
			}
		}
	}
	c.m[key] = intentEntry{hint: hint, at: now}
}

// classifyIntent 返回当前任务的档位提示（simple / standard / complex）。
// 返回空串表示不用分类器（未启用、取不到任务文本或调用失败），走原来的打分。
//
// 旁路调用（参考 magpie 的旁路小模型约定）：显式关闭思考（模型声明了可控
// thinking 时）、跳过没有额度/不健康的模型，并把这次调用的用量与成本记进
// 决策日志（kind=classifier）、用量库与预算，不再是一笔看不见的消耗。
func (s *Server) classifyIntent(ctx context.Context, client, agent string, req *ir.Request, cfg *config.Config) string {
	cc := cfg.Routing.Complexity.Classifier
	if !cc.Enabled {
		return ""
	}
	task := strings.TrimSpace(router.CurrentTaskText(req))
	if task == "" {
		return ""
	}
	// 指令过期：agent 在执行旧指令，不调模型，直接按执行回合处理。
	if router.InstructionStale(req, cfg.Routing.Complexity.StaleTurns()) {
		return "standard"
	}
	sum := sha256.Sum256([]byte(task))
	key := hex.EncodeToString(sum[:])
	if hint, ok := s.intentCache.get(key, time.Now()); ok {
		return hint
	}

	temp := 0.0
	ask := &ir.Request{
		Protocol: "chat",
		Model:    "classifier",
		// 上游要求会话标识头（如 OpenCode 的 X-Opencode-Session）时，旁路调用也得带上，
		// 否则上游直接 400 MissingSessionID，分类器静默失效。
		SessionID: "llmgw-classifier",
		Messages:  []ir.Message{{Role: ir.RoleUser, Parts: []ir.Part{{Kind: ir.PartText, Text: intentPrompt + task}}}},
		Params:    ir.GenParams{Temperature: &temp, MaxOutputTokens: 8},
	}
	now := time.Now()
	m, ok := s.pickClassifierModel(cfg, token.EstimateRequest(ask), now)
	if !ok {
		return ""
	}
	up, err := s.providers.UpstreamFor(m, m.Plan != "")
	if err != nil {
		return ""
	}
	timeout := cc.Timeout.Std()
	if timeout <= 0 {
		timeout = config.DefaultClassifierTimeout.Std()
	}
	callCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	// 能关思考的模型显式关掉：分类只要一个词，思考纯属浪费（magpie 旁路模型默认关）。
	thinkingOff := canDisableThinking(m)
	if thinkingOff {
		up.Thinking = config.ThinkingDisabled
	}
	t0 := time.Now()
	resp, err := s.providers.Chat(callCtx, up, ask)
	if err != nil && thinkingOff && callCtx.Err() == nil {
		// 模型拒绝关闭思考（例如强制思考的模型）：按模型原配置再试一次。
		if up2, err2 := s.providers.UpstreamFor(m, m.Plan != ""); err2 == nil {
			// 不干预思考：不发 thinking 字段，用模型自己的默认行为。
			up2.Thinking = ""
			resp, err = s.providers.Chat(callCtx, up2, ask)
			if err == nil {
				thinkingOff = false
			}
		}
	}
	if err != nil || len(resp.Messages) == 0 {
		return ""
	}
	s.recordSideCall(client, agent, m, resp.Usage, t0, "classifier")
	var b strings.Builder
	for _, p := range resp.Messages[0].Parts {
		if p.Kind == ir.PartText {
			b.WriteString(p.Text)
		}
	}
	hint := parseIntent(strings.ToLower(b.String()))
	if hint == "" {
		return ""
	}
	s.intentCache.put(key, hint, time.Now())
	return hint
}

// parseIntent 从模型输出里取档位；认不出来返回空串（回退到关键词打分）。
func parseIntent(out string) string {
	switch {
	case strings.Contains(out, "complex"):
		return "complex"
	case strings.Contains(out, "simple"):
		return "simple"
	case strings.Contains(out, "standard"):
		return "standard"
	}
	return ""
}

// canDisableThinking 判断模型配置是否允许网关显式关闭思考。
//
// 只对「网关控制 thinking」的模型生效：auto / disabled / adaptive 都可关；
// 省略（不改上游）与 enabled（强制开）不行——例如强制思考的 MiniMax-M4 /
// M3.1-Flash 收到 disabled 会被上游 400 拒绝。
func canDisableThinking(m config.ModelConfig) bool {
	switch m.Thinking {
	case config.ThinkingAuto, config.ThinkingDisabled, config.ThinkingAdaptive:
		return true
	}
	return false
}

// classifierCandidates 返回分类器可选模型：配置指定的模型最优先，其余启用的
// light 档订阅模型随后；其中能关思考的排在强制思考的前面。
func classifierCandidates(cfg *config.Config) []config.ModelConfig {
	cc := cfg.Routing.Complexity.Classifier
	var out []config.ModelConfig
	seen := map[string]bool{}
	add := func(m config.ModelConfig) {
		if seen[m.Ref()] {
			return
		}
		seen[m.Ref()] = true
		out = append(out, m)
	}
	if ref := strings.TrimSpace(cc.Model); ref != "" {
		var m config.ModelConfig
		var ok bool
		if p, id, isRef := config.ParseRef(ref); isRef {
			m, ok = cfg.ModelByRef(p, id)
		} else {
			m, ok = cfg.ModelByID(ref)
		}
		if ok && m.IsEnabled() {
			add(m)
		}
	}
	var controllable, forced []config.ModelConfig
	for _, m := range cfg.Models {
		if !m.IsEnabled() || m.Tier != config.TierLight || m.Plan == "" {
			continue
		}
		if canDisableThinking(m) {
			controllable = append(controllable, m)
		} else {
			forced = append(forced, m)
		}
	}
	for _, m := range controllable {
		add(m)
	}
	for _, m := range forced {
		add(m)
	}
	return out
}

// pickClassifierModel 选第一个健康、额度允许的分类器模型。
func (s *Server) pickClassifierModel(cfg *config.Config, estTokens int, now time.Time) (config.ModelConfig, bool) {
	for _, m := range classifierCandidates(cfg) {
		if s.health != nil && !s.health.Healthy(m.ID, now) {
			continue
		}
		if s.quota != nil && m.Plan != "" {
			if ok, _ := s.quota.Allowed(m, estTokens, now); !ok {
				continue
			}
		}
		return m, true
	}
	return config.ModelConfig{}, false
}
