package webui

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/myhfw003/large-model-routing-gateway/internal/config"
	"github.com/myhfw003/large-model-routing-gateway/internal/health"
)

// newServerWithSessionFile 建一个带会话存档路径的看板。
func newServerWithSessionFile(t *testing.T, sessionFile string) *Server {
	t.Helper()
	s, err := New(Deps{
		Config:      config.NewStore(testConfig(t)),
		Health:      health.New(),
		Token:       "test-token",
		Version:     "0.0.0-test",
		Addr:        "127.0.0.1:10010",
		SessionTTL:  time.Hour,
		SessionFile: sessionFile,
	})
	if err != nil {
		t.Fatalf("创建看板: %v", err)
	}
	return s
}

// 会话表落盘后，重启（换一个新的 Server 实例）不该把登录状态弄丢：
// 这正是「看板老是弹令牌框」的主因——升级、改配置、崩溃恢复都会重启。
func TestSessionSurvivesRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ui-sessions.json")

	first := newServerWithSessionFile(t, path)
	cookie := login(t, first, "test-token")

	// 模拟重启：新建一个实例，共用同一个存档文件。
	second := newServerWithSessionFile(t, path)

	req := httptest.NewRequest(http.MethodGet, "/ui/api/session", nil)
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	second.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 %d，期望 200：%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"authenticated":true`) {
		t.Fatalf("重启后会话应仍然有效，实际: %s", rec.Body.String())
	}
}

// 存档文件里存的是会话凭据，权限必须只给本人。
func TestSessionFileIsOwnerOnly(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ui-sessions.json")
	s := newServerWithSessionFile(t, path)
	login(t, s, "test-token")

	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("会话存档未生成: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("会话存档权限 = %o，期望 600", perm)
	}
}

// 退出登录要真正作废会话：存档里不能再留着它。
func TestLogoutRemovesSessionFromArchive(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ui-sessions.json")
	s := newServerWithSessionFile(t, path)
	cookie := login(t, s, "test-token")

	req := httptest.NewRequest(http.MethodPost, "/ui/api/logout", nil)
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("退出状态码 %d，期望 200", rec.Code)
	}

	// 换一个实例读同一个存档：这个会话应当已经不在里面了。
	second := newServerWithSessionFile(t, path)
	req2 := httptest.NewRequest(http.MethodGet, "/ui/api/session", nil)
	req2.AddCookie(cookie)
	rec2 := httptest.NewRecorder()
	second.Handler().ServeHTTP(rec2, req2)
	if strings.Contains(rec2.Body.String(), `"authenticated":true`) {
		t.Fatalf("退出后的会话不应再有效: %s", rec2.Body.String())
	}
}

// 剩余时间不足一半时自动续期：一直在用的会话不会过期。
func TestSessionRenewsWhenPastHalfTTL(t *testing.T) {
	s := newSessionStore(100*time.Millisecond, "")
	sid := s.create()

	time.Sleep(60 * time.Millisecond)
	renewed, ok := s.valid(sid)
	if !ok {
		t.Fatal("会话应仍然有效")
	}
	if !renewed {
		t.Error("剩余时间不足一半时应续期")
	}
}
