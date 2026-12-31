package config

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"

	"github.com/myhfw003/large-model-routing-gateway/internal/schedule"
)

// 路由模式。
const (
	// ModeStrongOnly 是质量优先模式：auto 等价 auto:strong，复杂度分档只记录不参与选型。
	ModeStrongOnly = "strong_only"
	// ModeComplexity 表示按复杂度分档路由，是默认模式。
	ModeComplexity = "complexity"
)

// 模型档位。
const (
	TierStrong = "strong"
	TierLight  = "light"
)

// TPM 桶的归组方式（isolation.limits.per_agent.tpm_scope）。
const (
	// TPMScopeAgent 是默认值：同一 client+agent 共用一个 TPM 桶。
	TPMScopeAgent = "agent"
	// TPMScopeSession 让每个会话（含 subagent）各自一个 TPM 桶。
	TPMScopeSession = "session"
)

// 模型级思考开关（models[].thinking）。
const (
	// ThinkingAuto 跟随客户端：客户端要求思考就开，否则关掉。
	ThinkingAuto = "auto"
	// ThinkingEnabled 强制开启思考。
	ThinkingEnabled = "enabled"
	// ThinkingDisabled 强制关闭思考。
	ThinkingDisabled = "disabled"
	// ThinkingAdaptive 由网关按任务复杂度档位决定要不要思考、思考多强。
	ThinkingAdaptive = "adaptive"
)

// 思考强度档位（models[].thinking_effort 的取值）。
const (
	ThinkingEffortLow    = "low"
	ThinkingEffortMedium = "medium"
	ThinkingEffortHigh   = "high"
	// ThinkingEffortOff 表示该复杂度档位不思考。
	ThinkingEffortOff = "off"
)

// 订阅额度不可用时的策略。
const (
	// SubscriptionExhaustedRoute 硬过滤掉订阅模型，由路由改选其他模型（默认）。
	SubscriptionExhaustedRoute = "route"
	// SubscriptionExhaustedPayg 同模型改用按量 Key，保持模型不变。
	SubscriptionExhaustedPayg = "payg"
)

// 未知模型名的处理方式。
const (
	UnknownRoute       = "route"
	UnknownReject      = "reject"
	UnknownPassthrough = "passthrough"
)

// 网关内置的三个路由档位别名。
const (
	AliasAuto       = "auto"
	AliasAutoStrong = "auto:strong"
	AliasAutoCheap  = "auto:cheap"
)

// IsAlias 判断一个模型名是否是内置档位别名。
func IsAlias(name string) bool {
	switch name {
	case AliasAuto, AliasAutoStrong, AliasAutoCheap:
		return true
	}
	return false
}

// Validate 做启动前的静态校验：引用完整性、取值范围、必填项。
// 所有问题一次返回，方便一次改完。
func (c *Config) Validate() error {
	var errs []error
	add := func(format string, args ...any) {
		errs = append(errs, fmt.Errorf(format, args...))
	}

	if strings.TrimSpace(c.Server.Addr) == "" {
		add("server.addr 不能为空")
	}
	if c.Server.MaxBodyBytes <= 0 {
		add("server.max_body_bytes 必须大于 0")
	}
	if c.Server.FirstByteTimeout.Std() < 0 {
		add("server.first_byte_timeout 不能为负")
	}
	if c.Server.StreamIdleTimeout.Std() < 0 {
		add("server.stream_idle_timeout 不能为负")
	}

	if strings.TrimSpace(c.Admin.Addr) == "" {
		add("admin.addr 不能为空")
	} else if !c.Admin.AllowNonLoopback {
		host, _, err := net.SplitHostPort(c.Admin.Addr)
		if err != nil {
			add("admin.addr 必须是 host:port 形式，当前为 %q", c.Admin.Addr)
		} else if !isLoopbackHost(host) {
			add("admin.addr 必须绑定回环地址（127.0.0.1 / ::1 / localhost）；" +
				"确需非回环请显式设置 admin.allow_non_loopback: true")
		}
	}
	if c.Admin.MaxBodyBytes <= 0 {
		add("admin.max_body_bytes 必须大于 0")
	}
	if c.Server.ShutdownTimeout.Std() < 0 {
		add("server.shutdown_timeout 不能为负")
	}
	if c.Server.AuthFailLimit < -1 {
		add("server.auth_fail_limit 必须大于等于 0（-1 表示关闭）")
	}
	if c.Server.AuthFailWindow.Std() < 0 {
		add("server.auth_fail_window 不能为负")
	}
	for i, k := range c.Server.APIKeys {
		if strings.TrimSpace(k.ExpiresAt) == "" {
			continue
		}
		if _, ok := ParseKeyExpiry(k.ExpiresAt); !ok {
			add("server.api_keys[%d]（name=%q）: expires_at 必须是 RFC3339 或 2006-01-02 格式，当前为 %q",
				i, k.Name, k.ExpiresAt)
		}
	}
	if strings.TrimSpace(c.Alerts.WebhookURL) != "" {
		u, err := url.Parse(c.Alerts.WebhookURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			add("alerts.webhook_url 必须是 http(s) 地址，当前为 %q", c.Alerts.WebhookURL)
		}
		if c.Alerts.MinInterval.Std() < 0 {
			add("alerts.min_interval 不能为负")
		}
		if c.Alerts.QuotaLowPct < 0 || c.Alerts.QuotaLowPct > 100 {
			add("alerts.quota_low_pct 必须在 0 到 100 之间")
		}
		if c.Alerts.Timeout.Std() < 0 {
			add("alerts.timeout 不能为负")
		}
	}
	if c.Cache.L2Semantic.Enabled {
		add("cache.l2_semantic 尚未实现，不能启用；请删除该段或设为 enabled: false")
	}
	if strings.TrimSpace(c.Admin.OverridesFile) == "" {
		add("admin.overrides_file 不能为空")
	}
	if strings.TrimSpace(c.Admin.TokenFile) == "" {
		add("admin.token_file 不能为空")
	}

	if c.UI.UIEnabled() {
		uiAddr := strings.TrimSpace(c.UI.Addr)
		if uiAddr == "" {
			add("ui.addr 不能为空")
		} else {
			host, port, err := net.SplitHostPort(uiAddr)
			if err != nil {
				add("ui.addr 必须是 host:port 形式，当前为 %q", uiAddr)
			} else {
				if port == "" {
					add("ui.addr 缺少端口")
				}
				// 看板与业务面、管理面必须分端口，否则会互相顶掉。
				for _, other := range []struct{ name, addr string }{
					{"server.addr", c.Server.Addr},
					{"admin.addr", c.Admin.Addr},
				} {
					_, otherPort, err := net.SplitHostPort(strings.TrimSpace(other.addr))
					if err != nil {
						continue
					}
					if otherPort == port {
						add("ui.addr 的端口 %s 与 %s 冲突", port, other.name)
					}
				}
				_ = host
			}
		}
		if c.UI.SessionTTL.Std() <= 0 {
			add("ui.session_ttl 必须大于 0")
		}
	}

	if c.AdminUI.AdminUIEnabled() {
		if c.AdminUI.SessionTTL.Std() <= 0 {
			add("admin_ui.session_ttl 必须大于 0")
		}
		if strings.TrimSpace(c.AdminUI.CredentialsFile) == "" {
			add("admin_ui.credentials_file 不能为空")
		}
	}

	if c.FreeModels.FreeModelsEnabled() {
		for i, src := range c.FreeModels.Sources {
			name := fmt.Sprintf("free_models.sources[%d]", i)
			if strings.TrimSpace(src.Provider) == "" {
				add("%s.provider 不能为空", name)
			} else if !c.skipPoolValidation {
				if _, ok := c.Providers[src.Provider]; !ok {
					add("%s.provider %q 未在 providers 中定义", name, src.Provider)
				}
			}
			u, err := url.Parse(strings.TrimSpace(src.ModelsURL))
			if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
				add("%s.models_url 必须是 http(s) URL，当前为 %q", name, src.ModelsURL)
			}
			if src.Interval.Std() <= 0 {
				add("%s.interval 必须大于 0", name)
			}
			if src.Tier != TierLight && src.Tier != TierStrong {
				add("%s.tier 必须是 light 或 strong，当前为 %q", name, src.Tier)
			}
			if src.Quality < 0 || src.Quality > 1 {
				add("%s.quality 必须在 0 到 1 之间，当前为 %v", name, src.Quality)
			}
		}
	}

	// 依赖模型池的校验单独放在 validatePool：模型可能定义在上游配置文件里，
	// 单独校验主配置时这些检查没有意义（skipPoolValidation）。
	if !c.skipPoolValidation {
		c.validatePool(add)
	}

	switch c.Routing.Mode {
	case ModeStrongOnly, ModeComplexity:
	default:
		add("routing.mode 必须是 %q 或 %q", ModeStrongOnly, ModeComplexity)
	}
	for _, pin := range []struct{ where, value string }{
		{"routing.pin.on_quota_exhausted", c.Routing.Pin.OnQuotaExhausted},
		{"routing.pin.on_unhealthy", c.Routing.Pin.OnUnhealthy},
	} {
		switch pin.value {
		case "", "fail", "fallback":
		default:
			add("%s 必须是 fail 或 fallback，当前为 %q", pin.where, pin.value)
		}
	}
	t := c.Routing.Complexity.Thresholds
	if !(t.C0 > 0 && t.C0 < t.C1 && t.C1 <= 1) {
		add("routing.complexity.thresholds 必须满足 0 < c0 < c1 <= 1")
	}
	w := c.Routing.Weights
	if w.Quality < 0 || w.Cost < 0 || w.Subscription < 0 || w.Latency < 0 || w.Risk < 0 {
		add("routing.weights 不能为负")
	}
	if c.Routing.MaxAttempts < 1 {
		add("routing.max_attempts 必须大于等于 1")
	}
	switch c.Routing.OnSubscriptionExhausted {
	case "", SubscriptionExhaustedRoute, SubscriptionExhaustedPayg:
	default:
		add("routing.on_subscription_exhausted 必须是 %q 或 %q",
			SubscriptionExhaustedRoute, SubscriptionExhaustedPayg)
	}

	if cc := c.Routing.Complexity.Classifier; cc.Enabled {
		if ref := strings.TrimSpace(cc.Model); ref != "" {
			ok := false
			if p, id, isRef := ParseRef(ref); isRef {
				_, ok = c.ModelByRef(p, id)
			} else {
				_, ok = c.ModelByID(ref)
			}
			if !ok {
				add("routing.complexity.classifier.model %q 不在模型池里", ref)
			}
		}
	}
	if c.Isolation.Limits.PerAgent.DailyTokens < 0 {
		add("isolation.limits.per_agent.daily_tokens 不能为负")
	}
	if c.Isolation.Limits.PerAgent.WeeklyTokens < 0 {
		add("isolation.limits.per_agent.weekly_tokens 不能为负")
	}
	if c.Isolation.Limits.PerAgent.DailyCost < 0 {
		add("isolation.limits.per_agent.daily_cost 不能为负")
	}
	if c.Isolation.Limits.PerAgent.WeeklyCost < 0 {
		add("isolation.limits.per_agent.weekly_cost 不能为负")
	}
	for i, r := range c.Isolation.Limits.PerModel {
		prefix := fmt.Sprintf("isolation.limits.per_model[%d]", i)
		if strings.TrimSpace(r.Model) == "" {
			add("%s.model 不能为空", prefix)
		}
		if r.DailyTokens < 0 || r.WeeklyTokens < 0 || r.DailyCost < 0 || r.WeeklyCost < 0 {
			add("%s 的预算上限不能为负", prefix)
		}
		if r.Model != "" && !r.Any() {
			add("%s 至少配置一项预算上限或暂停规则（daily_tokens/weekly_tokens/daily_cost/weekly_cost/pause_hours）", prefix)
		}
		if r.PauseAfterTokens < 0 {
			add("%s.pause_after_tokens 不能为负", prefix)
		}
		if r.PauseAfterTokens > 0 && strings.TrimSpace(r.PauseHours) == "" {
			add("%s.pause_after_tokens 需要同时配置 pause_hours", prefix)
		}
		if strings.TrimSpace(r.PauseHours) != "" {
			if _, err := schedule.Parse(r.PauseHours); err != nil {
				add("%s.pause_hours 无法解析: %v", prefix, err)
			}
		}
		if r.Model != "" {
			matched := false
			for _, m := range c.Models {
				if r.Matches(m) {
					matched = true
					break
				}
			}
			if !matched {
				add("%s.model %q 没有匹配到任何已配置的模型", prefix, r.Model)
			}
		}
	}
	if c.Isolation.Limits.QueueWaitMillis < 0 {
		add("isolation.limits.queue_wait_ms 不能为负")
	}
	if c.Routing.QuotaPressure.Enabled {
		if p := c.Routing.QuotaPressure.MinRemainingPct; p < 0 || p > 100 {
			add("routing.quota_pressure.min_remaining_pct 必须在 0 到 100 之间")
		}
	}
	if c.Routing.Renewal.WindowHours < 0 {
		add("routing.renewal.window_hours 不能为负")
	}
	if r := c.Routing.Retry; true {
		if r.SameModelRetries != nil && *r.SameModelRetries < 0 {
			add("routing.retry.same_model_retries 不能为负")
		}
		if r.BaseBackoff.Std() < 0 {
			add("routing.retry.base_backoff 不能为负")
		}
		if r.MaxWait.Std() < 0 {
			add("routing.retry.max_wait 不能为负")
		}
		if r.Jitter < 0 || r.Jitter > 1 {
			add("routing.retry.jitter 必须在 0 到 1 之间")
		}
	}
	if v := c.Routing.Complexity.StaleInstructionTurns; v != nil && *v < 0 {
		add("routing.complexity.stale_instruction_turns 不能为负")
	}
	if c.Context.CompressRatio < 0 || c.Context.CompressRatio > 1 {
		add("context.compress_ratio 必须在 0 到 1 之间")
	}
	if c.Context.KeepRecentMessages < 0 {
		add("context.keep_recent_messages 不能为负")
	}

	switch c.Isolation.Limits.PerAgent.TPMScope {
	case "", TPMScopeAgent, TPMScopeSession:
	default:
		add("isolation.limits.per_agent.tpm_scope 必须是 %q 或 %q", TPMScopeAgent, TPMScopeSession)
	}

	switch c.Agents.UnknownModel {
	case UnknownRoute, UnknownReject, UnknownPassthrough:
	default:
		add("agents.unknown_model 必须是 route / reject / passthrough")
	}

	if strings.TrimSpace(c.Telemetry.DecisionLog) == "" {
		add("telemetry.decision_log 不能为空")
	}

	tel := c.Telemetry
	if tel.ShadowTrafficRatio < 0 || tel.ShadowTrafficRatio > 1 {
		add("telemetry.shadow_traffic_ratio 必须在 0 到 1 之间")
	}
	if tel.ShadowTrafficRatio > 0 {
		if strings.TrimSpace(tel.ShadowLog) == "" {
			add("telemetry.shadow_traffic_ratio 大于 0 时必须配置 telemetry.shadow_log")
		}
		if tel.ShadowMaxConcurr < 1 {
			add("telemetry.shadow_traffic_ratio 大于 0 时 telemetry.shadow_max_concurrent 必须大于等于 1")
		}
		if tel.ShadowTimeout.Std() <= 0 {
			add("telemetry.shadow_traffic_ratio 大于 0 时 telemetry.shadow_timeout 必须大于 0")
		}
	}
	if err := c.validateShadowModel(tel.ShadowModel); err != nil {
		add("%s", err)
	}
	if tel.UsageRetention.Std() < 0 {
		add("telemetry.usage_retention 不能为负")
	}

	h := c.Health
	if h.FailureThreshold < 1 {
		add("health.failure_threshold 必须大于等于 1")
	}
	if h.Cooldown.Std() <= 0 {
		add("health.cooldown 必须大于 0")
	}
	if h.ProbeTimeout.Std() <= 0 {
		add("health.probe_timeout 必须大于 0")
	}
	if h.TimeoutThreshold < 1 {
		add("health.timeout_threshold 必须大于等于 1")
	}
	if h.FailureRateWindow < 1 {
		add("health.failure_rate_window 必须大于等于 1")
	}
	if h.FailureRateMinSamples < 1 || h.FailureRateMinSamples > h.FailureRateWindow {
		add("health.failure_rate_min_samples 必须大于等于 1 且不超过 failure_rate_window")
	}
	if h.FailureRateThreshold < 0 || h.FailureRateThreshold > 1 {
		add("health.failure_rate_threshold 必须在 0 到 1 之间（0 表示关闭该信号）")
	}
	if h.LatencyWindow < 1 {
		add("health.latency_window 必须大于等于 1")
	}

	if c.Scheduling.Enabled {
		if c.Scheduling.Workers < 1 {
			add("scheduling.workers 必须大于等于 1")
		}
		if c.Scheduling.MaxQueue < 1 {
			add("scheduling.max_queue 必须大于等于 1")
		}
		if c.Scheduling.TaskTTL.Std() <= 0 {
			add("scheduling.task_ttl 必须大于 0")
		}
		if c.Scheduling.PollInterval.Std() <= 0 {
			add("scheduling.poll_interval 必须大于 0")
		}
		if c.Scheduling.MaxTaskBytes <= 0 {
			add("scheduling.max_task_bytes 必须大于 0")
		}
	}

	rot := &c.Telemetry.LogRotation
	if rot.MaxBytes != nil && *rot.MaxBytes < 0 {
		add("telemetry.log_rotation.max_bytes 不能为负")
	}
	if rot.MaxFiles != nil && *rot.MaxFiles < 0 {
		add("telemetry.log_rotation.max_files 不能为负")
	}
	if rot.Retention != nil && rot.Retention.Std() < 0 {
		add("telemetry.log_rotation.retention 不能为负")
	}
	if rot.ShadowRetention != nil && rot.ShadowRetention.Std() < 0 {
		add("telemetry.log_rotation.shadow_retention 不能为负")
	}
	if rot.AuditRetention != nil && rot.AuditRetention.Std() < 0 {
		add("telemetry.log_rotation.audit_retention 不能为负")
	}

	return errors.Join(errs...)
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// validatePool 校验模型池与厂商相关的部分：模型条目本身、厂商声明、
// 以及引用模型的地方（routing.fallback、固定模型、模型别名、影子基线）。
//
// 这一组检查必须等「主配置 ⊕ 上游配置」合并之后再做——模型与厂商可能定义在
// 上游配置文件里，单独校验主配置时它们还不存在。
func (c *Config) validatePool(add func(format string, args ...any)) {
	if len(c.Models) == 0 {
		add("models 不能为空")
	}
	seen := make(map[string]bool, len(c.Models))
	for i, m := range c.Models {
		where := fmt.Sprintf("models[%d]（id=%q）", i, m.ID)
		if m.ID == "" {
			add("%s: id 不能为空", where)
			continue
		}
		if seen[m.ID] {
			add("%s: id 重复", where)
		}
		seen[m.ID] = true
		if _, ok := c.Providers[m.Provider]; !ok {
			add("%s: provider %q 未在 providers 中声明", where, m.Provider)
		}
		if m.Tier != TierStrong && m.Tier != TierLight {
			add("%s: tier 必须是 %q 或 %q", where, TierStrong, TierLight)
		}
		if m.Quality < 0 || m.Quality > 1 {
			add("%s: quality 必须在 0 到 1 之间", where)
		}
		if m.ContextLimit <= 0 {
			add("%s: context_limit 必须大于 0", where)
		}
		switch m.Thinking {
		case "", ThinkingAuto, ThinkingEnabled, ThinkingDisabled, ThinkingAdaptive:
		default:
			add("%s: thinking 必须是 %q / %q / %q / %q 或省略，当前为 %q",
				where, ThinkingAuto, ThinkingEnabled, ThinkingDisabled, ThinkingAdaptive, m.Thinking)
		}
		for bucket, eff := range m.ThinkingEffort {
			switch strings.ToLower(bucket) {
			case "c0", "c1", "c2":
			default:
				add("%s: thinking_effort 的键 %q 只能是 c0 / c1 / c2", where, bucket)
			}
			switch strings.ToLower(eff) {
			case ThinkingEffortLow, ThinkingEffortMedium, ThinkingEffortHigh, ThinkingEffortOff:
			default:
				add("%s: thinking_effort[%q] 只能是 %q / %q / %q / %q",
					where, bucket, ThinkingEffortLow, ThinkingEffortMedium, ThinkingEffortHigh, ThinkingEffortOff)
			}
		}
		if m.Plan != "" {
			if _, ok := c.Plans[m.Plan]; !ok {
				add("%s: plan %q 未在 plans 中声明", where, m.Plan)
			}
		} else if _, ok := c.Pricing.Models[m.ID]; !ok {
			add("%s: 按量模型必须在 pricing 下配置价格", where)
		}
	}

	if err := c.validatePinRef("routing.pin.model", c.Routing.Pin.Model); err != nil {
		add("%s", err)
	}
	for i, k := range c.Server.APIKeys {
		if err := c.validatePinRef(fmt.Sprintf("server.api_keys[%d]（name=%q）", i, k.Name), k.Pin); err != nil {
			add("%s", err)
		}
	}
	for i, p := range c.Agents.Profiles {
		if err := c.validatePinRef(fmt.Sprintf("agents.profiles[%d]（name=%q）", i, p.Name), p.Pin); err != nil {
			add("%s", err)
		}
	}

	for name, p := range c.Providers {
		u, err := url.Parse(p.BaseURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			add("providers.%s.base_url 必须是 http(s) 地址，当前为 %q", name, p.BaseURL)
		}
		if p.APIKeyEnv == "" && p.SubscriptionKeyEnv == "" && p.PaygKeyEnv == "" {
			add("providers.%s: 至少要配置一个密钥环境变量", name)
		}
	}

	for _, id := range c.Routing.Fallback {
		if _, ok := c.ModelByID(id); !ok {
			add("routing.fallback 中的 %q 不在模型池里", id)
		}
	}
	if c.Routing.OnSubscriptionExhausted == SubscriptionExhaustedPayg {
		for _, m := range c.Models {
			if m.Plan == "" {
				continue
			}
			p := c.Providers[m.Provider]
			if p.PaygKeyEnv == "" {
				add("routing.on_subscription_exhausted=payg 时，订阅模型 %q 的厂商缺 payg_key_env", m.Ref())
			}
			if _, ok := c.Pricing.Models[m.ID]; !ok {
				add("routing.on_subscription_exhausted=payg 时，订阅模型 %q 必须在 pricing 下配置按量价格", m.Ref())
			}
		}
	}

	for alias, target := range c.ModelAliases {
		if IsAlias(target) {
			continue
		}
		if _, ok := c.ModelByID(target); !ok {
			add("model_aliases.%s 指向的 %q 既不是内置档位也不是模型池里的模型", alias, target)
		}
	}

	for src, dst := range c.UsageAliases {
		if strings.TrimSpace(src) == "" || strings.TrimSpace(dst) == "" {
			add("usage_aliases 的键和值都不能为空")
			continue
		}
		if src == dst {
			add("usage_aliases.%s 不能指向自己", src)
			continue
		}
		if _, ok := c.ModelByID(src); !ok {
			add("usage_aliases.%s 不是模型池里的模型 ID", src)
		}
	}

	for name, p := range c.Pricing.Models {
		for label, price := range map[string]Price{"peak": p.Peak, "off": p.Off} {
			if price.In < 0 || price.Out < 0 || price.CacheHit < 0 {
				add("pricing.%s.%s 的价格不能为负", name, label)
			}
		}
	}

	for name, p := range c.Plans {
		if p.Sync.Enabled {
			u, err := url.Parse(p.Sync.URL)
			if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
				add("plans.%s.sync.url 必须是 http(s) 地址", name)
			}
			if p.Sync.KeyEnv == "" {
				add("plans.%s.sync.key_env 不能为空", name)
			}
			switch p.Sync.Format {
			case "", "minimax_remains", "opencode_usage":
			default:
				add("plans.%s.sync.format 必须是 minimax_remains / opencode_usage 或省略", name)
			}
		}
		if p.Window.SafetyPct < 0 || p.Window.SafetyPct > 100 {
			add("plans.%s.window.safety_pct 必须在 0 到 100 之间", name)
		}
	}

	if err := c.validateShadowModel(c.Telemetry.ShadowModel); err != nil {
		add("%s", err)
	}
}

// validateShadowModel 校验影子基线模型：必须是模型池里的 strong 档模型（§8）。
func (c *Config) validateShadowModel(value string) error {
	if value == "" {
		return nil
	}
	provider, id, ok := ParseRef(value)
	if !ok {
		return fmt.Errorf("telemetry.shadow_model 必须是 provider/model 形式，当前为 %q", value)
	}
	m, ok := c.ModelByRef(provider, id)
	if !ok {
		return fmt.Errorf("telemetry.shadow_model 引用的模型 %q 不在模型池里", value)
	}
	if m.Tier != TierStrong {
		return fmt.Errorf("telemetry.shadow_model 引用的模型 %q 是 %s 档，影子基线必须是 strong 档", value, m.Tier)
	}
	return nil
}

// validatePinRef 校验 "provider/model" 形式的固定模型引用。
func (c *Config) validatePinRef(where, value string) error {
	if value == "" {
		return nil
	}
	provider, id, ok := ParseRef(value)
	if !ok {
		return fmt.Errorf("%s 必须是 provider/model 形式，当前为 %q", where, value)
	}
	if _, ok := c.Providers[provider]; !ok {
		return fmt.Errorf("%s 引用的厂商 %q 未在 providers 中声明", where, provider)
	}
	if _, ok := c.ModelByRef(provider, id); !ok {
		return fmt.Errorf("%s 引用的模型 %q 不在模型池里", where, value)
	}
	return nil
}
