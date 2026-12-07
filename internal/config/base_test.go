package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestSetBaseYAMLPreservesComments(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	src := `# 顶层注释
server:
  addr: "127.0.0.1:8080"   # 监听地址
routing:
  alpha: 0.62             # 路由阈值
  weights:
    quality: 0.45
`
	if err := os.WriteFile(path, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := SetBaseYAML(path, "routing.alpha", 0.75); err != nil {
		t.Fatalf("SetBaseYAML: %v", err)
	}
	data, _ := os.ReadFile(path)
	out := string(data)
	if !strings.Contains(out, "# 顶层注释") {
		t.Error("顶层注释应保留")
	}
	if !strings.Contains(out, "监听地址") || !strings.Contains(out, "路由阈值") {
		t.Errorf("行内注释应保留:\n%s", out)
	}
	if !strings.Contains(out, "alpha: 0.75") {
		t.Errorf("值未更新:\n%s", out)
	}

	var parsed map[string]any
	if err := yaml.Unmarshal(data, &parsed); err != nil {
		t.Fatalf("修改后不是合法 YAML: %v", err)
	}
}

func TestSetBaseYAMLCreatesNestedKey(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte("routing:\n  alpha: 0.5\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := SetBaseYAML(path, "routing.pin.model", "deepseek/deepseek-v4-pro"); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(path)
	out := string(data)
	if !strings.Contains(out, "pin:") || !strings.Contains(out, "deepseek/deepseek-v4-pro") {
		t.Errorf("嵌套键未创建:\n%s", out)
	}
	var parsed map[string]any
	if err := yaml.Unmarshal(data, &parsed); err != nil {
		t.Fatalf("不是合法 YAML: %v", err)
	}
}

func TestSetBaseYAMLRejectsNonMapping(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte("routing:\n  - a\n  - b\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := SetBaseYAML(path, "routing.alpha", 0.5); err == nil {
		t.Fatal("数组路径应报错")
	}
}
