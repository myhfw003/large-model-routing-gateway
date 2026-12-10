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
	// 环境变量命中时也应镜像到文件，保证 CLI 侧无需设置环境变量即可读取。
	data, err := os.ReadFile(tokenFile)
	if err != nil {
		t.Fatalf("环境变量命中时应镜像到 token 文件: %v", err)
	}
	if got := strings.TrimSpace(string(data)); got != "env-token" {
		t.Errorf("镜像内容 = %q，期望 env-token", got)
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
	// 隔离用户级 token 文件，否则回退逻辑会读到开发机上真实存在的那份。
	t.Setenv("HOME", t.TempDir())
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

// 系统路径的 token 文件读不到时，回退到用户级那份。
func TestReadAdminTokenFallsBackToUserFile(t *testing.T) {
	t.Setenv("GW_ADMIN_TOKEN", "")
	home := t.TempDir()
	t.Setenv("HOME", home)

	// 系统路径那份：存在但当前用户读不到（权限不足）。
	sysDir := t.TempDir()
	sysToken := filepath.Join(sysDir, "admin-token")
	if err := os.WriteFile(sysToken, []byte("sys-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(sysDir, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(sysDir, 0o700) })

	// 用户级那份：管理员自己能读。
	userDir := filepath.Join(home, ".llmgw")
	if err := os.MkdirAll(userDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(userDir, "admin-token"), []byte("user-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	token, err := readAdminToken("GW_ADMIN_TOKEN", sysToken)
	if err != nil {
		t.Fatalf("应回退到用户级 token 文件: %v", err)
	}
	if token != "user-token" {
		t.Fatalf("token = %q，期望 user-token", token)
	}
}
