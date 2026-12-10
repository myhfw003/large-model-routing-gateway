package main

import "testing"

// 监听地址绑 0.0.0.0 时，客户端片段要换成能访问的地址。
func TestClientReachableAddr(t *testing.T) {
	cases := map[string]string{
		"0.0.0.0:10007":      "127.0.0.1:10007",
		":10007":             "127.0.0.1:10007",
		"127.0.0.1:10007":    "127.0.0.1:10007",
		"192.168.1.50:10007": "192.168.1.50:10007",
	}
	for in, want := range cases {
		if got := clientReachableAddr(in); got != want {
			t.Errorf("clientReachableAddr(%q) = %q，期望 %q", in, got, want)
		}
	}
}
