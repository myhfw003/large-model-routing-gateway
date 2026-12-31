// Package config 负责加载、校验并持有网关配置快照。
//
// 配置是网关唯一的「事实来源」：模型池、定价、额度、路由权重、协议开关都在这里。
// 加载后的 *Config 视为不可变对象，热加载时整体替换快照（见 Store）。
package config

import (
	"fmt"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Duration 让 YAML 里的 "30s" / "720h" 能直接解析为 time.Duration。
type Duration time.Duration

// Std 转回标准库的 time.Duration。
func (d Duration) Std() time.Duration { return time.Duration(d) }

// UnmarshalYAML 实现 yaml.Unmarshaler。
func (d *Duration) UnmarshalYAML(node *yaml.Node) error {
	var s string
	if err := node.Decode(&s); err != nil {
		return fmt.Errorf("时长必须是字符串（如 30s、720h）: %w", err)
	}
	parsed, err := time.ParseDuration(s)
	if err != nil {
		return fmt.Errorf("无法解析时长 %q: %w", s, err)
	}
	*d = Duration(parsed)
	return nil
}

// MarshalYAML 输出成 "30s" 这样的字符串，与 UnmarshalYAML 对称。
//
// 不实现的话 yaml 会按底层 int64 写成纳秒数字（30000000000），
// 那既不好读，也解析不回来——UnmarshalYAML 只接受字符串。
func (d Duration) MarshalYAML() (any, error) {
	return d.Std().String(), nil
}

// Config 是 config.yaml 的完整结构。
type Config struct {
	Server       ServerConfig      `yaml:"server"`
	Admin        AdminConfig       `yaml:"admin"`
	UI           UIConfig          `yaml:"ui"`
	AdminUI      AdminUIConfig     `yaml:"admin_ui"`
	Isolation    IsolationConfig   `yaml:"isolation"`
	Redis        RedisConfig       `yaml:"redis"`
	Health       HealthConfig      `yaml:"health"`
	Protocols    ProtocolsConfig   `yaml:"protocols"`
	Agents       AgentsConfig      `yaml:"agents"`
	ModelAliases map[string]string `yaml:"model_aliases"`
	// UsageAliases 只影响用量报表：把同一模型的不同 id 合并为一行显示
	// （计价、预算与请求列表仍按各自 id）。键是模型 ID，值是报表里的显示名。
	UsageAliases map[string]string         `yaml:"usage_aliases,omitempty"`
	Providers    map[string]ProviderConfig `yaml:"providers"`
	Pricing      PricingConfig             `yaml:"pricing"`
	Plans        map[string]PlanConfig     `yaml:"plans"`
	Models       []ModelConfig             `yaml:"models"`
	// FreeModels 自动发现并纳入模型池的免费模型（如 OpenCode Go 的贡献者免费模型）。
	FreeModels FreeModelsConfig `yaml:"free_models"`
	Routing    RoutingConfig    `yaml:"routing"`
	// Patches 是按身份定位的运行时补丁（见 patches.go）。
	// 通常写在覆盖文件里，用来替代「整数组替换」式的覆盖。
	Patches    PatchesConfig    `yaml:"patches,omitempty"`
	Cache      CacheConfig      `yaml:"cache"`
	Scheduling SchedulingConfig `yaml:"scheduling"`
	Telemetry  TelemetryConfig  `yaml:"telemetry"`
	Context    ContextConfig    `yaml:"context"`
	// Alerts 是轻量告警：额度低、额度耗尽、预算超限时向 webhook 发 JSON。
	// webhook_url 为空表示不启用。
	Alerts AlertsConfig `yaml:"alerts"`

	// skipPoolValidation 为 true 时跳过依赖模型池的校验。
	// 模型可能定义在上游配置文件里，单独校验主配置时这些检查没有意义；
	// 合并之后再做完整校验（见 LoadLayeredMulti）。
	skipPoolValidation bool
}

// ServerConfig 是监听与接入参数。
type ServerConfig struct {
	Addr             string   `yaml:"addr"`
	ReadTimeout      Duration `yaml:"read_timeout"`
	WriteTimeout     Duration `yaml:"write_timeout"`
	FirstByteTimeout Duration `yaml:"first_byte_timeout"`
	// StreamIdleTimeout 是流式响应的写侧空闲上限：客户端停止读取又不断开时，
	// 网关的写操作会一直阻塞，占住 goroutine、上游连接与并发槽。
	// 0 表示不设上限（不推荐）。
	StreamIdleTimeout    Duration `yaml:"stream_idle_timeout"`
	MaxBodyBytes         int64    `yaml:"max_body_bytes"`
	MaxConcurrentStreams int      `yaml:"max_concurrent_streams"`
	AllowAnonymous       bool     `yaml:"allow_anonymous"`
	APIKeys              []APIKey `yaml:"api_keys"`
	// KeyFile 是看板/CLI 创建的托管虚拟 Key 的落盘位置（JSON，权限 0600）。
	// 与 server.api_keys（环境变量引用）按名称合并；为空时默认 data/virtual-keys.json。
	KeyFile string `yaml:"key_file"`
	// ShutdownTimeout 是收到 SIGTERM 后等待在途请求（含长 SSE）结束的上限，默认 60s。
	ShutdownTimeout Duration `yaml:"shutdown_timeout"`
	// AuthFailLimit 是同一客户端 IP 在 AuthFailWindow 内认证失败次数的上限，
	// 超过后暂时返回 429；省略默认 20，设为 -1 关闭。看门狗式限流，
	// 防止虚拟 Key 被暴力枚举。
	AuthFailLimit int `yaml:"auth_fail_limit"`
	// AuthFailWindow 是认证失败计数的滑动窗口，默认 1m。
	AuthFailWindow Duration `yaml:"auth_fail_window"`
}

// APIKey 是一个虚拟 Key 的声明。密钥本身只从环境变量读取，不落配置文件。
type APIKey struct {
	Name string `yaml:"name"`
	Env  string `yaml:"env"`
	Pin  string `yaml:"pin"` // 可选：该 Key 的请求固定到 provider/model（§5.7）
	// ExpiresAt 可选：到期时间（RFC3339 或 2006-01-02，按本地时区零点）。
	// 过期的虚拟 Key 启动/热加载时不再加载（告警提示），用于轮换。
	ExpiresAt string `yaml:"expires_at,omitempty"`
}

// AlertsConfig 是 webhook 告警参数。
type AlertsConfig struct {
	WebhookURL  string   `yaml:"webhook_url"`
	MinInterval Duration `yaml:"min_interval"`  // 同一事件的最小重复间隔，默认 5m
	QuotaLowPct float64  `yaml:"quota_low_pct"` // 套餐窗口剩余低于该百分比告警，默认 20
	Timeout     Duration `yaml:"timeout"`       // 单次 webhook 超时，默认 5s
}

// AdminConfig 是管理面的监听与持久化参数（§10）。
type AdminConfig struct {
	Enabled   *bool  `yaml:"enabled"` // 省略视为启用；token 未设置且无法生成时仍不会启动
	Addr      string `yaml:"addr"`
	TokenEnv  string `yaml:"token_env"`
	TokenFile string `yaml:"token_file"` // 未通过 TokenEnv 提供时，serve 自动生成并落盘到此文件
	// TokenShared 决定 token 文件是否对所有本地用户可读。
	//
	// 默认共享（true）：网关是机器级服务，本机任何用户都应当能用 llmgw 命令
	// 管理它（`llmgw payg on`、`llmgw config set` …），不必 sudo。
	// token 文件 0644、所在目录 0755。
	//
	// 置 false 恢复私有模式：token 文件 0600、目录 0700，只有 root 与服务用户
	// 能读，其他用户要用 CLI 得自己复制一份或设置 GW_ADMIN_TOKEN。
	//
	// 注意：共享模式下，本机任何用户都能拿到管理权限（改配置、开关模型、
	// 读决策日志）。共享机器上要收紧就把它关掉。
	TokenShared      *bool  `yaml:"token_shared"`
	OverridesFile    string `yaml:"overrides_file"`
	AuditLog         string `yaml:"audit_log"`
	MaxBodyBytes     int64  `yaml:"max_body_bytes"`
	AllowNonLoopback bool   `yaml:"allow_non_loopback"`
}

// AdminEnabled 判断管理面是否显式启用（默认启用）。
func (a AdminConfig) AdminEnabled() bool { return a.Enabled == nil || *a.Enabled }

// TokenSharedMode 判断 token 文件是否对所有本地用户可读（默认共享）。
func (a AdminConfig) TokenSharedMode() bool { return a.TokenShared == nil || *a.TokenShared }

// UIConfig 是 Web 看板的监听与鉴权参数。
//
// 与管理 API 的分工：管理 API 是 CLI 的后端，只绑回环、只认 Bearer token；
// 看板是给人看的页面，浏览器要能登录，所以自带会话 cookie。
// 看板默认只读，不暴露配置写接口。
type UIConfig struct {
	Enabled    *bool    `yaml:"enabled"`     // 省略视为启用
	Addr       string   `yaml:"addr"`        // 监听地址；绑非回环地址时启动会打高危告警
	SessionTTL Duration `yaml:"session_ttl"` // 登录会话有效期
	// SessionFile 是会话表落盘路径：写了这个文件，看板登录状态跨重启保留，
	// 升级或改配置重启后不用重新输令牌。留空则纯内存（重启即失效）。
	SessionFile string `yaml:"session_file"`
	ReadOnly    *bool  `yaml:"read_only"` // 省略视为只读；关闭后开放配置写接口
}

// UIEnabled 判断看板是否显式启用（默认启用）。
func (u UIConfig) UIEnabled() bool { return u.Enabled == nil || *u.Enabled }

// UIReadOnly 判断看板是否只读（默认只读）。
func (u UIConfig) UIReadOnly() bool { return u.ReadOnly == nil || *u.ReadOnly }

// AdminUIConfig 是 Web 管理端（创建/撤销虚拟 Key、模型启停、额度、配置与决策管理）的
// 登录与凭据参数。
//
// 管理端页面挂在管理面端口（admin.addr，默认 10008）的 /console/ 路径下，
// 不单独监听；用单管理员账号（用户名 + 密码）登录，密码哈希存 credentials_file，
// 不落配置。外部访问与看板一致：由反向代理（Caddy 等）从回环转到管理面端口。
type AdminUIConfig struct {
	Enabled         *bool    `yaml:"enabled"`          // 省略视为启用
	CredentialsFile string   `yaml:"credentials_file"` // 管理员账号与密码哈希（JSON，0600）
	SessionTTL      Duration `yaml:"session_ttl"`      // 登录会话有效期
	SessionFile     string   `yaml:"session_file"`     // 会话表落盘路径
}

// AdminUIEnabled 判断管理端页面是否启用（默认启用）。
func (a AdminUIConfig) AdminUIEnabled() bool { return a.Enabled == nil || *a.Enabled }

// ContextConfig 是上下文压缩参数（§4.13）。
type ContextConfig struct {
	// CompressRatio 是触发压缩的软阈值：估算输入 token 超过
	// (context_limit − max_output) × CompressRatio 时，把旧工具结果压成
	// 「头 + 省略标记 + 尾」的短文本。默认 0.30；设为 1 表示只在超上限时才压缩。
	CompressRatio float64 `yaml:"compress_ratio"`
	// KeepRecentMessages 是最近多少条消息里的工具结果不压缩。默认 8。
	KeepRecentMessages int `yaml:"keep_recent_messages"`
}

// 上下文压缩默认值。
const (
	DefaultCompressRatio      = 0.30
	DefaultKeepRecentMessages = 8
)

// IsolationConfig 是多 Agent 并发共存相关的隔离参数（§4.14）。
type IsolationConfig struct {
	CacheKeyIncludeClient  bool         `yaml:"cache_key_include_client"`
	ResponseStateNamespace string       `yaml:"response_state_namespace"`
	Limits                 LimitsConfig `yaml:"limits"`
}

// LimitsConfig 是限流阈值。
type LimitsConfig struct {
	PerAgent AgentLimits `yaml:"per_agent"`
	// PerModel 是按模型的预算上限：同一模型跨所有 (client, agent) 汇总，
	// 用来给强档模型（如 MiniMax-M4）单独设日/周上限，防止它把订阅窗口烧光。
	// 路由阶段检查：到上限的模型被硬过滤掉，请求改走其他模型。
	PerModel []ModelLimitsConfig `yaml:"per_model,omitempty"`
	Global   GlobalLimits        `yaml:"global"`
	// QueueWaitMillis 是并发槽位满时最多排队等待多少毫秒，0 表示立刻 429。
	// 只对并发限制排队；RPM/TPM/预算超限不排队。
	QueueWaitMillis int `yaml:"queue_wait_ms,omitempty"`
}

// ModelLimitsConfig 是单个模型（或一组模型）的预算上限。
//
// Model 支持三种写法：
//
//	"minimax/MiniMax-M4"  provider/model 精确匹配
//	"minimax/*"           该 provider 下所有模型
//	"MiniMax-M4"          只按模型 ID 匹配（任意 provider）
type ModelLimitsConfig struct {
	Model        string  `yaml:"model"`
	DailyTokens  int64   `yaml:"daily_tokens,omitempty"`
	WeeklyTokens int64   `yaml:"weekly_tokens,omitempty"`
	DailyCost    float64 `yaml:"daily_cost,omitempty"`
	WeeklyCost   float64 `yaml:"weekly_cost,omitempty"`
	// PauseHours 是暂停时段表达式，语法同 pricing.peak_hours
	// （如 "Mon-Fri 08:30-17:30 Asia/Shanghai"）。时段内该模型不出现在候选里：
	// 没配 PauseAfterTokens 时整个时段暂停；配了就只在该模型本时段内已用
	// token 达到 PauseAfterTokens 后暂停，时段结束自动恢复（参考 magpie 的 pause 规则）。
	PauseHours string `yaml:"pause_hours,omitempty"`
	// PauseAfterTokens 是暂停时段内的 token 阈值（必须配合 PauseHours）。
	PauseAfterTokens int64 `yaml:"pause_after_tokens,omitempty"`
}

// Matches 判断模型是否命中该条限额。
func (r ModelLimitsConfig) Matches(m ModelConfig) bool {
	p := strings.TrimSpace(r.Model)
	if p == "" {
		return false
	}
	if prov, rest, ok := strings.Cut(p, "/"); ok {
		if prov != m.Provider {
			return false
		}
		return rest == "*" || rest == m.ID
	}
	return p == m.ID
}

// Any 判断是否配置了任何预算上限或暂停规则。
func (r ModelLimitsConfig) Any() bool {
	return r.DailyTokens > 0 || r.WeeklyTokens > 0 || r.DailyCost > 0 || r.WeeklyCost > 0 ||
		strings.TrimSpace(r.PauseHours) != ""
}

// AgentLimits 是单 Agent 的限流阈值。
type AgentLimits struct {
	RPM int `yaml:"rpm"`
	TPM int `yaml:"tpm"`
	// DailyTokens / WeeklyTokens 是按 (client, agent) 的 token 预算（0 表示不限）。
	// 每日按本地零点重置，每周从本地周一零点起算；到达上限后新请求直接 429。
	// 防止某个 Agent 循环或多 subagent 把订阅窗口一口气烧光（参考 magpie 的
	// gateway-key limit）。
	DailyTokens  int64 `yaml:"daily_tokens,omitempty"`
	WeeklyTokens int64 `yaml:"weekly_tokens,omitempty"`
	// DailyCost / WeeklyCost 是按挂牌价估算的费用预算（元，0 表示不限）。
	// 订阅模型也按 pricing 里的挂牌价折算，便于给 OpenCode 这类按挂牌价计量
	// 额度的套餐设费用上限；与 token 预算同时生效（都满足才放行）。
	DailyCost  float64 `yaml:"daily_cost,omitempty"`
	WeeklyCost float64 `yaml:"weekly_cost,omitempty"`
	// TPMScope 决定 TPM 桶按什么归组：
	//   agent（默认）  同一 client+agent 的请求共用一个桶
	//   session        每个会话（含 subagent）各自一个桶，并发 subagent 不再互相挤占
	TPMScope   string `yaml:"tpm_scope,omitempty"`
	Concurrent int    `yaml:"concurrent"`
}

// GlobalLimits 是全局限流阈值。
type GlobalLimits struct {
	Concurrent int `yaml:"concurrent"`
}

// RedisConfig 是 Redis 连接参数。地址与密码同样只从环境变量读取。
type RedisConfig struct {
	AddrEnv      string   `yaml:"addr_env"`
	PasswordEnv  string   `yaml:"password_env"`
	DB           int      `yaml:"db"`
	PoolSize     int      `yaml:"pool_size"`
	ResponsesTTL Duration `yaml:"responses_ttl"`
}

// HealthConfig 是熔断与健康参数（§5.3 / §5.6）。全部热生效。
type HealthConfig struct {
	FailureThreshold      int      `yaml:"failure_threshold"`        // 连续失败达到该次数即熔断
	Cooldown              Duration `yaml:"cooldown"`                 // 熔断持续时间，到期后进入半开
	ProbeTimeout          Duration `yaml:"probe_timeout"`            // 半开探测超过该时长未归还则释放名额
	TimeoutThreshold      int      `yaml:"timeout_threshold"`        // 连续首包超时达到该次数即熔断
	FailureRateWindow     int      `yaml:"failure_rate_window"`      // 失败率滑动窗口大小（请求数）
	FailureRateMinSamples int      `yaml:"failure_rate_min_samples"` // 窗口内样本不足该数时不按失败率判定
	FailureRateThreshold  float64  `yaml:"failure_rate_threshold"`   // 窗口内失败率达到该值即熔断；0 表示关闭该信号
	LatencyWindow         int      `yaml:"latency_window"`           // 延迟滑动窗口样本数
}

// ProtocolsConfig 是入站协议开关。
type ProtocolsConfig struct {
	ChatCompletions   ProtocolSwitch `yaml:"chat_completions"`
	AnthropicMessages MessagesSwitch `yaml:"anthropic_messages"`
	Responses         ProtocolSwitch `yaml:"responses"`
}

// ProtocolSwitch 是单个协议的开关。
type ProtocolSwitch struct {
	Enabled bool `yaml:"enabled"`
}

// MessagesSwitch 是 Anthropic Messages 协议开关，附带版本头。
type MessagesSwitch struct {
	Enabled bool   `yaml:"enabled"`
	Version string `yaml:"version"`
}

// AgentsConfig 是 Agent 兼容层的全局参数。
type AgentsConfig struct {
	IdentifyHeader string         `yaml:"identify_header"`
	UnknownModel   string         `yaml:"unknown_model"`
	AuthHeaders    []string       `yaml:"auth_headers"`
	Profiles       []AgentProfile `yaml:"profiles"`
}

// AgentProfile 描述一类客户端的协议、识别方式与默认路由偏好（§4.8）。
type AgentProfile struct {
	Name         string          `yaml:"name"`
	Protocol     string          `yaml:"protocol"`
	BaseURLHint  string          `yaml:"base_url_hint"`
	Pin          string          `yaml:"pin"` // 可选：该 Agent 的请求固定到 provider/model（§5.7）
	Features     map[string]bool `yaml:"features"`
	DefaultHints Hints           `yaml:"default_hints"`
}

// Hints 是可由客户端或 Agent Profile 提供的路由偏好。
type Hints struct {
	Quality    string  `yaml:"quality"`
	MaxCost    float64 `yaml:"max_cost"`
	CacheOff   bool    `yaml:"cache_off"`
	Deferrable bool    `yaml:"deferrable"`
	ForceModel string  `yaml:"force_model"`
	Trace      bool    `yaml:"trace"`
}

// ProviderConfig 是一个上游厂商的接入参数。
type ProviderConfig struct {
	BaseURL            string   `yaml:"base_url"`
	APIKeyEnv          string   `yaml:"api_key_env"`
	SubscriptionKeyEnv string   `yaml:"subscription_key_env"`
	PaygKeyEnv         string   `yaml:"payg_key_env"`
	Timeout            Duration `yaml:"timeout"`
	// TextToolCall 打开后，上游把工具调用写成正文文本（MiniMax 文本模式）时，
	// 由网关转成结构化工具调用，Agent 循环才不会断。默认关闭，见 internal/provider/texttool.go。
	TextToolCall bool `yaml:"text_tool_call"`
	// SessionHeader 是上游要求的会话标识头（如 OpenCode 的 X-Opencode-Session：
	// 缺这个头，上游直接 400）。有值时网关把当前会话标识写进该头。
	SessionHeader string `yaml:"session_header,omitempty"`
	// DisplayPrefix 是报表/看板里该厂商渠道模型名的前缀（如 oc / mm / dp），
	// 只影响展示，不改模型 ID、请求名与上游调用。
	DisplayPrefix string `yaml:"display_prefix,omitempty"`
}

// PricingConfig 是按量计费模型的定价表，单位为元 / 百万 token。
type PricingConfig struct {
	PeakHours string                  `yaml:"peak_hours"`
	Holidays  []string                `yaml:"holidays"`
	Models    map[string]ModelPricing `yaml:"models"`
}

// ModelPricing 是单个模型的峰谷定价。
type ModelPricing struct {
	Peak Price `yaml:"peak"`
	Off  Price `yaml:"off"`
}

// Price 是一档价格。
type Price struct {
	In       float64 `yaml:"in"`
	Out      float64 `yaml:"out"`
	CacheHit float64 `yaml:"cache_hit"`
}

// FreeModelsConfig 配置「自动发现免费模型」：网关定期请求模型列表接口，
// 把价格为 0 的模型加入模型池的无套餐池（免费池，不占订阅额度）。
// 免费模型名单会随时变化，所以按 interval 重新拉取，拉不到就保持上一次结果。
type FreeModelsConfig struct {
	Enabled *bool             `yaml:"enabled"` // 省略视为启用
	Sources []FreeModelSource `yaml:"sources"`
}

// FreeModelsEnabled 判断是否启用免费模型自动发现（默认启用）。
func (f FreeModelsConfig) FreeModelsEnabled() bool { return f.Enabled == nil || *f.Enabled }

// FreeModelSource 描述一个免费模型来源（OpenAI 风格 GET /models 接口）。
type FreeModelSource struct {
	Provider     string   `yaml:"provider"`     // 归属 provider（需在 providers 中定义）
	ModelsURL    string   `yaml:"models_url"`   // 模型列表地址，如 https://opencode.ai/inference/go/v1/models
	KeyEnv       string   `yaml:"key_env"`      // 鉴权环境变量；空则用 provider.api_key_env
	Interval     Duration `yaml:"interval"`     // 重新拉取间隔，默认 6h
	Tier         string   `yaml:"tier"`         // 纳入模型池的档位，默认 light
	Quality      float64  `yaml:"quality"`      // 质量分，默认 0.75
	Priority     int      `yaml:"priority"`     // 同档排序优先级（额度优先级）
	Capabilities []string `yaml:"capabilities"` // 附加能力；tools/json/vision 会按接口声明自动补齐
	// AllowTraining 允许纳入「需要开启训练授权才能用」的免费模型。
	// 这类模型（接口 go.training=true）要求账号在提供方控制台打开「允许用于训练的
	// 付费端点」设置，默认不纳入，避免启用后请求被上游判定不可用。
	AllowTraining bool `yaml:"allow_training"`
}

// PlanConfig 是一个订阅套餐的额度参数（§6）。
type PlanConfig struct {
	Sync        SyncConfig         `yaml:"sync"`
	Window      WindowConfig       `yaml:"window"`
	Week        string             `yaml:"week"`
	Ignore      []string           `yaml:"ignore"`
	Consumption map[string]float64 `yaml:"consumption"`
}

// SyncConfig 是官方余量接口的同步参数。
type SyncConfig struct {
	Enabled bool   `yaml:"enabled"`
	URL     string `yaml:"url"`
	KeyEnv  string `yaml:"key_env"`
	// Format 是余量响应的格式："" / "minimax_remains"（MiniMax token_plan/remains）
	// 或 "opencode_usage"（OpenCode Go 的 /inference/go/v1/usage）。
	Format     string   `yaml:"format,omitempty"`
	Interval   Duration `yaml:"interval"`
	StaleAfter Duration `yaml:"stale_after"`
}

// WindowConfig 是订阅额度窗口的闸门参数。
type WindowConfig struct {
	Name           string   `yaml:"name"`
	APIModelName   string   `yaml:"api_model_name"`
	SafetyPct      float64  `yaml:"safety_pct"`
	StaleSafetyPct float64  `yaml:"stale_safety_pct"`
	HardStopAfter  Duration `yaml:"hard_stop_after"`
}

// ModelConfig 是模型池里的一个模型。
type ModelConfig struct {
	ID       string `yaml:"id"`
	Provider string `yaml:"provider"`
	// UpstreamModel 是发给上游的模型名；为空时用 ID。同一上游模型经不同厂商
	// 渠道接入、但又需要不同模型 ID（ID 必须全池唯一，定价与额度折算按 ID 记）
	// 时使用，例如 opencode 渠道的 deepseek-v4-pro-oc → upstream_model: deepseek-v4-pro。
	UpstreamModel string `yaml:"upstream_model,omitempty"`
	// DisplayName 是报表/看板里的基础显示名（可选，默认用 ID）；最终显示名为
	// 「厂商 display_prefix + "-" + DisplayName」，只影响展示，不影响实际调用。
	DisplayName  string   `yaml:"display_name,omitempty"`
	Tier         string   `yaml:"tier"`
	Plan         string   `yaml:"plan"`
	Quality      float64  `yaml:"quality"`
	Capabilities []string `yaml:"capabilities"`
	ContextLimit int      `yaml:"context_limit"`
	MaxOutput    int      `yaml:"max_output"`
	Enabled      *bool    `yaml:"enabled"` // 省略视为启用；CLI 热启停时不改动其他字段
	// Thinking 控制要不要替客户端决定上游的思考开关（上游 thinking.type）。
	//
	//   ""（省略）  不干预：网关不发 thinking 字段，行为与旧版一致。
	//              MiniMax-M4 / M3.1-Flash 必须留空——它们强制自适应思考，
	//              发 disabled 会被上游 400 拒绝。
	//   auto      跟随客户端：客户端要求思考（thinking enabled/adaptive 或
	//              reasoning_effort 非空）就开，否则关掉。能开关思考的模型用它省 token。
	//   enabled   强制开；disabled 强制关。
	//   adaptive  网关按任务复杂度档位自己定：C0 不思考、C1 低强度、C2 高强度。
	//              客户端的 thinking 与 reasoning_effort 在这个模式下不作数。
	Thinking string `yaml:"thinking,omitempty"`
	// Included 表示「已付费订阅、但按量计价」的模型（例如 OpenCode Go 月度额度里的
	// 模型）：照常参与自动选型与成本核算，不受「按量模型不参与常规选型」的限制。
	Included bool `yaml:"included,omitempty"`
	// ThinkingEffort 是 adaptive 模式下的强度表：键为 c0 / c1 / c2（不区分大小写），
	// 值为 low / medium / high / off（off 表示该档位不思考）。
	// 缺省时：c0 不思考、c1 低强度、c2 高强度。
	ThinkingEffort map[string]string `yaml:"thinking_effort,omitempty"`
	// Priority 是同一档位内的偏好顺序（默认 0，数字越大越优先）。
	// 通过全部硬过滤（能力、质量下限、熔断、额度闸门）后，先按 Priority 降序、
	// 再按 utility 降序选模型：比如让 OpenCode Go 套餐（priority 1）排在 MiniMax
	// 套餐（0）前面，先花 OpenCode 的额度；它额度用尽被闸门拦下时自然落到 MiniMax。
	// Priority 不绕过任何硬过滤，只在同一 tier 的候选里排序。
	Priority int `yaml:"priority,omitempty"`
}

// IsEnabled 判断模型是否参与候选集。未显式配置时默认启用。
func (m ModelConfig) IsEnabled() bool { return m.Enabled == nil || *m.Enabled }

// Ref 返回 provider/model 形式的引用。
func (m ModelConfig) Ref() string { return m.Provider + "/" + m.ID }

// ModelDisplayName 返回模型在报表/看板里的显示名：厂商配置了 display_prefix 时
// 加前缀（如 oc-、mm-、dp-），模型配置了 display_name 时用它替代 ID 作为基础名；
// 都未配置时就是模型 ID。只用于展示，不改变模型 ID、路由与上游调用。
func (c *Config) ModelDisplayName(id string) string {
	if id == "" {
		return ""
	}
	m, ok := c.ModelByID(id)
	if !ok {
		return id
	}
	base := strings.TrimSpace(m.DisplayName)
	if base == "" {
		base = m.ID
	}
	prefix := ""
	if p, ok := c.Providers[m.Provider]; ok {
		prefix = strings.TrimSpace(p.DisplayPrefix)
	}
	if prefix == "" {
		return base
	}
	return prefix + "-" + base
}

// HasCapability 判断模型是否具备某项能力。
func (m ModelConfig) HasCapability(name string) bool {
	for _, c := range m.Capabilities {
		if c == name {
			return true
		}
	}
	return false
}

// RoutingConfig 是路由引擎参数。
type RoutingConfig struct {
	Mode        string           `yaml:"mode"`
	Alpha       float64          `yaml:"alpha"`
	Pin         PinConfig        `yaml:"pin"`
	Complexity  ComplexityConfig `yaml:"complexity"`
	MinQuality  MinQualityConfig `yaml:"min_quality"`
	Weights     ScoreWeights     `yaml:"weights"`
	Fallback    []string         `yaml:"fallback"`
	MaxAttempts int              `yaml:"max_attempts"`
	// Sticky 是会话粘性（§7）：同一段对话优先继续用上一轮实际调用的模型，
	// 保住上游的自动前缀缓存，避免每次换模型都要把整段上下文按全价重发。
	Sticky StickyConfig `yaml:"sticky"`
	// OnSubscriptionExhausted 是订阅额度不可用时的策略（§6.5）：
	// route（默认，硬过滤掉订阅模型、改选其他模型）| payg（同模型改用按量 Key）。
	OnSubscriptionExhausted string `yaml:"on_subscription_exhausted"`
	// AllowPaygFallback 控制自动路由能不能用按量计费的模型（DeepSeek API 等）。
	//
	// 默认关闭：订阅额度不可用时直接返回「订阅额度不足」，不自动改用按量模型花钱。
	// 2026-12-15 实测：额度用尽后网关把流量自动切到 DeepSeek 按量端点，
	// 十来天就花掉七十多元，而这类切换用户完全不知情。
	//
	// 关掉时按量兜底整体关闭，包括 on_subscription_exhausted=payg
	// （同模型改用按量 Key）也算自动花钱。客户端点名某个按量模型、
	// 或全局 pin 到按量模型不受影响——那是显式意图。
	AllowPaygFallback bool `yaml:"allow_payg_fallback"`
	// QuotaPressure 是额度压力降档：套餐窗口剩余低于阈值时，复杂任务也优先走
	// light 档，避免强模型把窗口烧光（参考 magpie 的 pace 思路）。
	QuotaPressure QuotaPressureConfig `yaml:"quota_pressure"`
	// Retry 是最后候选短暂重试的参数（参考 magpie 的失败重试）。
	Retry RetryConfig `yaml:"retry"`
	// Renewal 是「快续期的套餐优先消耗」（参考 magpie 的 smart 配方）：
	// 多个订阅模型同一档位、同一优先级时，窗口快到点（剩余额度过期作废）的套餐加分，
	// 让快到期的额度先用掉。只作用于订阅模型，是 utility 的附加分（不是硬排序），
	// 不绕过任何硬过滤；重置时间未知或窗口剩余为 0 时不加分。
	Renewal RenewalConfig `yaml:"renewal"`
}

// RetryConfig 是最后候选的短暂重试参数。
type RetryConfig struct {
	// SameModelRetries 是最后一个候选遇到瞬时错误后，对同一模型额外重试的次数；
	// 省略默认 1，0 表示不重试。
	SameModelRetries *int     `yaml:"same_model_retries,omitempty"`
	BaseBackoff      Duration `yaml:"base_backoff"` // 无 Retry-After 时的初始等待，默认 500ms
	MaxWait          Duration `yaml:"max_wait"`     // 单次最多等多久，默认 8s（Retry-After 超过它就不重试）
	Jitter           float64  `yaml:"jitter"`       // 0~1 的随机抖动比例，默认 0.2
}

// EffectiveSameModelRetries 返回实际生效的同模型重试次数。
func (r RetryConfig) EffectiveSameModelRetries() int {
	if r.SameModelRetries == nil {
		return 1
	}
	if *r.SameModelRetries < 0 {
		return 0
	}
	return *r.SameModelRetries
}

// RenewalConfig 是快续期优先的参数。
type RenewalConfig struct {
	Enabled bool `yaml:"enabled"`
	// WindowHours：距离窗口重置超过这么多小时就不加分（线性递减到 0），默认 6。
	WindowHours float64 `yaml:"window_hours,omitempty"`
}

// DefaultRenewalWindowHours 是快续期优先的默认时间窗（小时）。
const DefaultRenewalWindowHours = 6.0

// QuotaPressureConfig 是额度压力降档的参数。
type QuotaPressureConfig struct {
	// Enabled 打开后才生效（默认关闭）。
	Enabled bool `yaml:"enabled"`
	// MinRemainingPct：套餐 5 小时窗口剩余百分比低于该值时触发降档（默认 20）。
	MinRemainingPct float64 `yaml:"min_remaining_pct"`
}

// DefaultQuotaPressurePct 是额度压力降档的默认阈值（窗口剩余百分比）。
const DefaultQuotaPressurePct = 20.0

// StickyConfig 是会话粘性的参数。
//
// 粘性只加一点效用加成，不改档位与付费属性的硬规则：
// 订阅模型跨档位（M4 与 M3.1-Flash 之间）会差 10 倍窗口消耗，
// 那不是缓存能换回来的；档位内的切换则几乎不花钱，缓存值得保。
type StickyConfig struct {
	Enabled bool     `yaml:"enabled"`
	Bonus   float64  `yaml:"bonus"` // 效用加成，默认 0.02
	TTL     Duration `yaml:"ttl"`   // 会话记忆时长，默认 30 分钟
}

// PinConfig 是全局固定模型（§5.7）。
type PinConfig struct {
	Model            string `yaml:"model"`              // provider/model；空表示不固定
	ApplyToCheap     bool   `yaml:"apply_to_cheap"`     // 全局 pin 是否接管 auto:cheap
	OnQuotaExhausted string `yaml:"on_quota_exhausted"` // fail（默认）| fallback
	OnUnhealthy      string `yaml:"on_unhealthy"`       // fail（默认）| fallback
}

// ComplexityConfig 是复杂度评分的权重与阈值。
type ComplexityConfig struct {
	Weights    map[string]float64 `yaml:"weights"`
	Thresholds Thresholds         `yaml:"thresholds"`
	// Classifier 是意图分类器：启用后由一个小模型读当前任务文本给档位
	// （simple / standard / complex），取代关键词打分（§5.2）。
	Classifier ClassifierConfig `yaml:"classifier,omitempty"`
	// StaleInstructionTurns 是「指令过期」的判定阈值：最后一条带正文的用户消息
	// 之后 assistant 回合达到这个数，说明当前是在执行而不是在下指令——此时
	// 任务文本里的重任务/多步/长输出关键词不再作数，避免一条设计类指令让后续
	// 所有例行执行回合都被判成 C2 走强模型。省略时为 2；0 表示关闭该判定。
	StaleInstructionTurns *int `yaml:"stale_instruction_turns,omitempty"`
}

// ClassifierConfig 是意图分类器的配置。
type ClassifierConfig struct {
	Enabled bool `yaml:"enabled"`
	// Model 是判档用的小模型（引用形式 provider/id 或裸 id）；空则取配置里的
	// 第一个 light 档订阅模型。
	Model   string   `yaml:"model,omitempty"`
	Timeout Duration `yaml:"timeout,omitempty"`
}

// DefaultClassifierTimeout 是意图分类器调用的默认超时。
const DefaultClassifierTimeout = Duration(8 * time.Second)

// DefaultStaleInstructionTurns 是指令过期判定的默认阈值（assistant 回合数）。
const DefaultStaleInstructionTurns = 2

// StaleTurns 返回指令过期判定阈值；配置省略时取默认值。
func (c ComplexityConfig) StaleTurns() int {
	if c.StaleInstructionTurns == nil {
		return DefaultStaleInstructionTurns
	}
	return *c.StaleInstructionTurns
}

// Thresholds 是复杂度分档阈值。
type Thresholds struct {
	C0 float64 `yaml:"c0"`
	C1 float64 `yaml:"c1"`
}

// MinQualityConfig 是各复杂度档位的质量下限。
type MinQualityConfig struct {
	C0 float64 `yaml:"c0"`
	C1 float64 `yaml:"c1"`
	C2 float64 `yaml:"c2"`
}

// ScoreWeights 是效用打分的各项权重。
type ScoreWeights struct {
	Quality      float64 `yaml:"quality"`
	Cost         float64 `yaml:"cost"`
	Subscription float64 `yaml:"subscription"`
	Latency      float64 `yaml:"latency"`
	Risk         float64 `yaml:"risk"`
}

// CacheConfig 是缓存参数。
type CacheConfig struct {
	L1Exact L1Config `yaml:"l1_exact"`
	// L2Semantic 是遗留字段：语义缓存尚未实现，保留解析以兼容旧配置；
	// enabled=true 会被校验拒绝，新配置不要写。
	L2Semantic   L2Config `yaml:"l2_semantic,omitempty"`
	StablePrefix bool     `yaml:"stable_prefix"`
}

// L1Config 是精确缓存参数。
//
// MaxEntries / MaxBytes 给进程内缓存兜上界。缓存键包含整条规范化请求，
// 几乎每个不同 prompt 都是新键，不设上限时低命中率场景下内存只增不减。
// 走 Redis 后端时这两项不生效。
type L1Config struct {
	Enabled    bool     `yaml:"enabled"`
	TTL        Duration `yaml:"ttl"`
	MaxEntries int      `yaml:"max_entries"` // 条目数上限；0 = 默认 1024
	MaxBytes   int64    `yaml:"max_bytes"`   // 响应体总字节上限；0 = 默认 256 MiB
}

// L2Config 是语义缓存参数。
type L2Config struct {
	Enabled   bool    `yaml:"enabled"`
	Threshold float64 `yaml:"threshold"`
}

// SchedulingConfig 是分时段调度参数（DESIGN §7.2）。
//
// 高峰期收到的 X-GW-Deferrable 请求先入队并返回 202，空闲时段再执行。
// 队列后端在启动时确定：配置了 Redis 用 Redis，否则用进程内存储。
type SchedulingConfig struct {
	Enabled      bool     `yaml:"enabled"`
	Workers      int      `yaml:"workers"`        // 空闲时段并发执行数
	MaxQueue     int      `yaml:"max_queue"`      // 队列上限，满时返回 503
	TaskTTL      Duration `yaml:"task_ttl"`       // 任务与结果的保留期
	PollInterval Duration `yaml:"poll_interval"`  // worker 检查峰谷的间隔
	MaxTaskBytes int64    `yaml:"max_task_bytes"` // 超过该大小的请求体不延迟，直接执行
}

// TelemetryConfig 是可观测性参数。
type TelemetryConfig struct {
	DecisionLog        string   `yaml:"decision_log"`
	ShadowTrafficRatio float64  `yaml:"shadow_traffic_ratio"`
	ShadowLog          string   `yaml:"shadow_log"`
	ShadowModel        string   `yaml:"shadow_model"`
	ShadowStoreContent bool     `yaml:"shadow_store_content"`
	ShadowMaxConcurr   int      `yaml:"shadow_max_concurrent"`
	ShadowTimeout      Duration `yaml:"shadow_timeout"`
	MetricsAddr        string   `yaml:"metrics_addr"`
	UsageDB            string   `yaml:"usage_db"`
	UsageRetention     Duration `yaml:"usage_retention"` // 用量明细保留期；0 表示永久保留
	// RawUpstream 打开后把上游的原始 SSE 行逐条落盘（默认关闭）。
	//
	// 用途是排查「模型把工具调用吐成正文文本」这类问题：决策日志与用量明细
	// 都不含正文，只看它们无法判断乱码来自上游还是网关。打开后每个响应一行，
	// 文件含完整 prompt 与输出，按敏感文件对待（§12）。
	RawUpstream bool `yaml:"raw_upstream"`
	// RawUpstreamPath 是原始上游流的落盘路径；为空时用 logs/upstream-raw.jsonl。
	RawUpstreamPath string `yaml:"raw_upstream_path"`
	// LogRotation 是三处 JSONL 日志（决策 / 影子 / 审计）的统一轮转与保留策略。
	LogRotation LogRotationConfig `yaml:"log_rotation"`
}

// LogRotationConfig 是日志轮转与保留策略（§17.3 第 14 项）。
//
// 默认开启：决策日志随请求量线性增长，影子日志含完整 prompt 与两份输出，
// 两者都不应无限增长。
//
// MaxBytes 与 MaxFiles 需要区分「显式设为 0」与「省略」：
// 省略时套用默认值，显式设为 0 时表示关闭对应行为
// （max_bytes 为 0 = 不按大小轮转，max_files 为 0 = 不留备份）。
// 因此这两个字段用指针承载，解析后由 Resolve 拆开。
type LogRotationConfig struct {
	// MaxBytes 是单个日志文件写满后触发轮转的字节数；0 表示不按大小轮转。
	MaxBytes *int64 `yaml:"max_bytes"`
	// MaxFiles 是保留的备份份数；0 表示只保留当前文件。
	MaxFiles *int `yaml:"max_files"`
	// Retention 是备份文件的保留期；0 表示不按时间清理。
	Retention *Duration `yaml:"retention"`
	// ShadowRetention 单独覆盖影子日志的保留期。
	//
	// 影子日志含完整 prompt 与两份输出，是隐私敏感文件，默认保留期比决策日志短。
	ShadowRetention *Duration `yaml:"shadow_retention"`
	// AuditRetention 单独覆盖管理审计日志的保留期；省略时沿用 Retention。
	AuditRetention *Duration `yaml:"audit_retention"`
}

// 日志轮转的默认值（省略配置时套用）。
const (
	DefaultLogRotationMaxBytes int64 = 64 << 20 // 64 MiB
	DefaultLogRotationMaxFiles       = 5
	// DefaultLogRotationRetention 是决策日志与审计日志的默认保留期（30 天）。
	DefaultLogRotationRetention = 30 * 24 * time.Hour
	// DefaultLogShadowRetention 是影子日志的默认保留期（7 天）。
	//
	// 影子日志含完整 prompt 与两份输出，是隐私敏感文件，保留期比决策日志短。
	DefaultLogShadowRetention = 7 * 24 * time.Hour
)

// ResolvedLogRotation 是解析后的轮转策略，指针已拆开。
type ResolvedLogRotation struct {
	MaxBytes        int64
	MaxFiles        int
	Retention       time.Duration
	ShadowRetention time.Duration
	AuditRetention  time.Duration
}

// Resolve 把配置解析成不含指针的策略。
func (c *LogRotationConfig) Resolve() ResolvedLogRotation {
	r := ResolvedLogRotation{
		MaxBytes:        DefaultLogRotationMaxBytes,
		MaxFiles:        DefaultLogRotationMaxFiles,
		Retention:       DefaultLogRotationRetention,
		ShadowRetention: DefaultLogShadowRetention,
	}
	if c.MaxBytes != nil {
		r.MaxBytes = *c.MaxBytes
	}
	if c.MaxFiles != nil {
		r.MaxFiles = *c.MaxFiles
	}
	if c.Retention != nil {
		r.Retention = c.Retention.Std()
	}
	if c.ShadowRetention != nil {
		r.ShadowRetention = c.ShadowRetention.Std()
	}
	// 审计日志省略时沿用决策日志的保留期。
	r.AuditRetention = r.Retention
	if c.AuditRetention != nil {
		r.AuditRetention = c.AuditRetention.Std()
	}
	return r
}

// ModelByID 按模型 ID 查找模型配置。
func (c *Config) ModelByID(id string) (ModelConfig, bool) {
	for _, m := range c.Models {
		if m.ID == id {
			return m, true
		}
	}
	return ModelConfig{}, false
}

// ParseRef 拆分 "provider/model" 引用。模型 ID 本身可能含 "/"，只按第一个 "/" 拆分。
func ParseRef(ref string) (provider, id string, ok bool) {
	provider, id, found := strings.Cut(ref, "/")
	if !found || provider == "" || id == "" {
		return "", "", false
	}
	return provider, id, true
}

// ModelByRef 按 provider + 模型 ID 查找模型配置。
func (c *Config) ModelByRef(provider, id string) (ModelConfig, bool) {
	for _, m := range c.Models {
		if m.ID == id && m.Provider == provider {
			return m, true
		}
	}
	return ModelConfig{}, false
}

// ParseKeyExpiry 解析虚拟 Key 的到期时间。支持 RFC3339 或 2006-01-02
// （纯日期按本地时区当天 00:00 计，即当天起失效）。
func ParseKeyExpiry(s string) (time.Time, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}, false
	}
	for _, layout := range []string{time.RFC3339, "2006-01-02"} {
		if t, err := time.ParseInLocation(layout, s, time.Local); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}
