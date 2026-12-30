package console

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestCredentialStoreLifecycle(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "admin-console.json")
	creds, initial, err := OpenCredentialStore(path)
	if err != nil {
		t.Fatalf("OpenCredentialStore: %v", err)
	}
	if creds.Username() != "admin" {
		t.Errorf("默认用户名 = %q，期望 admin", creds.Username())
	}
	if len(initial) < 16 {
		t.Errorf("初始密码过短: %q", initial)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("凭据文件权限 = %o，期望 600", perm)
	}
	if !creds.Verify("admin", initial) {
		t.Error("初始密码应校验通过")
	}
	if creds.Verify("admin", "wrong") || creds.Verify("root", initial) {
		t.Error("错误用户名或密码不应通过")
	}

	if err := creds.ChangePassword("admin", "wrong", "new-password-123"); err == nil {
		t.Error("原密码错误时不应允许修改")
	}
	if err := creds.ChangePassword("admin", initial, "short"); err == nil {
		t.Error("新密码过短时不应允许修改")
	}
	if err := creds.ChangePassword("admin", initial, "new-password-123"); err != nil {
		t.Fatalf("修改密码: %v", err)
	}
	if creds.Verify("admin", initial) {
		t.Error("旧密码修改后不应再通过")
	}

	// 重新打开：不生成新密码，且新密码有效。
	reopened, again, err := OpenCredentialStore(path)
	if err != nil {
		t.Fatalf("重新打开: %v", err)
	}
	if again != "" {
		t.Errorf("已有凭据时不应生成初始密码: %q", again)
	}
	if !reopened.Verify("admin", "new-password-123") {
		t.Error("重新打开后新密码应有效")
	}
}

type adminBackend struct {
	gotAuth string
	gotPath string
	gotQ    string
}

func newConsoleHarness(t *testing.T) (*Server, *CredentialStore, string, *adminBackend) {
	t.Helper()
	dir := t.TempDir()
	creds, initial, err := OpenCredentialStore(filepath.Join(dir, "admin-console.json"))
	if err != nil {
		t.Fatalf("OpenCredentialStore: %v", err)
	}
	backend := &adminBackend{}
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		backend.gotAuth = r.Header.Get("Authorization")
		backend.gotPath = r.URL.Path
		backend.gotQ = r.URL.RawQuery
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	t.Cleanup(api.Close)
	adminAddr := strings.TrimPrefix(api.URL, "http://")

	s, err := New(Deps{
		AdminAddr:   adminAddr,
		AdminToken:  "admin-token",
		Version:     "test",
		Credentials: creds,
		SessionTTL:  time.Hour,
		SessionFile: filepath.Join(dir, "sessions.json"),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return s, creds, initial, backend
}

func doJSON(t *testing.T, h http.Handler, method, path, body string, cookie *http.Cookie) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if cookie != nil {
		req.AddCookie(cookie)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func consoleLogin(t *testing.T, h http.Handler, user, pass string) *http.Cookie {
	t.Helper()
	data, _ := json.Marshal(map[string]string{"username": user, "password": pass})
	rec := doJSON(t, h, http.MethodPost, "/api/login", string(data), nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("登录状态码 = %d：%s", rec.Code, rec.Body.String())
	}
	for _, c := range rec.Result().Cookies() {
		if c.Name == sessionCookie {
			return c
		}
	}
	t.Fatal("登录未下发会话 cookie")
	return nil
}

func TestConsoleLoginAndAdminProxy(t *testing.T) {
	s, _, initial, backend := newConsoleHarness(t)
	h := s.Handler()

	// 未登录不能访问代理接口。
	rec := doJSON(t, h, http.MethodGet, "/api/admin/status", "", nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("未登录代理状态码 = %d，期望 401", rec.Code)
	}

	// 错误密码 401。
	rec = doJSON(t, h, http.MethodPost, "/api/login", `{"username":"admin","password":"nope"}`, nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("错误密码状态码 = %d，期望 401", rec.Code)
	}

	cookie := consoleLogin(t, h, "admin", initial)

	rec = doJSON(t, h, http.MethodGet, "/api/session", "", cookie)
	if !strings.Contains(rec.Body.String(), `"authenticated":true`) {
		t.Errorf("会话接口 = %s", rec.Body.String())
	}

	rec = doJSON(t, h, http.MethodGet, "/api/admin/status?x=1", "", cookie)
	if rec.Code != http.StatusOK {
		t.Fatalf("代理状态码 = %d：%s", rec.Code, rec.Body.String())
	}
	if backend.gotAuth != "Bearer admin-token" {
		t.Errorf("代理注入的 Authorization = %q", backend.gotAuth)
	}
	if backend.gotPath != "/admin/status" || backend.gotQ != "x=1" {
		t.Errorf("代理转发路径 = %s?%s", backend.gotPath, backend.gotQ)
	}

	// 非法路径不得代理。
	rec = doJSON(t, h, http.MethodGet, "/api/admin/../../etc/passwd", "", cookie)
	if rec.Code == http.StatusOK {
		t.Error("含 .. 的路径不应被代理")
	}
}

func TestConsolePasswordChange(t *testing.T) {
	s, creds, initial, _ := newConsoleHarness(t)
	h := s.Handler()
	cookie := consoleLogin(t, h, "admin", initial)

	rec := doJSON(t, h, http.MethodPost, "/api/password",
		`{"old_password":"wrong","new_password":"new-password-123"}`, cookie)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("旧密码错误状态码 = %d，期望 400", rec.Code)
	}
	rec = doJSON(t, h, http.MethodPost, "/api/password",
		`{"old_password":"`+initial+`","new_password":"new-password-123"}`, cookie)
	if rec.Code != http.StatusOK {
		t.Fatalf("修改密码状态码 = %d：%s", rec.Code, rec.Body.String())
	}
	if !creds.Verify("admin", "new-password-123") {
		t.Error("修改后新密码应有效")
	}
	// 旧密码不能再登录，新密码可以。
	rec = doJSON(t, h, http.MethodPost, "/api/login", `{"username":"admin","password":"`+initial+`"}`, nil)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("旧密码登录状态码 = %d，期望 401", rec.Code)
	}
	consoleLogin(t, h, "admin", "new-password-123")
}

func TestConsoleStaticAssets(t *testing.T) {
	s, _, _, _ := newConsoleHarness(t)
	h := s.Handler()
	rec := doJSON(t, h, http.MethodGet, "/", "", nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "llmgw 管理端") {
		t.Fatalf("首页状态码 = %d", rec.Code)
	}
	rec = doJSON(t, h, http.MethodGet, "/app.js", "", nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "api/admin/") {
		t.Errorf("app.js 未正常输出")
	}
}
