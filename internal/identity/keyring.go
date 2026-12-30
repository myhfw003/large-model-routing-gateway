// Package identity 负责虚拟 Key 校验与客户端身份识别。
//
// Agent 只持有网关虚拟 Key，厂商真实密钥永远不出网关。
package identity

import (
	"crypto/subtle"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/myhfw003/large-model-routing-gateway/internal/config"
)

// Client 是通过认证的客户端身份。
type Client struct {
	// Name 是配置里 api_keys[].name，用于归因与限流维度。
	Name string
}

type keyEntry struct {
	name    string
	expires time.Time // 零值表示永不过期
}

// KeyRing 持有已解析的虚拟 Key。密钥只从环境变量读取，不落配置文件、不写日志。
type KeyRing struct {
	// keys 是「密钥 -> 名称/到期时间」的映射，只在进程内存里。
	keys map[string]keyEntry
}

// NewKeyRing 按配置解析环境变量，返回密钥环与告警列表。
//
// 某个 Key 的环境变量缺失只告警、不报错（可能是该 Agent 暂未接入）；
// 但一个 Key 都没有且未显式允许匿名时返回错误，避免网关裸奔。
func NewKeyRing(cfg *config.Config, getenv func(string) string) (*KeyRing, []string, error) {
	kr := &KeyRing{keys: make(map[string]keyEntry, len(cfg.Server.APIKeys))}
	var warnings []string
	for _, decl := range cfg.Server.APIKeys {
		if decl.Name == "" || decl.Env == "" {
			warnings = append(warnings, fmt.Sprintf("server.api_keys 中存在缺少 name 或 env 的条目，已忽略"))
			continue
		}
		secret := getenv(decl.Env)
		if secret == "" {
			warnings = append(warnings, fmt.Sprintf("虚拟 Key %q 的环境变量 %s 未设置，该 Key 不可用", decl.Name, decl.Env))
			continue
		}
		entry := keyEntry{name: decl.Name}
		if strings.TrimSpace(decl.ExpiresAt) != "" {
			exp, ok := config.ParseKeyExpiry(decl.ExpiresAt)
			if !ok {
				warnings = append(warnings, fmt.Sprintf("虚拟 Key %q 的 expires_at %q 无法解析，该 Key 已忽略", decl.Name, decl.ExpiresAt))
				continue
			}
			if !time.Now().Before(exp) {
				warnings = append(warnings, fmt.Sprintf("虚拟 Key %q 已于 %s 过期，不再加载", decl.Name, exp.Format(time.RFC3339)))
				continue
			}
			entry.expires = exp
		}
		if prev, dup := kr.keys[secret]; dup {
			return nil, warnings, fmt.Errorf("虚拟 Key %q 与 %q 使用了相同的密钥值", decl.Name, prev.name)
		}
		kr.keys[secret] = entry
	}
	if len(kr.keys) == 0 && !cfg.Server.AllowAnonymous {
		return nil, warnings, fmt.Errorf("没有可用的虚拟 Key（server.api_keys 引用的环境变量均未设置）；" +
			"请设置至少一个，或显式配置 server.allow_anonymous: true")
	}
	return kr, warnings, nil
}

// Empty 判断是否没有任何可用 Key（即匿名模式）。
func (k *KeyRing) Empty() bool { return len(k.keys) == 0 }

// Lookup 按密钥查找客户端身份。比较用常量时间实现，避免时序侧信道。
func (k *KeyRing) Lookup(secret string) (Client, bool) {
	if secret == "" {
		return Client{}, false
	}
	// 遍历全部 Key 而不是直接 map 查找，让耗时与命中位置无关。
	var found Client
	ok := false
	for candidate, entry := range k.keys {
		if subtle.ConstantTimeCompare([]byte(candidate), []byte(secret)) == 1 {
			if !entry.expires.IsZero() && !time.Now().Before(entry.expires) {
				continue
			}
			found, ok = Client{Name: entry.name}, true
		}
	}
	return found, ok
}

// Names 返回已配置的 Key 名称，按字典序排列，用于启动自检打印。
func (k *KeyRing) Names() []string {
	names := make([]string, 0, len(k.keys))
	for _, e := range k.keys {
		names = append(names, e.name)
	}
	sort.Strings(names)
	return names
}

// ExtractKeys 按配置顺序收集请求里出现的认证头，返回「头名（小写）-> 密钥」。
//
// headerNames 的顺序即优先级（配置项 agents.auth_headers）。
// Authorization 只接受 Bearer 形式，其他形式忽略。
func ExtractKeys(headerNames []string, get func(string) string) map[string]string {
	out := make(map[string]string, len(headerNames))
	for _, h := range headerNames {
		v := strings.TrimSpace(get(h))
		if v == "" {
			continue
		}
		if strings.EqualFold(h, "authorization") {
			if len(v) < 7 || !strings.EqualFold(v[:7], "Bearer ") {
				continue
			}
			v = strings.TrimSpace(v[7:])
		}
		if v == "" {
			continue
		}
		out[strings.ToLower(h)] = v
	}
	return out
}

// PrimaryKey 按优先级取主密钥，并报告多个认证头的值是否冲突。
//
// 冲突时（apiKeyHelper 同时发 x-api-key 与 Authorization 且值不同）调用方应返回 401（§4.10）。
func PrimaryKey(headerNames []string, found map[string]string) (secret string, present bool, conflict bool) {
	for _, h := range headerNames {
		v, ok := found[strings.ToLower(h)]
		if !ok {
			continue
		}
		if !present {
			secret, present = v, true
			continue
		}
		if v != secret {
			conflict = true
		}
	}
	return secret, present, conflict
}
