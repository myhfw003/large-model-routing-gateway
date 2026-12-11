package config

import (
	"bytes"
	"fmt"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

// 上游厂商配置单独成文件（§9 upstream_file / --upstream）。
//
// 目的：把「谁家的模型、什么能力、多少钱」与「网关自身怎么跑」分开。
// 网关自身配置（监听地址、路由权重、缓存、遥测、协议）留在 config.yaml，
// 上游相关配置放 upstream.yaml，改上游不用翻网关配置。
//
// 上游文件只允许下面这几个顶层段，段内字段与主配置一样严格校验：
// 写错段名或字段名一律报错，不会被静默忽略。

// upstreamSections 是上游配置文件允许出现的顶层段。
var upstreamSections = map[string]bool{
	"providers":     true,
	"models":        true,
	"pricing":       true,
	"plans":         true,
	"model_aliases": true,
}

// UpstreamSections 返回上游配置允许的顶层段名称（有序）。
func UpstreamSections() []string {
	out := make([]string, 0, len(upstreamSections))
	for k := range upstreamSections {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// IsUpstreamPath 判断点号路径是否落在上游段里（providers.* / models.* / ...）。
// 用于决定 CLI 的 config set 该写主配置还是上游配置。
func IsUpstreamPath(path string) bool {
	seg := strings.TrimSpace(path)
	if i := strings.Index(seg, "."); i >= 0 {
		seg = seg[:i]
	}
	return upstreamSections[seg]
}

// UpstreamConfig 是上游配置文件的结构。
type UpstreamConfig struct {
	ModelAliases map[string]string         `yaml:"model_aliases"`
	Providers    map[string]ProviderConfig `yaml:"providers"`
	Pricing      PricingConfig             `yaml:"pricing"`
	Plans        map[string]PlanConfig     `yaml:"plans"`
	Models       []ModelConfig             `yaml:"models"`
}

// ParseUpstream 解析上游配置文件，返回用于合并的通用 map 与结构化内容。
//
// 两道校验：
//  1. 顶层段必须在白名单内——上游文件里写 server、routing 这类网关自身的段会直接报错，
//     避免「以为改了上游、其实改的是网关」的误解。
//  2. 段内字段严格解析（KnownFields）——与主配置同一标准，字段拼错会报错。
func ParseUpstream(data []byte, path string) (map[string]any, *UpstreamConfig, error) {
	raw, err := unmarshalMap(data)
	if err != nil {
		return nil, nil, fmt.Errorf("上游配置 %s: 解析 YAML: %w", path, err)
	}
	if raw == nil {
		return map[string]any{}, &UpstreamConfig{}, nil
	}
	unknown := make([]string, 0, len(raw))
	for k := range raw {
		if !upstreamSections[k] {
			unknown = append(unknown, k)
		}
	}
	if len(unknown) > 0 {
		sort.Strings(unknown)
		return nil, nil, fmt.Errorf("上游配置 %s 含非上游段：%s（只允许 %s）",
			path, strings.Join(unknown, ", "), strings.Join(UpstreamSections(), ", "))
	}

	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	var up UpstreamConfig
	if err := dec.Decode(&up); err != nil {
		return nil, nil, fmt.Errorf("上游配置 %s: 解析 YAML: %w", path, err)
	}
	return raw, &up, nil
}

// MergeUpstream 把上游配置合进基线 YAML。
//
// providers / pricing / plans / model_aliases 是映射，深度合并：同名条目上游覆盖基线，
// 基线独有的条目保留。
//
// models 是列表，按 id 合并而不是整体替换：整体替换会让基线里 routing.fallback
// 引用的模型凭空消失，配置校验直接失败。上游同 id 的模型整体覆盖基线那条。
//
// 「上游没写 models 段」与「上游写了 models: []」含义不同：前者基线模型池原样保留，
// 后者显式清空（与覆盖文件里数组整体替换的语义一致），随后校验报「models 不能为空」，
// 而不是静默保留一份用户以为已经清掉的模型池。
func MergeUpstream(base []byte, raw map[string]any, up *UpstreamConfig) ([]byte, error) {
	rest := make(map[string]any, len(raw))
	hasModels := false
	for k, v := range raw {
		if k == "models" {
			hasModels = true
			continue
		}
		rest[k] = v
	}
	merged := base
	if len(rest) > 0 {
		restYAML, err := yaml.Marshal(rest)
		if err != nil {
			return nil, err
		}
		merged, err = MergeYAML(merged, restYAML)
		if err != nil {
			return nil, err
		}
	}

	if !hasModels {
		return merged, nil
	}

	doc, err := unmarshalMap(merged)
	if err != nil {
		return nil, err
	}
	if doc == nil {
		doc = map[string]any{}
	}

	if len(up.Models) == 0 {
		// 上游显式写了空 models：清空基线模型池。
		doc["models"] = []any{}
		out, err := yaml.Marshal(doc)
		if err != nil {
			return nil, err
		}
		return out, nil
	}

	// 保留基线里模型的原始顺序，上游新增的模型追加在后面。
	existing, _ := doc["models"].([]any)
	order := make([]string, 0, len(existing)+len(up.Models))
	byID := make(map[string]any, len(up.Models))
	for i, item := range existing {
		m, ok := item.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("基线 models 列表第 %d 项不是映射", i+1)
		}
		id, ok := m["id"].(string)
		if !ok || id == "" {
			return nil, fmt.Errorf("基线 models 列表第 %d 项缺少字符串 id", i+1)
		}
		byID[id] = m
		order = append(order, id)
	}
	for _, m := range up.Models {
		node, err := modelToMap(m)
		if err != nil {
			return nil, err
		}
		if _, exists := byID[m.ID]; !exists {
			order = append(order, m.ID)
		}
		byID[m.ID] = node
	}
	list := make([]any, 0, len(order))
	for _, id := range order {
		list = append(list, byID[id])
	}
	doc["models"] = list

	out, err := yaml.Marshal(doc)
	if err != nil {
		return nil, err
	}
	return out, nil
}

// modelToMap 把一个模型条目转成通用 map，丢掉零值字段，避免把
// plan: ""、enabled: null 这类「没写」的东西写进合并结果。
func modelToMap(m ModelConfig) (map[string]any, error) {
	data, err := yaml.Marshal(m)
	if err != nil {
		return nil, err
	}
	node, err := unmarshalMap(data)
	if err != nil {
		return nil, err
	}
	for k, v := range node {
		switch {
		case v == nil:
			delete(node, k)
		case k == "plan" && v == "":
			delete(node, k)
		case k == "capabilities" && v == nil:
			delete(node, k)
		}
	}
	return node, nil
}
