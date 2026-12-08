package server

import (
	"net/http"

	"github.com/myhfw003/large-model-routing-gateway/internal/protocol/ir"
	"github.com/myhfw003/large-model-routing-gateway/internal/protocol/responses"
)

// handleResponses 服务 OpenAI Responses API（Codex CLI）。
func (s *Server) handleResponses(w http.ResponseWriter, r *http.Request) {
	cfg := s.cfg.Get()
	if !cfg.Protocols.Responses.Enabled {
		writeErrorFor(w, "responses", http.StatusNotFound, "not_found_error", "Responses 协议未启用", "protocol_disabled")
		return
	}
	body, err := readLimitedBody(w, r, cfg.Server.MaxBodyBytes)
	if err != nil {
		writeErrorFor(w, "responses", http.StatusBadRequest, "invalid_request_error", err.Error(), "invalid_request")
		return
	}
	decoded, err := responses.Decode(body)
	if err != nil {
		writeErrorFor(w, "responses", http.StatusBadRequest, "invalid_request_error", err.Error(), "invalid_request")
		return
	}

	if decoded.PreviousResponseID != "" {
		if s.responses == nil {
			writeErrorFor(w, "responses", http.StatusBadRequest, "invalid_request_error",
				"previous_response_id 需要会话状态存储", "previous_response_not_found")
			return
		}
		session, ok := s.responses.Get(r.Context(), clientName(r), decoded.PreviousResponseID)
		if !ok {
			// Redis/内存丢失会话时明确报错，不静默重开新会话（§4.6）。
			writeErrorFor(w, "responses", http.StatusBadRequest, "invalid_request_error",
				"previous_response_id 不存在或已过期", "previous_response_not_found")
			return
		}
		// previous_response_id 不继承 instructions，只展开历史消息。
		req := decoded.Request
		req.Messages = append(append([]ir.Message{}, session.Messages...), req.Messages...)
	}

	decoded.Request.StoreResponse = decoded.Store
	s.process(w, r, decoded.Request, body, cfg)
}
