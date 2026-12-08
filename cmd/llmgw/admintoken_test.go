package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestEnsureAdminTokenGeneratesAndPersists(t *testing.T) {
	t.Setenv("GW_ADMIN_TOKEN", "")
	tokenFile := filepath.Join(t.TempDir(), "admin-token")

	token, err := ensureAdminToken("GW_ADMIN_TOKEN", tokenFile)
	if err != nil {
		t.Fatalf("ensureAdminToken: %v", err)
	}
	if len(token) < 32 {
		t.Fatalf("token 过短: %q", token)
	}

	info, err := os.Stat(tokenFile)
	if err != nil {
		t.Fatalf("token 文件未落盘: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("token 文件权限 = %o，期望 0600", info.Mode().Perm())
	}

	// 二次调用应复用已落盘的 token，而不是重新生成。
	again, err := ensureAdminToken("GW_ADMIN_TOKEN", tokenFile)
	if err != nil {
		t.Fatalf("二次 ensureAdminToken: %v", err)
	}
	if again != token {
		t.Errorf("token 不一致：%q != %q", again, token)
	}
}

func TestEnsureAdminTokenPrefersEnv(t *testing.T) {
	t.Setenv("GW_ADMIN_TOKEN", "env-token")
	tokenFile := filepath.Join(t.TempDir(), "admin-token")

	token, err := ensureAdminToken("GW_ADMIN_TOKEN", tokenFile)
	if err != nil {
		t.Fatalf("ensureAdminToken: %v", err)
	}
	if token != "env-token" {
		t.Errorf("token = %q，期望 env-token", token)
	}
	if _, err := os.Stat(tokenFile); !os.IsNotExist(err) {
		t.Errorf("环境变量已提供时不应写 token 文件")
	}
}

func TestReadAdminTokenFromFile(t *testing.T) {
	t.Setenv("GW_ADMIN_TOKEN", "")
	tokenFile := filepath.Join(t.TempDir(), "admin-token")
	if err := persistAdminToken(tokenFile, "file-token"); err != nil {
		t.Fatalf("persistAdminToken: %v", err)
	}

	token, err := readAdminToken("GW_ADMIN_TOKEN", tokenFile)
	if err != nil {
		t.Fatalf("readAdminToken: %v", err)
	}
	if token != "file-token" {
		t.Errorf("token = %q，期望 file-token", token)
	}
}

func TestReadAdminTokenPrefersEnv(t *testing.T) {
	t.Setenv("GW_ADMIN_TOKEN", "env-token")
	tokenFile := filepath.Join(t.TempDir(), "admin-token")
	if err := persistAdminToken(tokenFile, "file-token"); err != nil {
		t.Fatalf("persistAdminToken: %v", err)
	}

	token, err := readAdminToken("GW_ADMIN_TOKEN", tokenFile)
	if err != nil {
		t.Fatalf("readAdminToken: %v", err)
	}
	if token != "env-token" {
		t.Errorf("token = %q，期望 env-token", token)
	}
}

func TestReadAdminTokenMissing(t *testing.T) {
	t.Setenv("GW_ADMIN_TOKEN", "")
	tokenFile := filepath.Join(t.TempDir(), "does-not-exist")

	_, err := readAdminToken("GW_ADMIN_TOKEN", tokenFile)
	ee, ok := err.(*exitError)
	if !ok {
		t.Fatalf("错误类型 = %T，期望 *exitError", err)
	}
	if ee.Code != 3 {
		t.Errorf("退出码 = %d，期望 3", ee.Code)
	}
	if !strings.Contains(ee.Msg, "llmgw serve") {
		t.Errorf("错误信息应提示启动 serve：%s", ee.Msg)
	}
}
