package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 上游配置文件只允许上游段；写进网关自身的段必须报错。
func TestParseUpstreamRejectsNonUpstreamSections(t *testing.T) {
	_, _, err := ParseUpstream([]byte("server:\n  addr: \"0.0.0.0:10007\"\n"), "upstream.yaml")
	if err == nil {
		t.Fatal("上游配置含 server 段时应报错")
	}
	if !strings.Contains(err.Error(), "server") {
		t.Fatalf("错误信息应点名 server 段，实际: %v", err)
	}
}

// 上游段内字段拼错要报错，与主配置同一标准。
func TestParseUpstreamRejectsUnknownField(t *testing.T) {
	_, _, err := ParseUpstream([]byte("providers:\n  deepseek:\n    base_urll: \"https://x\"\n"), "upstream.yaml")
	if err == nil {
		t.Fatal("上游配置字段拼错时应报错")
	}
}

// 基线配置：网关自身 + 一个基线模型。
const upstreamTestBase = `
server:
  addr: "127.0.0.1:10007"
  api_keys:
    - { name: generic, env: GATEWAY_API_KEY }
providers:
  deepseek:
    base_url: "https://base.example.com"
    api_key_env: BASE_KEY
models:
  - id: base-model
    provider: deepseek
    tier: light
    quality: 0.5
    capabilities: [tools]
    context_limit: 8192
pricing:
  peak_hours: "Mon-Fri 09:00-12:00,14:00-18:00 Asia/Shanghai"
  models:
    base-model: { peak: { in: 1, out: 2, cache_hit: 0 }, off: { in: 1, out: 2, cache_hit: 0 } }
routing:
  mode: complexity
  complexity:
    thresholds: { c0: 0.35, c1: 0.70 }
  fallback: [base-model]
telemetry:
  decision_log: "logs/decision.jsonl"
`

// 合并顺序：上游覆盖基线的同名条目，基线独有的条目保留；
// models 按 id 合并；运行时覆盖优先级最高。
func TestLoadLayeredMultiMergeOrder(t *testing.T) {
	dir := t.TempDir()
	basePath := filepath.Join(dir, "config.yaml")
	upstreamPath := filepath.Join(dir, "upstream.yaml")
	overridesPath := filepath.Join(dir, "overrides.yaml")

	upstream := `
providers:
  deepseek:
    base_url: "https://upstream.example.com"
models:
  - id: upstream-model
    provider: deepseek
    tier: light
    quality: 0.7
    capabilities: [tools]
    context_limit: 16384
pricing:
  models:
    upstream-model: { peak: { in: 0, out: 0, cache_hit: 0 }, off: { in: 0, out: 0, cache_hit: 0 } }
`
	overrides := `
routing:
  mode: strong_only
`
	for path, content := range map[string]string{
		basePath:      upstreamTestBase,
		upstreamPath:  upstream,
		overridesPath: overrides,
	} {
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	cfg, err := LoadLayeredMulti([]string{basePath}, []string{upstreamPath}, overridesPath)
	if err != nil {
		t.Fatalf("加载失败: %v", err)
	}
	if got := cfg.Providers["deepseek"].BaseURL; got != "https://upstream.example.com" {
		t.Fatalf("上游应覆盖基线的 base_url，实际 %q", got)
	}
	// models 按 id 合并：基线的 base-model 与上游的 upstream-model 都还在。
	ids := make([]string, 0, len(cfg.Models))
	for _, m := range cfg.Models {
		ids = append(ids, m.ID)
	}
	if len(ids) != 2 || ids[0] != "base-model" || ids[1] != "upstream-model" {
		t.Fatalf("模型池 = %v，应为 [base-model upstream-model]", ids)
	}
	// 上游模型的价格是 0（免费），基线模型的价格不受影响。
	if _, ok := cfg.Pricing.Models["base-model"]; !ok {
		t.Fatal("基线模型的定价不应被上游抹掉")
	}
	if p := cfg.Pricing.Models["upstream-model"]; p.Peak.In != 0 {
		t.Fatalf("上游模型定价 = %v", p)
	}
	// 覆盖文件优先级最高。
	if cfg.Routing.Mode != ModeStrongOnly {
		t.Fatalf("覆盖文件应生效，routing.mode = %q", cfg.Routing.Mode)
	}
	// 基线里没被上游覆盖的段要保留。
	if cfg.Server.Addr != "127.0.0.1:10007" {
		t.Fatalf("server.addr = %q", cfg.Server.Addr)
	}
	if cfg.Telemetry.DecisionLog == "" {
		t.Fatal("telemetry.decision_log 不应丢")
	}
}

// 上游里同名模型整体覆盖基线那条。
func TestLoadLayeredMultiUpstreamModelOverridesBase(t *testing.T) {
	dir := t.TempDir()
	basePath := filepath.Join(dir, "config.yaml")
	upstreamPath := filepath.Join(dir, "upstream.yaml")

	upstream := `
models:
  - id: base-model
    provider: deepseek
    tier: light
    quality: 0.9
    capabilities: [tools]
    context_limit: 65536
`
	for path, content := range map[string]string{basePath: upstreamTestBase, upstreamPath: upstream} {
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	cfg, err := LoadLayeredMulti([]string{basePath}, []string{upstreamPath}, "")
	if err != nil {
		t.Fatalf("加载失败: %v", err)
	}
	if len(cfg.Models) != 1 {
		t.Fatalf("模型数 = %d，应为 1", len(cfg.Models))
	}
	if cfg.Models[0].Quality != 0.9 || cfg.Models[0].ContextLimit != 65536 {
		t.Fatalf("上游应覆盖同名模型，实际 %+v", cfg.Models[0])
	}
}

// 没有上游文件时，等价于只读基线。
func TestLoadLayeredMultiWithoutUpstream(t *testing.T) {
	dir := t.TempDir()
	basePath := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(basePath, []byte(upstreamTestBase), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadLayeredMulti([]string{basePath}, nil, "")
	if err != nil {
		t.Fatalf("加载失败: %v", err)
	}
	if len(cfg.Models) != 1 {
		t.Fatalf("模型数 = %d", len(cfg.Models))
	}
}

// 上游文件不存在要报错，不要静默忽略。
func TestLoadLayeredMultiMissingUpstream(t *testing.T) {
	dir := t.TempDir()
	basePath := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(basePath, []byte(upstreamTestBase), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := LoadLayeredMulti([]string{basePath}, []string{filepath.Join(dir, "missing.yaml")}, "")
	if err == nil {
		t.Fatal("上游文件缺失时应报错")
	}
}

// 路径归属：上游段与非上游段要能区分。
func TestIsUpstreamPath(t *testing.T) {
	for _, p := range []string{"providers.deepseek.base_url", "models.0.quality", "pricing.models.m", "plans.p", "model_aliases.x"} {
		if !IsUpstreamPath(p) {
			t.Fatalf("%q 应属于上游段", p)
		}
	}
	for _, p := range []string{"server.addr", "routing.mode", "ui.addr", "telemetry.usage_db"} {
		if IsUpstreamPath(p) {
			t.Fatalf("%q 不应属于上游段", p)
		}
	}
}
