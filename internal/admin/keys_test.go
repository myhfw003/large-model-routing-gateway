package admin

import (
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"testing"
)

func TestAdminKeyLifecycle(t *testing.T) {
	h := newHarness(t)

	// 创建
	rec := h.request(t, http.MethodPost, "/admin/keys", "admin-token", map[string]any{
		"name": "laohu-mac", "note": "老胡的 Mac",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("创建状态码 = %d，期望 201：%s", rec.Code, rec.Body.String())
	}
	var created struct {
		Name   string `json:"name"`
		Secret string `json:"secret"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("解析创建响应: %v", err)
	}
	if !strings.HasPrefix(created.Secret, "sk-gw-") {
		t.Errorf("secret = %q，期望 sk-gw- 前缀", created.Secret)
	}

	// 列表能同时看到配置 Key 与托管 Key
	rec = h.request(t, http.MethodGet, "/admin/keys", "admin-token", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("列表状态码 = %d", rec.Code)
	}
	var list struct {
		Keys []struct {
			Name   string `json:"name"`
			Source string `json:"source"`
			Secret string `json:"secret"`
		} `json:"keys"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatalf("解析列表: %v", err)
	}
	sources := map[string]string{}
	for _, k := range list.Keys {
		sources[k.Name] = k.Source
	}
	if sources["generic"] != "config" || sources["laohu-mac"] != "managed" {
		t.Errorf("列表来源不符: %v", sources)
	}

	// 重名（配置里已有 generic）应被拒
	rec = h.request(t, http.MethodPost, "/admin/keys", "admin-token", map[string]any{"name": "generic"})
	if rec.Code != http.StatusBadRequest {
		t.Errorf("与配置 Key 重名状态码 = %d，期望 400", rec.Code)
	}

	// 撤销配置里的 Key 应被拒
	rec = h.request(t, http.MethodDelete, "/admin/keys/generic", "admin-token", nil)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("撤销配置 Key 状态码 = %d，期望 400", rec.Code)
	}

	// 撤销不存在
	rec = h.request(t, http.MethodDelete, "/admin/keys/nope", "admin-token", nil)
	if rec.Code != http.StatusNotFound {
		t.Errorf("撤销不存在 Key 状态码 = %d，期望 404", rec.Code)
	}

	// 撤销托管 Key
	rec = h.request(t, http.MethodDelete, "/admin/keys/laohu-mac", "admin-token", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("撤销状态码 = %d，期望 200：%s", rec.Code, rec.Body.String())
	}
	if _, ok := h.managed.Lookup(created.Secret); ok {
		t.Error("撤销后密钥仍然有效")
	}

	// 审计日志有记录
	data, err := os.ReadFile(h.auditPath)
	if err != nil {
		t.Fatalf("读审计日志: %v", err)
	}
	if !strings.Contains(string(data), "key create") || !strings.Contains(string(data), "key revoke") {
		t.Errorf("审计日志缺少 Key 操作记录")
	}
}

// 固定模型要支持管理端创建的托管 Key：pin 写进 server.key_file，立即生效。
func TestAdminPinManagedKey(t *testing.T) {
	h := newHarness(t)
	rec := h.request(t, http.MethodPost, "/admin/keys", "admin-token", map[string]any{"name": "mac-opendesign"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("创建托管 Key 状态码 = %d：%s", rec.Code, rec.Body.String())
	}
	rec = h.request(t, http.MethodPut, "/admin/pin", "admin-token",
		map[string]any{"scope": "client:mac-opendesign", "model": "deepseek/model-b"})
	if rec.Code != http.StatusOK {
		t.Fatalf("托管 Key pin 状态码 = %d：%s", rec.Code, rec.Body.String())
	}
	if got := h.managed.PinFor("mac-opendesign"); got != "deepseek/model-b" {
		t.Errorf("托管 Key pin = %q，期望 deepseek/model-b", got)
	}
	rec = h.request(t, http.MethodGet, "/admin/pin", "admin-token", nil)
	var pins struct {
		Clients map[string]string `json:"clients"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &pins)
	if pins.Clients["mac-opendesign"] != "deepseek/model-b" {
		t.Errorf("pin 列表未显示托管 Key: %v", pins.Clients)
	}
	rec = h.request(t, http.MethodDelete, "/admin/pin?scope=client:mac-opendesign", "admin-token", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("取消 pin 状态码 = %d：%s", rec.Code, rec.Body.String())
	}
	if got := h.managed.PinFor("mac-opendesign"); got != "" {
		t.Errorf("取消后托管 Key pin 仍为 %q", got)
	}
	// 不存在的 Key 仍然报错。
	rec = h.request(t, http.MethodPut, "/admin/pin", "admin-token",
		map[string]any{"scope": "client:no-such", "model": "deepseek/model-b"})
	if rec.Code != http.StatusBadRequest {
		t.Errorf("不存在 Key 的 pin 状态码 = %d，期望 400", rec.Code)
	}
}
