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
func (s *Server) classifyIntent(ctx context.Context, req *ir.Request, cfg *config.Config) string {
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

	m, ok := s.classifierModel(cfg)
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

	temp := 0.0
	ask := &ir.Request{
		Protocol: "chat",
		Model:    m.ID,
		Messages: []ir.Message{{Role: ir.RoleUser, Parts: []ir.Part{{Kind: ir.PartText, Text: intentPrompt + task}}}},
		Params:   ir.GenParams{Temperature: &temp, MaxOutputTokens: 8},
	}
	resp, err := s.providers.Chat(callCtx, up, ask)
	if err != nil || len(resp.Messages) == 0 {
		return ""
	}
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

// classifierModel 取配置里的判档模型；没配就取第一个启用的 light 档订阅模型。
func (s *Server) classifierModel(cfg *config.Config) (config.ModelConfig, bool) {
	ref := strings.TrimSpace(cfg.Routing.Complexity.Classifier.Model)
	if ref != "" {
		if p, id, ok := config.ParseRef(ref); ok {
			return cfg.ModelByRef(p, id)
		}
		return cfg.ModelByID(ref)
	}
	for _, m := range cfg.Models {
		if m.IsEnabled() && m.Tier == config.TierLight && m.Plan != "" {
			return m, true
		}
	}
	return config.ModelConfig{}, false
}
