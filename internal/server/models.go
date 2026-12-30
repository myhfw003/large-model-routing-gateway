package server

import (
	"encoding/json"
	"net/http"
	"sort"
	"strconv"
	"time"

	"github.com/myhfw003/large-model-routing-gateway/internal/config"
	"github.com/myhfw003/large-model-routing-gateway/internal/protocol/ir"
)

type modelItem struct {
	ID            string   `json:"id"`
	Object        string   `json:"object"`
	Created       int64    `json:"created"`
	OwnedBy       string   `json:"owned_by"`
	DisplayName   string   `json:"display_name,omitempty"`
	Description   string   `json:"description,omitempty"`
	Capabilities  []string `json:"capabilities,omitempty"`
	ContextWindow int      `json:"context_window,omitempty"`
	Tier          string   `json:"tier,omitempty"`
	Provider      string   `json:"provider,omitempty"`
}

// handleModels 返回模型目录：内置档位 ∪ 模型池 ∪ provider/model ∪ 别名（§4.9）。
//
// Claude Code 以 ?limit=1000 请求且 3 秒超时；这里只读内存配置，必然远低于该阈值。
func (s *Server) handleModels(w http.ResponseWriter, r *http.Request) {
	cfg := s.cfg.Get()
	created := time.Now().Unix()
	items := make([]modelItem, 0, len(cfg.Models)*2+len(cfg.ModelAliases)+3)

	// auto 的说明要跟当前路由模式一致：客户端会把这个列表直接展示给用户，
	// 写着「P0 阶段等价 auto:strong」会让人以为自动路由没生效。
	autoDesc := "自动路由：按复杂度分档挑选上游模型"
	if cfg.Routing.Mode == config.ModeStrongOnly {
		autoDesc = "自动路由：固定 strong 档（当前路由模式 strong_only）"
	}
	items = append(items,
		modelItem{ID: ir.AliasAuto, Object: "model", Created: created, OwnedBy: "gateway",
			Description: autoDesc},
		modelItem{ID: ir.AliasAutoStrong, Object: "model", Created: created, OwnedBy: "gateway",
			Description: "强制 strong 档"},
		modelItem{ID: ir.AliasAutoCheap, Object: "model", Created: created, OwnedBy: "gateway",
			Description: "后台小任务 light 档"},
	)

	for _, m := range cfg.Models {
		name := m.ID + "（" + m.Provider + "）"
		items = append(items,
			modelItem{
				ID: m.ID, Object: "model", Created: created, OwnedBy: m.Provider,
				DisplayName:   name,
				Description:   modelDescription(m.Provider, m.Tier, m.Quality),
				Capabilities:  m.Capabilities,
				ContextWindow: m.ContextLimit,
				Tier:          m.Tier, Provider: m.Provider,
			},
			modelItem{
				ID: m.Ref(), Object: "model", Created: created, OwnedBy: m.Provider,
				DisplayName:   name,
				Description:   "固定模型形式（provider/model）",
				Capabilities:  m.Capabilities,
				ContextWindow: m.ContextLimit,
				Tier:          m.Tier, Provider: m.Provider,
			},
		)
	}

	aliases := make([]string, 0, len(cfg.ModelAliases))
	for name := range cfg.ModelAliases {
		aliases = append(aliases, name)
	}
	sort.Strings(aliases)
	for _, name := range aliases {
		items = append(items, modelItem{
			ID: name, Object: "model", Created: created, OwnedBy: "gateway",
			Description: "别名 → " + cfg.ModelAliases[name],
		})
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"object": "list",
		"data":   items,
	})
}

func modelDescription(provider, tier string, quality float64) string {
	return "provider=" + provider + " tier=" + tier + " quality=" + strconv.FormatFloat(quality, 'f', 2, 64)
}

// handleHealthz 返回存活状态与上游健康摘要。
func (s *Server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"status":    "ok",
		"upstreams": s.health.Snapshot(),
	})
}

// handleReadyz 返回就绪状态：配置已加载，且所有需要官方余量同步的套餐
// 都有未过期的快照。未就绪返回 503，供负载均衡/监控探活使用。
func (s *Server) handleReadyz(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	ready, issues := s.quota.Readiness(r.Context())
	body := map[string]any{"status": "ready"}
	if !ready {
		body["status"] = "not_ready"
		body["issues"] = issues
		w.WriteHeader(http.StatusServiceUnavailable)
	}
	_ = json.NewEncoder(w).Encode(body)
}
