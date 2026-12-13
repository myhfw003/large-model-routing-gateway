package config

import (
	"fmt"

	"gopkg.in/yaml.v3"
)

// SplitOptions 是拆分部署配置时的改写参数。空字符串表示保持原值。
type SplitOptions struct {
	// ServerAddr 是业务面监听地址。
	ServerAddr string
	// AdminAddr 是管理面监听地址。
	AdminAddr string
	// UIAddr 是看板监听地址。
	UIAddr string
	// StateDir 是状态目录：用量库、管理覆盖、管理令牌。
	StateDir string
	// LogDir 是日志目录：决策日志、影子日志、审计日志。
	LogDir string
}

// deployConfig 是「网关自身」那一份配置的序列化结构。
//
// 显式列字段而不是直接序列化 Config：Config 里还有上游那五段，
// 拆出去之后不该再出现在主配置里。
type deployConfig struct {
	Server     ServerConfig     `yaml:"server"`
	Admin      AdminConfig      `yaml:"admin"`
	UI         UIConfig         `yaml:"ui"`
	Isolation  IsolationConfig  `yaml:"isolation"`
	Health     HealthConfig     `yaml:"health"`
	Redis      RedisConfig      `yaml:"redis"`
	Protocols  ProtocolsConfig  `yaml:"protocols"`
	Agents     AgentsConfig     `yaml:"agents"`
	Routing    RoutingConfig    `yaml:"routing"`
	Cache      CacheConfig      `yaml:"cache"`
	Scheduling SchedulingConfig `yaml:"scheduling"`
	Telemetry  TelemetryConfig  `yaml:"telemetry"`
}

// deployUpstream 是「上游厂商」那一份配置的序列化结构。
type deployUpstream struct {
	ModelAliases map[string]string         `yaml:"model_aliases,omitempty"`
	Providers    map[string]ProviderConfig `yaml:"providers,omitempty"`
	Pricing      PricingConfig             `yaml:"pricing"`
	Plans        map[string]PlanConfig     `yaml:"plans,omitempty"`
	Models       []ModelConfig             `yaml:"models,omitempty"`
}

// SplitForDeploy 把一份完整配置拆成「网关自身」与「上游厂商」两份 YAML，
// 并按 opts 改写监听地址与文件路径。
//
// 拆分点是上游那五段：providers、models、pricing、plans、model_aliases。
// 拆出来的上游配置可以直接用 `serve --upstream` 加载；主配置则不再含这些段。
func SplitForDeploy(cfg *Config, opts SplitOptions) (confYAML, upstreamYAML []byte, err error) {
	if cfg == nil {
		return nil, nil, fmt.Errorf("配置为空")
	}

	conf := deployConfig{
		Server:     cfg.Server,
		Admin:      cfg.Admin,
		UI:         cfg.UI,
		Isolation:  cfg.Isolation,
		Health:     cfg.Health,
		Redis:      cfg.Redis,
		Protocols:  cfg.Protocols,
		Agents:     cfg.Agents,
		Routing:    cfg.Routing,
		Cache:      cfg.Cache,
		Scheduling: cfg.Scheduling,
		Telemetry:  cfg.Telemetry,
	}
	upstream := deployUpstream{
		ModelAliases: cfg.ModelAliases,
		Providers:    cfg.Providers,
		Pricing:      cfg.Pricing,
		Plans:        cfg.Plans,
		Models:       cfg.Models,
	}

	// 监听地址。
	if opts.ServerAddr != "" {
		conf.Server.Addr = opts.ServerAddr
	}
	if opts.AdminAddr != "" {
		conf.Admin.Addr = opts.AdminAddr
	}
	if opts.UIAddr != "" {
		conf.UI.Addr = opts.UIAddr
	}

	// 文件路径：全部改成系统路径，不留相对路径与家目录展开。
	if opts.StateDir != "" {
		conf.Admin.TokenFile = opts.StateDir + "/admin-token"
		conf.Admin.OverridesFile = opts.StateDir + "/overrides.yaml"
		conf.Telemetry.UsageDB = opts.StateDir + "/usage.db"
		// 看板会话存档跟着状态目录走，登录状态才能跨重启保留。
		conf.UI.SessionFile = opts.StateDir + "/ui-sessions.json"
	}
	if opts.LogDir != "" {
		conf.Admin.AuditLog = opts.LogDir + "/admin-audit.jsonl"
		conf.Telemetry.DecisionLog = opts.LogDir + "/decision.jsonl"
		conf.Telemetry.ShadowLog = opts.LogDir + "/shadow.jsonl"
	}

	confYAML, err = yaml.Marshal(conf)
	if err != nil {
		return nil, nil, fmt.Errorf("序列化网关配置: %w", err)
	}
	upstreamYAML, err = yaml.Marshal(upstream)
	if err != nil {
		return nil, nil, fmt.Errorf("序列化上游配置: %w", err)
	}
	return confYAML, upstreamYAML, nil
}
