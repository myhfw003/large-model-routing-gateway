package server

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"

	"github.com/myhfw003/large-model-routing-gateway/internal/config"
	"github.com/myhfw003/large-model-routing-gateway/internal/protocol/messages"
	"github.com/myhfw003/large-model-routing-gateway/internal/token"
)

// handleMessages 服务 Anthropic Messages（Claude Code / MiniMax Code）。
func (s *Server) handleMessages(w http.ResponseWriter, r *http.Request) {
	cfg := s.cfg.Get()
	if !cfg.Protocols.AnthropicMessages.Enabled {
		writeErrorFor(w, "messages", http.StatusNotFound, "not_found_error", "Messages 协议未启用", "protocol_disabled")
		return
	}
	if !checkAnthropicVersion(w, r, cfg) {
		return
	}
	body, err := readLimitedBody(w, r, cfg.Server.MaxBodyBytes)
	if err != nil {
		writeErrorFor(w, "messages", http.StatusBadRequest, "invalid_request_error", err.Error(), "invalid_request")
		return
	}
	req, err := messages.Decode(body)
	if err != nil {
		writeErrorFor(w, "messages", http.StatusBadRequest, "invalid_request_error", err.Error(), "invalid_request")
		return
	}
	if r.Header.Get("anthropic-beta") != "" {
		req.Absorbed = append(req.Absorbed, "anthropic-beta")
	}
	req.Beta = r.URL.Query().Get("beta") == "true"
	s.process(w, r, req, body, cfg)
}

// handleCountTokens 本地估算 input tokens；不调上游、不计费、不扣额度（§4.11）。
func (s *Server) handleCountTokens(w http.ResponseWriter, r *http.Request) {
	cfg := s.cfg.Get()
	if !cfg.Protocols.AnthropicMessages.Enabled {
		writeErrorFor(w, "messages", http.StatusNotFound, "not_found_error", "Messages 协议未启用", "protocol_disabled")
		return
	}
	if !checkAnthropicVersion(w, r, cfg) {
		return
	}
	body, err := readLimitedBody(w, r, cfg.Server.MaxBodyBytes)
	if err != nil {
		writeErrorFor(w, "messages", http.StatusBadRequest, "invalid_request_error", err.Error(), "invalid_request")
		return
	}
	req, err := messages.DecodeCountTokens(body)
	if err != nil {
		writeErrorFor(w, "messages", http.StatusBadRequest, "invalid_request_error", err.Error(), "invalid_request")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]int{"input_tokens": token.EstimateRequest(req)})
}

func checkAnthropicVersion(w http.ResponseWriter, r *http.Request, cfg *config.Config) bool {
	want := cfg.Protocols.AnthropicMessages.Version
	got := r.Header.Get("anthropic-version")
	if got == "" || (want != "" && got != want) {
		writeErrorFor(w, "messages", http.StatusBadRequest, "invalid_request_error",
			fmt.Sprintf("anthropic-version 不受支持：%q（期望 %q）", got, want), "invalid_request")
		return false
	}
	return true
}

func readLimitedBody(w http.ResponseWriter, r *http.Request, limit int64) ([]byte, error) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	if err != nil {
		return nil, fmt.Errorf("请求体读取失败或超过 %d 字节上限", limit)
	}
	return body, nil
}
