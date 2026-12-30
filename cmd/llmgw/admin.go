package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/myhfw003/large-model-routing-gateway/internal/config"
)

// exitError 携带 CLI 退出码：0 成功、1 参数/校验错误、2 服务不可达、3 未授权。
type exitError struct {
	Code int
	Msg  string
}

func (e *exitError) Error() string { return e.Msg }

type adminClient struct {
	base  string
	token string
	http  *http.Client
}

func newAdminClient() (*adminClient, error) {
	// 连接参数：环境变量优先，其次默认配置文件（与 serve 的默认 -c 一致），最后内置默认值。
	// token 文件默认放用户级目录（~/.llmgw/admin-token），保证任意 cwd 都能执行 CLI。
	envName := "GW_ADMIN_TOKEN"
	tokenFile := config.DefaultAdminTokenFile()
	addr := "127.0.0.1:10008"
	if cfg := loadAdminConfig(); cfg != nil {
		if cfg.Admin.TokenEnv != "" {
			envName = cfg.Admin.TokenEnv
		}
		if cfg.Admin.TokenFile != "" {
			tokenFile = cfg.Admin.TokenFile
		}
		if cfg.Admin.Addr != "" {
			addr = cfg.Admin.Addr
		}
	}

	base := os.Getenv("GW_ADMIN_ADDR")
	if base == "" {
		base = addr
	}
	if !strings.HasPrefix(base, "http://") && !strings.HasPrefix(base, "https://") {
		base = "http://" + base
	}
	token, err := readAdminToken(envName, tokenFile)
	if err != nil {
		return nil, err
	}
	return &adminClient{base: strings.TrimRight(base, "/"), token: token, http: &http.Client{Timeout: 15 * time.Second}}, nil
}

func (c *adminClient) do(method, path string, body any) (json.RawMessage, error) {
	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return nil, &exitError{Code: 1, Msg: err.Error()}
		}
		reader = bytes.NewReader(data)
	}
	req, err := http.NewRequest(method, c.base+path, reader)
	if err != nil {
		return nil, &exitError{Code: 1, Msg: err.Error()}
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, &exitError{Code: 2, Msg: fmt.Sprintf("管理 API 不可达（%s）: %v", c.base, err)}
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))

	switch {
	case resp.StatusCode == http.StatusUnauthorized:
		return nil, &exitError{Code: 3, Msg: "管理 API 未授权：请检查 GW_ADMIN_TOKEN"}
	case resp.StatusCode >= 400:
		var e struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(data, &e)
		msg := e.Error
		if msg == "" {
			msg = strings.TrimSpace(string(data))
		}
		return nil, &exitError{Code: 1, Msg: fmt.Sprintf("管理 API 返回 %d: %s", resp.StatusCode, msg)}
	}
	return data, nil
}

func cmdAdmin(args []string) error {
	if len(args) == 0 {
		usage()
		return nil
	}
	switch args[0] {
	case "status":
		return cmdStatus(args[1:])
	case "config":
		return cmdConfig(args[1:])
	case "model":
		return cmdModel(args[1:])
	case "quota":
		return cmdQuota(args[1:])
	case "agent":
		return cmdAgent(args[1:])
	case "decision":
		return cmdDecision(args[1:])
	case "usage":
		return cmdUsage(args[1:])
	case "key":
		return cmdKey(args[1:])
	case "payg":
		return cmdPayg(args[1:])
	}
	return &exitError{Code: 1, Msg: "未知管理子命令: " + args[0]}
}

func cmdStatus(args []string) error {
	jsonOut := hasFlag(args, "--json")
	c, err := newAdminClient()
	if err != nil {
		return err
	}
	data, err := c.do(http.MethodGet, "/admin/status", nil)
	if err != nil {
		return err
	}
	if jsonOut {
		return printJSON(data)
	}
	var st struct {
		Version       string  `json:"version"`
		UptimeSeconds int     `json:"uptime_seconds"`
		UsageDropped  int64   `json:"usage_dropped"`
		RoutingMode   string  `json:"routing_mode"`
		Alpha         float64 `json:"alpha"`
		Models        struct {
			Total         int `json:"total"`
			StrongEnabled int `json:"strong_enabled"`
			LightEnabled  int `json:"light_enabled"`
		} `json:"models"`
		Pins struct {
			Global       string            `json:"global"`
			ApplyToCheap bool              `json:"apply_to_cheap"`
			Agents       map[string]string `json:"agents"`
			Clients      map[string]string `json:"clients"`
		} `json:"pins"`
		Quota struct {
			Available bool   `json:"available"`
			Detail    string `json:"detail"`
			Mode      string `json:"mode"`
			Plans     []any  `json:"plans"`
		} `json:"quota"`
		Bypass struct {
			Available bool    `json:"available"`
			Total     float64 `json:"total"`
			ByModel   []struct {
				Model string  `json:"model"`
				Count float64 `json:"count"`
			} `json:"by_model"`
		} `json:"bypass"`
	}
	if err := json.Unmarshal(data, &st); err != nil {
		return &exitError{Code: 1, Msg: err.Error()}
	}
	fmt.Printf("版本: %s\n运行时长: %ds\n路由模式: %s（alpha=%.2f）\n", st.Version, st.UptimeSeconds, st.RoutingMode, st.Alpha)
	fmt.Printf("模型: 共 %d 个，strong 启用 %d，light 启用 %d\n", st.Models.Total, st.Models.StrongEnabled, st.Models.LightEnabled)
	fmt.Printf("全局 pin: %s（apply_to_cheap=%v）\n", orNone(st.Pins.Global), st.Pins.ApplyToCheap)
	if len(st.Pins.Agents) > 0 {
		fmt.Printf("Agent pin: %v\n", st.Pins.Agents)
	}
	if len(st.Pins.Clients) > 0 {
		fmt.Printf("Key pin: %v\n", st.Pins.Clients)
	}
	if st.Quota.Available {
		fmt.Printf("额度: mode=%s，%d 个套餐（详情用 llmgw quota status）\n", st.Quota.Mode, len(st.Quota.Plans))
	} else {
		fmt.Printf("额度: available=false，%s\n", st.Quota.Detail)
	}
	// 用量明细丢了才提示：数字不为 0 说明写入跟不上请求量，
	// 看板上的调用数与 token 数都会偏小，需要人介入。
	if st.UsageDropped > 0 {
		fmt.Printf("用量明细: 队列满已丢弃 %d 条记录（写入跟不上请求量，看板数据会偏小）\n", st.UsageDropped)
	}
	printBypass(st.Bypass)
	return nil
}

// printBypass 提示有多少请求因客户端点名模型而绕过了自动路由（§17.4）。
//
// 这类请求不参与订阅额度优先，是订阅额度闲置的常见原因。
// 只有在确实有绕过时才提示，避免每次看状态都多一行噪音。
func printBypass(b struct {
	Available bool    `json:"available"`
	Total     float64 `json:"total"`
	ByModel   []struct {
		Model string  `json:"model"`
		Count float64 `json:"count"`
	} `json:"by_model"`
}) {
	if !b.Available || b.Total == 0 {
		return
	}
	parts := make([]string, 0, len(b.ByModel))
	for _, m := range b.ByModel {
		parts = append(parts, fmt.Sprintf("%s=%.0f", m.Model, m.Count))
	}
	fmt.Printf("绕过自动路由: %.0f 个请求（客户端点名模型）%s\n",
		b.Total, strings.Join(parts, " "))
	fmt.Printf("  这些请求不参与订阅额度优先；若额度在空转，检查客户端的 model 设置\n")
}

func cmdConfig(args []string) error {
	if len(args) == 0 {
		return &exitError{Code: 1, Msg: "用法: llmgw config get|set|unset|reload|diff|history|restore|split"}
	}
	// split 是纯本地的文件操作，不经过管理 API。
	if args[0] == "split" {
		return cmdConfigSplit(args[1:])
	}
	c, err := newAdminClient()
	if err != nil {
		return err
	}
	switch args[0] {
	case "get":
		path := argOr(args, 1)
		if path == "" {
			return &exitError{Code: 1, Msg: "用法: llmgw config get <path>"}
		}
		data, err := c.do(http.MethodGet, "/admin/config?path="+url.QueryEscape(path), nil)
		if err != nil {
			return err
		}
		if hasFlag(args, "--json") {
			return printJSON(data)
		}
		var resp struct {
			Value any `json:"value"`
		}
		if err := json.Unmarshal(data, &resp); err != nil {
			return &exitError{Code: 1, Msg: err.Error()}
		}
		fmt.Println(formatValue(resp.Value))
		return nil
	case "set":
		path := argOr(args, 1)
		raw := argOr(args, 2)
		if path == "" || raw == "" {
			return &exitError{Code: 1, Msg: "用法: llmgw config set <path> <value>"}
		}
		var value any
		if err := yaml.Unmarshal([]byte(raw), &value); err != nil {
			return &exitError{Code: 1, Msg: "value 解析失败: " + err.Error()}
		}
		persist := "override"
		if hasFlag(args, "--base") {
			persist = "base"
		}
		if hasFlag(args, "--upstream") {
			persist = "upstream"
		}
		data, err := c.do(http.MethodPut, "/admin/config", map[string]any{
			"path": path, "value": value, "persist": persist,
		})
		if err != nil {
			return err
		}
		var resp struct {
			RestartRequired bool `json:"restart_required"`
		}
		_ = json.Unmarshal(data, &resp)
		if resp.RestartRequired {
			fmt.Printf("已写入覆盖 %s=%v；该项需重启网关生效\n", path, value)
		} else {
			fmt.Printf("已写入覆盖 %s=%v，已热生效\n", path, value)
		}
		return nil
	case "unset":
		path := argOr(args, 1)
		if path == "" {
			return &exitError{Code: 1, Msg: "用法: llmgw config unset <path>"}
		}
		data, err := c.do(http.MethodDelete, "/admin/config?path="+url.QueryEscape(path), nil)
		if err != nil {
			return err
		}
		var resp struct {
			Deleted         bool `json:"deleted"`
			RestartRequired bool `json:"restart_required"`
		}
		_ = json.Unmarshal(data, &resp)
		fmt.Printf("已删除覆盖 %s（存在=%v，需重启=%v）\n", path, resp.Deleted, resp.RestartRequired)
		return nil
	case "reload":
		if _, err := c.do(http.MethodPost, "/admin/config/reload", map[string]any{}); err != nil {
			return err
		}
		fmt.Println("配置已重新加载")
		return nil
	case "history":
		if id := argOr(args, 1); id != "" {
			data, err := c.do(http.MethodGet, "/admin/config/history/"+url.PathEscape(id), nil)
			if err != nil {
				return err
			}
			if hasFlag(args, "--json") {
				return printJSON(data)
			}
			var resp struct {
				ID      string `json:"id"`
				Content string `json:"content"`
			}
			if err := json.Unmarshal(data, &resp); err != nil {
				return &exitError{Code: 1, Msg: err.Error()}
			}
			fmt.Print(resp.Content)
			return nil
		}
		data, err := c.do(http.MethodGet, "/admin/config/history", nil)
		if err != nil {
			return err
		}
		if hasFlag(args, "--json") {
			return printJSON(data)
		}
		var resp struct {
			History []struct {
				ID   string `json:"id"`
				Time string `json:"time"`
				Size int64  `json:"size"`
			} `json:"history"`
		}
		if err := json.Unmarshal(data, &resp); err != nil {
			return &exitError{Code: 1, Msg: err.Error()}
		}
		if len(resp.History) == 0 {
			fmt.Println("暂无覆盖历史")
			return nil
		}
		for _, h := range resp.History {
			fmt.Printf("%s  %s  %d bytes\n", h.ID, h.Time, h.Size)
		}
		return nil
	case "restore":
		id := argOr(args, 1)
		if id == "" {
			return &exitError{Code: 1, Msg: "用法: llmgw config restore <历史快照ID>（先用 config history 查看）"}
		}
		if _, err := c.do(http.MethodPost, "/admin/config/restore", map[string]any{"id": id}); err != nil {
			return err
		}
		fmt.Printf("已恢复覆盖配置 %s 并热加载\n", id)
		return nil
	case "diff":
		data, err := c.do(http.MethodGet, "/admin/config/diff", nil)
		if err != nil {
			return err
		}
		if hasFlag(args, "--json") {
			return printJSON(data)
		}
		var resp struct {
			Changes []struct {
				Path       string `json:"path"`
				Base       any    `json:"base"`
				Effective  any    `json:"effective"`
				Overridden bool   `json:"overridden"`
			} `json:"changes"`
		}
		if err := json.Unmarshal(data, &resp); err != nil {
			return &exitError{Code: 1, Msg: err.Error()}
		}
		if len(resp.Changes) == 0 {
			fmt.Println("有效配置与基线一致")
			return nil
		}
		for _, ch := range resp.Changes {
			mark := ""
			if ch.Overridden {
				mark = "（被 overrides 覆盖，改配置文件不会生效）"
			}
			fmt.Printf("%s: %v -> %v%s\n", ch.Path, ch.Base, ch.Effective, mark)
		}
		return nil
	}
	return &exitError{Code: 1, Msg: "未知 config 子命令: " + args[0]}
}

func cmdModel(args []string) error {
	if len(args) == 0 {
		return &exitError{Code: 1, Msg: "用法: llmgw model list|show|enable|disable|pin|unpin|pins"}
	}
	c, err := newAdminClient()
	if err != nil {
		return err
	}
	switch args[0] {
	case "list":
		data, err := c.do(http.MethodGet, "/admin/models", nil)
		if err != nil {
			return err
		}
		if hasFlag(args, "--json") {
			return printJSON(data)
		}
		var resp struct {
			Models []struct {
				Ref          string   `json:"ref"`
				Tier         string   `json:"tier"`
				Quality      float64  `json:"quality"`
				ContextLimit int      `json:"context_limit"`
				Capabilities []string `json:"capabilities"`
				Enabled      bool     `json:"enabled"`
			} `json:"models"`
		}
		if err := json.Unmarshal(data, &resp); err != nil {
			return &exitError{Code: 1, Msg: err.Error()}
		}
		fmt.Printf("%-28s %-6s %-7s %-10s %-6s %s\n", "REF", "TIER", "QUALITY", "CONTEXT", "ENABLED", "CAPABILITIES")
		for _, m := range resp.Models {
			fmt.Printf("%-28s %-6s %-7.2f %-10d %-6v %s\n",
				m.Ref, m.Tier, m.Quality, m.ContextLimit, m.Enabled, strings.Join(m.Capabilities, ","))
		}
		return nil
	case "show":
		ref := argOr(args, 1)
		if ref == "" {
			return &exitError{Code: 1, Msg: "用法: llmgw model show <provider/model>"}
		}
		data, err := c.do(http.MethodGet, "/admin/models", nil)
		if err != nil {
			return err
		}
		var resp struct {
			Models []json.RawMessage `json:"models"`
		}
		_ = json.Unmarshal(data, &resp)
		for _, raw := range resp.Models {
			var m map[string]any
			_ = json.Unmarshal(raw, &m)
			if m["ref"] == ref {
				return printJSON(raw)
			}
		}
		return &exitError{Code: 1, Msg: "模型不存在: " + ref}
	case "enable", "disable":
		ref := argOr(args, 1)
		if ref == "" {
			return &exitError{Code: 1, Msg: "用法: llmgw model enable|disable <provider/model>"}
		}
		provider, id, ok := strings.Cut(ref, "/")
		if !ok {
			return &exitError{Code: 1, Msg: "ref 必须是 provider/model"}
		}
		enabled := args[0] == "enable"
		path := "/admin/models/" + url.PathEscape(provider) + "/" + url.PathEscape(id)
		data, err := c.do(http.MethodPost, path, map[string]any{"enabled": enabled})
		if err != nil {
			return err
		}
		fmt.Printf("模型 %s 已%s\n", ref, map[bool]string{true: "启用", false: "停用"}[enabled])
		printNote(data)
		return nil
	case "pin":
		ref := argOr(args, 1)
		if ref == "" {
			return &exitError{Code: 1, Msg: "用法: llmgw model pin <provider/model> [--agent NAME|--client NAME]"}
		}
		scope := "global"
		if v := flagValue(args, "--agent"); v != "" {
			scope = "agent:" + v
		} else if v := flagValue(args, "--client"); v != "" {
			scope = "client:" + v
		}
		data, err := c.do(http.MethodPut, "/admin/pin", map[string]any{"scope": scope, "model": ref})
		if err != nil {
			return err
		}
		fmt.Printf("已固定 %s（作用域 %s）\n", ref, scope)
		printNote(data)
		return nil
	case "unpin":
		scope := "global"
		if v := flagValue(args, "--agent"); v != "" {
			scope = "agent:" + v
		} else if v := flagValue(args, "--client"); v != "" {
			scope = "client:" + v
		}
		data, err := c.do(http.MethodDelete, "/admin/pin?scope="+url.QueryEscape(scope), nil)
		if err != nil {
			return err
		}
		fmt.Printf("已取消 pin（作用域 %s）\n", scope)
		printNote(data)
		return nil
	case "pins":
		data, err := c.do(http.MethodGet, "/admin/pin", nil)
		if err != nil {
			return err
		}
		if hasFlag(args, "--json") {
			return printJSON(data)
		}
		var pins struct {
			Global       string            `json:"global"`
			ApplyToCheap bool              `json:"apply_to_cheap"`
			Agents       map[string]string `json:"agents"`
			Clients      map[string]string `json:"clients"`
		}
		if err := json.Unmarshal(data, &pins); err != nil {
			return &exitError{Code: 1, Msg: err.Error()}
		}
		fmt.Printf("global: %s（apply_to_cheap=%v）\n", orNone(pins.Global), pins.ApplyToCheap)
		for name, pin := range pins.Agents {
			fmt.Printf("agent %s: %s\n", name, pin)
		}
		for name, pin := range pins.Clients {
			fmt.Printf("client %s: %s\n", name, pin)
		}
		return nil
	}
	return &exitError{Code: 1, Msg: "未知 model 子命令: " + args[0]}
}

// cmdPayg 管理临时按量兜底开关。
//
// 用法：
//
//	llmgw payg on          临时放行（默认 2 小时后自动失效）
//	llmgw payg on 30m      临时放行 30 分钟
//	llmgw payg off         立即关闭
//	llmgw payg status      查看当前状态
//
// 放行后只有「订阅模型一个都接不了」（额度用尽、能力不够）时才可能用按量模型；
// 额度恢复后开关自动关闭。
func cmdPayg(args []string) error {
	c, err := newAdminClient()
	if err != nil {
		return err
	}
	sub := "status"
	rest := args
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		sub = args[0]
		rest = args[1:]
	}
	switch sub {
	case "status":
		data, err := c.do(http.MethodGet, "/admin/payg", nil)
		if err != nil {
			return err
		}
		if hasFlag(args, "--json") {
			return printJSON(data)
		}
		printPaygStatus(data)
		return nil
	case "on":
		body := map[string]any{"on": true}
		if len(rest) > 0 && rest[0] != "" {
			ttl, err := time.ParseDuration(rest[0])
			if err != nil {
				return &exitError{Code: 1, Msg: "时长格式不对（示例 30m、2h）: " + err.Error()}
			}
			body["ttl"] = ttl.String()
		}
		data, err := c.do(http.MethodPost, "/admin/payg", body)
		if err != nil {
			return err
		}
		printPaygStatus(data)
		fmt.Println("已放行：MiniMax 额度用尽时会改用按量模型（DeepSeek API）。")
		fmt.Println("到期自动失效，MiniMax 额度恢复后也会自动关。")
		return nil
	case "off":
		data, err := c.do(http.MethodPost, "/admin/payg", map[string]any{"on": false})
		if err != nil {
			return err
		}
		printPaygStatus(data)
		return nil
	}
	return &exitError{Code: 1, Msg: "用法: llmgw payg on [时长] | off | status"}
}

// humanDuration 把时长说成人话：2 小时 5 分 / 30 分钟 / 不到 1 分钟。
func humanDuration(d time.Duration) string {
	if d < time.Minute {
		return "不到 1 分钟"
	}
	if d < time.Hour {
		return fmt.Sprintf("%d 分钟", int(d.Minutes()))
	}
	return fmt.Sprintf("%d 小时 %d 分", int(d.Hours()), int(d.Minutes())%60)
}

// printPaygStatus 打印临时按量兜底开关的状态。
func printPaygStatus(data []byte) {
	var st struct {
		Available       bool   `json:"available"`
		On              bool   `json:"on"`
		Until           string `json:"until"`
		RemainingSecond int    `json:"remaining_second"`
	}
	if err := json.Unmarshal(data, &st); err != nil {
		fmt.Println(string(data))
		return
	}
	if !st.Available {
		fmt.Println("按量兜底：该网关未启用")
		return
	}
	if !st.On {
		fmt.Println("按量兜底：关闭（只用订阅模型，额度用尽时直接报额度不足）")
		return
	}
	fmt.Printf("按量兜底：已放行，剩余 %s（%s 到期）\n",
		humanDuration(time.Duration(st.RemainingSecond)*time.Second), st.Until)
}

func cmdQuota(args []string) error {
	c, err := newAdminClient()
	if err != nil {
		return err
	}
	sub := "status"
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		sub = args[0]
	}
	switch sub {
	case "status":
		data, err := c.do(http.MethodGet, "/admin/quota", nil)
		if err != nil {
			return err
		}
		if hasFlag(args, "--json") {
			return printJSON(data)
		}
		printQuota(data)
		return nil
	case "set":
		pct := argOr(args, 1)
		if pct == "" {
			return &exitError{Code: 1, Msg: "用法: llmgw quota set <pct> [--plan NAME]"}
		}
		var value float64
		if _, err := fmt.Sscanf(pct, "%f", &value); err != nil {
			return &exitError{Code: 1, Msg: "pct 必须是数字"}
		}
		body := map[string]any{"pct_remaining": value}
		if plan := flagValue(args, "--plan"); plan != "" {
			body["plan"] = plan
		}
		data, err := c.do(http.MethodPut, "/admin/quota", body)
		if err != nil {
			return err
		}
		fmt.Printf("已校准剩余百分比为 %.0f%%\n", value)
		_ = data
		return nil
	case "cooldown":
		if len(args) < 2 || args[1] != "clear" {
			return &exitError{Code: 1, Msg: "用法: llmgw quota cooldown clear [--plan NAME]"}
		}
		path := "/admin/quota/cooldown/clear"
		if plan := flagValue(args, "--plan"); plan != "" {
			path += "?plan=" + url.QueryEscape(plan)
		}
		if _, err := c.do(http.MethodPost, path, map[string]any{}); err != nil {
			return err
		}
		fmt.Println("额度冷却已清除")
		return nil
	}
	return &exitError{Code: 1, Msg: "未知 quota 子命令: " + sub}
}

func printQuota(data json.RawMessage) {
	var q struct {
		Available bool   `json:"available"`
		Detail    string `json:"detail"`
		Mode      string `json:"mode"`
		Plans     []struct {
			Plan     string `json:"plan"`
			Mode     string `json:"mode"`
			Snapshot *struct {
				PctRemaining     float64   `json:"pct_remaining"`
				WeeklyPct        float64   `json:"weekly_pct_remaining"`
				WeeklyAvailable  bool      `json:"weekly_available"`
				WeeklyResetAt    time.Time `json:"weekly_reset_at"`
				MonthlyPct       float64   `json:"monthly_pct_remaining"`
				MonthlyAvailable bool      `json:"monthly_available"`
				MonthlyResetAt   time.Time `json:"monthly_reset_at"`
				IntervalStatus   int       `json:"interval_status"`
				WeeklyStatus     int       `json:"weekly_status"`
				MonthlyStatus    int       `json:"monthly_status"`
				WindowStart      time.Time `json:"window_start"`
				ResetAt          time.Time `json:"reset_at"`
				SyncedAt         time.Time `json:"synced_at"`
			} `json:"snapshot"`
			InflightPct    float64            `json:"inflight_pct"`
			Cooldown       *time.Time         `json:"cooldown_until"`
			SyncError      string             `json:"sync_error"`
			Consumption    map[string]float64 `json:"consumption"`
			BurnPctPerHour float64            `json:"burn_pct_per_hour"`
		} `json:"plans"`
	}
	if err := json.Unmarshal(data, &q); err != nil {
		fmt.Println(string(data))
		return
	}
	if !q.Available {
		fmt.Printf("额度管理不可用: %s\n", q.Detail)
		return
	}
	fmt.Printf("额度模式: %s\n", q.Mode)
	for _, p := range q.Plans {
		fmt.Printf("套餐 %s:\n", p.Plan)
		if p.Snapshot != nil {
			fmt.Printf("  剩余 %.0f%%，窗口 %s ~ %s，同步于 %s\n",
				p.Snapshot.PctRemaining,
				p.Snapshot.WindowStart.Local().Format("01-02 15:04"),
				p.Snapshot.ResetAt.Local().Format("01-02 15:04"),
				p.Snapshot.SyncedAt.Local().Format("15:04:05"))
			if p.Snapshot.WeeklyAvailable {
				week := fmt.Sprintf("  周额度 %.0f%%", p.Snapshot.WeeklyPct)
				if !p.Snapshot.WeeklyResetAt.IsZero() {
					week += "，重置 " + p.Snapshot.WeeklyResetAt.Local().Format("01-02 15:04")
				}
				fmt.Println(week)
			}
			if p.Snapshot.MonthlyAvailable {
				month := fmt.Sprintf("  月额度 %.0f%%", p.Snapshot.MonthlyPct)
				if !p.Snapshot.MonthlyResetAt.IsZero() {
					month += "，重置 " + p.Snapshot.MonthlyResetAt.Local().Format("01-02 15:04")
				}
				fmt.Println(month)
			}
			if p.Snapshot.WeeklyAvailable || p.Snapshot.MonthlyAvailable {
				fmt.Printf("  官方状态 窗口 %d / 周 %d / 月 %d\n",
					p.Snapshot.IntervalStatus, p.Snapshot.WeeklyStatus, p.Snapshot.MonthlyStatus)
			}
			// 消耗速度与耗尽预测：让人提前知道窗口会不会突然见底（参考 magpie 的
			// 余额趋势预测与窗口续期提醒）。
			if p.BurnPctPerHour > 0 && p.Snapshot.PctRemaining > 0 {
				eta := p.Snapshot.SyncedAt.Add(time.Duration(p.Snapshot.PctRemaining / p.BurnPctPerHour * float64(time.Hour)))
				if eta.Before(p.Snapshot.ResetAt) {
					fmt.Printf("  消耗约 %.1f%%/小时，按此速度预计 %s 耗尽\n", p.BurnPctPerHour, eta.Local().Format("15:04"))
				} else {
					fmt.Printf("  消耗约 %.1f%%/小时，按此速度可撑到窗口重置（%s）\n", p.BurnPctPerHour, p.Snapshot.ResetAt.Local().Format("15:04"))
				}
			}
			if left := time.Until(p.Snapshot.ResetAt); left > 0 && left < 30*time.Minute && p.Snapshot.PctRemaining >= 30 {
				fmt.Printf("  提醒：窗口将于 %s 重置，当前还剩 %.0f%%，用不完会作废\n",
					p.Snapshot.ResetAt.Local().Format("15:04"), p.Snapshot.PctRemaining)
			}
		} else {
			fmt.Println("  尚无官方余量快照")
		}
		fmt.Printf("  在途 %.2f%%\n", p.InflightPct)
		if p.Cooldown != nil {
			fmt.Printf("  冷却至 %s\n", p.Cooldown.Local().Format("15:04:05"))
		}
		if p.SyncError != "" {
			fmt.Printf("  同步错误: %s\n", p.SyncError)
		}
		for model, v := range p.Consumption {
			fmt.Printf("  校准 %s: %.0f tokens/window\n", model, v)
		}
	}
}

func cmdAgent(args []string) error {
	if len(args) == 0 {
		return &exitError{Code: 1, Msg: "用法: llmgw agent list|snippet <name>"}
	}
	c, err := newAdminClient()
	if err != nil {
		return err
	}
	switch args[0] {
	case "list":
		data, err := c.do(http.MethodGet, "/admin/agents", nil)
		if err != nil {
			return err
		}
		if hasFlag(args, "--json") {
			return printJSON(data)
		}
		var resp struct {
			Profiles []struct {
				Name        string `json:"name"`
				Protocol    string `json:"protocol"`
				BaseURLHint string `json:"base_url_hint"`
				Pin         string `json:"pin"`
			} `json:"profiles"`
		}
		if err := json.Unmarshal(data, &resp); err != nil {
			return &exitError{Code: 1, Msg: err.Error()}
		}
		fmt.Printf("%-16s %-10s %-10s %s\n", "NAME", "PROTOCOL", "BASE_URL", "PIN")
		for _, p := range resp.Profiles {
			fmt.Printf("%-16s %-10s %-10s %s\n", p.Name, p.Protocol, p.BaseURLHint, orNone(p.Pin))
		}
		return nil
	case "snippet":
		name := argOr(args, 1)
		if name == "" {
			return &exitError{Code: 1, Msg: "用法: llmgw agent snippet <claude-code|ccs|codex|workbuddy|minimax-code|openai-generic>"}
		}
		return printSnippet(c, name)
	}
	return &exitError{Code: 1, Msg: "未知 agent 子命令: " + args[0]}
}

func printSnippet(c *adminClient, name string) error {
	addr, err := getConfigValue(c, "server.addr")
	if err != nil {
		return err
	}
	// 监听地址可能是 0.0.0.0（绑所有网卡），那不是能拿去访问的地址。
	// 片段是给本机客户端用的，换成 127.0.0.1；局域网里的其它机器换成实际 IP。
	origin := "http://" + clientReachableAddr(addr)
	switch name {
	case "claude-code":
		fmt.Printf(`export ANTHROPIC_BASE_URL=%s
export ANTHROPIC_AUTH_TOKEN=<网关虚拟 Key>
export ANTHROPIC_MODEL=auto
export ANTHROPIC_DEFAULT_SONNET_MODEL=auto
export ANTHROPIC_DEFAULT_OPUS_MODEL=auto
export ANTHROPIC_DEFAULT_HAIKU_MODEL=auto:cheap
export CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1
`, origin)
	case "ccs":
		fmt.Printf(`# ccs（cc-switch 1.x）新增本地网关配置：
# 1. 保存为 ~/.claude/profiles/llmgw.json，把 AUTH_TOKEN 换成网关虚拟 Key
#    （必须与 server.api_keys 引用的环境变量值一致）。
{
  "id": "llmgw",
  "name": "llmgw",
  "description": "本地大模型路由网关",
  "config": {
    "env": {
      "ANTHROPIC_BASE_URL": "%s",
      "ANTHROPIC_AUTH_TOKEN": "<网关虚拟 Key>",
      "ANTHROPIC_MODEL": "auto",
      "ANTHROPIC_DEFAULT_SONNET_MODEL": "auto",
      "ANTHROPIC_DEFAULT_OPUS_MODEL": "auto",
      "ANTHROPIC_DEFAULT_HAIKU_MODEL": "auto:cheap",
      "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC": "1"
    }
  }
}
# 2. 切换：
#      ccs list
#      ccs use llmgw
# 3. 新开终端启动 Claude Code（切换只影响之后启动的进程）。
#
# BASE_URL 是裸 origin，不要加 /v1。其它 ccs / cc-switch 版本如果没有
# profiles 目录，把同样的 env 键值写进 ~/.claude/settings.json 的 env 字段即可。
# 切换前确认网关已启动；切回官方配置用 ccs use <对应配置名>。
`, origin)
	case "minimax-code":
		fmt.Printf(`export ANTHROPIC_BASE_URL=%s
export ANTHROPIC_AUTH_TOKEN=<网关虚拟 Key>
export ANTHROPIC_MODEL=auto
export ANTHROPIC_DEFAULT_SONNET_MODEL=auto
export ANTHROPIC_DEFAULT_OPUS_MODEL=auto
export ANTHROPIC_DEFAULT_HAIKU_MODEL=auto:cheap
`, origin)
	case "codex":
		// env_key 要与 server.api_keys 里 codex 那一项的 env 一致：
		// 多 Key 配置下写死 GATEWAY_API_KEY 会让 Codex 的流量归到别的 Key 上
		// （限流与归因错位），只设了 GW_KEY_CODEX 时还会直接 401。
		envKey := keyEnvFor(c, "codex", "GATEWAY_API_KEY")
		fmt.Printf(`# ~/.codex/config.toml（顶层字段必须写在所有 [表] 之前）
model = "auto"
model_provider = "gateway"

[model_providers.gateway]
name = "llmgw"
base_url = "%s/v1"
env_key = "%s"
wire_api = "responses"
`, origin, envKey)
	case "workbuddy":
		fmt.Printf(`WorkBuddy「添加模型」→ 自定义供应商（仅支持 OpenAI 兼容）:
  base_url: %s/v1
  api_key:  <网关虚拟 Key>
  model:    auto
`, origin)
	default:
		fmt.Printf(`OpenAI 兼容客户端配置:
  base_url: %s/v1
  api_key:  <网关虚拟 Key>
  model:    auto
`, origin)
	}
	return nil
}

// keyEnvFor 返回 server.api_keys 里指定名字那把虚拟 Key 的环境变量名。
// 查不到（或管理面不可达）时退回 fallback，保证片段仍然可用。
func keyEnvFor(c *adminClient, name, fallback string) string {
	data, err := c.do(http.MethodGet, "/admin/keys", nil)
	if err != nil {
		return fallback
	}
	var resp struct {
		Keys []struct {
			Name string `json:"name"`
			Env  string `json:"env"`
		} `json:"keys"`
	}
	if json.Unmarshal(data, &resp) != nil {
		return fallback
	}
	for _, k := range resp.Keys {
		if k.Name == name && k.Env != "" {
			return k.Env
		}
	}
	return fallback
}

func getConfigValue(c *adminClient, path string) (string, error) {
	data, err := c.do(http.MethodGet, "/admin/config?path="+url.QueryEscape(path), nil)
	if err != nil {
		return "", err
	}
	var resp struct {
		Value any `json:"value"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return "", &exitError{Code: 1, Msg: err.Error()}
	}
	return fmt.Sprint(resp.Value), nil
}

func cmdDecision(args []string) error {
	if len(args) > 0 && args[0] == "replay" {
		return cmdDecisionReplay(args[1:])
	}
	if len(args) > 0 && args[0] != "tail" {
		return &exitError{Code: 1, Msg: "用法: llmgw decision tail [-n 20] [--agent NAME] | replay [-n 500] [--json]"}
	}
	c, err := newAdminClient()
	if err != nil {
		return err
	}
	n := "20"
	if v := flagValue(args, "-n"); v != "" {
		n = v
	}
	agent := flagValue(args, "--agent")
	path := "/admin/decisions?tail=" + url.QueryEscape(n)
	if agent != "" {
		path += "&agent=" + url.QueryEscape(agent)
	}
	data, err := c.do(http.MethodGet, path, nil)
	if err != nil {
		return err
	}
	if hasFlag(args, "--json") {
		return printJSON(data)
	}
	var resp struct {
		Decisions []struct {
			TS             time.Time `json:"ts"`
			RequestID      string    `json:"request_id"`
			Agent          string    `json:"agent"`
			RequestedModel string    `json:"requested_model"`
			Status         string    `json:"status"`
			Cost           float64   `json:"cost"`
			InputTokens    int       `json:"input_tokens"`
			OutputTokens   int       `json:"output_tokens"`
			Decision       struct {
				Model    string `json:"model"`
				Provider string `json:"provider"`
				Reason   string `json:"reason"`
			} `json:"decision"`
			Error string `json:"error"`
		} `json:"decisions"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return &exitError{Code: 1, Msg: err.Error()}
	}
	for _, d := range resp.Decisions {
		line := fmt.Sprintf("%s %-12s %-9s %s→%s/%s in=%d out=%d cost=%.4f",
			d.TS.Format("15:04:05"), orNone(d.Agent), d.Status,
			d.RequestedModel, d.Decision.Provider, d.Decision.Model,
			d.InputTokens, d.OutputTokens, d.Cost)
		if d.Error != "" {
			line += " err=" + d.Error
		}
		fmt.Println(line)
		// 选型原因才是用户看这条日志最想知道的东西（为什么给我这个模型），
		// 默认视图要给出，不能藏在 --json 里。缩进一行，避免挤掉主行。
		if d.Decision.Reason != "" {
			fmt.Println("    " + shortenRunes(d.Decision.Reason, 100))
		}
	}
	return nil
}

// shortenRunes 按字符数截断，避免把中文截成半个字。
func shortenRunes(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + "…"
}

// usagePeriodRow 是周期汇总的一行：周期 + 与汇总视图相同的指标列。
type usagePeriodRow struct {
	Period string `json:"period"`
	usageRow
}

type usageRow struct {
	Key             string  `json:"key"`
	Calls           int64   `json:"calls"`
	OK              int64   `json:"ok"`
	Errors          int64   `json:"errors"`
	Cancelled       int64   `json:"cancelled"`
	CacheHits       int64   `json:"cache_hits"`
	InputTokens     int64   `json:"input_tokens"`
	OutputTokens    int64   `json:"output_tokens"`
	CacheReadTokens int64   `json:"cache_read_tokens"`
	TotalTokens     int64   `json:"total_tokens"`
	Cost            float64 `json:"cost"`
	AvgTTFTMs       float64 `json:"avg_ttft_ms"`
	AvgDurationMs   float64 `json:"avg_duration_ms"`
	// Switched 是换了模型的请求数；SwitchedUncached 是这些请求未命中缓存的输入 token。
	Switched         int64 `json:"switched"`
	SwitchedUncached int64 `json:"switched_uncached"`
	// Unpriced 是所用模型没有配置价格的调用次数（费用未知）。
	Unpriced int64 `json:"unpriced"`
}

// isNaturalDay 判断时间窗是否是「某个自然日的 00:00:00 ~ 23:59:59」。
func isNaturalDay(since, until time.Time) bool {
	s, u := since.Local(), until.Local()
	return s.Hour() == 0 && s.Minute() == 0 && s.Second() == 0 &&
		u.Hour() == 23 && u.Minute() == 59 && u.Second() == 59 &&
		s.Year() == u.Year() && s.YearDay() == u.YearDay()
}

func cmdUsage(args []string) error {
	c, err := newAdminClient()
	if err != nil {
		return err
	}
	since := flagValue(args, "--since")
	groupBy := flagValue(args, "--group-by")
	if groupBy == "" {
		groupBy = "model"
	}
	var path string
	if by := flagValue(args, "--by"); by != "" {
		// 周期汇总：不传 since 时由服务端按周期给默认回看范围。
		path = "/admin/usage/period?by=" + url.QueryEscape(by) + "&group_by=" + url.QueryEscape(groupBy)
		if since != "" {
			path += "&since=" + url.QueryEscape(since)
		}
	} else {
		// 不传 --since 时不拼 since 参数，由服务端按「当前自然日」处理
		// （今天 00:00:00 ~ 23:59:59）。CLI 不再自己塞 24h，
		// 否则会把日历日口径覆盖回滚动窗口。
		path = "/admin/usage/summary?group_by=" + url.QueryEscape(groupBy)
		if since != "" {
			path += "&since=" + url.QueryEscape(since)
		}
	}
	data, err := c.do(http.MethodGet, path, nil)
	if err != nil {
		return err
	}
	if hasFlag(args, "--json") {
		return printJSON(data)
	}

	var resp struct {
		Available bool             `json:"available"`
		Detail    string           `json:"detail"`
		Since     time.Time        `json:"since"`
		Until     time.Time        `json:"until"`
		Period    string           `json:"period"`
		GroupBy   string           `json:"group_by"`
		Rows      []usagePeriodRow `json:"rows"`
		Total     usageRow         `json:"total"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return &exitError{Code: 1, Msg: err.Error()}
	}
	if !resp.Available {
		return &exitError{Code: 1, Msg: "用量库不可用: " + resp.Detail}
	}
	window := fmt.Sprintf("%s ~ %s",
		resp.Since.Local().Format("2006-01-02 15:04:05"),
		resp.Until.Local().Format("2006-01-02 15:04:05"))
	switch {
	case resp.Period != "":
		note := ""
		if resp.Period == "week" {
			note = "，周一为起点"
		}
		fmt.Printf("时间窗: %s（按 %s 汇总%s，按 %s 分组）\n", window, resp.Period, note, resp.GroupBy)
	case isNaturalDay(resp.Since, resp.Until):
		// 自然日窗口：明确标出是「今天」，避免被误读成滚动窗口。
		fmt.Printf("时间窗: %s（当前自然日，按 %s 分组）\n", window, resp.GroupBy)
	default:
		fmt.Printf("时间窗: %s（按 %s 分组）\n", window, resp.GroupBy)
	}
	if len(resp.Rows) == 0 {
		fmt.Println("该时间窗内没有记录")
		return nil
	}

	// 用网格表格输出：列多且数字密集，没有框线一眼难对齐。
	var header []string
	var rows [][]string
	var footer []string
	if resp.Period != "" {
		header = []string{"PERIOD", "KEY", "CALLS", "OK", "ERR", "CANCEL", "HITS", "SWITCH",
			"IN", "OUT", "CACHE", "TOTAL", "COST", "UNPRICED", "AVG_TTFT", "AVG_MS"}
		for _, row := range resp.Rows {
			rows = append(rows, append([]string{row.Period, orNone(row.Key)}, usageCells(row.usageRow)...))
		}
		footer = append([]string{"合计", ""}, usageCells(resp.Total)...)
	} else {
		header = []string{"KEY", "CALLS", "OK", "ERR", "CANCEL", "HITS", "SWITCH",
			"IN", "OUT", "CACHE", "TOTAL", "COST", "UNPRICED", "AVG_TTFT", "AVG_MS"}
		for _, row := range resp.Rows {
			rows = append(rows, append([]string{orNone(row.Key)}, usageCells(row.usageRow)...))
		}
		footer = append([]string{"TOTAL"}, usageCells(resp.Total)...)
	}
	printGrid(os.Stdout, header, rows, footer)
	return nil
}

// formatWan 按「万分位」给整数加分隔符：每 4 位一组，用逗号隔开。
// 中文读者习惯以「万」为单位，10841053 → "1084,1053" 一眼可读出「1084 万 1053」，
// 比千分位 10,841,053 更省心。不足 5 位不加逗号；负数保留符号。
func formatWan(n int64) string {
	s := strconv.FormatInt(n, 10)
	neg := strings.HasPrefix(s, "-")
	if neg {
		s = s[1:]
	}
	if len(s) <= 4 {
		if neg {
			return "-" + s
		}
		return s
	}
	// 第一组可能不足 4 位（按总长度对 4 取余），其余每组 4 位。
	head := len(s) % 4
	if head == 0 {
		head = 4
	}
	var b strings.Builder
	b.WriteString(s[:head])
	for i := head; i < len(s); i += 4 {
		b.WriteByte(',')
		b.WriteString(s[i : i+4])
	}
	if neg {
		return "-" + b.String()
	}
	return b.String()
}

// usageCells 把一行指标格式化成字符串单元，顺序与表头一致（不含首列 KEY）。
// 计数类指标按万分位分隔；成本与耗时保持原样（数值小或需保留精度）。
func usageCells(row usageRow) []string {
	return []string{
		formatWan(row.Calls), formatWan(row.OK), formatWan(row.Errors),
		formatWan(row.Cancelled), formatWan(row.CacheHits),
		formatWan(row.Switched),
		formatWan(row.InputTokens), formatWan(row.OutputTokens),
		formatWan(row.CacheReadTokens), formatWan(row.TotalTokens),
		fmt.Sprintf("%.6f", row.Cost),
		formatWan(row.Unpriced),
		fmt.Sprintf("%.0f", row.AvgTTFTMs),
		fmt.Sprintf("%.0f", row.AvgDurationMs),
	}
}

func cmdKey(args []string) error {
	if len(args) > 0 {
		switch args[0] {
		case "create":
			return cmdKeyCreate(args[1:])
		case "revoke":
			return cmdKeyRevoke(args[1:])
		case "list":
			args = args[1:]
		}
	}
	c, err := newAdminClient()
	if err != nil {
		return err
	}
	data, err := c.do(http.MethodGet, "/admin/keys", nil)
	if err != nil {
		return err
	}
	if hasFlag(args, "--json") {
		return printJSON(data)
	}
	var resp struct {
		Keys []struct {
			Name      string `json:"name"`
			Source    string `json:"source"`
			Env       string `json:"env"`
			Pin       string `json:"pin"`
			Note      string `json:"note"`
			ExpiresAt string `json:"expires_at"`
			Expired   bool   `json:"expired"`
		} `json:"keys"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return &exitError{Code: 1, Msg: err.Error()}
	}
	fmt.Printf("%-16s %-8s %-24s %-12s %s\n", "NAME", "SOURCE", "ENV/NOTE", "EXPIRES", "STATUS")
	for _, k := range resp.Keys {
		detail := k.Env
		if k.Source == "managed" {
			detail = k.Note
		}
		status := "active"
		if k.Expired {
			status = "expired"
		}
		fmt.Printf("%-16s %-8s %-24s %-12s %s\n", k.Name, orNone(k.Source), orNone(detail), orNone(k.ExpiresAt), status)
	}
	return nil
}

func cmdKeyCreate(args []string) error {
	name := firstPositional(args, "--note", "--expires", "--json")
	if name == "" {
		return &exitError{Code: 1, Msg: "用法: llmgw key create <名称> [--note 备注] [--expires YYYY-MM-DD]"}
	}
	body := map[string]any{
		"name":       name,
		"note":       flagValue(args, "--note"),
		"expires_at": flagValue(args, "--expires"),
	}
	c, err := newAdminClient()
	if err != nil {
		return err
	}
	data, err := c.do(http.MethodPost, "/admin/keys", body)
	if err != nil {
		return err
	}
	if hasFlag(args, "--json") {
		return printJSON(data)
	}
	var resp struct {
		Name      string `json:"name"`
		Secret    string `json:"secret"`
		ExpiresAt string `json:"expires_at"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return &exitError{Code: 1, Msg: err.Error()}
	}
	fmt.Printf("已创建虚拟 Key %s\n", resp.Name)
	fmt.Printf("密钥: %s\n", resp.Secret)
	if resp.ExpiresAt != "" {
		fmt.Printf("到期时间: %s\n", resp.ExpiresAt)
	}
	return nil
}

func cmdKeyRevoke(args []string) error {
	name := firstPositional(args, "--json")
	if name == "" {
		return &exitError{Code: 1, Msg: "用法: llmgw key revoke <名称>"}
	}
	c, err := newAdminClient()
	if err != nil {
		return err
	}
	data, err := c.do(http.MethodDelete, "/admin/keys/"+url.PathEscape(name), nil)
	if err != nil {
		return err
	}
	if hasFlag(args, "--json") {
		return printJSON(data)
	}
	fmt.Printf("已撤销虚拟 Key %s\n", name)
	return nil
}

// firstPositional 返回第一个位置参数。valueFlags 是带值的选项名，
// 它们后面的那个参数是选项值，不算位置参数。
func firstPositional(args []string, valueFlags ...string) string {
	value := make(map[string]bool, len(valueFlags))
	for _, f := range valueFlags {
		value[f] = true
	}
	for i := 0; i < len(args); i++ {
		a := args[i]
		if value[a] {
			i++
			continue
		}
		if strings.HasPrefix(a, "--") {
			continue
		}
		return a
	}
	return ""
}

func printJSON(data json.RawMessage) error {
	var buf bytes.Buffer
	if err := json.Indent(&buf, data, "", "  "); err != nil {
		fmt.Println(string(data))
		return nil
	}
	fmt.Println(buf.String())
	return nil
}

func formatValue(v any) string {
	switch t := v.(type) {
	case string:
		return t
	default:
		data, err := json.Marshal(v)
		if err != nil {
			return fmt.Sprint(v)
		}
		return string(data)
	}
}

func hasFlag(args []string, name string) bool {
	for _, a := range args {
		if a == name {
			return true
		}
	}
	return false
}

func flagValue(args []string, name string) string {
	for i, a := range args {
		if a == name && i+1 < len(args) {
			return args[i+1]
		}
		if strings.HasPrefix(a, name+"=") {
			return strings.TrimPrefix(a, name+"=")
		}
	}
	return ""
}

func argOr(args []string, i int) string {
	if i < len(args) && !strings.HasPrefix(args[i], "-") {
		return args[i]
	}
	return ""
}

func orNone(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// clientReachableAddr 把监听地址换成客户端能用的地址。
//
// 绑 0.0.0.0 或空 host 时表示「所有网卡」，但把 0.0.0.0 写进客户端配置是不行的
// （连过去没有意义），所以换成 127.0.0.1。
func clientReachableAddr(addr string) string {
	host, port, err := net.SplitHostPort(strings.TrimSpace(addr))
	if err != nil {
		return addr
	}
	switch strings.ToLower(host) {
	case "", "0.0.0.0", "::", "[::]":
		return net.JoinHostPort("127.0.0.1", port)
	}
	return addr
}

// printNote 打印管理 API 返回的说明。
//
// 停用模型、给 Agent/虚拟 Key 设 pin 这类操作写的是「补丁」
// （patches 段），只改指定的那一项，配置文件里对同一数组的其它修改仍然生效。
// 把这件事说出来，用户才知道改完之后该看哪里、怎么恢复。
func printNote(data json.RawMessage) {
	var resp struct {
		Note    string `json:"note"`
		Warning string `json:"warning"`
	}
	if json.Unmarshal(data, &resp) != nil {
		return
	}
	msg := resp.Note
	if msg == "" {
		msg = resp.Warning
	}
	if msg == "" {
		return
	}
	fmt.Println("提示: " + msg)
}

// cmdDecisionReplay 用当前复杂度权重/阈值重算最近的请求，看改配置后它们会被分到哪档。
func cmdDecisionReplay(args []string) error {
	c, err := newAdminClient()
	if err != nil {
		return err
	}
	n := "500"
	if v := flagValue(args, "-n"); v != "" {
		n = v
	}
	path := "/admin/decisions/replay?tail=" + url.QueryEscape(n)
	if agent := flagValue(args, "--agent"); agent != "" {
		path += "&agent=" + url.QueryEscape(agent)
	}
	data, err := c.do(http.MethodGet, path, nil)
	if err != nil {
		return err
	}
	if hasFlag(args, "--json") {
		return printJSON(data)
	}
	var resp struct {
		Replayed    int            `json:"replayed"`
		Transitions map[string]int `json:"transitions"`
		Samples     []struct {
			Ts        string             `json:"ts"`
			Model     string             `json:"model"`
			OldBucket string             `json:"old_bucket"`
			NewBucket string             `json:"new_bucket"`
			OldScore  float64            `json:"old_score"`
			NewScore  float64            `json:"new_score"`
			Stale     bool               `json:"stale"`
			Features  map[string]float64 `json:"features"`
		} `json:"samples"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return &exitError{Code: 1, Msg: err.Error()}
	}
	fmt.Printf("回放 %d 条带复杂度特征的决策，按当前权重/阈值重算：\n", resp.Replayed)
	keys := make([]string, 0, len(resp.Transitions))
	for k := range resp.Transitions {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		fmt.Printf("  %s × %d\n", k, resp.Transitions[k])
	}
	if len(resp.Samples) > 0 {
		fmt.Printf("发生变化的样本（最多 30 条）：\n")
		for _, sp := range resp.Samples {
			ts := sp.Ts
			if len(ts) >= 19 {
				ts = ts[5:19]
			}
			fmt.Printf("  %s %-22s %s(%.2f) → %s(%.2f) stale=%v\n", ts, sp.Model, sp.OldBucket, sp.OldScore, sp.NewBucket, sp.NewScore, sp.Stale)
		}
	}
	return nil
}
