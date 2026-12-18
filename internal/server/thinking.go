package server

import (
	"strings"

	"github.com/myhfw003/large-model-routing-gateway/internal/config"
)

// resolveThinking 决定本次调用要不要思考、思考多强。
//
// 模型的 thinking 配置决定「谁来决定」：
//
//	""        不干预：网关不发 thinking 字段，行为与旧版一致
//	auto      跟随客户端：客户端要思考就开，不要就关
//	enabled   强制开
//	disabled  强制关
//	adaptive  网关按任务复杂度档位自己定（见 thinkingEffortFor）
//
// 返回的 mode 交给上游请求构造（provider.Upstream.Thinking）；
// effort 非空时覆盖客户端给的 reasoning_effort。
func resolveThinking(m config.ModelConfig, bucket string) (mode string, effort string) {
	switch m.Thinking {
	case config.ThinkingAdaptive:
		eff := thinkingEffortFor(m, bucket)
		if eff == "" || eff == config.ThinkingEffortOff {
			return config.ThinkingDisabled, ""
		}
		return config.ThinkingEnabled, eff
	case config.ThinkingAuto, config.ThinkingEnabled, config.ThinkingDisabled:
		return m.Thinking, ""
	}
	return "", ""
}

// thinkingEffortFor 按复杂度档位取思考强度。
//
// 缺省阶梯：C0 不思考、C1 低强度、C2 高强度。模型可以用 thinking_effort 覆盖，
// 例如 {c0: off, c1: off, c2: medium}：只有复杂任务才思考，且只思考到中等强度。
func thinkingEffortFor(m config.ModelConfig, bucket string) string {
	key := strings.ToLower(strings.TrimSpace(bucket))
	if v, ok := m.ThinkingEffort[key]; ok {
		return strings.ToLower(strings.TrimSpace(v))
	}
	switch key {
	case "c0":
		return config.ThinkingEffortOff
	case "c1":
		return config.ThinkingEffortLow
	case "c2":
		return config.ThinkingEffortHigh
	}
	// 档位未知（理论上不会发生：决策里总有档位）时按最强档处理，
	// 宁可多想也不要少想——少想会让复杂任务做不好。
	return config.ThinkingEffortHigh
}
