package identity

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/myhfw003/large-model-routing-gateway/internal/config"
)

func TestManagedStoreCreateLookupRevoke(t *testing.T) {
	path := filepath.Join(t.TempDir(), "virtual-keys.json")
	m, err := OpenManagedStore(path)
	if err != nil {
		t.Fatalf("OpenManagedStore: %v", err)
	}
	if m.ActiveCount() != 0 {
		t.Fatalf("空库 ActiveCount = %d", m.ActiveCount())
	}

	key, err := m.Create("laohu-mac", "老胡的 Mac", "")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if !strings.HasPrefix(key.Secret, managedKeyPrefix) {
		t.Errorf("密钥前缀 = %q", key.Secret)
	}
	if key.Name != "laohu-mac" {
		t.Errorf("Name = %q", key.Name)
	}

	client, ok := m.Lookup(key.Secret)
	if !ok || client.Name != "laohu-mac" {
		t.Errorf("Lookup = (%q, %v)，期望命中 laohu-mac", client.Name, ok)
	}
	if _, ok := m.Lookup("sk-wrong"); ok {
		t.Error("错误密钥不应命中")
	}

	// 文件权限必须是 0600（明文密钥）。
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("文件权限 = %o，期望 600", perm)
	}

	// 重新打开能读回同一把 Key（重启后仍可用）。
	m2, err := OpenManagedStore(path)
	if err != nil {
		t.Fatalf("重新打开: %v", err)
	}
	if client, ok := m2.Lookup(key.Secret); !ok || client.Name != "laohu-mac" {
		t.Errorf("重启后 Lookup 未命中: %q %v", client.Name, ok)
	}

	if err := m2.Revoke("laohu-mac"); err != nil {
		t.Fatalf("Revoke: %v", err)
	}
	if _, ok := m2.Lookup(key.Secret); ok {
		t.Error("撤销后不应再命中")
	}
	if err := m2.Revoke("laohu-mac"); !errors.Is(err, ErrManagedKeyNotFound) {
		t.Errorf("重复撤销 err = %v，期望 ErrManagedKeyNotFound", err)
	}
}

func TestManagedStoreRejectsBadInput(t *testing.T) {
	m, err := OpenManagedStore(filepath.Join(t.TempDir(), "keys.json"))
	if err != nil {
		t.Fatalf("OpenManagedStore: %v", err)
	}
	if _, err := m.Create("laohu-mac", "", ""); err != nil {
		t.Fatalf("首次创建失败: %v", err)
	}
	tests := []struct {
		name string
		arg  [3]string
	}{
		{"空名称", [3]string{"", "", ""}},
		{"名称含空白", [3]string{"laohu mac", "", ""}},
		{"重名", [3]string{"laohu-mac", "", ""}},
		{"过期格式错误", [3]string{"other", "", "2027/01/01"}},
		{"过期时间已过", [3]string{"other", "", "2000-01-01"}},
	}
	for _, tc := range tests {
		if _, err := m.Create(tc.arg[0], tc.arg[1], tc.arg[2]); err == nil {
			t.Errorf("%s: 期望报错", tc.name)
		}
	}
}

func TestManagedStoreExpiry(t *testing.T) {
	path := filepath.Join(t.TempDir(), "keys.json")
	m, err := OpenManagedStore(path)
	if err != nil {
		t.Fatalf("OpenManagedStore: %v", err)
	}
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.Local)
	m.now = func() time.Time { return now }

	key, err := m.Create("temp", "", "2026-12-31")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if _, ok := m.Lookup(key.Secret); !ok {
		t.Fatal("到期前应命中")
	}
	m.now = func() time.Time { return time.Date(2027, 1, 1, 0, 0, 0, 0, time.Local) }
	if _, ok := m.Lookup(key.Secret); ok {
		t.Error("到期后不应命中")
	}
	if m.ActiveCount() != 0 {
		t.Errorf("ActiveCount = %d，期望 0", m.ActiveCount())
	}
}

func TestKeyRingWithManaged(t *testing.T) {
	store, err := OpenManagedStore(filepath.Join(t.TempDir(), "keys.json"))
	if err != nil {
		t.Fatalf("OpenManagedStore: %v", err)
	}
	cfg := testConfig([]config.APIKey{{Name: "generic", Env: "GW_KEY"}}, false)
	kr, _, err := NewKeyRingWithManaged(cfg, envFrom(map[string]string{"GW_KEY": "sk-static"}), store)
	if err != nil {
		t.Fatalf("NewKeyRingWithManaged: %v", err)
	}

	key, err := kr.CreateManagedKey("laohu-mac", "", "")
	if err != nil {
		t.Fatalf("CreateManagedKey: %v", err)
	}
	if client, ok := kr.Lookup(key.Secret); !ok || client.Name != "laohu-mac" {
		t.Errorf("托管 Key 未命中: %q %v", client.Name, ok)
	}
	if client, ok := kr.Lookup("sk-static"); !ok || client.Name != "generic" {
		t.Errorf("配置 Key 失效: %q %v", client.Name, ok)
	}
	if got, want := strings.Join(kr.Names(), ","), "generic,laohu-mac"; got != want {
		t.Errorf("Names() = %q，期望 %q", got, want)
	}

	// 与配置里的 Key 重名应被拒绝。
	if _, err := kr.CreateManagedKey("generic", "", ""); err == nil {
		t.Error("与配置 Key 重名应报错")
	}
	if err := kr.RevokeManagedKey("generic"); err == nil {
		t.Error("配置里的 Key 不应能通过托管接口撤销")
	}
	if err := kr.RevokeManagedKey("laohu-mac"); err != nil {
		t.Fatalf("撤销托管 Key: %v", err)
	}
	if _, ok := kr.Lookup(key.Secret); ok {
		t.Error("撤销后不应命中")
	}
}

func TestKeyRingManagedCountsAsAvailable(t *testing.T) {
	store, err := OpenManagedStore(filepath.Join(t.TempDir(), "keys.json"))
	if err != nil {
		t.Fatalf("OpenManagedStore: %v", err)
	}
	if _, err := store.Create("laohu-mac", "", ""); err != nil {
		t.Fatalf("Create: %v", err)
	}
	// 没有任何静态 Key，但托管库里有有效 Key：应能正常构造。
	cfg := testConfig(nil, false)
	if _, _, err := NewKeyRingWithManaged(cfg, envFrom(nil), store); err != nil {
		t.Fatalf("有托管 Key 时不应报错: %v", err)
	}
}

func TestManagedStorePin(t *testing.T) {
	path := filepath.Join(t.TempDir(), "keys.json")
	m, err := OpenManagedStore(path)
	if err != nil {
		t.Fatalf("OpenManagedStore: %v", err)
	}
	if _, err := m.Create("mac-opendesign", "", ""); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := m.SetPin("mac-opendesign", "opencode/deepseek-v4-pro-oc"); err != nil {
		t.Fatalf("SetPin: %v", err)
	}
	if got := m.PinFor("mac-opendesign"); got != "opencode/deepseek-v4-pro-oc" {
		t.Errorf("PinFor = %q", got)
	}
	m2, err := OpenManagedStore(path)
	if err != nil {
		t.Fatalf("重新打开: %v", err)
	}
	if got := m2.PinFor("mac-opendesign"); got != "opencode/deepseek-v4-pro-oc" {
		t.Errorf("重启后 PinFor = %q", got)
	}
	if err := m2.SetPin("mac-opendesign", ""); err != nil {
		t.Fatalf("清除 pin: %v", err)
	}
	if got := m2.PinFor("mac-opendesign"); got != "" {
		t.Errorf("清除后 PinFor = %q", got)
	}
	if err := m2.SetPin("nope", "x"); !errors.Is(err, ErrManagedKeyNotFound) {
		t.Errorf("不存在 Key 的 SetPin err = %v", err)
	}
}
