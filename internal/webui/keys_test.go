package webui

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/myhfw003/large-model-routing-gateway/internal/config"
	"github.com/myhfw003/large-model-routing-gateway/internal/health"
	"github.com/myhfw003/large-model-routing-gateway/internal/identity"
)

func newKeyServer(t *testing.T) (*Server, *identity.ManagedStore) {
	t.Helper()
	managed, err := identity.OpenManagedStore(filepath.Join(t.TempDir(), "virtual-keys.json"))
	if err != nil {
		t.Fatalf("OpenManagedStore: %v", err)
	}
	s, err := New(Deps{
		Config:      config.NewStore(testConfig(t)),
		Usage:       &fakeUsage{available: true},
		Health:      health.New(),
		ManagedKeys: managed,
		Token:       "test-token",
		Version:     "0.0.0-test",
		Addr:        "127.0.0.1:10010",
		SessionTTL:  time.Hour,
	})
	if err != nil {
		t.Fatalf("创建看板: %v", err)
	}
	return s, managed
}

func TestDashboardIncludesKeysAndByClient(t *testing.T) {
	s, _ := newKeyServer(t)
	cookie := login(t, s, "test-token")

	req := httptest.NewRequest(http.MethodGet, "/ui/api/dashboard", nil)
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("看板状态码 = %d：%s", rec.Code, rec.Body.String())
	}
	var body struct {
		Keys  []identity.KeyInfo `json:"keys"`
		Usage struct {
			ByClient []map[string]any `json:"by_client"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("解析响应: %v", err)
	}
	if len(body.Keys) != 1 || body.Keys[0].Name != "generic" || body.Keys[0].Source != "config" {
		t.Errorf("keys = %+v，期望包含配置 Key generic", body.Keys)
	}
	if body.Usage.ByClient == nil {
		t.Error("usage 缺少 by_client")
	}
}

func TestKeyCreateAndRevokeViaUI(t *testing.T) {
	s, managed := newKeyServer(t)
	cookie := login(t, s, "test-token")

	req := httptest.NewRequest(http.MethodPost, "/ui/api/keys",
		strings.NewReader(`{"name":"laohu-mac","note":"老胡的 Mac"}`))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("创建状态码 = %d：%s", rec.Code, rec.Body.String())
	}
	var created struct {
		Name   string `json:"name"`
		Secret string `json:"secret"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("解析创建响应: %v", err)
	}
	if _, ok := managed.Lookup(created.Secret); !ok {
		t.Error("创建的 Key 未生效")
	}

	// 与配置 Key 重名应被拒
	req = httptest.NewRequest(http.MethodPost, "/ui/api/keys", strings.NewReader(`{"name":"generic"}`))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(cookie)
	rec = httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("重名状态码 = %d，期望 400", rec.Code)
	}

	// 撤销
	req = httptest.NewRequest(http.MethodDelete, "/ui/api/keys/laohu-mac", nil)
	req.AddCookie(cookie)
	rec = httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("撤销状态码 = %d：%s", rec.Code, rec.Body.String())
	}
	if _, ok := managed.Lookup(created.Secret); ok {
		t.Error("撤销后仍能命中")
	}

	// 撤销配置里的 Key 应被拒
	req = httptest.NewRequest(http.MethodDelete, "/ui/api/keys/generic", nil)
	req.AddCookie(cookie)
	rec = httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("撤销配置 Key 状态码 = %d，期望 400", rec.Code)
	}
}

func TestKeyEndpointsRequireSession(t *testing.T) {
	s, _ := newKeyServer(t)
	for _, tc := range []struct{ method, path, body string }{
		{http.MethodGet, "/ui/api/keys", ""},
		{http.MethodPost, "/ui/api/keys", `{"name":"x"}`},
		{http.MethodDelete, "/ui/api/keys/x", ""},
	} {
		req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("%s %s 未登录状态码 = %d，期望 401", tc.method, tc.path, rec.Code)
		}
	}
}

func TestKeyCreateWithoutManagedStore(t *testing.T) {
	s := newServer(t, &fakeUsage{available: true})
	cookie := login(t, s, "test-token")
	req := httptest.NewRequest(http.MethodPost, "/ui/api/keys", strings.NewReader(`{"name":"x"}`))
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusNotImplemented {
		t.Errorf("未启用托管 Key 状态码 = %d，期望 501", rec.Code)
	}
}
