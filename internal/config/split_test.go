package config

import (
	"strings"
	"testing"
)

const splitTestConfig = `
server:
  addr: "127.0.0.1:10008"
  api_keys:
    - { name: generic, env: GATEWAY_API_KEY }
admin:
  addr: "127.0.0.1:10007"
  token_env: GW_ADMIN_TOKEN
  token_file: "/home/u/.llmgw/admin-token"
  overrides_file: "data/overrides.yaml"
  audit_log: "logs/admin-audit.jsonl"
ui:
  addr: ":10010"
  session_ttl: 12h
providers:
  deepseek:
    base_url: "https://api.deepseek.com"
    api_key_env: DEEPSEEK_API_KEY
pricing:
  peak_hours: "Mon-Fri 09:00-12:00 Asia/Shanghai"
  models:
    m: { peak: { in: 1, out: 2, cache_hit: 0 }, off: { in: 1, out: 2, cache_hit: 0 } }
models:
  - id: m
    provider: deepseek
    tier: light
    quality: 0.8
    capabilities: [tools]
    context_limit: 1000000
routing:
  mode: complexity
  complexity:
    thresholds: { c0: 0.35, c1: 0.70 }
  fallback: [m]
telemetry:
  decision_log: "logs/decision.jsonl"
  shadow_log: "logs/shadow.jsonl"
  usage_db: "data/usage.db"
`

func TestSplitForDeploy(t *testing.T) {
	cfg := mustParse(t, splitTestConfig)

	confYAML, upstreamYAML, err := SplitForDeploy(cfg, SplitOptions{
		ServerAddr: "0.0.0.0:10007",
		AdminAddr:  "127.0.0.1:10008",
		UIAddr:     "0.0.0.0:10009",
		StateDir:   "/var/lib/llmgw",
		LogDir:     "/var/log/llmgw",
	})
	if err != nil {
		t.Fatalf("拆分失败: %v", err)
	}

	confText := string(confYAML)
	upText := string(upstreamYAML)

	// 主配置不该再有上游那五段。
	for _, section := range []string{"providers:", "models:", "pricing:", "plans:", "model_aliases:"} {
		if strings.Contains(confText, "\n"+section) {
			t.Fatalf("主配置不该含上游段 %q：\n%s", section, confText)
		}
	}
	// 上游配置该有那五段里的三段（这份配置没写 plans）。
	for _, section := range []string{"providers:", "models:", "pricing:"} {
		if !strings.Contains(upText, section) {
			t.Fatalf("上游配置缺 %q：\n%s", section, upText)
		}
	}

	// 端口改写。
	for _, want := range []string{"0.0.0.0:10007", "127.0.0.1:10008", "0.0.0.0:10009"} {
		if !strings.Contains(confText, want) {
			t.Fatalf("主配置缺监听地址 %q：\n%s", want, confText)
		}
	}
	// 路径改写：家目录与相对路径都不该残留。
	for _, want := range []string{
		"/var/lib/llmgw/admin-token",
		"/var/lib/llmgw/overrides.yaml",
		"/var/lib/llmgw/usage.db",
		"/var/log/llmgw/decision.jsonl",
		"/var/log/llmgw/shadow.jsonl",
		"/var/log/llmgw/admin-audit.jsonl",
	} {
		if !strings.Contains(confText, want) {
			t.Fatalf("主配置缺路径 %q：\n%s", want, confText)
		}
	}
	if strings.Contains(confText, "/home/u/") || strings.Contains(confText, `"data/`) {
		t.Fatalf("主配置还有家目录或相对路径：\n%s", confText)
	}

	// 时长必须写成 "30s" 这类字符串，不能是纳秒数字。
	if !strings.Contains(confText, "session_ttl: 12h") {
		t.Fatalf("时长序列化不对：\n%s", confText)
	}
	if strings.Contains(confText, "session_ttl: 43200000000000") {
		t.Fatalf("时长被写成了纳秒数字：\n%s", confText)
	}
}

// 拆出来的两份配置要能被网关自己读回去。
func TestSplitForDeployRoundTrip(t *testing.T) {
	cfg := mustParse(t, splitTestConfig)
	confYAML, upstreamYAML, err := SplitForDeploy(cfg, SplitOptions{
		ServerAddr: "0.0.0.0:10007",
		AdminAddr:  "127.0.0.1:10008",
		UIAddr:     "0.0.0.0:10009",
		StateDir:   "/var/lib/llmgw",
		LogDir:     "/var/log/llmgw",
	})
	if err != nil {
		t.Fatalf("拆分失败: %v", err)
	}

	// 上游文件单独解析：只允许上游段。
	if _, _, err := ParseUpstream(upstreamYAML, "upstream.yaml"); err != nil {
		t.Fatalf("上游配置解析失败: %v", err)
	}
	// 主配置单独解析：跳过模型池检查。
	if _, err := parse(confYAML); err != nil {
		t.Fatalf("主配置解析失败: %v", err)
	}
	// 合并后要能通过完整校验。
	merged, err := MergeYAML(confYAML, upstreamYAML)
	if err != nil {
		t.Fatalf("合并失败: %v", err)
	}
	full, err := parse(merged)
	if err != nil {
		t.Fatalf("合并配置解析失败: %v", err)
	}
	if err := full.Validate(); err != nil {
		t.Fatalf("合并配置校验失败: %v", err)
	}
	if len(full.Models) != 1 || full.Models[0].ID != "m" {
		t.Fatalf("模型数 = %d", len(full.Models))
	}
}
