package admin

import (
	"encoding/json"
	"net/http"
	"testing"
)

// status 里应带 bypass 字段，让「有多少请求绕过了自动路由」无需翻决策日志即可看到（§17.4）。
func TestAdminStatusIncludesBypass(t *testing.T) {
	h := newHarness(t)

	rec := h.request(t, http.MethodGet, "/admin/status", "admin-token", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d", rec.Code)
	}
	var st struct {
		Bypass struct {
			Available bool    `json:"available"`
			Total     float64 `json:"total"`
			ByModel   []struct {
				Model string  `json:"model"`
				Count float64 `json:"count"`
			} `json:"by_model"`
		} `json:"bypass"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil {
		t.Fatal(err)
	}
	if !st.Bypass.Available {
		t.Error("bypass 字段应标记为可用")
	}
	// 还没有任何请求时计数为 0，明细为空。
	if st.Bypass.Total != 0 {
		t.Errorf("bypass 总数 = %v，期望 0", st.Bypass.Total)
	}
	if len(st.Bypass.ByModel) != 0 {
		t.Errorf("bypass 明细 = %v，期望为空", st.Bypass.ByModel)
	}
}

// 观测到绕过之后，status 应报出总数与按模型的明细，且明细按数量倒序。
func TestAdminStatusReportsBypassCounts(t *testing.T) {
	h := newHarness(t)
	m := h.srv.deps.Metrics
	if m == nil {
		t.Fatal("测试用的服务器未配置指标")
	}
	m.AutoRouteBypassed("client-a", "agent-a", "model-x")
	m.AutoRouteBypassed("client-a", "agent-a", "model-x")
	m.AutoRouteBypassed("client-a", "agent-a", "model-y")

	rec := h.request(t, http.MethodGet, "/admin/status", "admin-token", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d", rec.Code)
	}
	var st struct {
		Bypass struct {
			Total   float64 `json:"total"`
			ByModel []struct {
				Model string  `json:"model"`
				Count float64 `json:"count"`
			} `json:"by_model"`
		} `json:"bypass"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil {
		t.Fatal(err)
	}
	if st.Bypass.Total != 3 {
		t.Errorf("bypass 总数 = %v，期望 3", st.Bypass.Total)
	}
	if len(st.Bypass.ByModel) != 2 {
		t.Fatalf("bypass 明细条数 = %d，期望 2", len(st.Bypass.ByModel))
	}
	// 数量多的排前面，便于一眼看出是哪个模型在被点名。
	if st.Bypass.ByModel[0].Model != "model-x" || st.Bypass.ByModel[0].Count != 2 {
		t.Errorf("第一条明细 = %+v，期望 model-x 计数 2", st.Bypass.ByModel[0])
	}
	if st.Bypass.ByModel[1].Model != "model-y" || st.Bypass.ByModel[1].Count != 1 {
		t.Errorf("第二条明细 = %+v，期望 model-y 计数 1", st.Bypass.ByModel[1])
	}
}
