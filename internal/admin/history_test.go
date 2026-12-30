package admin

import (
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"testing"
)

func TestConfigHistoryAndRestore(t *testing.T) {
	h := newHarness(t)
	rec := h.request(t, http.MethodPut, "/admin/config", "admin-token",
		map[string]any{"path": "routing.alpha", "value": 0.77})
	if rec.Code != http.StatusOK {
		t.Fatalf("设置 alpha 失败: %d %s", rec.Code, rec.Body.String())
	}
	rec = h.request(t, http.MethodGet, "/admin/config/history", "admin-token", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("history 状态码 = %d body=%s", rec.Code, rec.Body.String())
	}
	var list struct {
		History []struct {
			ID string `json:"id"`
		} `json:"history"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if len(list.History) != 1 {
		t.Fatalf("应有 1 份历史快照，实际 %d: %s", len(list.History), rec.Body.String())
	}
	firstID := list.History[0].ID

	rec = h.request(t, http.MethodGet, "/admin/config/history/"+firstID, "admin-token", nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "0.77") {
		t.Fatalf("读取快照失败: %d %s", rec.Code, rec.Body.String())
	}

	rec = h.request(t, http.MethodPut, "/admin/config", "admin-token",
		map[string]any{"path": "routing.alpha", "value": 0.5})
	if rec.Code != http.StatusOK {
		t.Fatalf("设置 alpha=0.5 失败: %d %s", rec.Code, rec.Body.String())
	}
	if h.store.Get().Routing.Alpha != 0.5 {
		t.Fatalf("alpha 应为 0.5，实际 %v", h.store.Get().Routing.Alpha)
	}

	rec = h.request(t, http.MethodPost, "/admin/config/restore", "admin-token",
		map[string]any{"id": firstID})
	if rec.Code != http.StatusOK {
		t.Fatalf("恢复失败: %d %s", rec.Code, rec.Body.String())
	}
	if h.store.Get().Routing.Alpha != 0.77 {
		t.Errorf("恢复后 alpha = %v，期望 0.77", h.store.Get().Routing.Alpha)
	}
	data, _ := os.ReadFile(h.overrides)
	if !strings.Contains(string(data), "0.77") {
		t.Errorf("恢复后 overrides 内容不含 0.77: %s", data)
	}

	// 恢复动作自身也会记一份历史（与最新内容不同）。
	rec = h.request(t, http.MethodGet, "/admin/config/history", "admin-token", nil)
	_ = json.Unmarshal(rec.Body.Bytes(), &list)
	if len(list.History) != 3 {
		t.Errorf("两次设置 + 一次恢复后应有 3 份历史，实际 %d", len(list.History))
	}

	// 非法 ID 与不存在的 ID。
	rec = h.request(t, http.MethodPost, "/admin/config/restore", "admin-token",
		map[string]any{"id": "../overrides.yaml"})
	if rec.Code != http.StatusBadRequest {
		t.Errorf("路径穿越 ID 状态码 = %d，期望 400", rec.Code)
	}
	rec = h.request(t, http.MethodPost, "/admin/config/restore", "admin-token",
		map[string]any{"id": "overrides-nope.yaml"})
	if rec.Code != http.StatusNotFound {
		t.Errorf("不存在的 ID 状态码 = %d，期望 404", rec.Code)
	}
}
