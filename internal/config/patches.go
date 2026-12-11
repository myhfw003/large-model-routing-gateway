package config

import (
	"fmt"
	"strings"
)

// 补丁（patches）：按身份定位的运行时覆盖。
//
// 为什么需要它：overrides 文件与配置合并时，数组是**整体替换**的（映射才逐键深合并）。
// 于是 CLI 想改一个模型的 enabled，只能把当前生效的整个 models 数组写进 overrides；
// 那之后，配置文件里对同一个数组的修改（加模型、调能力声明、轮换虚拟 Key）
// 就全部不再生效，而且没有任何提示——「改了配置不生效」是最难自查的一类问题。
//
// 补丁把「改一项」和「保留其余」分开：
//
//	# overrides.yaml
//	model_patches:
//	  - id: deepseek-v4-pro
//	    enabled: false
//	agent_patches:
//	  - name: claude-code
//	    pin: zai-org/GLM-5.3-Flash
//	key_patches:
//	  - name: generic
//	    pin: zai-org/GLM-5.3-Flash
//
// 补丁只写要改的字段，其余字段沿用基线与上游文件里的值。
// 删掉一条补丁即恢复基线（不需要「反向补丁」）。

// PatchesConfig 是按身份定位的补丁集合。
//
// 补丁通常写在覆盖文件（overrides.yaml）里；写在主配置里也能生效，
// 但那里的值会被覆盖文件的同名段整体替换。
type PatchesConfig struct {
	Models []ModelPatch `yaml:"model_patches"`
	Agents []AgentPatch `yaml:"agent_patches"`
	Keys   []KeyPatch   `yaml:"key_patches"`
}

// ModelPatch 是单个模型的补丁。字段都是可选的，只有写了的才覆盖。
type ModelPatch struct {
	ID           string   `yaml:"id"`
	Enabled      *bool    `yaml:"enabled,omitempty"`
	Tier         string   `yaml:"tier,omitempty"`
	Quality      *float64 `yaml:"quality,omitempty"`
	Capabilities []string `yaml:"capabilities,omitempty"`
	ContextLimit *int     `yaml:"context_limit,omitempty"`
	MaxOutput    *int     `yaml:"max_output,omitempty"`
}

// AgentPatch 是单个 Agent Profile 的补丁。
type AgentPatch struct {
	Name string `yaml:"name"`
	Pin  string `yaml:"pin,omitempty"`
}

// KeyPatch 是单把虚拟 Key 的补丁。
type KeyPatch struct {
	Name string `yaml:"name"`
	Pin  string `yaml:"pin,omitempty"`
}

// applyPatches 把补丁应用到配置上。必须在 Validate 之前调用：
// 补丁改的就是最终生效的值，校验要对最终值做。
//
// 补丁引用了不存在的模型/Agent/Key 时直接报错，不静默忽略——
// 拼错 id 的补丁如果被静默吞掉，问题会一直查不出来。
func (c *Config) applyPatches() error {
	for _, p := range c.Patches.Models {
		idx := -1
		for i, m := range c.Models {
			if m.ID == p.ID {
				idx = i
				break
			}
		}
		if idx < 0 {
			return fmt.Errorf("model_patches 引用了不存在的模型 %q", p.ID)
		}
		m := &c.Models[idx]
		if p.Enabled != nil {
			m.Enabled = p.Enabled
		}
		if p.Tier != "" {
			m.Tier = p.Tier
		}
		if p.Quality != nil {
			m.Quality = *p.Quality
		}
		if p.Capabilities != nil {
			m.Capabilities = p.Capabilities
		}
		if p.ContextLimit != nil {
			m.ContextLimit = *p.ContextLimit
		}
		if p.MaxOutput != nil {
			m.MaxOutput = *p.MaxOutput
		}
	}
	for _, p := range c.Patches.Agents {
		idx := -1
		for i, a := range c.Agents.Profiles {
			if a.Name == p.Name {
				idx = i
				break
			}
		}
		if idx < 0 {
			return fmt.Errorf("agent_patches 引用了不存在的 Agent Profile %q", p.Name)
		}
		c.Agents.Profiles[idx].Pin = p.Pin
	}
	for _, p := range c.Patches.Keys {
		idx := -1
		for i, k := range c.Server.APIKeys {
			if k.Name == p.Name {
				idx = i
				break
			}
		}
		if idx < 0 {
			return fmt.Errorf("key_patches 引用了不存在的虚拟 Key %q", p.Name)
		}
		c.Server.APIKeys[idx].Pin = p.Pin
	}
	return nil
}

// 补丁段与它作用的目标路径的对应关系。
// 用于 config diff 判断某项差异是不是由补丁造成的。
var patchTargets = map[string]string{
	"models":          PatchSectionModels,
	"agents.profiles": PatchSectionAgents,
	"server.api_keys": PatchSectionKeys,
}

// PatchSectionFor 返回作用于某个配置路径的补丁段名；没有对应补丁段时返回空串。
func PatchSectionFor(path string) string { return patchTargets[path] }

// 补丁段在覆盖文件里的位置。
const (
	PatchSectionModels = "patches.model_patches"
	PatchSectionAgents = "patches.agent_patches"
	PatchSectionKeys   = "patches.key_patches"
)

// SetPatch 在覆盖文件的补丁段里按 keyField 定位元素并写入 fields。
//
// 定位不到就追加一条。fields 里的键直接写到补丁元素上，
// 调用方负责只用合法字段名（写入前由 yaml 的严格解析兜底）。
func SetPatch(m map[string]any, section, keyField, key string, fields map[string]any) error {
	list, err := patchList(m, section)
	if err != nil {
		return err
	}
	for _, raw := range list {
		elem, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if s, _ := elem[keyField].(string); s == key {
			for k, v := range fields {
				elem[k] = v
			}
			return nil
		}
	}
	elem := map[string]any{keyField: key}
	for k, v := range fields {
		elem[k] = v
	}
	cur, leaf, err := patchParent(m, section)
	if err != nil {
		return err
	}
	cur[leaf] = append(list, elem)
	return nil
}

// RemovePatch 从覆盖文件的补丁段里删掉指定元素，返回是否找到。
func RemovePatch(m map[string]any, section, keyField, key string) (bool, error) {
	list, err := patchList(m, section)
	if err != nil {
		return false, err
	}
	out := make([]any, 0, len(list))
	found := false
	for _, raw := range list {
		elem, ok := raw.(map[string]any)
		if ok {
			if s, _ := elem[keyField].(string); s == key {
				found = true
				continue
			}
		}
		out = append(out, raw)
	}
	if !found {
		return false, nil
	}
	cur, leaf, err := patchParent(m, section)
	if err != nil {
		return false, err
	}
	cur[leaf] = out
	return true, nil
}

// patchList 取出补丁段当前的元素列表（不存在时返回空列表）。
func patchList(m map[string]any, section string) ([]any, error) {
	segs := strings.Split(section, ".")
	cur := m
	// 只走到父级：最后一段是列表本身。
	for _, seg := range segs[:len(segs)-1] {
		next, ok := cur[seg].(map[string]any)
		if !ok {
			return nil, nil
		}
		cur = next
	}
	raw, ok := cur[segs[len(segs)-1]]
	if !ok {
		return nil, nil
	}
	list, ok := raw.([]any)
	if !ok {
		return nil, fmt.Errorf("补丁段 %s 不是列表", section)
	}
	return list, nil
}

// patchParent 定位补丁段的父映射，并创建缺失的中间层。
func patchParent(m map[string]any, section string) (map[string]any, string, error) {
	segs := strings.Split(section, ".")
	cur := m
	for _, seg := range segs[:len(segs)-1] {
		next, ok := cur[seg].(map[string]any)
		if !ok {
			next = map[string]any{}
			cur[seg] = next
		}
		cur = next
	}
	return cur, segs[len(segs)-1], nil
}
