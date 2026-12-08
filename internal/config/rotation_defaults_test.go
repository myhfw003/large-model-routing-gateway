package config

import (
	"strings"
	"testing"
)

// 日志轮转的默认值（§17.3 第 14 项）应在省略 log_rotation 时自动生效。
func TestLogRotationDefaults(t *testing.T) {
	cfg := mustParse(t, validConfig)

	rot := cfg.Telemetry.LogRotation.Resolve()
	if got, want := rot.MaxBytes, DefaultLogRotationMaxBytes; got != want {
		t.Errorf("max_bytes 默认值 = %d, 期望 %d", got, want)
	}
	if got, want := rot.MaxFiles, DefaultLogRotationMaxFiles; got != want {
		t.Errorf("max_files 默认值 = %d, 期望 %d", got, want)
	}
	if got, want := rot.Retention.Hours(), 720.0; got != want {
		t.Errorf("retention 默认值 = %v, 期望 %vh", got, want)
	}
	// 影子日志含完整 prompt 与两份输出，保留期比决策日志短。
	if got, want := rot.ShadowRetention.Hours(), 168.0; got != want {
		t.Errorf("shadow_retention 默认值 = %v, 期望 %vh", got, want)
	}
	if got, want := rot.AuditRetention, rot.Retention; got != want {
		t.Errorf("audit_retention 默认值 = %v, 期望沿用 retention %v", got, want)
	}
}

// 显式配置的值不应被默认值覆盖。
func TestLogRotationExplicitValues(t *testing.T) {
	src := validConfig + `
  log_rotation:
    max_bytes: 1048576
    max_files: 2
    retention: 48h
    shadow_retention: 12h
    audit_retention: 24h
`
	cfg := mustParse(t, src)

	rot := cfg.Telemetry.LogRotation.Resolve()
	if got, want := rot.MaxBytes, int64(1048576); got != want {
		t.Errorf("max_bytes = %d, 期望 %d", got, want)
	}
	if got, want := rot.MaxFiles, 2; got != want {
		t.Errorf("max_files = %d, 期望 %d", got, want)
	}
	if got, want := rot.Retention.Hours(), 48.0; got != want {
		t.Errorf("retention = %v, 期望 %vh", got, want)
	}
	if got, want := rot.ShadowRetention.Hours(), 12.0; got != want {
		t.Errorf("shadow_retention = %v, 期望 %vh", got, want)
	}
	if got, want := rot.AuditRetention.Hours(), 24.0; got != want {
		t.Errorf("audit_retention = %v, 期望 %vh", got, want)
	}
}

// 负值应当被校验拦下。
func TestLogRotationRejectsNegative(t *testing.T) {
	for _, field := range []string{
		"max_bytes: -1",
		"max_files: -1",
		"retention: -1h",
		"shadow_retention: -1h",
		"audit_retention: -1h",
	} {
		src := validConfig + "\n  log_rotation:\n    " + field + "\n"
		if _, err := Parse([]byte(src)); err == nil {
			t.Errorf("log_rotation.%s 为负值时应当报错，但没有", field)
		}
	}
}

// 关闭轮转是允许的：max_bytes 与 max_files 显式设为 0 时不应被默认值覆盖。
// 这正是这两个字段用指针的原因——「省略」与「显式为 0」必须能区分。
func TestLogRotationAllowsZero(t *testing.T) {
	src := strings.Replace(validConfig,
		`telemetry:
  decision_log: "logs/decision.jsonl"`,
		`telemetry:
  decision_log: "logs/decision.jsonl"
  log_rotation:
    max_bytes: 0
    max_files: 0
    retention: 0
    shadow_retention: 0`, 1)
	cfg := mustParse(t, src)

	rot := cfg.Telemetry.LogRotation.Resolve()
	if rot.MaxBytes != 0 {
		t.Errorf("显式设为 0 时 max_bytes 应为 0，实际 %d", rot.MaxBytes)
	}
	if rot.MaxFiles != 0 {
		t.Errorf("显式设为 0 时 max_files 应为 0，实际 %d", rot.MaxFiles)
	}
	if rot.Retention != 0 {
		t.Errorf("显式设为 0 时保留期应为 0，实际 %v", rot.Retention)
	}
	if rot.ShadowRetention != 0 {
		t.Errorf("显式设为 0 时影子保留期应为 0，实际 %v", rot.ShadowRetention)
	}
	// 审计日志省略时沿用决策日志的保留期；决策日志关闭时间清理，审计也一并关闭。
	if rot.AuditRetention != 0 {
		t.Errorf("审计保留期应沿用决策日志的 0，实际 %v", rot.AuditRetention)
	}
}
