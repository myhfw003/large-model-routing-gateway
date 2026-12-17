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

	token, err := ensureAdminToken("GW_ADMIN_TOKEN", tokenFile, false)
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
	again, err := ensureAdminToken("GW_ADMIN_TOKEN", tokenFile, false)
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

	token, err := ensureAdminToken("GW_ADMIN_TOKEN", tokenFile, false)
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
	if err := persistAdminToken(tokenFile, "file-token", false); err != nil {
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
	if err := persistAdminToken(tokenFile, "file-token", false); err != nil {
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

// TestEnsureAdminTokenSharedMode 验证共享模式下的权限。
//
// 网关是机器级服务，本机任何用户都应当能用 llmgw 命令管理它，
// 不必 sudo：token 文件 0644、所在目录 0755。
func TestEnsureAdminTokenSharedMode(t *testing.T) {
	t.Setenv("GW_ADMIN_TOKEN", "")
	dir := t.TempDir()
	tokenFile := filepath.Join(dir, "admin-token")

	if _, err := ensureAdminToken("GW_ADMIN_TOKEN", tokenFile, true); err != nil {
		t.Fatalf("ensureAdminToken: %v", err)
	}
	info, err := os.Stat(tokenFile)
	if err != nil {
		t.Fatalf("token 文件未落盘: %v", err)
	}
	if info.Mode().Perm() != 0o644 {
		t.Errorf("共享模式 token 文件权限 = %o，期望 0644", info.Mode().Perm())
	}
	dirInfo, err := os.Stat(dir)
	if err != nil {
		t.Fatalf("token 目录: %v", err)
	}
	if dirInfo.Mode().Perm() != 0o755 {
		t.Errorf("共享模式 token 目录权限 = %o，期望 0755", dirInfo.Mode().Perm())
	}
}

// TestEnsureAdminTokenModeFollowsConfig 验证改了配置重启后权限会被校正。
func TestEnsureAdminTokenModeFollowsConfig(t *testing.T) {
	t.Setenv("GW_ADMIN_TOKEN", "")
	dir := t.TempDir()
	tokenFile := filepath.Join(dir, "admin-token")

	// 先按私有模式生成。
	if _, err := ensureAdminToken("GW_ADMIN_TOKEN", tokenFile, false); err != nil {
		t.Fatalf("ensureAdminToken: %v", err)
	}
	// 再按共享模式启动：权限应被校正，token 不变。
	token, err := ensureAdminToken("GW_ADMIN_TOKEN", tokenFile, true)
	if err != nil {
		t.Fatalf("ensureAdminToken: %v", err)
	}
	info, err := os.Stat(tokenFile)
	if err != nil {
		t.Fatalf("token 文件: %v", err)
	}
	if info.Mode().Perm() != 0o644 {
		t.Errorf("权限未被校正 = %o，期望 0644", info.Mode().Perm())
	}
	again, err := ensureAdminToken("GW_ADMIN_TOKEN", tokenFile, true)
	if err != nil {
		t.Fatalf("ensureAdminToken: %v", err)
	}
	if again != token {
		t.Errorf("token 变了：%q != %q", again, token)
	}
}
