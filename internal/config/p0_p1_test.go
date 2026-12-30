package config

import (
	"strings"
	"testing"
	"time"
)

func TestP0P1Defaults(t *testing.T) {
	cfg := mustParse(t, validConfig)
	if got := cfg.Server.ShutdownTimeout.Std(); got != 60*time.Second {
		t.Errorf("shutdown_timeout 默认 = %v，期望 60s", got)
	}
	if cfg.Server.AuthFailLimit != 20 {
		t.Errorf("auth_fail_limit 默认 = %d，期望 20", cfg.Server.AuthFailLimit)
	}
	if got := cfg.Server.AuthFailWindow.Std(); got != time.Minute {
		t.Errorf("auth_fail_window 默认 = %v，期望 1m", got)
	}
	if got := cfg.Routing.Retry.EffectiveSameModelRetries(); got != 1 {
		t.Errorf("same_model_retries 默认 = %d，期望 1", got)
	}
	if got := cfg.Routing.Retry.BaseBackoff.Std(); got != 500*time.Millisecond {
		t.Errorf("retry.base_backoff 默认 = %v", got)
	}
	if got := cfg.Routing.Retry.MaxWait.Std(); got != 8*time.Second {
		t.Errorf("retry.max_wait 默认 = %v", got)
	}
	if cfg.Routing.Retry.Jitter != 0.2 {
		t.Errorf("retry.jitter 默认 = %v", cfg.Routing.Retry.Jitter)
	}
}

func TestAlertsDefaultsAndValidation(t *testing.T) {
	withAlerts := strings.Replace(validConfig, "telemetry:", `alerts:
  webhook_url: https://example.com/hook
telemetry:`, 1)
	cfg := mustParse(t, withAlerts)
	if got := cfg.Alerts.MinInterval.Std(); got != 5*time.Minute {
		t.Errorf("alerts.min_interval 默认 = %v，期望 5m", got)
	}
	if cfg.Alerts.QuotaLowPct != 20 {
		t.Errorf("alerts.quota_low_pct 默认 = %v，期望 20", cfg.Alerts.QuotaLowPct)
	}
	if got := cfg.Alerts.Timeout.Std(); got != 5*time.Second {
		t.Errorf("alerts.timeout 默认 = %v，期望 5s", got)
	}
	// 没配 webhook 时不套用默认，保持关闭。
	plain := mustParse(t, validConfig)
	if plain.Alerts.QuotaLowPct != 0 || plain.Alerts.WebhookURL != "" {
		t.Errorf("未配置 webhook 时 alerts 应保持零值: %+v", plain.Alerts)
	}

	_, err := Parse([]byte(strings.Replace(validConfig, "telemetry:", `alerts:
  webhook_url: ftp://bad
telemetry:`, 1)))
	if err == nil {
		t.Error("非 http(s) webhook_url 应校验失败")
	}
}

func TestRetryAndKeyValidation(t *testing.T) {
	badRetry := strings.Replace(validConfig, "  fallback: [deepseek-flash]", `  retry:
    same_model_retries: -1
    jitter: 2
  fallback: [deepseek-flash]`, 1)
	if _, err := Parse([]byte(badRetry)); err == nil {
		t.Error("非法 retry 配置应校验失败")
	}

	badExpiry := strings.Replace(validConfig,
		"- { name: generic, env: GATEWAY_API_KEY }",
		"- { name: generic, env: GATEWAY_API_KEY, expires_at: tomorrow }", 1)
	if _, err := Parse([]byte(badExpiry)); err == nil {
		t.Error("非法 expires_at 应校验失败")
	}
	goodExpiry := strings.Replace(validConfig,
		"- { name: generic, env: GATEWAY_API_KEY }",
		"- { name: generic, env: GATEWAY_API_KEY, expires_at: 2030-01-02 }", 1)
	if _, err := Parse([]byte(goodExpiry)); err != nil {
		t.Errorf("合法 expires_at 不应失败: %v", err)
	}
}

func TestL2SemanticEnabledRejected(t *testing.T) {
	src := strings.Replace(validConfig, "telemetry:", `cache:
  l2_semantic:
    enabled: true
telemetry:`, 1)
	if _, err := Parse([]byte(src)); err == nil {
		t.Error("启用未实现的 l2_semantic 应校验失败")
	}
	off := strings.Replace(validConfig, "telemetry:", `cache:
  l2_semantic:
    enabled: false
telemetry:`, 1)
	if _, err := Parse([]byte(off)); err != nil {
		t.Errorf("已关闭的遗留 l2_semantic 段应仍可加载: %v", err)
	}
}

func TestParseKeyExpiry(t *testing.T) {
	if exp, ok := ParseKeyExpiry("2030-01-02"); !ok || exp.Year() != 2030 || exp.Hour() != 0 {
		t.Errorf("日期解析 = %v ok=%v", exp, ok)
	}
	if exp, ok := ParseKeyExpiry("2030-01-02T03:04:05Z"); !ok || exp.UTC().Hour() != 3 {
		t.Errorf("RFC3339 解析 = %v ok=%v", exp, ok)
	}
	if _, ok := ParseKeyExpiry("bad"); ok {
		t.Error("非法格式应返回 false")
	}
}
