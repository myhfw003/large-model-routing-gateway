package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// LoadLayered 加载「基线 config.yaml ⊕ CLI 覆盖 overrides.yaml」（§10.3）。
// overrides 不存在时等价于只读基线；校验在合并后的完整配置上执行。
func LoadLayered(basePath, overridesPath string) (*Config, error) {
	return LoadLayeredMulti([]string{basePath}, nil, overridesPath)
}

// LoadLayeredMulti 按「基线 ⊕ 上游 ⊕ 覆盖」三层加载。
//
// 上游配置（upstreamPaths）只允许 providers / models / pricing / plans / model_aliases
// 五个段，段内字段与主配置同样严格；上游段的值覆盖基线里的同名段。
// 覆盖文件（overridesPath）优先级最高，是运行时的临时调整。
func LoadLayeredMulti(basePaths, upstreamPaths []string, overridesPath string) (*Config, error) {
	var merged []byte
	var basePath string
	for i, p := range basePaths {
		data, err := os.ReadFile(p)
		if err != nil {
			return nil, fmt.Errorf("读取配置 %s: %w", p, err)
		}
		if i == 0 {
			merged = data
			basePath = p
			continue
		}
		merged, err = MergeYAML(merged, data)
		if err != nil {
			return nil, fmt.Errorf("合并配置 %s: %w", p, err)
		}
	}
	if merged == nil {
		return nil, fmt.Errorf("没有指定配置文件")
	}

	for _, p := range upstreamPaths {
		data, err := os.ReadFile(p)
		if err != nil {
			return nil, fmt.Errorf("读取上游配置 %s: %w", p, err)
		}
		raw, up, err := ParseUpstream(data, p)
		if err != nil {
			return nil, err
		}
		merged, err = MergeUpstream(merged, raw, up)
		if err != nil {
			return nil, fmt.Errorf("合并上游配置 %s: %w", p, err)
		}
	}

	if overridesPath != "" {
		overrides, err := os.ReadFile(overridesPath)
		switch {
		case err == nil:
			merged, err = MergeYAML(merged, overrides)
			if err != nil {
				return nil, fmt.Errorf("合并 overrides %s: %w", overridesPath, err)
			}
		case errors.Is(err, os.ErrNotExist):
			// 没有覆盖文件：使用基线。
		default:
			return nil, fmt.Errorf("读取 overrides %s: %w", overridesPath, err)
		}
	}
	cfg, err := parse(merged)
	if err != nil {
		return nil, fmt.Errorf("配置 %s: %w", basePath, err)
	}
	// 合并之后再做完整校验：模型池与厂商可能来自上游文件。
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("配置 %s: 校验失败:\n%w", basePath, err)
	}
	return cfg, nil
}

// MergeYAML 把 overrides 深度合并到 base 上（overrides 优先，数组整体替换）。
func MergeYAML(base, overrides []byte) ([]byte, error) {
	var b, o map[string]any
	if err := yaml.Unmarshal(base, &b); err != nil {
		return nil, err
	}
	if err := yaml.Unmarshal(overrides, &o); err != nil {
		return nil, err
	}
	if b == nil {
		b = map[string]any{}
	}
	deepMerge(b, o)
	return yaml.Marshal(b)
}

func deepMerge(dst, src map[string]any) {
	for k, v := range src {
		if sv, ok := v.(map[string]any); ok {
			if dv, ok := dst[k].(map[string]any); ok {
				deepMerge(dv, sv)
				continue
			}
			dst[k] = sv
			continue
		}
		dst[k] = v
	}
}

// ReadOverrides 读取覆盖文件为通用 map；文件不存在时返回空 map。
func ReadOverrides(path string) (map[string]any, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return map[string]any{}, nil
	}
	if err != nil {
		return nil, err
	}
	var m map[string]any
	if err := yaml.Unmarshal(data, &m); err != nil {
		return nil, fmt.Errorf("解析 overrides: %w", err)
	}
	if m == nil {
		m = map[string]any{}
	}
	return m, nil
}

// WriteOverrides 原子写入覆盖文件（临时文件 + rename）。
func WriteOverrides(path string, m map[string]any) error {
	dir := filepath.Dir(path)
	if dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	data, err := yaml.Marshal(m)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".overrides-*.yaml")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}

// SetPath 按点号路径写入 YAML 风格的值。
//
// 路径可以带数组下标，如 models.0.quality 指向 models 列表的第 0 项。
// 下标用 strconv.Atoi 解析，非数字的段一律当对象键处理。
//
// 走到数组节点时只允许继续带下标：把整个数组替换成对象会破坏配置结构
// （例如把 models 列表写成 {0: {...}}，解析时直接报类型不匹配），
// 所以这里显式拒绝并报错。
func SetPath(m map[string]any, path string, value any) error {
	segs, err := splitPath(path)
	if err != nil {
		return err
	}
	cur := m
	for i := 0; i < len(segs)-1; i++ {
		seg := segs[i]
		next, ok := cur[seg]
		if !ok || next == nil {
			child := map[string]any{}
			cur[seg] = child
			cur = child
			continue
		}
		switch node := next.(type) {
		case map[string]any:
			cur = node
		case []any:
			// 数组节点：下一段必须是下标。
			idx, err := strconv.Atoi(segs[i+1])
			if err != nil {
				return fmt.Errorf("路径 %q 的 %q 是数组，下一段必须是下标", path, seg)
			}
			if idx < 0 || idx >= len(node) {
				return fmt.Errorf("路径 %q 的下标 %d 越界（数组长度 %d）", path, idx, len(node))
			}
			elem, ok := node[idx].(map[string]any)
			if !ok {
				return fmt.Errorf("路径 %q 的第 %d 项不是对象", path, idx)
			}
			cur = elem
			// 已消费的下标段，跳过它。
			i++
		default:
			return fmt.Errorf("路径 %q 的 %q 不是对象", path, seg)
		}
	}
	last := segs[len(segs)-1]
	// 最后一段落在数组上时不能整体赋值。
	if _, ok := cur[last].([]any); ok {
		return fmt.Errorf("路径 %q 的 %q 是数组，不能整体赋值；请用下标定位元素", path, last)
	}
	cur[last] = value
	return nil
}

// DeletePath 删除点号路径上的覆盖项，返回是否存在。
func DeletePath(m map[string]any, path string) (bool, error) {
	segs, err := splitPath(path)
	if err != nil {
		return false, err
	}
	cur := m
	for _, seg := range segs[:len(segs)-1] {
		next, ok := cur[seg].(map[string]any)
		if !ok {
			return false, nil
		}
		cur = next
	}
	last := segs[len(segs)-1]
	if _, ok := cur[last]; !ok {
		return false, nil
	}
	delete(cur, last)
	return true, nil
}

// GetPath 读取通用 map 的点号路径。
func GetPath(m map[string]any, path string) (any, bool) {
	segs, err := splitPath(path)
	if err != nil {
		return nil, false
	}
	var cur any = m
	for _, seg := range segs {
		obj, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		cur, ok = obj[seg]
		if !ok {
			return nil, false
		}
	}
	return cur, true
}

// ToMap 把有效配置转成通用 map，供 /admin/config 查询。
func ToMap(c *Config) (map[string]any, error) {
	data, err := yaml.Marshal(c)
	if err != nil {
		return nil, err
	}
	var m map[string]any
	if err := yaml.Unmarshal(data, &m); err != nil {
		return nil, err
	}
	return m, nil
}

func splitPath(path string) ([]string, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return nil, fmt.Errorf("路径不能为空")
	}
	segs := strings.Split(path, ".")
	for _, s := range segs {
		if s == "" {
			return nil, fmt.Errorf("路径 %q 含空段", path)
		}
	}
	return segs, nil
}
