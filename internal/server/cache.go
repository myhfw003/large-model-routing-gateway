package server

import (
	"log"
	"net/http"
	"time"

	"github.com/yourorg/large-model-routing-gateway/internal/cache"
	"github.com/yourorg/large-model-routing-gateway/internal/protocol/ir"
	"github.com/yourorg/large-model-routing-gateway/internal/router"
	"github.com/yourorg/large-model-routing-gateway/internal/telemetry"
)

// serveCached 直接返回 L1 缓存响应，不参与路由与额度预扣。
func (s *Server) serveCached(w http.ResponseWriter, r *http.Request, req *ir.Request, entry cache.Entry, started time.Time) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-GW-Cache", "hit")
	w.Header().Set("X-GW-Attempt", "0")
	w.Header().Set("X-GW-Decision", decisionHeader(&entry.Decision))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(entry.Body)

	s.logCacheHit(r, req, entry.Decision, started)
}

func (s *Server) logCacheHit(r *http.Request, req *ir.Request, decision router.Decision, started time.Time) {
	rec := telemetry.DecisionRecord{
		TS:             time.Now(),
		RequestID:      req.RequestID,
		Client:         clientName(r),
		Agent:          req.AgentProfile,
		Protocol:       req.Protocol,
		RequestedModel: req.ClientModel,
		Decision:       decision,
		Status:         "ok",
		CacheHit:       true,
		PrefixHash:     cache.PrefixHash(req),
		Absorbed:       req.Absorbed,
		DurationMs:     time.Since(started).Milliseconds(),
	}
	if err := s.decisions.Log(rec); err != nil {
		log.Printf("写决策日志失败: %v", err)
	}
	if s.metrics != nil {
		client := clientName(r)
		s.metrics.CacheHit(client, req.Protocol)
		s.metrics.ObserveRequest(req.Protocol, client, req.AgentProfile, decision.Model, decision.Tier,
			"ok", time.Since(started), 0)
	}
}
