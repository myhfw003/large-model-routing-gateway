package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 补丁的核心价值：只改一项，配置文件里对同一个数组的其它修改仍然生效。
// 这是整数组覆盖做不到的——数组合并时是整体替换的。
func TestPatchAppliesToSingleElement(t *testing.T) {
	dir := t.TempDir()
	base := filepath.Join(dir, "config.yaml")
	over := filepath.Join(dir, "overrides.yaml")
	writeFile(t, base, `
server:
  addr: "127.0.0.1:10007"
  api_keys:
    - { name: generic, env: GATEWAY_API_KEY }
    - { name: claude-code, env: GW_KEY_CLAUDE }
agents:
  profiles:
    - { name: claude-code, protocol: messages }
    - { name: codex, protocol: responses }
providers:
  deepseek: { base_url: "https://api.deepseek.com", api_key_env: DEEPSEEK_API_KEY }
pricing:
  models:
    m1: { peak: { in: 1, out: 2, cache_hit: 0 }, off: { in: 1, out: 2, cache_hit: 0 } }
    m2: { peak: { in: 1, out: 2, cache_hit: 0 }, off: { in: 1, out: 2, cache_hit: 0 } }
routing:
  mode: strong_only
  complexity: { thresholds: { c0: 0.35, c1: 0.7 } }
telemetry: { decision_log: "logs/decision.jsonl" }
models:
  - { id: m1, provider: deepseek, tier: strong, quality: 0.9, capabilities: [tools], context_limit: 100000 }
  - { id: m2, provider: deepseek, tier: light, quality: 0.7, capabilities: [tools], context_limit: 100000 }
`)
	writeFile(t, over, `
patches:
  model_patches:
    - id: m2
      enabled: false
  agent_patches:
    - name: codex
      pin: deepseek/m1
  key_patches:
    - name: claude-code
      pin: deepseek/m1
`)

	cfg, err := LoadLayered(base, over)
	if err != nil {
		t.Fatalf("加载失败: %v", err)
	}
	if cfg.Models[1].IsEnabled() {
		t.Error("m2 应被补丁停用")
	}
	if !cfg.Models[0].IsEnabled() {
		t.Error("补丁不应影响其它模型")
	}
	if cfg.Models[0].Quality != 0.9 || cfg.Models[0].ContextLimit != 100000 {
		t.Errorf("补丁不应改动其它字段: %+v", cfg.Models[0])
	}
	if cfg.Agents.Profiles[1].Pin != "deepseek/m1" {
		t.Errorf("Agent 补丁未生效: %+v", cfg.Agents.Profiles[1])
	}
	if cfg.Agents.Profiles[0].Pin != "" {
		t.Errorf("Agent 补丁不应影响其它 Profile: %+v", cfg.Agents.Profiles[0])
	}
	if cfg.Server.APIKeys[1].Pin != "deepseek/m1" {
		t.Errorf("虚拟 Key 补丁未生效: %+v", cfg.Server.APIKeys[1])
	}
}

// 补丁引用了不存在的模型必须报错：拼错 id 的补丁被静默吞掉的话，
// 问题会一直查不出来。
func TestPatchUnknownModelRejected(t *testing.T) {
	dir := t.TempDir()
	base := filepath.Join(dir, "config.yaml")
	over := filepath.Join(dir, "overrides.yaml")
	writeFile(t, base, `
server: { addr: "127.0.0.1:10007" }
providers:
  deepseek: { base_url: "https://api.deepseek.com", api_key_env: DEEPSEEK_API_KEY }
pricing:
  models:
    m1: { peak: { in: 1, out: 2, cache_hit: 0 }, off: { in: 1, out: 2, cache_hit: 0 } }
    m2: { peak: { in: 1, out: 2, cache_hit: 0 }, off: { in: 1, out: 2, cache_hit: 0 } }
routing:
  mode: strong_only
  complexity: { thresholds: { c0: 0.35, c1: 0.7 } }
telemetry: { decision_log: "logs/decision.jsonl" }
models:
  - { id: m1, provider: deepseek, tier: strong, quality: 0.9, capabilities: [tools], context_limit: 100000 }
`)
	writeFile(t, over, `
patches:
  model_patches:
    - id: 不存在的模型
      enabled: false
`)
	_, err := LoadLayered(base, over)
	if err == nil {
		t.Fatal("补丁引用不存在的模型应当报错")
	}
	if !strings.Contains(err.Error(), "不存在的模型") {
		t.Errorf("错误信息应指出是哪个模型，实际: %v", err)
	}
}

// 补丁段里的字段名写错要报错（yaml 严格解析），不能静默忽略。
func TestPatchUnknownFieldRejected(t *testing.T) {
	dir := t.TempDir()
	base := filepath.Join(dir, "config.yaml")
	over := filepath.Join(dir, "overrides.yaml")
	writeFile(t, base, `
server: { addr: "127.0.0.1:10007" }
providers:
  deepseek: { base_url: "https://api.deepseek.com", api_key_env: DEEPSEEK_API_KEY }
pricing:
  models:
    m1: { peak: { in: 1, out: 2, cache_hit: 0 }, off: { in: 1, out: 2, cache_hit: 0 } }
    m2: { peak: { in: 1, out: 2, cache_hit: 0 }, off: { in: 1, out: 2, cache_hit: 0 } }
routing:
  mode: strong_only
  complexity: { thresholds: { c0: 0.35, c1: 0.7 } }
telemetry: { decision_log: "logs/decision.jsonl" }
models:
  - { id: m1, provider: deepseek, tier: strong, quality: 0.9, capabilities: [tools], context_limit: 100000 }
`)
	writeFile(t, over, `
patches:
  model_patches:
    - id: m1
      enabledd: false
`)
	if _, err := LoadLayered(base, over); err == nil {
		t.Fatal("补丁字段名写错应当报错")
	}
}

// 补丁与整数组覆盖共存：整数组先整体替换，补丁再按 id 定位生效。
func TestPatchAppliesAfterArrayOverride(t *testing.T) {
	dir := t.TempDir()
	base := filepath.Join(dir, "config.yaml")
	over := filepath.Join(dir, "overrides.yaml")
	writeFile(t, base, `
server: { addr: "127.0.0.1:10007" }
providers:
  deepseek: { base_url: "https://api.deepseek.com", api_key_env: DEEPSEEK_API_KEY }
pricing:
  models:
    m1: { peak: { in: 1, out: 2, cache_hit: 0 }, off: { in: 1, out: 2, cache_hit: 0 } }
    m2: { peak: { in: 1, out: 2, cache_hit: 0 }, off: { in: 1, out: 2, cache_hit: 0 } }
routing:
  mode: strong_only
  complexity: { thresholds: { c0: 0.35, c1: 0.7 } }
telemetry: { decision_log: "logs/decision.jsonl" }
models:
  - { id: m1, provider: deepseek, tier: strong, quality: 0.9, capabilities: [tools], context_limit: 100000 }
`)
	// 旧的整数组写法（整体替换）+ 新补丁
	writeFile(t, over, `
models:
  - { id: m1, provider: deepseek, tier: strong, quality: 0.9, capabilities: [tools], context_limit: 100000 }
patches:
  model_patches:
    - id: m1
      quality: 0.99
`)
	cfg, err := LoadLayered(base, over)
	if err != nil {
		t.Fatalf("加载失败: %v", err)
	}
	if cfg.Models[0].Quality != 0.99 {
		t.Errorf("补丁应在整数组覆盖之后生效，quality = %v", cfg.Models[0].Quality)
	}
}

// SetPatch / RemovePatch：按 id 或 name 定位补丁，写入与删除。
func TestSetAndRemovePatch(t *testing.T) {
	m := map[string]any{}
	if err := SetPatch(m, PatchSectionModels, "id", "m1", map[string]any{"enabled": false}); err != nil {
		t.Fatalf("SetPatch: %v", err)
	}
	if err := SetPatch(m, PatchSectionModels, "id", "m2", map[string]any{"enabled": true}); err != nil {
		t.Fatalf("SetPatch: %v", err)
	}
	// 同一项再写一次应更新而不是追加。
	if err := SetPatch(m, PatchSectionModels, "id", "m1", map[string]any{"quality": 0.5}); err != nil {
		t.Fatalf("SetPatch: %v", err)
	}
	list, err := patchList(m, PatchSectionModels)
	if err != nil {
		t.Fatalf("patchList: %v", err)
	}
	if len(list) != 2 {
		t.Fatalf("补丁条数 = %d，期望 2", len(list))
	}
	first, _ := list[0].(map[string]any)
	if first["enabled"] != false || first["quality"] != 0.5 {
		t.Errorf("同一条补丁应合并字段: %+v", first)
	}
	removed, err := RemovePatch(m, PatchSectionModels, "id", "m1")
	if err != nil || !removed {
		t.Fatalf("RemovePatch: removed=%v err=%v", removed, err)
	}
	list, _ = patchList(m, PatchSectionModels)
	if len(list) != 1 {
		t.Fatalf("删除后补丁条数 = %d，期望 1", len(list))
	}
	if removed, err := RemovePatch(m, PatchSectionModels, "id", "不存在"); err != nil || removed {
		t.Fatalf("删除不存在的补丁应返回 false: removed=%v err=%v", removed, err)
	}
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}
