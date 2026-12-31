// Command llmgw 是网关的唯一二进制：serve 启动服务，其余子命令是管理客户端。
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"runtime"
	"strings"
	"syscall"
	"time"
	_ "time/tzdata"

	"github.com/redis/go-redis/v9"

	"github.com/myhfw003/large-model-routing-gateway/internal/admin"
	"github.com/myhfw003/large-model-routing-gateway/internal/cache"
	"github.com/myhfw003/large-model-routing-gateway/internal/config"
	"github.com/myhfw003/large-model-routing-gateway/internal/console"
	"github.com/myhfw003/large-model-routing-gateway/internal/cost"
	"github.com/myhfw003/large-model-routing-gateway/internal/freemodels"
	"github.com/myhfw003/large-model-routing-gateway/internal/health"
	"github.com/myhfw003/large-model-routing-gateway/internal/identity"
	"github.com/myhfw003/large-model-routing-gateway/internal/limit"
	"github.com/myhfw003/large-model-routing-gateway/internal/metrics"
	"github.com/myhfw003/large-model-routing-gateway/internal/protocol/responses"
	"github.com/myhfw003/large-model-routing-gateway/internal/provider"
	"github.com/myhfw003/large-model-routing-gateway/internal/quota"
	"github.com/myhfw003/large-model-routing-gateway/internal/server"
	"github.com/myhfw003/large-model-routing-gateway/internal/tasks"
	"github.com/myhfw003/large-model-routing-gateway/internal/telemetry"
	usageStorePkg "github.com/myhfw003/large-model-routing-gateway/internal/usage"
	"github.com/myhfw003/large-model-routing-gateway/internal/webui"
)

var (
	// version 与 buildTime 由构建时注入（见 Makefile 的 LDFLAGS 与 .goreleaser.yaml）。
	// 这里的默认值只是占位：直接 `go build` 而不注入时，version 会是 "dev"，
	// 便于一眼看出这不是正式构建的产物。
	version   = "dev"
	buildTime = "unknown"
)

// formatBuildTime 把构建时注入的 UTC 时间戳转成北京时间显示。
//
// 构建时统一注入 UTC（Makefile 用 date -u、goreleaser 用 .Date），
// 展示层再换算成本地时区，避免构建机器时区不同导致版本信息含义漂移。
// 中国自 1991 年起不再使用夏令时，北京时间恒为 UTC+8，因此用固定偏移，
// 不依赖运行环境是否安装了 tzdata。
func formatBuildTime(s string) string {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		// unknown / dev 构建或非 RFC3339 的旧产物，原样返回。
		return s
	}
	beijing := time.FixedZone("CST", 8*60*60)
	return t.In(beijing).Format("2006-01-02 15:04:05")
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "错误:", err)
		code := 1
		var ee *exitError
		if errors.As(err, &ee) {
			code = ee.Code
		}
		os.Exit(code)
	}
}

func run(args []string) error {
	if len(args) == 0 {
		usage()
		return nil
	}
	switch args[0] {
	case "serve":
		return cmdServe(args[1:])
	case "init":
		return cmdInit(args[1:])
	case "version":
		fmt.Printf("llmgw %s\n构建时间: %s（北京时间）\nGo 版本: %s\n", version, formatBuildTime(buildTime), runtime.Version())
		return nil
	case "doctor":
		return cmdDoctor(args[1:])
	case "status", "config", "model", "quota", "agent", "decision", "usage", "key", "payg":
		return cmdAdmin(args)
	case "-h", "--help", "help":
		usage()
		return nil
	default:
		usage()
		return &exitError{Code: 1, Msg: fmt.Sprintf("未知子命令 %q", args[0])}
	}
}

func usage() {
	fmt.Print(`llmgw —— 大模型路由网关

用法:
  llmgw init [-o configs/config.yaml] [--provider deepseek,minimax]   生成配置
  llmgw serve [-c configs/config.yaml]   启动网关
  llmgw doctor [-c ...] [--json]         启动前自检
  llmgw version                          版本信息

管理命令（经 loopback 管理 API）:
  status · config get|set|unset|reload|diff|history|restore · model list|show|enable|disable|pin|unpin|pins
  quota status|set|cooldown clear · agent list|snippet · decision tail|replay · key list|create|revoke
  payg on|off|status        临时放行按量模型（MiniMax 额度用尽时用 DeepSeek 顶上）
  usage [--since 24h] [--group-by model] [--json]   按模型/厂商/客户端/Agent/会话(session) 汇总用量
  usage --by day|week|month [--since 30d|2026-11-01] [--group-by model] [--json]
                                                      按天/周/月汇总每个模型的用量
`)
}

// loadConfig 读取主配置。只做结构校验：模型可能定义在上游配置文件里，
// 模型池的完整检查在合并之后做。
func loadConfig(path string) (*config.Config, error) {
	cfg, err := config.LoadBase(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("%w\n提示：还没有配置文件，先运行 llmgw init -o %s", err, path)
		}
		return nil, err
	}
	return cfg, nil
}

// loadFullConfig 按「主配置 ⊕ 上游配置 ⊕ 覆盖」加载，用于 doctor 展示真实生效的模型池。
func loadFullConfig(cfgPath string, upstreamPaths []string) (*config.Config, error) {
	base, err := config.LoadBase(cfgPath)
	if err != nil {
		return nil, err
	}
	return config.LoadLayeredMulti([]string{cfgPath}, upstreamPaths, base.Admin.OverridesFile)
}

// isLoopbackAddr 判断监听地址是否只绑回环。
//
// 空 host（如 ":10009"）按所有网卡处理，不算回环。
func isLoopbackAddr(addr string) bool {
	host, _, err := net.SplitHostPort(strings.TrimSpace(addr))
	if err != nil {
		return false
	}
	switch strings.ToLower(host) {
	case "localhost", "127.0.0.1", "::1":
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func cmdServe(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	cfgPath := fs.String("c", "configs/config.yaml", "配置文件路径")
	upstreamPaths := &pathList{}
	fs.Var(upstreamPaths, "upstream", "上游厂商配置文件路径（可重复；只允许 providers/models/pricing/plans/model_aliases）")
	if err := fs.Parse(args); err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	startedAt := time.Now()

	base, err := loadConfig(*cfgPath)
	if err != nil {
		return err
	}
	cfg, err := config.LoadLayeredMulti([]string{*cfgPath}, *upstreamPaths, base.Admin.OverridesFile)
	if err != nil {
		return err
	}
	if _, err := cost.ParseSchedule(cfg.Pricing.PeakHours); err != nil {
		return fmt.Errorf("pricing.peak_hours 无法解析: %w", err)
	}
	managedKeys, err := identity.OpenManagedStore(cfg.Server.KeyFile)
	if err != nil {
		return err
	}
	keys, keyWarnings, err := identity.NewKeyRingWithManaged(cfg, os.Getenv, managedKeys)
	if err != nil {
		return err
	}
	providers, providerWarnings := provider.NewRegistry(cfg, os.Getenv)
	decisions, err := telemetry.NewDecisionLoggerWithOptions(cfg.Telemetry.DecisionLog,
		telemetry.DecisionOptions(cfg.Telemetry.LogRotation))
	if err != nil {
		return fmt.Errorf("打开决策日志: %w", err)
	}
	defer decisions.Close()

	var shadowLog *telemetry.ShadowLogger
	if cfg.Telemetry.ShadowLog != "" {
		shadowLog, err = telemetry.NewShadowLoggerWithOptions(cfg.Telemetry.ShadowLog,
			telemetry.ShadowOptions(cfg.Telemetry.LogRotation))
		if err != nil {
			return fmt.Errorf("打开影子对比日志: %w", err)
		}
		defer shadowLog.Close()
	}

	var usageStore *usageStorePkg.Store
	if cfg.Telemetry.UsageDB != "" {
		usageStore, err = usageStorePkg.Open(cfg.Telemetry.UsageDB, cfg.Telemetry.UsageRetention.Std())
		if err != nil {
			return fmt.Errorf("打开用量库: %w", err)
		}
		defer usageStore.Close()
	}

	store := config.NewStore(cfg)
	// 免费模型自动发现：定期拉取配置的 provider 免费模型名单，写入动态模型叠加层。
	go freemodels.New(store, os.Getenv, nil).Run(ctx)
	breaker := health.NewWith(healthConfig(cfg.Health))
	quotaManager, rdb := setupQuota(ctx, cfg, store, providers.HTTPClient())
	prom := metrics.New()
	startMetricsServer(ctx, cfg.Telemetry.MetricsAddr, prom, quotaManager, breaker)
	var responseStore responses.Store = responses.NewMemoryStore()
	var l1Cache cache.Cache = cache.NewMemory(cfg.Cache.L1Exact.MaxEntries, cfg.Cache.L1Exact.MaxBytes)
	// 延迟任务队列与额度后端共用 Redis；未配置 Redis 时退回进程内存储，
	// 重启会丢失排队任务（与额度在途预扣同样的限制，§12）。
	var taskStore tasks.Store = tasks.NewMemoryStore()
	if rdb != nil {
		responseStore = responses.NewRedisStore(rdb)
		l1Cache = cache.NewRedis(rdb)
		taskStore = tasks.NewRedisStore(rdb)
	}
	srv, err := server.New(server.Deps{
		Config:    store,
		Keys:      keys,
		Providers: providers,
		Health:    breaker,
		Decisions: decisions,
		Shadow:    shadowLog,
		Responses: responseStore,
		Quota:     quotaManager,
		Cache:     l1Cache,
		Metrics:   prom,
		TaskStore: taskStore,
		Usage:     usageStore,
	})
	if err != nil {
		return err
	}
	// 重启后从用量库回填日/周预算已用量，避免预算归零后当天的额度被重复放行。
	if usageStore != nil && usageStore.Available() {
		now := time.Now()
		seed := func(since time.Time) []server.BudgetSeed {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			totals, err := usageStore.BudgetTotals(ctx, since)
			if err != nil {
				log.Printf("读取预算回填用量失败: %v", err)
				return nil
			}
			out := make([]server.BudgetSeed, 0, len(totals))
			for _, t := range totals {
				out = append(out, server.BudgetSeed{
					Client: t.Client, Agent: t.Agent, Provider: t.Provider, Model: t.Model,
					Tokens: t.Tokens, Cost: t.Cost,
				})
			}
			return out
		}
		srv.SeedBudgets(seed(limit.DayStart(now)), seed(limit.WeekStart(now)), now)
	}

	// 额度低/耗尽后台告警检查（alerts.webhook_url 未配置时不发请求）。
	go srv.RunAlerts(ctx)

	// reload 是所有热加载路径的唯一入口：基线 ⊕ 上游 ⊕ overrides → 校验 → 原子替换。
	reload := func() error {
		next, err := config.LoadLayeredMulti([]string{*cfgPath}, *upstreamPaths, store.Get().Admin.OverridesFile)
		if err != nil {
			return err
		}
		if _, err := cost.ParseSchedule(next.Pricing.PeakHours); err != nil {
			return fmt.Errorf("pricing.peak_hours 无法解析: %w", err)
		}
		newKeys, warnings, err := identity.NewKeyRingWithManaged(next, os.Getenv, managedKeys)
		if err != nil {
			return err
		}
		srv.Reload(next, newKeys)
		breaker.SetConfig(healthConfig(next.Health))
		// 额度同步循环要按新配置重建：新增的套餐否则永远不会同步
		// （闸门拿不到余量快照，会直接拒绝该套餐的模型），
		// 改过的 URL / 间隔 / 密钥环境变量也还是按旧值跑。
		if quotaManager != nil {
			quotaManager.RunSync(ctx)
		}
		for _, w := range warnings {
			log.Printf("告警: %s", w)
		}
		return nil
	}

	for _, w := range append(keyWarnings, providerWarnings...) {
		log.Printf("告警: %s", w)
	}
	for _, w := range inertConfigWarnings(cfg) {
		log.Printf("告警: %s", w)
	}
	logStartup(cfg, keys, *cfgPath)

	go watchSIGHUP(ctx, reload)
	go srv.RunDeferred(ctx)

	var adminSrv *admin.Server
	var usageQuerier admin.UsageQuerier
	if usageStore != nil {
		usageQuerier = usageStore
	}
	adminEnabled := cfg.Admin.AdminEnabled()
	uiEnabled := cfg.UI.UIEnabled()
	var token string
	if adminEnabled || uiEnabled {
		t, terr := ensureAdminToken(cfg.Admin.TokenEnv, cfg.Admin.TokenFile, cfg.Admin.TokenSharedMode())
		if terr != nil {
			log.Printf("管理令牌不可用：%v（管理 API 与看板均不启动）", terr)
		} else {
			token = t
		}
	}
	if token != "" && adminEnabled {
		var consoleHandler http.Handler
		if cfg.AdminUI.AdminUIEnabled() {
			creds, initialPwd, cerr := console.OpenCredentialStore(cfg.AdminUI.CredentialsFile)
			if cerr != nil {
				log.Printf("管理端页面未启动：%v", cerr)
			} else {
				consoleSrv, cerr := console.New(console.Deps{
					AdminAddr:   cfg.Admin.Addr,
					AdminToken:  token,
					Version:     version,
					Credentials: creds,
					SessionTTL:  cfg.AdminUI.SessionTTL.Std(),
					SessionFile: cfg.AdminUI.SessionFile,
					Start:       startedAt,
				})
				if cerr != nil {
					return fmt.Errorf("启动管理端页面: %w", cerr)
				}
				consoleHandler = consoleSrv.Handler()
				if initialPwd != "" {
					log.Printf("管理端页面首次启动：已创建管理员账号 %s，初始密码 %s（管理端地址 http://%s/console/，请登录后尽快修改）",
						creds.Username(), initialPwd, cfg.Admin.Addr)
				}
			}
		} else {
			log.Printf("管理端页面已禁用（admin_ui.enabled=false）")
		}
		if cfg.Admin.AllowNonLoopback {
			log.Printf("高危告警: admin.allow_non_loopback=true，管理 API 与 /console/ 管理端将接受非回环来源（%s）", cfg.Admin.Addr)
		}
		adminSrv, err = admin.New(admin.Deps{
			Config:           store,
			Console:          consoleHandler,
			BasePath:         *cfgPath,
			UpstreamPaths:    *upstreamPaths,
			OverridesPath:    cfg.Admin.OverridesFile,
			Version:          version,
			Health:           breaker,
			ManagedKeys:      managedKeys,
			Quota:            quotaManager,
			Usage:            usageQuerier,
			Metrics:          prom,
			DecisionsPath:    cfg.Telemetry.DecisionLog,
			AdminAddr:        cfg.Admin.Addr,
			Token:            token,
			AllowNonLoopback: cfg.Admin.AllowNonLoopback,
			AuditPath:        cfg.Admin.AuditLog,
			AuditOptions:     telemetry.AuditOptions(cfg.Telemetry.LogRotation),
			Reload:           reload,
			Payg:             srv.PaygBypass(),
		})
		if err != nil {
			return fmt.Errorf("启动管理 API: %w", err)
		}
		defer adminSrv.Close()
		go func() {
			if err := adminSrv.ListenAndServe(ctx); err != nil && ctx.Err() == nil {
				log.Printf("管理 API 退出: %v", err)
			}
		}()
	} else if !adminEnabled {
		log.Printf("管理 API 已禁用（admin.enabled=false），仅业务面可用")
	}

	if token != "" && uiEnabled {
		var uiUsage webui.UsageQuerier
		if usageStore != nil {
			uiUsage = usageStore
		}
		uiSrv, err := webui.New(webui.Deps{
			Config:      store,
			Usage:       uiUsage,
			Quota:       quotaManager,
			Health:      breaker,
			Token:       token,
			Version:     version,
			Addr:        cfg.UI.Addr,
			SessionTTL:  cfg.UI.SessionTTL.Std(),
			SessionFile: cfg.UI.SessionFile,
			Start:       startedAt,
		})
		if err != nil {
			return fmt.Errorf("启动看板: %w", err)
		}
		if !isLoopbackAddr(cfg.UI.Addr) {
			log.Printf("高危告警: 看板绑定非回环地址（%s），同网段可访问，需管理令牌登录", cfg.UI.Addr)
		}
		go func() {
			if err := uiSrv.ListenAndServe(ctx); err != nil && ctx.Err() == nil {
				log.Printf("看板退出: %v", err)
			}
		}()
	} else if !uiEnabled {
		log.Printf("看板已禁用（ui.enabled=false）")
	}

	err = srv.ListenAndServe(ctx)
	// 关闭前给在途影子调用一点时间落盘；超时即放弃，不阻塞退出。
	srv.WaitShadow(5 * time.Second)
	// 延迟任务 worker 可能正在执行任务，它还要写用量明细与决策日志，
	// 这些依赖在函数返回后的 defer 里才关闭，必须等它收尾。
	srv.WaitDeferred(10 * time.Second)
	srv.WaitAlerts(2 * time.Second)
	return err
}

// setupQuota 选择额度后端：REDIS_ADDR 已设置则用 Redis，否则进程内存储。
// Redis 配置了但连不上时使用 unavailable 模式，闸门会拒绝订阅模型（§15）。
func setupQuota(ctx context.Context, cfg *config.Config, store *config.Store, httpClient *http.Client) (*quota.Manager, *redis.Client) {
	var backend quota.Backend
	var rdb *redis.Client
	mode := "memory"

	addr := os.Getenv(cfg.Redis.AddrEnv)
	if addr == "" {
		backend = quota.NewMemoryBackend()
		log.Printf("告警: %s 未设置，额度管理使用进程内存储（仅单进程；重启丢失在途预扣）", cfg.Redis.AddrEnv)
	} else {
		client := redis.NewClient(&redis.Options{
			Addr:     addr,
			Password: os.Getenv(cfg.Redis.PasswordEnv),
			DB:       cfg.Redis.DB,
			PoolSize: cfg.Redis.PoolSize,
		})
		if err := client.Ping(ctx).Err(); err != nil {
			log.Printf("告警: Redis 不可用（%v），订阅模型将被额度闸门拒绝", err)
			_ = client.Close()
			mode = "unavailable"
		} else {
			rdb = client
			backend = quota.NewRedisBackend(client)
			mode = "redis"
			log.Printf("额度存储: Redis %s（db=%d）", addr, cfg.Redis.DB)
		}
	}

	m := quota.NewManager(store, backend, mode, os.Getenv, httpClient)
	go m.RunSync(ctx)
	return m, rdb
}

// startMetricsServer 在独立端口暴露 /metrics，并定期刷新额度/熔断 gauge。
func startMetricsServer(ctx context.Context, addr string, m *metrics.Metrics, qm *quota.Manager, breaker *health.Registry) {
	if addr == "" {
		return
	}
	srv := &http.Server{Addr: addr, Handler: m.Handler(), ReadHeaderTimeout: 5 * time.Second}
	go func() {
		log.Printf("Prometheus 指标监听 %s", addr)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Printf("指标服务退出: %v", err)
		}
	}()
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	}()
	go func() {
		refresh := func() {
			for _, st := range qm.Statuses(ctx) {
				if st.Snapshot != nil {
					m.SetQuota(st.Plan, st.Snapshot.PctRemaining)
				}
			}
			for model, status := range breaker.Snapshot() {
				m.SetBreaker(model, !status.Healthy, status.HalfOpen)
			}
		}
		refresh()
		ticker := time.NewTicker(15 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				refresh()
			}
		}
	}()
}

func watchSIGHUP(ctx context.Context, reload func() error) {
	hup := make(chan os.Signal, 1)
	signal.Notify(hup, syscall.SIGHUP)
	defer signal.Stop(hup)

	for {
		select {
		case <-ctx.Done():
			return
		case <-hup:
			if err := reload(); err != nil {
				log.Printf("SIGHUP 重新加载失败，保留旧配置: %v", err)
				continue
			}
			log.Printf("SIGHUP: 配置已重新加载")
		}
	}
}

func logStartup(cfg *config.Config, keys *identity.KeyRing, cfgPath string) {
	log.Printf("llmgw %s 已加载配置 %s", version, cfgPath)
	log.Printf("模型池: %d 个；虚拟 Key: %v", len(cfg.Models), keys.Names())
	if keys.Empty() && !cfg.Server.AllowAnonymous {
		log.Printf("提示: 尚未创建任何虚拟 Key，业务面请求会返回 401；请在 Web 看板（http://%s）或执行 llmgw key create 创建，创建后立即生效", cfg.UI.Addr)
	}
	log.Printf("路由模式: %s；兜底链: %v", cfg.Routing.Mode, cfg.Routing.Fallback)
	if cfg.Scheduling.Enabled {
		log.Printf("分时段调度: 已启用（并发 %d，队列上限 %d，轮询间隔 %s）；高峰期的 X-GW-Deferrable 请求返回 202 并在空闲时段执行",
			cfg.Scheduling.Workers, cfg.Scheduling.MaxQueue, cfg.Scheduling.PollInterval.Std())
	}
	if cfg.Telemetry.UsageDB != "" {
		retention := "永久"
		if cfg.Telemetry.UsageRetention.Std() > 0 {
			retention = cfg.Telemetry.UsageRetention.Std().String()
		}
		log.Printf("用量明细: SQLite %s（保留 %s）", cfg.Telemetry.UsageDB, retention)
	}
	if cfg.Telemetry.ShadowTrafficRatio > 0 {
		log.Printf("影子流量: 抽样 %.2f%%，基线 %s，日志 %s（含完整 prompt 与输出，注意保留期）",
			cfg.Telemetry.ShadowTrafficRatio*100, shadowBaseline(cfg), cfg.Telemetry.ShadowLog)
	}
	log.Printf("Agent 接入地址:")
	log.Printf("  Anthropic 系（Claude Code 等，裸 origin）: ANTHROPIC_BASE_URL=http://%s", cfg.Server.Addr)
	log.Printf("  OpenAI 系（Codex / WorkBuddy / Cline 等，带 /v1）: base_url=http://%s/v1", cfg.Server.Addr)
	log.Printf("管理 API: 监听 %s（仅回环；token 取 %s 或 %s）", cfg.Admin.Addr, cfg.Admin.TokenEnv, cfg.Admin.TokenFile)
}

func cmdDoctor(args []string) error {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	cfgPath := fs.String("c", "configs/config.yaml", "配置文件路径")
	upstreamPaths := &pathList{}
	fs.Var(upstreamPaths, "upstream", "上游厂商配置文件路径（可重复）")
	jsonOut := fs.Bool("json", false, "输出 JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}

	type check struct {
		Name   string `json:"name"`
		OK     bool   `json:"ok"`
		Detail string `json:"detail"`
	}
	var checks []check
	fail := false
	add := func(name string, ok bool, detail string) {
		checks = append(checks, check{Name: name, OK: ok, Detail: detail})
		if !ok {
			fail = true
		}
	}

	cfg, err := loadConfig(*cfgPath)
	if err != nil {
		add("配置", false, err.Error())
	} else if len(cfg.Models) == 0 && len(*upstreamPaths) > 0 {
		// 两文件部署下模型池在上游配置里，基线 0 个模型是正常的。
		add("配置", true, "已加载主配置（模型池在上游配置里，见合并配置）")
	} else {
		add("配置", true, fmt.Sprintf("已加载 %d 个模型", len(cfg.Models)))
	}

	// 上游配置文件单独自检：段写错、字段拼错都在这里报出来。
	if len(*upstreamPaths) > 0 {
		for _, p := range *upstreamPaths {
			data, rerr := os.ReadFile(p)
			if rerr != nil {
				add("上游配置", false, fmt.Sprintf("读取 %s: %v", p, rerr))
				continue
			}
			if _, _, perr := config.ParseUpstream(data, p); perr != nil {
				add("上游配置", false, perr.Error())
				continue
			}
			add("上游配置", true, p)
		}
		// 合并后的模型数才是真实生效的模型池。
		if full, ferr := loadFullConfig(*cfgPath, *upstreamPaths); ferr == nil {
			add("合并配置", true, fmt.Sprintf("主配置 ⊕ 上游配置共 %d 个模型", len(full.Models)))
			// 虚拟 Key 与上游密钥都定义在主配置里，但厂商与模型在上游文件里，
			// 后面必须按合并后的配置检查——只看基线会在两文件部署下给出假 OK
			// （基线没有 providers，逐项检查自然无告警）。
			cfg = full
		} else {
			add("合并配置", false, ferr.Error())
		}
	}

	if cfg != nil {
		managed, merr := identity.OpenManagedStore(cfg.Server.KeyFile)
		if merr != nil {
			add("托管 Key", false, merr.Error())
		} else if n := managed.ActiveCount(); n > 0 {
			add("托管 Key", true, fmt.Sprintf("%s 中有 %d 把有效托管 Key", managed.Path(), n))
		}
		kr, warnings, err := identity.NewKeyRingWithManaged(cfg, os.Getenv, managed)
		if err != nil {
			add("虚拟 Key", false, err.Error())
		} else {
			var detail string
			switch {
			case !kr.Empty():
				detail = fmt.Sprintf("虚拟 Key 可用（%v）", kr.Names())
			case cfg.Server.AllowAnonymous:
				detail = "匿名模式（server.allow_anonymous=true，未创建任何虚拟 Key 也放行）"
			default:
				detail = "尚无虚拟 Key：可正常启动，业务请求会返回 401；请在看板或 llmgw key create 创建"
			}
			if len(warnings) > 0 {
				detail += fmt.Sprintf("；%d 条告警: %v", len(warnings), warnings)
			}
			add("虚拟 Key", true, detail)
		}

		_, pWarnings := provider.NewRegistry(cfg, os.Getenv)
		usable := false
		for _, p := range cfg.Providers {
			for _, env := range []string{p.APIKeyEnv, p.SubscriptionKeyEnv, p.PaygKeyEnv} {
				if env != "" && os.Getenv(env) != "" {
					usable = true
				}
			}
		}
		switch {
		case len(pWarnings) == 0:
			add("上游密钥", true, "所有引用的环境变量均已设置")
		case usable:
			add("上游密钥", true, "至少一个厂商可用；"+detailOrOK(pWarnings, ""))
		default:
			add("上游密钥", false, "没有任何上游密钥可用；"+detailOrOK(pWarnings, ""))
		}

		logger, err := telemetry.NewDecisionLogger(cfg.Telemetry.DecisionLog)
		if err != nil {
			add("决策日志", false, err.Error())
		} else {
			_ = logger.Close()
			add("决策日志", true, cfg.Telemetry.DecisionLog)
		}

		if cfg.Telemetry.ShadowTrafficRatio > 0 {
			shadow, err := telemetry.NewShadowLogger(cfg.Telemetry.ShadowLog)
			if err != nil {
				add("影子对比日志", false, err.Error())
			} else {
				_ = shadow.Close()
				add("影子对比日志", true, fmt.Sprintf("%s（抽样比例 %.2f%%，基线 %s）",
					cfg.Telemetry.ShadowLog, cfg.Telemetry.ShadowTrafficRatio*100,
					shadowBaseline(cfg)))
			}
		}

		switch {
		case os.Getenv(cfg.Admin.TokenEnv) != "":
			add("管理 Token", true, fmt.Sprintf("%s 已设置", cfg.Admin.TokenEnv))
		default:
			if _, ok, _ := loadAdminTokenFile(cfg.Admin.TokenFile); ok {
				add("管理 Token", true, fmt.Sprintf("%s 已生成（%s）", cfg.Admin.TokenEnv, cfg.Admin.TokenFile))
			} else {
				add("管理 Token", true, fmt.Sprintf("%s 未设置，serve 启动时将自动生成并写入 %s", cfg.Admin.TokenEnv, cfg.Admin.TokenFile))
			}
		}
	}

	if *jsonOut {
		fmt.Println(mustJSON(checks))
	} else {
		for _, c := range checks {
			mark := "OK "
			if !c.OK {
				mark = "FAIL"
			}
			fmt.Printf("[%s] %s: %s\n", mark, c.Name, c.Detail)
		}
	}
	if fail {
		return fmt.Errorf("自检未通过")
	}
	return nil
}

// shadowBaseline 描述影子基线模型：显式配置或「自动选质量最高的 strong 档」。
func shadowBaseline(cfg *config.Config) string {
	if cfg.Telemetry.ShadowModel != "" {
		return cfg.Telemetry.ShadowModel
	}
	return "自动（quality 最高的 strong 档）"
}

// healthConfig 把 YAML 配置转成熔断器参数。
func healthConfig(c config.HealthConfig) health.Config {
	return health.Config{
		FailureThreshold:      c.FailureThreshold,
		Cooldown:              c.Cooldown.Std(),
		ProbeTimeout:          c.ProbeTimeout.Std(),
		TimeoutThreshold:      c.TimeoutThreshold,
		FailureRateWindow:     c.FailureRateWindow,
		FailureRateMinSamples: c.FailureRateMinSamples,
		FailureRateThreshold:  c.FailureRateThreshold,
		LatencyWindow:         c.LatencyWindow,
	}
}

func detailOrOK(warnings []string, okDetail string) string {
	if len(warnings) == 0 {
		return okDetail
	}
	out := ""
	for i, w := range warnings {
		if i > 0 {
			out += "；"
		}
		out += w
	}
	return out
}

func mustJSON(v any) string {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return "{}"
	}
	return string(data)
}

// pathList 收集可重复的 flag 值。serve 的 --upstream 可以给多次，
// 按给定顺序叠加，后面的覆盖前面的。
type pathList []string

func (p *pathList) String() string { return strings.Join(*p, ",") }

func (p *pathList) Set(v string) error {
	*p = append(*p, v)
	return nil
}

// inertConfigWarnings 对「配置里有、代码里没接」的字段给出告警。
//
// 这几项在结构体、默认值、示例配置里都存在，用户改了却没有任何效果，
// 属于最难自查的一类问题（看起来配了，行为不变）。在接入实现之前，
// 至少要在启动时说清楚，别让人以为是调参没到火候。
func inertConfigWarnings(cfg *config.Config) []string {
	var out []string
	if cfg.Server.MaxConcurrentStreams != 64 {
		out = append(out, "server.max_concurrent_streams 当前未生效（实际并发上限由 isolation.limits.global.concurrent 控制）")
	}
	if !cfg.Isolation.CacheKeyIncludeClient {
		out = append(out, "isolation.cache_key_include_client 当前未生效（缓存键始终包含客户端标识）")
	}
	if cfg.Isolation.ResponseStateNamespace != "" && cfg.Isolation.ResponseStateNamespace != "client" {
		out = append(out, fmt.Sprintf("isolation.response_state_namespace=%q 当前未生效（会话状态始终按客户端隔离）", cfg.Isolation.ResponseStateNamespace))
	}
	if !cfg.Cache.StablePrefix {
		out = append(out, "cache.stable_prefix 当前未生效（稳定前缀校验始终开启）")
	}
	if cfg.UI.UIEnabled() && !cfg.UI.UIReadOnly() {
		out = append(out, "ui.read_only=false 当前未生效（看板只提供只读接口，暂不支持配置写入）")
	}
	return out
}
