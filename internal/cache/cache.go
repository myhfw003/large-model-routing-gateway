// Package cache 实现 L1 精确缓存与稳定前缀哈希（§7.2 / §8）。
//
// 缓存 key 必须包含 clientID 与 agent，避免不同用户/Agent 命中彼此结果（§4.14）。
package cache

import (
	"context"
	"time"

	"github.com/myhfw003/large-model-routing-gateway/internal/protocol/ir"
	"github.com/myhfw003/large-model-routing-gateway/internal/router"
)

// Entry 是缓存的完整响应，决策也一并保存以便回放。
type Entry struct {
	Body     []byte          `json:"body"`
	Decision router.Decision `json:"decision"`
}

// Cache 是 L1 缓存接口。
type Cache interface {
	Get(ctx context.Context, key string) (Entry, bool)
	Set(ctx context.Context, key string, entry Entry, ttl time.Duration)
}

// Key 按 clientID + agent + 规范化请求计算缓存键。
//
// 用流式摘要而不是「规范化成 JSON 再 sha256」：长会话的规范化 JSON 有 1 MB 量级，
// 序列化一次要 30ms 上下，而这是每个请求的固定开销。
// 摘要覆盖的字段见 digest.go。
func Key(clientID, agent string, req *ir.Request) string {
	return digestRequest(clientID, agent, req, true, true)
}

// PrefixHash 计算上游实际看到的前缀哈希，用于验证稳定前缀（§7）。
//
// 只包含 system + tools + messages，不含生成参数。thinking 会作为
// reasoning_content 转发上游（DeepSeek / MiniMax 的 thinking 模式要求回传），
// 所以计入哈希；cache_control 不转发，不计入；signature 不转发，也不计入。
func PrefixHash(req *ir.Request) string {
	return digestRequest("", "", req, false, false)
}
