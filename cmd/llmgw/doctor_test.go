package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// useTempDecisionLog 把生成配置里的决策日志改到临时目录，
// 避免 go test 在包目录里留下 logs/。
func useTempDecisionLog(t *testing.T, path string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读取配置: %v", err)
	}
	replacement := fmt.Sprintf("decision_log: %q", filepath.Join(t.TempDir(), "decision.jsonl"))
	updated := strings.Replace(string(data), `decision_log: "logs/decision.jsonl"`, replacement, 1)
	if updated == string(data) {
		t.Fatal("未找到 decision_log 字段")
	}
	if err := os.WriteFile(path, []byte(updated), 0o644); err != nil {
		t.Fatalf("写入配置: %v", err)
	}
}

func TestDoctorAcceptsPartialProviderKeys(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	if _, err := runInitForTest(t, "--no-input", "--provider", "deepseek,minimax", "-o", path); err != nil {
		t.Fatalf("init: %v", err)
	}
	useTempDecisionLog(t, path)
	t.Setenv("GATEWAY_API_KEY", "sk-gw")
	t.Setenv("DEEPSEEK_API_KEY", "sk-deepseek")
	t.Setenv("MINIMAX_SUB_KEY", "")
	t.Setenv("MINIMAX_PAYG_KEY", "")
	t.Setenv("GW_ADMIN_TOKEN", "")

	if err := cmdDoctor([]string{"-c", path}); err != nil {
		t.Fatalf("配置了 DeepSeek 密钥时自检不应失败: %v", err)
	}
}

func TestDoctorFailsWithoutAnyProviderKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	if _, err := runInitForTest(t, "--no-input", "--provider", "deepseek", "-o", path); err != nil {
		t.Fatalf("init: %v", err)
	}
	useTempDecisionLog(t, path)
	t.Setenv("GATEWAY_API_KEY", "sk-gw")
	t.Setenv("DEEPSEEK_API_KEY", "")

	if err := cmdDoctor([]string{"-c", path}); err == nil {
		t.Fatal("没有任何上游密钥时自检应失败")
	}
}
