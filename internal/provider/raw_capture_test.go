package provider

import (
	"bufio"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestRawUpstreamCapture 验证原始上游流落盘开关。
//
// 排查「模型把工具调用吐成正文文本」时，决策日志与用量明细都不含正文，
// 只看它们分不清乱码来自上游还是网关。这个开关把上游的 SSE 原文逐行留下。
func TestRawUpstreamCapture(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n")
		io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	dir := t.TempDir()
	path := filepath.Join(dir, "raw.jsonl")

	reg := newTestRegistry(t, srv.URL)
	cfg := reg.Config()
	cfg.Telemetry.RawUpstream = true
	cfg.Telemetry.RawUpstreamPath = path
	reg.SetConfig(cfg)

	req := sampleRequest()
	req.RequestID = "req-raw-1"
	up := &Upstream{Provider: "deepseek", BaseURL: srv.URL, APIKey: "sk-test", Model: "m"}
	ch, err := reg.ChatStream(t.Context(), up, req)
	if err != nil {
		t.Fatalf("ChatStream: %v", err)
	}
	for range ch {
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读取落盘文件: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) < 2 {
		t.Fatalf("落盘行数 = %d，期望至少 2 行", len(lines))
	}
	var rec struct {
		RequestID string `json:"request_id"`
		Model     string `json:"model"`
		Raw       string `json:"raw"`
	}
	if err := json.Unmarshal([]byte(lines[0]), &rec); err != nil {
		t.Fatalf("解析落盘记录: %v", err)
	}
	if rec.RequestID != "req-raw-1" || rec.Model != "m" {
		t.Errorf("落盘记录 = %+v，期望带上 request_id 与 model", rec)
	}
	if !strings.Contains(rec.Raw, "delta") {
		t.Errorf("落盘原文 = %q，期望含上游原始内容", rec.Raw)
	}
}

// TestRawUpstreamCaptureOff 验证默认不落盘。
func TestRawUpstreamCaptureOff(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n")
	}))
	defer srv.Close()

	dir := t.TempDir()
	path := filepath.Join(dir, "raw.jsonl")

	reg := newTestRegistry(t, srv.URL)
	cfg := reg.Config()
	cfg.Telemetry.RawUpstreamPath = path
	reg.SetConfig(cfg)

	req := sampleRequest()
	up := &Upstream{Provider: "deepseek", BaseURL: srv.URL, APIKey: "sk-test", Model: "m"}
	ch, err := reg.ChatStream(t.Context(), up, req)
	if err != nil {
		t.Fatalf("ChatStream: %v", err)
	}
	for range ch {
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("未开启开关时不应产生落盘文件（err=%v）", err)
	}
}

// 确认 bufio 不被本文件误引入：仅为编译期检查。
var _ = bufio.NewScanner
