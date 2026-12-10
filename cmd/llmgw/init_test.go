package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/myhfw003/large-model-routing-gateway/internal/config"
)

func runInitForTest(t *testing.T, args ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	err := runInit(args, strings.NewReader(""), &out)
	return out.String(), err
}

func loadGenerated(t *testing.T, path string) *config.Config {
	t.Helper()
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatalf("生成配置无法加载: %v", err)
	}
	return cfg
}

func TestInitDeepSeekOnly(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	if _, err := runInitForTest(t, "--no-input", "--provider", "deepseek", "-o", path); err != nil {
		t.Fatalf("init: %v", err)
	}
	cfg := loadGenerated(t, path)

	if _, ok := cfg.Providers["deepseek"]; !ok {
		t.Fatal("缺少 deepseek provider")
	}
	if len(cfg.Models) != 2 {
		t.Fatalf("模型数 = %d，期望 2", len(cfg.Models))
	}
	if _, ok := cfg.Pricing.Models["deepseek-v4-pro"]; !ok {
		t.Fatal("缺少 deepseek-v4-pro 定价")
	}
	if len(cfg.Routing.Fallback) != 1 || cfg.Routing.Fallback[0] != "deepseek-v4-pro" {
		t.Fatalf("fallback = %v", cfg.Routing.Fallback)
	}
	if cfg.Server.Addr != "127.0.0.1:10007" {
		t.Fatalf("server.addr = %q", cfg.Server.Addr)
	}
	if cfg.Admin.Addr != "127.0.0.1:10008" {
		t.Fatalf("admin.addr = %q", cfg.Admin.Addr)
	}
}

func TestInitMiniMaxSubscriptionUsesPlan(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	if _, err := runInitForTest(t, "--no-input", "--provider", "minimax", "-o", path); err != nil {
		t.Fatalf("init: %v", err)
	}
	cfg := loadGenerated(t, path)

	for _, m := range cfg.Models {
		if m.Plan != "minimax_tokenplan_max" {
			t.Fatalf("模型 %s 的 plan = %q", m.ID, m.Plan)
		}
	}
	if _, ok := cfg.Plans["minimax_tokenplan_max"]; !ok {
		t.Fatal("缺少订阅套餐")
	}
	if len(cfg.Pricing.Models) != 0 {
		t.Fatalf("订阅模式不应配置按量价格: %v", cfg.Pricing.Models)
	}
}

func TestInitMiniMaxPaygUsesPricing(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	if _, err := runInitForTest(t, "--no-input", "--provider", "minimax", "--minimax-mode", "payg", "-o", path); err != nil {
		t.Fatalf("init: %v", err)
	}
	cfg := loadGenerated(t, path)

	if len(cfg.Plans) != 0 {
		t.Fatalf("按量模式不应配置订阅套餐: %v", cfg.Plans)
	}
	for _, m := range cfg.Models {
		if m.Plan != "" {
			t.Fatalf("按量模型 %s 不应有 plan", m.ID)
		}
		if _, ok := cfg.Pricing.Models[m.ID]; !ok {
			t.Fatalf("按量模型 %s 缺少定价", m.ID)
		}
	}
	if cfg.Providers["minimax"].APIKeyEnv != "MINIMAX_API_KEY" {
		t.Fatalf("按量密钥环境变量 = %q", cfg.Providers["minimax"].APIKeyEnv)
	}
}

func TestInitBothProviders(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	if _, err := runInitForTest(t, "--no-input", "--provider", "deepseek,minimax", "-o", path); err != nil {
		t.Fatalf("init: %v", err)
	}
	cfg := loadGenerated(t, path)

	if len(cfg.Models) != 4 {
		t.Fatalf("模型数 = %d，期望 4", len(cfg.Models))
	}
	if len(cfg.Routing.Fallback) != 2 {
		t.Fatalf("fallback = %v", cfg.Routing.Fallback)
	}
	// 订阅模型排在前，优先消耗套餐额度。
	if cfg.Routing.Fallback[0] != "MiniMax-M4" {
		t.Fatalf("fallback 首选 = %q", cfg.Routing.Fallback[0])
	}
}

func TestInitCustomProvider(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	_, err := runInitForTest(t, "--no-input", "--provider", "custom",
		"--custom-name", "myvendor",
		"--custom-base-url", "https://api.example.com/v1",
		"--custom-model", "my-model",
		"--custom-key-env", "MY_API_KEY",
		"-o", path)
	if err != nil {
		t.Fatalf("init: %v", err)
	}
	cfg := loadGenerated(t, path)
	if _, ok := cfg.Providers["myvendor"]; !ok {
		t.Fatal("缺少自定义 provider")
	}
	if len(cfg.Models) != 1 || cfg.Models[0].ID != "my-model" {
		t.Fatalf("models = %v", cfg.Models)
	}
	if cfg.Routing.Fallback[0] != "my-model" {
		t.Fatalf("fallback = %v", cfg.Routing.Fallback)
	}
}

func TestInitLightOnlyCustomRejected(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	_, err := runInitForTest(t, "--no-input", "--provider", "custom",
		"--custom-name", "myvendor",
		"--custom-base-url", "https://api.example.com/v1",
		"--custom-model", "my-model",
		"--custom-key-env", "MY_API_KEY",
		"--custom-tier", "light",
		"-o", path)
	if err == nil || !strings.Contains(err.Error(), "strong") {
		t.Fatalf("期望 strong 档缺失错误，实际 %v", err)
	}
	if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
		t.Fatal("失败时不应写出配置文件")
	}
}

func TestInitRefusesOverwriteWithoutForce(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	if _, err := runInitForTest(t, "--no-input", "--provider", "deepseek", "-o", path); err != nil {
		t.Fatalf("首次 init: %v", err)
	}
	_, err := runInitForTest(t, "--no-input", "--provider", "minimax", "-o", path)
	if err == nil || !strings.Contains(err.Error(), "--force") {
		t.Fatalf("期望覆盖保护错误，实际 %v", err)
	}

	if _, err := runInitForTest(t, "--no-input", "--provider", "minimax", "-o", path, "--force"); err != nil {
		t.Fatalf("--force init: %v", err)
	}
	backups, _ := filepath.Glob(path + ".bak-*")
	if len(backups) != 1 {
		t.Fatalf("备份文件数 = %d，期望 1", len(backups))
	}
	cfg := loadGenerated(t, path)
	if len(cfg.Models) != 2 || cfg.Models[0].Provider != "minimax" {
		t.Fatalf("覆盖后配置不是 minimax: %v", cfg.Models)
	}
}

func TestInitPrintDoesNotWriteFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	out, err := runInitForTest(t, "--no-input", "--provider", "deepseek", "-o", path, "--print")
	if err != nil {
		t.Fatalf("init --print: %v", err)
	}
	if !strings.Contains(out, "server:") {
		t.Fatalf("--print 未输出配置: %q", out[:min(len(out), 80)])
	}
	if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
		t.Fatal("--print 不应写文件")
	}
}

func TestInitUnknownProvider(t *testing.T) {
	_, err := runInitForTest(t, "--no-input", "--provider", "nope", "--print")
	if err == nil || !strings.Contains(err.Error(), "未知厂商") {
		t.Fatalf("期望未知厂商错误，实际 %v", err)
	}
}

func TestInitNonInteractiveRequiresProvider(t *testing.T) {
	_, err := runInitForTest(t, "--no-input", "--print")
	if err == nil || !strings.Contains(err.Error(), "--provider") {
		t.Fatalf("期望提示 --provider，实际 %v", err)
	}
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// init 生成的输出里要直接给出一把可用的网关虚拟 Key：
// 它不是上游凭据，是网关自己发的，让用户自己编一把纯属多余步骤。
func TestInitPrintsGeneratedGatewayKey(t *testing.T) {
	t.Setenv("GATEWAY_API_KEY", "")
	path := filepath.Join(t.TempDir(), "config.yaml")
	out, err := runInitForTest(t, "--no-input", "--provider", "deepseek", "-o", path)
	if err != nil {
		t.Fatalf("init: %v", err)
	}
	line := ""
	for _, l := range strings.Split(out, "\n") {
		if strings.Contains(l, "export GATEWAY_API_KEY=") {
			line = l
			break
		}
	}
	if line == "" {
		t.Fatalf("输出里没有 GATEWAY_API_KEY 行:\n%s", out)
	}
	key := strings.TrimSpace(strings.SplitN(strings.SplitN(line, "GATEWAY_API_KEY=", 2)[1], " ", 2)[0])
	if len(key) != 32 {
		t.Fatalf("生成的虚拟 Key 长度 = %d，期望 32（%q）", len(key), line)
	}
	if strings.Contains(key, "<") {
		t.Fatalf("仍是占位符而不是真 Key: %q", line)
	}

	// 用户已显式设置时不能覆盖成随机值，否则会把现有客户端凭据弄丢。
	t.Setenv("GATEWAY_API_KEY", "user-provided-key")
	out2, err := runInitForTest(t, "--no-input", "--provider", "deepseek", "-o", filepath.Join(t.TempDir(), "c2.yaml"))
	if err != nil {
		t.Fatalf("init: %v", err)
	}
	for _, l := range strings.Split(out2, "\n") {
		if strings.Contains(l, "export GATEWAY_API_KEY=") && strings.Contains(l, "已生成") {
			t.Fatalf("用户已设置 Key 时不应再生成一把:\n%s", l)
		}
	}
}
