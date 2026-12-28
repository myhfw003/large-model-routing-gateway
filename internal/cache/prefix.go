package cache

import (
	"sync"
	"time"

	"github.com/myhfw003/large-model-routing-gateway/internal/protocol/ir"
)

// 前缀稳定性校验（DESIGN §7 稳定前缀规范）。
//
// 上游使用自动前缀缓存，前缀逐字稳定是唯一可控变量。网关按会话记住上一轮的
// 前缀指纹（system、工具定义、每条历史消息各一个哈希），下一轮逐项比对：
// 只要前面任何一项变了，上游的前缀缓存就会失效。结论写入决策日志与指标，
// 用来定位「为什么缓存命中率掉了」，不影响请求本身。

// 校验结论。
const (
	PrefixFirst   = "first"   // 该会话首次出现，没有可比对的历史
	PrefixStable  = "stable"  // 与上一轮相比前缀逐字不变
	PrefixChanged = "changed" // 前缀发生变化
)

// 变化原因。
const (
	BreakSystem  = "system"  // system 变了
	BreakTools   = "tools"   // 工具定义变了（顺序、描述或参数）
	BreakHistory = "history" // 历史消息变了或变短了
	BreakTrimmed = "trimmed" // 网关裁剪上下文导致
)

// PrefixResult 是一次前缀稳定性校验的结论。
type PrefixResult struct {
	State    string // first | stable | changed
	Reason   string // changed 时的原因
	Index    int    // history 变化发生在第几条消息（从 0 起）
	Previous int    // 上一轮的消息条数
}

// Tracker 按会话记录上一轮的前缀指纹。并发安全。
//
// 会话键 = client + agent + 首条 user 消息的哈希。chat / messages 协议没有
// 会话 ID，用首条用户消息区分对话；首条消息被裁剪掉的请求由调用方标记为
// trimmed，不参与比对。
type Tracker struct {
	mu       sync.Mutex
	sessions map[string]*prefixSession
	order    []string // 按最近使用排序，最旧在前
	max      int
	ttl      time.Duration
	now      func() time.Time
}

type prefixSession struct {
	system   string
	tools    string
	messages []string
	updated  time.Time
}

// NewTracker 创建跟踪器：最多记住 256 个会话，2 小时未活跃即视为新会话。
func NewTracker() *Tracker {
	return NewTrackerWith(256, 2*time.Hour)
}

// NewTrackerWith 按指定上限与过期时间创建跟踪器。
func NewTrackerWith(max int, ttl time.Duration) *Tracker {
	if max < 1 {
		max = 1
	}
	return &Tracker{
		sessions: make(map[string]*prefixSession, max),
		max:      max,
		ttl:      ttl,
		now:      time.Now,
	}
}

// SessionKey 返回会话键：client + agent + 首条 user 消息的指纹。
//
// chat / messages 协议没有会话 ID，用首条用户消息区分对话。
// 前缀追踪与会话粘性共用这个键：同一段对话的两份状态必须落在同一个键上，
// 否则会出现「前缀判定是同一会话、粘性记到别的会话去」这种错位。
func SessionKey(client, agent string, req *ir.Request) string {
	return client + "\x00" + agent + "\x00" + sessionFingerprint(req.Messages)
}

// SessionKeyWithID 用客户端自带的会话标识（X-GW-Session / X-Conversation-ID）
// 生成会话键；两段首句相同的对话也不会撞键（参考 magpie 的原生会话头识别）。
func SessionKeyWithID(client, agent, sessionID string) string {
	return client + "\x00" + agent + "\x00id:" + sessionID
}

// sessionFingerprint 用首条 user 消息的指纹区分对话；没有 user 消息时退到首条消息。
func sessionFingerprint(msgs []ir.Message) string {
	for _, m := range msgs {
		if m.Role == ir.RoleUser {
			return hashMessage(m)
		}
	}
	if len(msgs) > 0 {
		return hashMessage(msgs[0])
	}
	return "empty"
}

// Check 比对本次请求与该会话上一轮的前缀，并把这轮记为新的基线。
//
// trimmed 为 true 表示网关裁剪了上下文：裁剪必然改变前缀，直接记为 changed/trimmed。
func (t *Tracker) Check(client, agent string, req *ir.Request, trimmed bool) PrefixResult {
	system := hashParts(req.System)
	tools := hashTools(req.Tools)
	messages := make([]string, len(req.Messages))
	for i, m := range req.Messages {
		messages[i] = hashMessage(m)
	}
	key := SessionKey(client, agent, req)
	now := t.now()

	t.mu.Lock()
	defer t.mu.Unlock()

	prev, ok := t.sessions[key]
	if ok && t.ttl > 0 && now.Sub(prev.updated) > t.ttl {
		ok = false
	}
	t.remember(key, &prefixSession{system: system, tools: tools, messages: messages, updated: now})

	switch {
	case trimmed:
		return PrefixResult{State: PrefixChanged, Reason: BreakTrimmed}
	case !ok:
		return PrefixResult{State: PrefixFirst}
	}

	if prev.system != system {
		return PrefixResult{State: PrefixChanged, Reason: BreakSystem, Previous: len(prev.messages)}
	}
	if prev.tools != tools {
		return PrefixResult{State: PrefixChanged, Reason: BreakTools, Previous: len(prev.messages)}
	}
	for i := 0; i < len(messages) && i < len(prev.messages); i++ {
		if messages[i] != prev.messages[i] {
			return PrefixResult{State: PrefixChanged, Reason: BreakHistory, Index: i, Previous: len(prev.messages)}
		}
	}
	if len(messages) < len(prev.messages) {
		return PrefixResult{State: PrefixChanged, Reason: BreakHistory, Index: len(messages), Previous: len(prev.messages)}
	}
	return PrefixResult{State: PrefixStable, Previous: len(prev.messages)}
}

// remember 写入或更新会话，并按 LRU 淘汰。
func (t *Tracker) remember(key string, s *prefixSession) {
	if _, exists := t.sessions[key]; !exists {
		t.order = append(t.order, key)
	}
	t.sessions[key] = s
	for len(t.order) > t.max {
		oldest := t.order[0]
		t.order = t.order[1:]
		delete(t.sessions, oldest)
	}
}

// Len 返回当前记住的会话数，供测试与状态展示使用。
func (t *Tracker) Len() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.sessions)
}

// 前缀追踪的逐项指纹改用流式摘要：原来每条消息都要序列化成 JSON 再哈希，
// 一段 30k 字的会话要 30ms、几百次分配，而它只是「比对上一轮有没有变」的辅助信息。

// hashParts 是 system 部分的指纹。
//
// thinking 片段不计入（它会作为 reasoning_content 单独转发，不属于稳定前缀），
// 计数也要按过滤后的份数算，否则「多了一段 thinking」会被误判成前缀变化。
func hashParts(parts []ir.Part) string {
	d := newDigest()
	d.num(countForwarded(parts))
	for _, p := range parts {
		if p.Kind == ir.PartThinking {
			continue
		}
		digestPart(d, p)
	}
	return d.sum()
}

// hashMessage 是单条消息的指纹。
func hashMessage(m ir.Message) string {
	d := newDigest()
	d.str(string(m.Role))
	d.str(m.Name)
	d.num(countForwarded(m.Parts))
	for _, p := range m.Parts {
		if p.Kind == ir.PartThinking {
			continue
		}
		digestPart(d, p)
	}
	return d.sum()
}

// countForwarded 数一算参与指纹的片段数（不含 thinking）。
func countForwarded(parts []ir.Part) int {
	n := 0
	for _, p := range parts {
		if p.Kind == ir.PartThinking {
			continue
		}
		n++
	}
	return n
}

// hashTools 是工具定义的指纹。
func hashTools(tools []ir.Tool) string {
	d := newDigest()
	d.num(len(tools))
	for _, t := range tools {
		d.str(t.Name)
		d.str(t.Description)
		d.bytes(canonicalJSONBytes(t.Parameters))
	}
	return d.sum()
}
