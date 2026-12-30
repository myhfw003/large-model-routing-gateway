package identity

import (
	"strings"
	"testing"
	"time"

	"github.com/myhfw003/large-model-routing-gateway/internal/config"
)

func testConfig(keys []config.APIKey, allowAnonymous bool) *config.Config {
	return &config.Config{
		Server: config.ServerConfig{
			Addr:           "127.0.0.1:8080",
			AllowAnonymous: allowAnonymous,
			APIKeys:        keys,
		},
	}
}

func envFrom(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func TestKeyRingLookup(t *testing.T) {
	cfg := testConfig([]config.APIKey{
		{Name: "claude-code", Env: "GW_KEY_CLAUDE"},
		{Name: "codex", Env: "GW_KEY_CODEX"},
	}, false)
	env := map[string]string{"GW_KEY_CLAUDE": "sk-cc", "GW_KEY_CODEX": "sk-cx"}

	kr, warnings, err := NewKeyRing(cfg, envFrom(env))
	if err != nil {
		t.Fatalf("NewKeyRing() 报错: %v", err)
	}
	if len(warnings) != 0 {
		t.Errorf("不应有告警，实际: %v", warnings)
	}

	tests := []struct {
		secret   string
		wantName string
		wantOK   bool
	}{
		{"sk-cc", "claude-code", true},
		{"sk-cx", "codex", true},
		{"sk-wrong", "", false},
		{"", "", false},
		{"sk-cc ", "", false}, // 不做隐式裁剪，避免歧义
	}
	for _, tc := range tests {
		client, ok := kr.Lookup(tc.secret)
		if ok != tc.wantOK || client.Name != tc.wantName {
			t.Errorf("Lookup(%q) = (%q, %v), 期望 (%q, %v)", tc.secret, client.Name, ok, tc.wantName, tc.wantOK)
		}
	}

	if got, want := strings.Join(kr.Names(), ","), "claude-code,codex"; got != want {
		t.Errorf("Names() = %q, 期望 %q", got, want)
	}
}

func TestKeyRingMissingEnvIsWarning(t *testing.T) {
	cfg := testConfig([]config.APIKey{
		{Name: "claude-code", Env: "GW_KEY_CLAUDE"},
		{Name: "codex", Env: "GW_KEY_CODEX"},
	}, false)

	kr, warnings, err := NewKeyRing(cfg, envFrom(map[string]string{"GW_KEY_CLAUDE": "sk-cc"}))
	if err != nil {
		t.Fatalf("NewKeyRing() 报错: %v", err)
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "GW_KEY_CODEX") {
		t.Errorf("应有一条指向 GW_KEY_CODEX 的告警，实际: %v", warnings)
	}
	if _, ok := kr.Lookup("sk-cx"); ok {
		t.Error("未设置环境变量的 Key 不应可用")
	}
}

func TestKeyRingAllowsEmptyStartup(t *testing.T) {
	cfg := testConfig([]config.APIKey{{Name: "generic", Env: "GATEWAY_API_KEY"}}, false)

	// 没有任何可用 Key 也能构造：网关照常启动，业务面由认证中间件拒绝。
	kr, _, err := NewKeyRing(cfg, envFrom(nil))
	if err != nil {
		t.Fatalf("空密钥环不应阻止启动: %v", err)
	}
	if !kr.Empty() {
		t.Error("没有任何可用 Key 时 Empty() 应为 true")
	}
	if _, ok := kr.Lookup("anything"); ok {
		t.Error("空密钥环不应命中任何 Key")
	}
}

func TestKeyRingAnonymousMode(t *testing.T) {
	cfg := testConfig(nil, true)

	kr, _, err := NewKeyRing(cfg, envFrom(nil))
	if err != nil {
		t.Fatalf("匿名模式下不应报错: %v", err)
	}
	if !kr.Empty() {
		t.Error("匿名模式下 KeyRing 应为空")
	}
}

func TestKeyRingRejectsDuplicateSecret(t *testing.T) {
	cfg := testConfig([]config.APIKey{
		{Name: "a", Env: "KEY_A"},
		{Name: "b", Env: "KEY_B"},
	}, false)

	_, _, err := NewKeyRing(cfg, envFrom(map[string]string{"KEY_A": "same", "KEY_B": "same"}))
	if err == nil {
		t.Fatal("两个 Key 使用相同密钥时应当报错")
	}
}

func TestExtractKeysAndPrimary(t *testing.T) {
	headers := []string{"x-api-key", "authorization"}

	tests := []struct {
		name        string
		given       map[string]string
		wantSecret  string
		wantPresent bool
		wantConfl   bool
	}{
		{
			name:        "只有 x-api-key",
			given:       map[string]string{"x-api-key": "sk-1"},
			wantSecret:  "sk-1",
			wantPresent: true,
		},
		{
			name:        "只有 Bearer",
			given:       map[string]string{"authorization": "Bearer sk-2"},
			wantSecret:  "sk-2",
			wantPresent: true,
		},
		{
			name:        "小写 bearer 也接受",
			given:       map[string]string{"authorization": "bearer sk-3"},
			wantSecret:  "sk-3",
			wantPresent: true,
		},
		{
			name:        "两者一致",
			given:       map[string]string{"x-api-key": "sk-4", "authorization": "Bearer sk-4"},
			wantSecret:  "sk-4",
			wantPresent: true,
		},
		{
			name:        "两者不一致时以 x-api-key 为准并报告冲突",
			given:       map[string]string{"x-api-key": "sk-5", "authorization": "Bearer sk-6"},
			wantSecret:  "sk-5",
			wantPresent: true,
			wantConfl:   true,
		},
		{
			name:  "没有认证头",
			given: map[string]string{},
		},
		{
			name:  "非 Bearer 的 Authorization 被忽略",
			given: map[string]string{"authorization": "Basic abc"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			get := func(h string) string { return tc.given[h] }
			found := ExtractKeys(headers, get)
			secret, present, conflict := PrimaryKey(headers, found)

			if secret != tc.wantSecret || present != tc.wantPresent || conflict != tc.wantConfl {
				t.Errorf("PrimaryKey() = (%q, %v, %v), 期望 (%q, %v, %v)",
					secret, present, conflict, tc.wantSecret, tc.wantPresent, tc.wantConfl)
			}
		})
	}
}

func TestKeyRingSkipsExpiredAndRejectsAfterExpiry(t *testing.T) {
	cfg := &config.Config{Server: config.ServerConfig{APIKeys: []config.APIKey{
		{Name: "old", Env: "K_OLD", ExpiresAt: "2020-01-01"},
		{Name: "soon", Env: "K_SOON", ExpiresAt: time.Now().Add(time.Second).Format(time.RFC3339)},
	}}}
	kr, warnings, err := NewKeyRing(cfg, envFrom(map[string]string{"K_OLD": "sk-old", "K_SOON": "sk-soon"}))
	if err != nil {
		t.Fatalf("NewKeyRing: %v", err)
	}
	if len(warnings) == 0 {
		t.Error("过期 Key 应产生告警")
	}
	if _, ok := kr.Lookup("sk-old"); ok {
		t.Error("已过期的 Key 不应可用")
	}
	if _, ok := kr.Lookup("sk-soon"); !ok {
		t.Error("未到期的 Key 应可用")
	}
	time.Sleep(1100 * time.Millisecond)
	if _, ok := kr.Lookup("sk-soon"); ok {
		t.Error("运行中到期的 Key 应立即失效")
	}
}
