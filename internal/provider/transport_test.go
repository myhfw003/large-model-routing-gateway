package provider

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// ALPN 必须限定为 http/1.1。Clone 自 DefaultTransport 后只关 ForceAttemptHTTP2，
// 仍会在 ALPN 里通告 h2，服务端据此回 h2 帧、客户端按 HTTP/1.1 解析就报
// "malformed HTTP response"——MiniMax 的余量接口就栽在这。
func TestBaseTransportForcesHTTP1ALPN(t *testing.T) {
	tr := newBaseTransport()
	if tr.TLSClientConfig == nil {
		t.Fatal("TLSClientConfig 不能为空，否则 ALPN 会重新通告 h2")
	}
	if got := tr.TLSClientConfig.NextProtos; len(got) != 1 || got[0] != "http/1.1" {
		t.Fatalf("ALPN NextProtos = %v，必须严格为 [http/1.1]", got)
	}
}

// 对同时支持 h2 的服务端，transport 要能正常拿到响应（回退到 HTTP/1.x）。
func TestTransportWorksAgainstH2CapableServer(t *testing.T) {
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "ok")
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()

	tr := newBaseTransport()
	// 测试服务端是自签证书：借用 httptest 客户端自带的 RootCAs，
	// 同时保留 newBaseTransport 限定的 ALPN。
	tr.TLSClientConfig.RootCAs = srv.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs
	c := &http.Client{Transport: tr, Timeout: 5 * time.Second}
	resp, err := c.Get(srv.URL)
	if err != nil {
		t.Fatalf("请求支持 h2 的服务端失败（ALPN 未限定 http/1.1？）: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "ok" {
		t.Fatalf("响应体 = %q，期望 ok", body)
	}
	if resp.ProtoMajor != 1 {
		t.Errorf("应回退到 HTTP/1.x，实际 %s", resp.Proto)
	}
}
