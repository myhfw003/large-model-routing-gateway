package config

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"

	"gopkg.in/yaml.v3"
)

// SetBaseYAML 原地修改基线 config.yaml 的某个点号路径，保留注释与字段顺序。
// 只支持映射节点；数组请直接编辑文件（§10.2 / §10.3）。
func SetBaseYAML(path, dotted string, value any) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return fmt.Errorf("解析基线 YAML: %w", err)
	}
	if len(doc.Content) == 0 {
		doc.Content = []*yaml.Node{{Kind: yaml.MappingNode, Tag: "!!map"}}
	}
	root := doc.Content[0]
	if root.Kind != yaml.MappingNode {
		return fmt.Errorf("基线 YAML 顶层必须是映射")
	}

	segs, err := splitPath(dotted)
	if err != nil {
		return err
	}
	cur := root
	for _, seg := range segs[:len(segs)-1] {
		next, ok := mapValue(cur, seg)
		if !ok {
			next = &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
			cur.Content = append(cur.Content,
				&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: seg}, next)
		}
		if next.Kind != yaml.MappingNode {
			return fmt.Errorf("路径 %q 的 %q 不是映射", dotted, seg)
		}
		cur = next
	}

	last := segs[len(segs)-1]
	newVal := &yaml.Node{}
	if err := newVal.Encode(value); err != nil {
		return fmt.Errorf("编码值失败: %w", err)
	}
	if old, ok := mapValue(cur, last); ok {
		// 尽量保留旧值节点上的注释。
		newVal.HeadComment = old.HeadComment
		newVal.LineComment = old.LineComment
		newVal.FootComment = old.FootComment
		for i := 0; i+1 < len(cur.Content); i += 2 {
			if cur.Content[i].Value == last {
				cur.Content[i+1] = newVal
				break
			}
		}
	} else {
		cur.Content = append(cur.Content,
			&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: last}, newVal)
	}

	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(&doc); err != nil {
		return err
	}
	if err := enc.Close(); err != nil {
		return err
	}
	return writeFileAtomic(path, buf.Bytes())
}

func mapValue(m *yaml.Node, key string) (*yaml.Node, bool) {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return m.Content[i+1], true
		}
	}
	return nil, false
}

func writeFileAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".config-*.yaml")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer os.Remove(name)
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(name, path)
}
