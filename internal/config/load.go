package config

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"gopkg.in/yaml.v3"
)

// Load 读取并校验配置文件。未知字段会报错，避免拼写错误被静默忽略。
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("读取配置 %s: %w", path, err)
	}
	cfg, err := Parse(data)
	if err != nil {
		return nil, fmt.Errorf("配置 %s: %w", path, err)
	}
	return cfg, nil
}

// LoadBase 读取配置文件并只做结构校验，跳过依赖模型池的检查。
// 用于「模型定义在上游配置文件」的部署：此时主配置里没有 models 段，
// 完整校验必然失败，模型池的检查留到合并之后做。
func LoadBase(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("读取配置 %s: %w", path, err)
	}
	cfg, err := parse(data)
	if err != nil {
		return nil, fmt.Errorf("配置 %s: %w", path, err)
	}
	cfg.skipPoolValidation = true
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("配置 %s: 校验失败:\n%w", path, err)
	}
	return cfg, nil
}

// Parse 解析并校验配置内容。
func Parse(data []byte) (*Config, error) {
	cfg, err := parse(data)
	if err != nil {
		return nil, err
	}
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("校验失败:\n%w", err)
	}
	return cfg, nil
}

// parse 只做解析与默认值填充，不校验。
func parse(data []byte) (*Config, error) {
	var cfg Config
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&cfg); err != nil {
		return nil, fmt.Errorf("解析 YAML: %w", err)
	}
	cfg.applyDefaults()
	// 补丁要在校验之前应用：它改的就是最终生效的值。
	if err := cfg.applyPatches(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

// applyDefaults 填充省略项。默认值只在字段为零值时生效。
func (c *Config) applyDefaults() {
	s := &c.Server
	if s.KeyFile == "" {
		s.KeyFile = "data/virtual-keys.json"
	}
	if s.ReadTimeout == 0 {
		s.ReadTimeout = Duration(30 * time.Second)
	}
	if s.FirstByteTimeout == 0 {
		s.FirstByteTimeout = Duration(30 * time.Second)
	}
	if s.StreamIdleTimeout == 0 {
		s.StreamIdleTimeout = Duration(5 * time.Minute)
	}
	if s.MaxBodyBytes == 0 {
		s.MaxBodyBytes = 10 << 20 // 10 MiB
	}
	if s.MaxConcurrentStreams == 0 {
		s.MaxConcurrentStreams = 64
	}
	if s.ShutdownTimeout == 0 {
		s.ShutdownTimeout = Duration(60 * time.Second)
	}
	if s.AuthFailLimit == 0 {
		s.AuthFailLimit = 20
	}
	if s.AuthFailWindow == 0 {
		s.AuthFailWindow = Duration(time.Minute)
	}
	if c.Alerts.WebhookURL != "" {
		if c.Alerts.MinInterval == 0 {
			c.Alerts.MinInterval = Duration(5 * time.Minute)
		}
		if c.Alerts.QuotaLowPct == 0 {
			c.Alerts.QuotaLowPct = 20
		}
		if c.Alerts.Timeout == 0 {
			c.Alerts.Timeout = Duration(5 * time.Second)
		}
	}
	if c.Routing.Retry.BaseBackoff == 0 {
		c.Routing.Retry.BaseBackoff = Duration(500 * time.Millisecond)
	}
	if c.Routing.Retry.MaxWait == 0 {
		c.Routing.Retry.MaxWait = Duration(8 * time.Second)
	}
	if c.Routing.Retry.Jitter == 0 {
		c.Routing.Retry.Jitter = 0.2
	}

	if c.Context.CompressRatio == 0 {
		c.Context.CompressRatio = DefaultCompressRatio
	}
	if c.Context.KeepRecentMessages == 0 {
		c.Context.KeepRecentMessages = DefaultKeepRecentMessages
	}

	r := &c.Redis
	if r.AddrEnv == "" {
		r.AddrEnv = "REDIS_ADDR"
	}
	if r.PasswordEnv == "" {
		r.PasswordEnv = "REDIS_PASSWORD"
	}
	if r.PoolSize == 0 {
		r.PoolSize = 32
	}
	if r.ResponsesTTL == 0 {
		r.ResponsesTTL = Duration(720 * time.Hour)
	}

	if c.Routing.MaxAttempts == 0 {
		// 3 次：首选失败后，同套餐的模型被跳过（额度是套餐级的），
		// 兜底链上至少还有一个别的厂商可试（§6.5）。
		c.Routing.MaxAttempts = 3
	}
	if c.Routing.OnSubscriptionExhausted == "" {
		c.Routing.OnSubscriptionExhausted = SubscriptionExhaustedRoute
	}
	if c.Routing.Sticky.Bonus == 0 {
		c.Routing.Sticky.Bonus = 0.02
	}
	if c.Routing.Sticky.TTL == 0 {
		c.Routing.Sticky.TTL = Duration(30 * time.Minute)
	}

	a := &c.Admin
	if a.Addr == "" {
		a.Addr = "127.0.0.1:10008"
	}
	if a.TokenEnv == "" {
		a.TokenEnv = "GW_ADMIN_TOKEN"
	}
	if a.TokenFile == "" {
		a.TokenFile = defaultAdminTokenFile()
	}
	if a.OverridesFile == "" {
		a.OverridesFile = "data/overrides.yaml"
	}
	if a.AuditLog == "" {
		a.AuditLog = "logs/admin-audit.jsonl"
	}
	if a.MaxBodyBytes == 0 {
		a.MaxBodyBytes = 1 << 20
	}

	// 看板会话表默认与管理令牌同目录落盘：登录状态跨重启保留，
	// 升级或改配置重启后不用重新输令牌。
	if c.UI.SessionFile == "" && a.TokenFile != "" {
		c.UI.SessionFile = filepath.Join(filepath.Dir(a.TokenFile), "ui-sessions.json")
	}

	u := &c.UI
	if u.Addr == "" {
		u.Addr = "127.0.0.1:10009"
	}
	if u.SessionTTL == 0 {
		u.SessionTTL = Duration(12 * time.Hour)
	}

	au := &c.AdminUI
	if au.SessionTTL == 0 {
		au.SessionTTL = Duration(12 * time.Hour)
	}

	for i := range c.FreeModels.Sources {
		src := &c.FreeModels.Sources[i]
		if src.Interval == 0 {
			src.Interval = Duration(6 * time.Hour)
		}
		if src.Tier == "" {
			src.Tier = TierLight
		}
		if src.Quality == 0 {
			src.Quality = 0.75
		}
	}
	if a.TokenFile != "" {
		if au.CredentialsFile == "" {
			au.CredentialsFile = filepath.Join(filepath.Dir(a.TokenFile), "admin-console.json")
		}
		if au.SessionFile == "" {
			au.SessionFile = filepath.Join(filepath.Dir(a.TokenFile), "admin-console-sessions.json")
		}
	}

	if c.Protocols.AnthropicMessages.Version == "" {
		c.Protocols.AnthropicMessages.Version = "2023-06-01"
	}

	if c.Cache.L1Exact.TTL == 0 {
		c.Cache.L1Exact.TTL = Duration(24 * time.Hour)
	}
	if c.Cache.L1Exact.MaxEntries == 0 {
		c.Cache.L1Exact.MaxEntries = 1024
	}
	if c.Cache.L1Exact.MaxBytes == 0 {
		c.Cache.L1Exact.MaxBytes = 256 << 20 // 256 MiB
	}

	h := &c.Health
	if h.FailureThreshold == 0 {
		h.FailureThreshold = 5
	}
	if h.Cooldown == 0 {
		h.Cooldown = Duration(30 * time.Second)
	}
	if h.ProbeTimeout == 0 {
		h.ProbeTimeout = Duration(30 * time.Second)
	}
	if h.TimeoutThreshold == 0 {
		h.TimeoutThreshold = 3
	}
	if h.FailureRateWindow == 0 {
		h.FailureRateWindow = 50
	}
	if h.FailureRateMinSamples == 0 {
		h.FailureRateMinSamples = 20
	}
	if h.LatencyWindow == 0 {
		h.LatencyWindow = 50
	}

	if c.Agents.IdentifyHeader == "" {
		c.Agents.IdentifyHeader = "X-GW-Agent"
	}
	if c.Agents.UnknownModel == "" {
		c.Agents.UnknownModel = UnknownRoute
	}
	if len(c.Agents.AuthHeaders) == 0 {
		c.Agents.AuthHeaders = []string{"x-api-key", "authorization"}
	}

	t := &c.Telemetry
	if t.ShadowMaxConcurr == 0 {
		t.ShadowMaxConcurr = 2
	}
	if t.ShadowTimeout == 0 {
		t.ShadowTimeout = Duration(120 * time.Second)
	}

	// 日志轮转默认开启（§17.3 第 14 项）。决策日志随请求量线性增长，
	// 影子日志含完整 prompt 与两份输出，两者都不应无限增长。
	//
	// 默认值在 LogRotationConfig.Resolve 里套用：这些字段都是指针，
	// 「省略」与「显式设为 0」必须能区分——省略套用默认值，
	// 显式为 0 表示关闭对应行为（如 max_bytes: 0 = 不按大小轮转）。

	sched := &c.Scheduling
	if sched.Workers == 0 {
		sched.Workers = 2
	}
	if sched.MaxQueue == 0 {
		sched.MaxQueue = 1000
	}
	if sched.TaskTTL == 0 {
		sched.TaskTTL = Duration(168 * time.Hour)
	}
	if sched.PollInterval == 0 {
		sched.PollInterval = Duration(30 * time.Second)
	}
	if sched.MaxTaskBytes == 0 {
		sched.MaxTaskBytes = 1 << 20 // 1 MiB
	}
}

// defaultAdminTokenFile 返回跨目录稳定的默认 token 文件路径（用户级）。
// os.UserHomeDir 不可用时回退到相对项目目录的 data/admin-token。
func defaultAdminTokenFile() string {
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return filepath.Join(home, ".llmgw", "admin-token")
	}
	return "data/admin-token"
}

// DefaultAdminTokenFile 暴露默认 admin token 文件路径，供 serve 与 CLI 共用，
// 保证「任意目录执行 CLI」时仍能读到同一个 token。
func DefaultAdminTokenFile() string { return defaultAdminTokenFile() }

// Store 持有当前生效的配置快照。读路径无锁，热加载时整体替换。
type Store struct {
	ptr atomic.Pointer[Config]
	// base 是最近一次 Set 的外部配置；dyn 是按 provider 分组的动态模型
	// （免费模型自动发现写入），Get 返回 base + dyn 合并后的快照。
	mu   sync.Mutex
	base *Config
	dyn  map[string][]ModelConfig
}

// NewStore 以一份已校验的配置创建快照。
func NewStore(c *Config) *Store {
	s := &Store{}
	s.Set(c)
	return s
}

// Get 返回当前配置快照。调用方不得修改返回值。
func (s *Store) Get() *Config { return s.ptr.Load() }

// Set 整体替换配置快照（保留已写入的动态模型叠加）。
func (s *Store) Set(c *Config) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.base = c
	s.ptr.Store(s.mergedLocked())
}

// SetDynamicModels 替换某个 provider 的动态模型（如自动发现的免费模型），
// 立即对路由与模型池查询生效。传空切片即清除该 provider 的动态模型。
func (s *Store) SetDynamicModels(provider string, models []ModelConfig) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.dyn == nil {
		s.dyn = make(map[string][]ModelConfig)
	}
	if len(models) == 0 {
		delete(s.dyn, provider)
	} else {
		s.dyn[provider] = append([]ModelConfig(nil), models...)
	}
	if s.base != nil {
		s.ptr.Store(s.mergedLocked())
	}
}

// IsDynamicModel 判断某个模型是否来自动态叠加层（免费模型自动发现），
// 而非配置文件里手工声明的模型。
func (s *Store) IsDynamicModel(provider, id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, m := range s.dyn[provider] {
		if m.ID == id {
			return true
		}
	}
	return false
}

func (s *Store) mergedLocked() *Config {
	if s.base == nil || len(s.dyn) == 0 {
		return s.base
	}
	eff := *s.base
	seen := make(map[string]bool, len(s.base.Models))
	models := make([]ModelConfig, 0, len(s.base.Models)+8)
	for _, m := range s.base.Models {
		seen[m.Provider+"/"+m.ID] = true
		models = append(models, m)
	}
	providers := make([]string, 0, len(s.dyn))
	for p := range s.dyn {
		providers = append(providers, p)
	}
	sort.Strings(providers)
	for _, p := range providers {
		for _, m := range s.dyn[p] {
			ref := m.Provider + "/" + m.ID
			if seen[ref] {
				// 配置里手工写了同 ID 的模型时，以手工配置为准。
				continue
			}
			seen[ref] = true
			models = append(models, m)
		}
	}
	eff.Models = models
	return &eff
}
