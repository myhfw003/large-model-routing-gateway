package telemetry

import (
	"time"

	"github.com/myhfw003/large-model-routing-gateway/internal/config"
	"github.com/myhfw003/large-model-routing-gateway/internal/rotate"
)

// cleanupInterval 是两次备份清理之间的最小间隔。
//
// 清理要遍历日志目录并 stat 每个备份文件，频率过高会带来无谓的磁盘 IO；
// 十分钟一次对个人网关足够。
const cleanupInterval = 10 * time.Minute

// RotationPolicy 把配置里的轮转策略换算成 rotate.Policy。
//
// retention 为 0 时沿用配置里的保留期。
func RotationPolicy(cfg config.LogRotationConfig, retention time.Duration) rotate.Policy {
	r := cfg.Resolve()
	if retention == 0 {
		retention = r.Retention
	}
	return rotate.Policy{
		MaxBytes:  r.MaxBytes,
		MaxFiles:  r.MaxFiles,
		Retention: retention,
	}
}

// DecisionOptions 返回决策日志的写入选项。
func DecisionOptions(cfg config.LogRotationConfig) JSONLOptions {
	return JSONLOptions{
		Policy:          RotationPolicy(cfg, 0),
		CleanupInterval: cleanupInterval,
	}
}

// ShadowOptions 返回影子日志的写入选项（保留期更短，因其含完整 prompt）。
func ShadowOptions(cfg config.LogRotationConfig) JSONLOptions {
	return JSONLOptions{
		Policy:          RotationPolicy(cfg, cfg.Resolve().ShadowRetention),
		CleanupInterval: cleanupInterval,
	}
}

// RawUpstreamOptions 返回原始上游流落盘文件的写入选项。
//
// 这个文件含完整的模型输出（含 prompt 与回复正文），按隐私敏感文件对待：
// 权限 0600，保留期沿用影子日志的短保留期。
func RawUpstreamOptions(cfg config.LogRotationConfig) JSONLOptions {
	return JSONLOptions{
		Policy:          RotationPolicy(cfg, cfg.Resolve().ShadowRetention),
		CleanupInterval: cleanupInterval,
		Mode:            0o600,
	}
}

// AuditOptions 返回管理审计日志的写入选项。
func AuditOptions(cfg config.LogRotationConfig) JSONLOptions {
	return JSONLOptions{
		Policy:          RotationPolicy(cfg, cfg.Resolve().AuditRetention),
		CleanupInterval: cleanupInterval,
	}
}
