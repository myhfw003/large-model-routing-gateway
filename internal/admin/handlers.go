package admin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"gopkg.in/yaml.v3"

	"github.com/myhfw003/large-model-routing-gateway/internal/config"
	"github.com/myhfw003/large-model-routing-gateway/internal/identity"
	"github.com/myhfw003/large-model-routing-gateway/internal/router"
)

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	cfg := s.deps.Config.Get()
	enabledStrong, enabledLight := 0, 0
	for _, m := range cfg.Models {
		if !m.IsEnabled() {
			continue
		}
		switch m.Tier {
		case config.TierStrong:
			enabledStrong++
		case config.TierLight:
			enabledLight++
		}
	}
	// 用量明细因队列满被丢弃的条数：这是「数据在悄悄变少」的信号，
	// 必须能从 status 看到，否则看板上的数字只是变小，没人会发现。
	usageDropped := int64(0)
	if d, ok := s.deps.Usage.(interface{ Dropped() int64 }); ok {
		usageDropped = d.Dropped()
	}
	writeAdminJSON(w, http.StatusOK, map[string]any{
		"version":        s.deps.Version,
		"uptime_seconds": int(time.Since(s.start).Seconds()),
		"usage_dropped":  usageDropped,
		"routing_mode":   cfg.Routing.Mode,
		"alpha":          cfg.Routing.Alpha,
		"models": map[string]any{
			"total": len(cfg.Models), "strong_enabled": enabledStrong, "light_enabled": enabledLight,
		},
		"pins":         pinsView(cfg, s.deps.ManagedKeys),
		"breakers":     s.deps.Health.Snapshot(),
		"decision_log": s.deps.DecisionsPath,
		"admin_addr":   s.deps.AdminAddr,
		"quota":        s.quotaView(r.Context()),
		"bypass":       s.bypassView(),
	})
}

// bypassView 汇总「客户端点名模型、绕过自动路由」的请求数（§17.4）。
//
// 这是订阅额度闲置的根因：客户端发的是具体模型名而不是 auto，
// 网关只能按固定模型处理，永远不会考虑额度更充足的订阅模型。
// 把这个数字放在 status 里，就不必翻决策日志才能发现额度在空转。
func (s *Server) bypassView() map[string]any {
	if s.deps.Metrics == nil {
		return map[string]any{"available": false, "detail": "指标未启用"}
	}
	total, byModel := s.deps.Metrics.AutoRouteBypassedTotal()
	models := make([]map[string]any, 0, len(byModel))
	for name, count := range byModel {
		models = append(models, map[string]any{"model": name, "count": count})
	}
	// 按数量倒序，便于一眼看出是哪个模型在被点名。
	sort.Slice(models, func(i, j int) bool {
		return models[i]["count"].(float64) > models[j]["count"].(float64)
	})
	return map[string]any{
		"available": true,
		"total":     total,
		"by_model":  models,
		"detail":    "客户端点名模型、绕过自动路由的请求数；这类请求不参与订阅额度优先",
	}
}

func (s *Server) handleConfigGet(w http.ResponseWriter, r *http.Request) {
	cfg := s.deps.Config.Get()
	m, err := config.ToMap(cfg)
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, "配置序列化失败")
		return
	}
	path := r.URL.Query().Get("path")
	if path == "" {
		writeAdminJSON(w, http.StatusOK, m)
		return
	}
	v, ok := config.GetPath(m, path)
	if !ok {
		writeAdminError(w, http.StatusNotFound, "路径不存在: "+path)
		return
	}
	writeAdminJSON(w, http.StatusOK, map[string]any{"path": path, "value": v})
}

// handlePaygStatus 返回临时按量兜底开关的状态。
func (s *Server) handlePaygStatus(w http.ResponseWriter, r *http.Request) {
	if s.deps.Payg == nil {
		writeAdminJSON(w, http.StatusOK, map[string]any{"available": false})
		return
	}
	on, until, remaining := s.deps.Payg.Status()
	writeAdminJSON(w, http.StatusOK, map[string]any{
		"available":        true,
		"on":               on,
		"until":            until,
		"remaining_second": int(remaining.Seconds()),
	})
}

// handlePaygSet 打开或关闭临时按量兜底。
//
// body: {"on": true, "ttl": "2h"}；ttl 省略用默认时长（2 小时）。
func (s *Server) handlePaygSet(w http.ResponseWriter, r *http.Request) {
	if s.deps.Payg == nil {
		writeAdminError(w, http.StatusBadRequest, "该网关未启用临时按量兜底")
		return
	}
	var body struct {
		On  bool   `json:"on"`
		TTL string `json:"ttl"`
	}
	if err := s.decodeBody(r, &body); err != nil {
		writeAdminError(w, http.StatusBadRequest, err.Error())
		return
	}
	if body.On {
		var ttl time.Duration
		if body.TTL != "" {
			d, err := time.ParseDuration(body.TTL)
			if err != nil {
				writeAdminError(w, http.StatusBadRequest, "ttl 解析失败: "+err.Error())
				return
			}
			if d <= 0 {
				writeAdminError(w, http.StatusBadRequest, "ttl 必须大于 0")
				return
			}
			ttl = d
		}
		s.deps.Payg.Enable(ttl)
	} else {
		s.deps.Payg.Disable()
	}
	on, until, remaining := s.deps.Payg.Status()
	writeAdminJSON(w, http.StatusOK, map[string]any{
		"available":        true,
		"on":               on,
		"until":            until,
		"remaining_second": int(remaining.Seconds()),
	})
}

func (s *Server) handleConfigSet(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Path    string `json:"path"`
		Value   any    `json:"value"`
		Persist string `json:"persist"`
	}
	if err := s.decodeBody(r, &body); err != nil {
		writeAdminError(w, http.StatusBadRequest, err.Error())
		return
	}
	if body.Path == "" {
		writeAdminError(w, http.StatusBadRequest, "path 不能为空")
		return
	}
	if body.Persist != "" && body.Persist != "override" && body.Persist != "base" && body.Persist != "upstream" {
		writeAdminError(w, http.StatusBadRequest, "persist 必须是 override、base 或 upstream")
		return
	}
	if body.Persist == "base" {
		s.handleConfigSetBase(w, r, body.Path, body.Value)
		return
	}
	if body.Persist == "upstream" {
		s.handleConfigSetUpstream(w, r, body.Path, body.Value)
		return
	}

	overrides, err := config.ReadOverrides(s.deps.OverridesPath)
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if err := config.SetPath(overrides, body.Path, body.Value); err != nil {
		writeAdminError(w, http.StatusBadRequest, err.Error())
		return
	}

	restart := restartRequired(body.Path)
	if err := s.commitOverrides(overrides, !restart); err != nil {
		s.audit.write(auditEntry{
			Remote: r.RemoteAddr, Command: "config set", Path: body.Path,
			New: body.Value, Result: "失败", Error: err.Error(),
		})
		writeAdminError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.audit.write(auditEntry{
		Remote: r.RemoteAddr, Command: "config set", Path: body.Path,
		New: body.Value, Result: "成功",
	})
	writeAdminJSON(w, http.StatusOK, map[string]any{
		"path": body.Path, "value": body.Value, "restart_required": restart,
	})
}

// handleConfigSetBase 用 yaml.Node 原地修改基线文件，保留注释（§10.3）。
//
// 上游段（providers / models / pricing / plans / model_aliases）自动落到上游配置文件，
// 其余段写主配置；这样 CLI 不必关心当前部署用的是单文件还是双文件。
func (s *Server) handleConfigSetBase(w http.ResponseWriter, r *http.Request, path string, value any) {
	if config.IsUpstreamPath(path) {
		s.handleConfigSetUpstream(w, r, path, value)
		return
	}
	if s.deps.BasePath == "" {
		writeAdminError(w, http.StatusInternalServerError, "未配置基线文件路径")
		return
	}
	// 与 overrides 写入走同一把锁：两个管理操作并发时不能互相覆盖，
	// 也不能读到对方写了一半的文件。
	s.mu.Lock()
	defer s.mu.Unlock()

	old, err := os.ReadFile(s.deps.BasePath)
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	restore := func() { _ = restoreFile(s.deps.BasePath, old) }

	if err := config.SetBaseYAML(s.deps.BasePath, path, value); err != nil {
		writeAdminError(w, http.StatusBadRequest, err.Error())
		return
	}
	if _, err := s.loadEffective(); err != nil {
		restore()
		writeAdminError(w, http.StatusBadRequest, "校验失败: "+err.Error())
		return
	}
	restart := restartRequired(path)
	if !restart {
		if err := s.deps.Reload(); err != nil {
			restore()
			writeAdminError(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	s.audit.write(auditEntry{
		Remote: r.RemoteAddr, Command: "config set --base", Path: path,
		New: value, Result: "成功",
	})
	writeAdminJSON(w, http.StatusOK, map[string]any{
		"path": path, "value": value, "restart_required": restart, "persisted": "base",
	})
}

// handleConfigSetUpstream 写上游配置文件（providers / models / pricing / plans / model_aliases）。
func (s *Server) handleConfigSetUpstream(w http.ResponseWriter, r *http.Request, path string, value any) {
	if !config.IsUpstreamPath(path) {
		writeAdminError(w, http.StatusBadRequest, "路径 "+path+" 不属于上游配置段")
		return
	}
	target := s.upstreamTarget()
	if target == "" {
		writeAdminError(w, http.StatusBadRequest,
			"该路径属于上游配置段，但服务没有配置上游配置文件（serve 加 --upstream 指定）")
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	old, err := os.ReadFile(target)
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	restore := func() { _ = restoreFile(target, old) }

	if err := config.SetBaseYAML(target, path, value); err != nil {
		writeAdminError(w, http.StatusBadRequest, err.Error())
		return
	}
	if _, err := s.loadEffective(); err != nil {
		restore()
		writeAdminError(w, http.StatusBadRequest, "校验失败: "+err.Error())
		return
	}
	restart := restartRequired(path)
	if !restart {
		if err := s.deps.Reload(); err != nil {
			restore()
			writeAdminError(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	s.audit.write(auditEntry{
		Remote: r.RemoteAddr, Command: "config set --upstream", Path: path,
		New: value, Result: "成功",
	})
	writeAdminJSON(w, http.StatusOK, map[string]any{
		"path": path, "value": value, "restart_required": restart, "persisted": "upstream",
		"file": target,
	})
}

// upstreamTarget 返回写入上游配置的目标文件。
// 多个上游文件时，按「该段已出现在哪个文件里」判断；都没有则写第一个。
func (s *Server) upstreamTarget() string {
	if len(s.deps.UpstreamPaths) == 0 {
		return ""
	}
	for _, p := range s.deps.UpstreamPaths {
		data, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		var raw map[string]any
		if err := yaml.Unmarshal(data, &raw); err != nil {
			continue
		}
		for seg := range raw {
			if config.IsUpstreamPath(seg) {
				return p
			}
		}
	}
	return s.deps.UpstreamPaths[0]
}

// loadEffective 按「基线 ⊕ 上游 ⊕ 覆盖」加载并校验，用于写盘后的确认。
func (s *Server) loadEffective() (*config.Config, error) {
	return config.LoadLayeredMulti([]string{s.deps.BasePath}, s.deps.UpstreamPaths, s.deps.OverridesPath)
}

func (s *Server) handleConfigDiff(w http.ResponseWriter, r *http.Request) {
	// 基线 = 主配置 ⊕ 上游配置（不含运行时覆盖），
	// 否则上游文件里的内容会被整段报成「与生效值不同」。
	base, err := config.LoadLayeredMulti([]string{s.deps.BasePath}, s.deps.UpstreamPaths, "")
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, "读取基线失败: "+err.Error())
		return
	}
	baseMap, err := config.ToMap(base)
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	effMap, err := config.ToMap(s.deps.Config.Get())
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	changes := diffMaps("", baseMap, effMap)
	// 标出哪些差异来自 overrides 文件：数组是整体替换的，CLI 写一次
	// 整个数组后，配置文件里对同一数组的修改就不会再生效。
	// 不标出来的话，使用者只会看到「生效值 ≠ 文件里的值」，却不知道被谁盖住了。
	overrides, _ := config.ReadOverrides(s.deps.OverridesPath)
	for i := range changes {
		changes[i].Overridden = overridesCoversPath(overrides, changes[i].Path)
	}
	sort.Slice(changes, func(i, j int) bool { return changes[i].Path < changes[j].Path })
	writeAdminJSON(w, http.StatusOK, map[string]any{"changes": changes})
}

// overridesCoversPath 判断某个配置路径是否被 overrides 文件覆盖。
//
// overrides 的结构与配置一致（点分路径 → 嵌套映射），数组作为整体存在。
// 路径上任何一段在 overrides 里出现，就算被覆盖。
func overridesCoversPath(overrides map[string]any, path string) bool {
	if len(overrides) == 0 || path == "" {
		return false
	}
	// 补丁造成的差异：路径是目标数组（如 models），但差异来自补丁段。
	if section := config.PatchSectionFor(path); section != "" {
		if overridesCoversPath(overrides, section) {
			return true
		}
	}
	cur := overrides
	for _, seg := range strings.Split(path, ".") {
		v, ok := cur[seg]
		if !ok {
			return false
		}
		if m, isMap := v.(map[string]any); isMap {
			cur = m
			continue
		}
		// 命中一个非映射值（标量或数组）：这一项确实来自 overrides。
		return true
	}
	// 整条路径都在 overrides 里。
	return true
}

type configChange struct {
	Path      string `json:"path"`
	Base      any    `json:"base"`
	Effective any    `json:"effective"`
	// Overridden 表示这项差异来自 overrides 文件，而不是配置文件本身。
	Overridden bool `json:"overridden,omitempty"`
}

func diffMaps(prefix string, base, eff map[string]any) []configChange {
	var out []configChange
	keys := make(map[string]bool, len(base)+len(eff))
	for k := range base {
		keys[k] = true
	}
	for k := range eff {
		keys[k] = true
	}
	for k := range keys {
		path := k
		if prefix != "" {
			path = prefix + "." + k
		}
		b, bok := base[k]
		e, eok := eff[k]
		bm, bIsMap := b.(map[string]any)
		em, eIsMap := e.(map[string]any)
		switch {
		case bIsMap && eIsMap:
			out = append(out, diffMaps(path, bm, em)...)
		case bIsMap != eIsMap:
			out = append(out, configChange{Path: path, Base: b, Effective: e})
		case !bok || !eok:
			out = append(out, configChange{Path: path, Base: b, Effective: e})
		case !reflect.DeepEqual(b, e):
			out = append(out, configChange{Path: path, Base: b, Effective: e})
		}
	}
	return out
}

func (s *Server) handleConfigDelete(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Query().Get("path")
	if path == "" {
		writeAdminError(w, http.StatusBadRequest, "path 不能为空")
		return
	}
	overrides, err := config.ReadOverrides(s.deps.OverridesPath)
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	deleted, err := config.DeletePath(overrides, path)
	if err != nil {
		writeAdminError(w, http.StatusBadRequest, err.Error())
		return
	}
	restart := restartRequired(path)
	if err := s.commitOverrides(overrides, !restart); err != nil {
		writeAdminError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.audit.write(auditEntry{
		Remote: r.RemoteAddr, Command: "config unset", Path: path, Result: "成功",
	})
	writeAdminJSON(w, http.StatusOK, map[string]any{
		"path": path, "deleted": deleted, "restart_required": restart,
	})
}

func (s *Server) handleConfigReload(w http.ResponseWriter, r *http.Request) {
	if err := s.deps.Reload(); err != nil {
		s.audit.write(auditEntry{
			Remote: r.RemoteAddr, Command: "config reload", Result: "失败", Error: err.Error(),
		})
		writeAdminError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.audit.write(auditEntry{Remote: r.RemoteAddr, Command: "config reload", Result: "成功"})
	writeAdminJSON(w, http.StatusOK, map[string]any{"reloaded": true})
}

func (s *Server) handleModels(w http.ResponseWriter, r *http.Request) {
	cfg := s.deps.Config.Get()
	type item struct {
		Ref          string   `json:"ref"`
		ID           string   `json:"id"`
		Provider     string   `json:"provider"`
		Tier         string   `json:"tier"`
		Quality      float64  `json:"quality"`
		Plan         string   `json:"plan,omitempty"`
		ContextLimit int      `json:"context_limit"`
		MaxOutput    int      `json:"max_output,omitempty"`
		Capabilities []string `json:"capabilities,omitempty"`
		Enabled      bool     `json:"enabled"`
	}
	out := make([]item, 0, len(cfg.Models))
	for _, m := range cfg.Models {
		out = append(out, item{
			Ref: m.Ref(), ID: m.ID, Provider: m.Provider, Tier: m.Tier, Quality: m.Quality,
			Plan: m.Plan, ContextLimit: m.ContextLimit, MaxOutput: m.MaxOutput,
			Capabilities: m.Capabilities, Enabled: m.IsEnabled(),
		})
	}
	writeAdminJSON(w, http.StatusOK, map[string]any{"models": out})
}

func (s *Server) handleModelToggle(w http.ResponseWriter, r *http.Request) {
	provider := chi.URLParam(r, "provider")
	id := chi.URLParam(r, "id")

	var body struct {
		Enabled *bool `json:"enabled"`
	}
	if err := s.decodeBody(r, &body); err != nil {
		writeAdminError(w, http.StatusBadRequest, err.Error())
		return
	}
	if body.Enabled == nil {
		writeAdminError(w, http.StatusBadRequest, "enabled 必填")
		return
	}
	cfg := s.deps.Config.Get()
	if _, ok := cfg.ModelByRef(provider, id); !ok {
		writeAdminError(w, http.StatusNotFound, "模型不存在: "+provider+"/"+id)
		return
	}
	if s.deps.Config.IsDynamicModel(provider, id) {
		writeAdminError(w, http.StatusBadRequest, "自动发现的免费模型由 free_models 同步管理，不能在配置里启停或补丁")
		return
	}

	overrides, err := config.ReadOverrides(s.deps.OverridesPath)
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	// 写补丁而不是整个 models 数组：数组在合并时是整体替换的，
	// 把整个数组固化进 overrides 会让配置文件里对 models 的后续修改全部失效。
	if err := config.SetPatch(overrides, config.PatchSectionModels, "id", id,
		map[string]any{"enabled": *body.Enabled}); err != nil {
		writeAdminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if err := s.commitOverrides(overrides, true); err != nil {
		s.audit.write(auditEntry{
			Remote: r.RemoteAddr, Command: "model enable/disable", Path: provider + "/" + id,
			New: *body.Enabled, Result: "失败", Error: err.Error(),
		})
		writeAdminError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.audit.write(auditEntry{
		Remote: r.RemoteAddr, Command: "model enable/disable", Path: provider + "/" + id,
		New: *body.Enabled, Result: "成功",
	})
	writeAdminJSON(w, http.StatusOK, map[string]any{
		"ref": provider + "/" + id, "enabled": *body.Enabled,
		"note": "已写入补丁（" + config.PatchSectionModels + "），只改这一项；" +
			"配置文件里对 models 的其它修改仍然生效",
	})
}

func (s *Server) handlePinGet(w http.ResponseWriter, r *http.Request) {
	writeAdminJSON(w, http.StatusOK, pinsView(s.deps.Config.Get(), s.deps.ManagedKeys))
}

func (s *Server) handlePinSet(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Scope string `json:"scope"`
		Model string `json:"model"`
	}
	if err := s.decodeBody(r, &body); err != nil {
		writeAdminError(w, http.StatusBadRequest, err.Error())
		return
	}
	if body.Model == "" {
		writeAdminError(w, http.StatusBadRequest, "model 不能为空；取消固定请用 DELETE")
		return
	}
	note, err := s.setPin(body.Scope, body.Model)
	if err != nil {
		s.audit.write(auditEntry{
			Remote: r.RemoteAddr, Command: "pin set", Path: body.Scope,
			New: body.Model, Result: "失败", Error: err.Error(),
		})
		writeAdminError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.audit.write(auditEntry{
		Remote: r.RemoteAddr, Command: "pin set", Path: body.Scope,
		New: body.Model, Result: "成功",
	})
	out := pinResult(s.deps.Config.Get(), s.deps.ManagedKeys)
	if note != "" {
		out["note"] = note
	}
	writeAdminJSON(w, http.StatusOK, out)
}

func (s *Server) handlePinDelete(w http.ResponseWriter, r *http.Request) {
	scope := r.URL.Query().Get("scope")
	if scope == "" {
		writeAdminError(w, http.StatusBadRequest, "scope 不能为空")
		return
	}
	note, err := s.setPin(scope, "")
	if err != nil {
		writeAdminError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.audit.write(auditEntry{
		Remote: r.RemoteAddr, Command: "pin delete", Path: scope, Result: "成功",
	})
	out := pinResult(s.deps.Config.Get(), s.deps.ManagedKeys)
	if note != "" {
		out["note"] = note
	}
	writeAdminJSON(w, http.StatusOK, out)
}

func (s *Server) setPin(scope, model string) (string, error) {
	cfg := s.deps.Config.Get()
	if model != "" {
		provider, id, ok := config.ParseRef(model)
		if !ok {
			return "", fmt.Errorf("model 必须是 provider/model 形式")
		}
		if _, ok := cfg.ModelByRef(provider, id); !ok {
			return "", fmt.Errorf("模型 %s 不在模型池里", model)
		}
	}

	overrides, err := config.ReadOverrides(s.deps.OverridesPath)
	if err != nil {
		return "", err
	}

	// note 非空表示本次操作写了一条补丁，说明改的是哪一项。
	// 补丁只描述要改的那一项，配置文件里对同一数组的其它修改仍然生效。
	var note string
	switch {
	case scope == "global":
		if err := config.SetPath(overrides, "routing.pin.model", model); err != nil {
			return "", err
		}
	case strings.HasPrefix(scope, "agent:"):
		name := strings.TrimPrefix(scope, "agent:")
		if !hasAgentProfile(cfg, name) {
			return "", fmt.Errorf("Agent Profile %q 不存在", name)
		}
		// 取消固定 = 删掉这条补丁，恢复配置文件里的值。
		if model == "" {
			if _, err := config.RemovePatch(overrides, config.PatchSectionAgents, "name", name); err != nil {
				return "", err
			}
		} else if err := config.SetPatch(overrides, config.PatchSectionAgents, "name", name,
			map[string]any{"pin": model}); err != nil {
			return "", err
		}
		note = "已写入补丁（" + config.PatchSectionAgents + "），只改这一项"
	case strings.HasPrefix(scope, "client:"):
		name := strings.TrimPrefix(scope, "client:")
		if hasAPIKey(cfg, name) {
			if model == "" {
				if _, err := config.RemovePatch(overrides, config.PatchSectionKeys, "name", name); err != nil {
					return "", err
				}
			} else if err := config.SetPatch(overrides, config.PatchSectionKeys, "name", name,
				map[string]any{"pin": model}); err != nil {
				return "", err
			}
			note = "已写入补丁（" + config.PatchSectionKeys + "），只改这一项；" +
				"配置文件里轮换虚拟 Key 仍然会生效"
			break
		}
		// 托管 Key（看板/CLI 创建）的 pin 直接写 server.key_file，立即生效。
		if s.deps.ManagedKeys == nil {
			return "", fmt.Errorf("虚拟 Key %q 不存在", name)
		}
		if err := s.deps.ManagedKeys.SetPin(name, model); err != nil {
			if errors.Is(err, identity.ErrManagedKeyNotFound) {
				return "", fmt.Errorf("虚拟 Key %q 不存在", name)
			}
			return "", err
		}
		note = "已写入托管 Key（server.key_file），立即生效"
	default:
		return "", fmt.Errorf("scope 必须是 global / agent:<name> / client:<name>")
	}
	if err := s.commitOverrides(overrides, true); err != nil {
		return "", err
	}
	return note, nil
}

// hasAgentProfile 判断 Agent Profile 是否存在。
func hasAgentProfile(cfg *config.Config, name string) bool {
	for _, p := range cfg.Agents.Profiles {
		if p.Name == name {
			return true
		}
	}
	return false
}

// hasAPIKey 判断虚拟 Key 是否存在。
func hasAPIKey(cfg *config.Config, name string) bool {
	for _, k := range cfg.Server.APIKeys {
		if k.Name == name {
			return true
		}
	}
	return false
}

func (s *Server) handleQuota(w http.ResponseWriter, r *http.Request) {
	writeAdminJSON(w, http.StatusOK, s.quotaView(r.Context()))
}

func (s *Server) handleQuotaSet(w http.ResponseWriter, r *http.Request) {
	if s.deps.Quota == nil {
		writeAdminError(w, http.StatusNotImplemented, "额度管理器未启用")
		return
	}
	var body struct {
		Plan         string   `json:"plan"`
		PctRemaining *float64 `json:"pct_remaining"`
	}
	if err := s.decodeBody(r, &body); err != nil {
		writeAdminError(w, http.StatusBadRequest, err.Error())
		return
	}
	if body.PctRemaining == nil {
		writeAdminError(w, http.StatusBadRequest, "pct_remaining 必填")
		return
	}
	plan, err := s.resolvePlan(body.Plan)
	if err != nil {
		writeAdminError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := s.deps.Quota.ManualSet(r.Context(), plan, *body.PctRemaining, time.Now()); err != nil {
		writeAdminError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.audit.write(auditEntry{
		Remote: r.RemoteAddr, Command: "quota set", Path: plan,
		New: *body.PctRemaining, Result: "成功",
	})
	writeAdminJSON(w, http.StatusOK, s.quotaView(r.Context()))
}

func (s *Server) handleQuotaCooldownClear(w http.ResponseWriter, r *http.Request) {
	if s.deps.Quota == nil {
		writeAdminError(w, http.StatusNotImplemented, "额度管理器未启用")
		return
	}
	plan := r.URL.Query().Get("plan")
	if plan == "" {
		var body struct {
			Plan string `json:"plan"`
		}
		_ = s.decodeBody(r, &body)
		plan = body.Plan
	}
	resolved, err := s.resolvePlan(plan)
	if err != nil {
		writeAdminError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := s.deps.Quota.ClearCooldown(r.Context(), resolved); err != nil {
		writeAdminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.audit.write(auditEntry{
		Remote: r.RemoteAddr, Command: "quota cooldown clear", Path: resolved, Result: "成功",
	})
	writeAdminJSON(w, http.StatusOK, s.quotaView(r.Context()))
}

func (s *Server) quotaView(ctx context.Context) map[string]any {
	if s.deps.Quota == nil {
		return map[string]any{"available": false, "detail": "额度管理器未启用"}
	}
	return map[string]any{
		"available": true,
		"mode":      s.deps.Quota.Mode(),
		"plans":     s.deps.Quota.Statuses(ctx),
	}
}

func (s *Server) resolvePlan(name string) (string, error) {
	plans := s.deps.Config.Get().Plans
	if name != "" {
		if _, ok := plans[name]; !ok {
			return "", fmt.Errorf("套餐 %q 不存在", name)
		}
		return name, nil
	}
	if len(plans) == 1 {
		for n := range plans {
			return n, nil
		}
	}
	return "", fmt.Errorf("存在多个套餐时 plan 必填")
}

func (s *Server) handleAgents(w http.ResponseWriter, r *http.Request) {
	cfg := s.deps.Config.Get()
	type item struct {
		Name         string          `json:"name"`
		Protocol     string          `json:"protocol"`
		BaseURLHint  string          `json:"base_url_hint"`
		Pin          string          `json:"pin,omitempty"`
		Features     map[string]bool `json:"features,omitempty"`
		DefaultHints config.Hints    `json:"default_hints"`
	}
	out := make([]item, 0, len(cfg.Agents.Profiles))
	for _, p := range cfg.Agents.Profiles {
		out = append(out, item{
			Name: p.Name, Protocol: p.Protocol, BaseURLHint: p.BaseURLHint,
			Pin: p.Pin, Features: p.Features, DefaultHints: p.DefaultHints,
		})
	}
	writeAdminJSON(w, http.StatusOK, map[string]any{"profiles": out})
}

func (s *Server) handleDecisions(w http.ResponseWriter, r *http.Request) {
	tail := 20
	if v := r.URL.Query().Get("tail"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			tail = n
		}
	}
	if tail > 500 {
		tail = 500
	}
	agent := r.URL.Query().Get("agent")

	records, err := tailDecisionLog(s.deps.DecisionsPath, tail, agent)
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeAdminJSON(w, http.StatusOK, map[string]any{"decisions": records})
}

// handleDecisionReplay 用当前的复杂度权重/阈值重算历史请求的分档，看改权重之后
// 这些请求会被分到哪一档（参考 magpie 的最近请求回放调参）。
func (s *Server) handleDecisionReplay(w http.ResponseWriter, r *http.Request) {
	cfg := s.deps.Config.Get()
	tail := 500
	if v := r.URL.Query().Get("tail"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			tail = n
		}
	}
	records, err := tailDecisionLog(cfg.Telemetry.DecisionLog, tail, r.URL.Query().Get("agent"))
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	type sample struct {
		Ts        string             `json:"ts"`
		Model     string             `json:"model"`
		OldBucket string             `json:"old_bucket"`
		NewBucket string             `json:"new_bucket"`
		OldScore  float64            `json:"old_score"`
		NewScore  float64            `json:"new_score"`
		Stale     bool               `json:"stale,omitempty"`
		Features  map[string]float64 `json:"features,omitempty"`
	}
	transitions := map[string]int{}
	samples := []sample{}
	replayed := 0
	for _, rec := range records {
		d, _ := rec["decision"].(map[string]any)
		if d == nil {
			continue
		}
		featsRaw, ok := d["complexity_features"].(map[string]any)
		if !ok {
			continue
		}
		feats := make(map[string]float64, len(featsRaw))
		for k, v := range featsRaw {
			if f, ok := v.(float64); ok {
				feats[k] = f
			}
		}
		if len(feats) == 0 {
			continue
		}
		score, bucket := router.Rescore(cfg, feats)
		oldBucket, _ := d["bucket"].(string)
		oldScore, _ := d["complexity"].(float64)
		replayed++
		transitions[oldBucket+"→"+bucket]++
		if oldBucket != "" && oldBucket != bucket && len(samples) < 30 {
			model, _ := d["model"].(string)
			ts, _ := rec["ts"].(string)
			stale, _ := d["stale"].(bool)
			samples = append(samples, sample{Ts: ts, Model: model, OldBucket: oldBucket, NewBucket: bucket,
				OldScore: oldScore, NewScore: score, Stale: stale, Features: feats})
		}
	}
	writeAdminJSON(w, http.StatusOK, map[string]any{
		"replayed": replayed, "transitions": transitions, "samples": samples,
	})
}

func (s *Server) handleKeys(w http.ResponseWriter, r *http.Request) {
	cfg := s.deps.Config.Get()
	keys := identity.ListKeyInfos(cfg, s.deps.ManagedKeys)
	writeAdminJSON(w, http.StatusOK, map[string]any{"keys": keys})
}

// handleKeyCreate 创建一把托管虚拟 Key，返回包含明文密钥的条目（仅此一次由调用方保存）。
func (s *Server) handleKeyCreate(w http.ResponseWriter, r *http.Request) {
	if s.deps.ManagedKeys == nil {
		writeAdminError(w, http.StatusNotImplemented, "托管 Key 未启用（server.key_file 未配置）")
		return
	}
	var body struct {
		Name      string `json:"name"`
		Note      string `json:"note"`
		ExpiresAt string `json:"expires_at"`
	}
	if err := s.decodeBody(r, &body); err != nil {
		writeAdminError(w, http.StatusBadRequest, err.Error())
		return
	}
	// 重名校验需要看到配置里的 Key：直接用当前配置快照包一层。
	cfg := s.deps.Config.Get()
	key, err := s.createManagedKey(cfg, body.Name, body.Note, body.ExpiresAt)
	if err != nil {
		s.audit.write(auditEntry{
			Remote: r.RemoteAddr, Command: "key create", Path: body.Name,
			Result: "失败", Error: err.Error(),
		})
		writeAdminError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.audit.write(auditEntry{
		Remote: r.RemoteAddr, Command: "key create", Path: key.Name,
		Result: "成功",
	})
	writeAdminJSON(w, http.StatusCreated, map[string]any{
		"name":       key.Name,
		"secret":     key.Secret,
		"note":       key.Note,
		"created_at": key.CreatedAt,
		"expires_at": key.ExpiresAt,
	})
}

func (s *Server) createManagedKey(cfg *config.Config, name, note, expiresAt string) (identity.ManagedKey, error) {
	trimmed := strings.TrimSpace(name)
	for _, k := range cfg.Server.APIKeys {
		if k.Name == trimmed {
			return identity.ManagedKey{}, fmt.Errorf("Key 名称 %q 已被配置文件 server.api_keys 占用，请换一个名称", trimmed)
		}
	}
	return s.deps.ManagedKeys.Create(name, note, expiresAt)
}

func (s *Server) handleKeyRevoke(w http.ResponseWriter, r *http.Request) {
	if s.deps.ManagedKeys == nil {
		writeAdminError(w, http.StatusNotImplemented, "托管 Key 未启用（server.key_file 未配置）")
		return
	}
	name := chi.URLParam(r, "name")
	if hasAPIKey(s.deps.Config.Get(), name) {
		writeAdminError(w, http.StatusBadRequest, fmt.Sprintf("Key %q 由配置文件 server.api_keys 声明，请修改配置删除", name))
		return
	}
	if err := s.deps.ManagedKeys.Revoke(name); err != nil {
		if errors.Is(err, identity.ErrManagedKeyNotFound) {
			writeAdminError(w, http.StatusNotFound, fmt.Sprintf("托管 Key %q 不存在", name))
			return
		}
		writeAdminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.audit.write(auditEntry{
		Remote: r.RemoteAddr, Command: "key revoke", Path: name,
		Result: "成功",
	})
	writeAdminJSON(w, http.StatusOK, map[string]any{"ok": true, "name": name})
}

// --- 辅助 ---

func pinsView(cfg *config.Config, managed *identity.ManagedStore) map[string]any {
	agents := map[string]string{}
	for _, p := range cfg.Agents.Profiles {
		if p.Pin != "" {
			agents[p.Name] = p.Pin
		}
	}
	clients := map[string]string{}
	for _, k := range cfg.Server.APIKeys {
		if k.Pin != "" {
			clients[k.Name] = k.Pin
		}
	}
	for _, k := range managed.List() {
		if k.Pin != "" {
			clients[k.Name] = k.Pin
		}
	}
	global := cfg.Routing.Pin.Model
	return map[string]any{
		"global":         global,
		"apply_to_cheap": cfg.Routing.Pin.ApplyToCheap,
		"agents":         agents,
		"clients":        clients,
	}
}

func pinResult(cfg *config.Config, managed *identity.ManagedStore) map[string]any {
	return pinsView(cfg, managed)
}

// commitOverrides 串行写覆盖文件；apply=true 时触发热加载，失败回滚文件。
func (s *Server) commitOverrides(overrides map[string]any, apply bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	old, oldErr := os.ReadFile(s.deps.OverridesPath)
	existed := oldErr == nil
	if oldErr != nil && !errors.Is(oldErr, os.ErrNotExist) {
		return oldErr
	}

	if err := config.WriteOverrides(s.deps.OverridesPath, overrides); err != nil {
		return err
	}
	if apply && s.deps.Reload != nil {
		if err := s.deps.Reload(); err != nil {
			if existed {
				_ = os.WriteFile(s.deps.OverridesPath, old, 0o644)
			} else {
				_ = os.Remove(s.deps.OverridesPath)
			}
			return err
		}
	}
	// 变更成功后记一份历史快照；快照失败不影响本次设置生效。
	if data, err := os.ReadFile(s.deps.OverridesPath); err == nil {
		_ = s.snapshotOverrides(data)
	}
	return nil
}

// restartRequired 判断设置是否属于「写入覆盖但需重启才生效」（§10.4）。
func restartRequired(path string) bool {
	for _, prefix := range []string{
		"server.addr", "server.key_file", "admin.addr", "admin.token_env", "admin.overrides_file", "admin_ui.",
		"redis.", "protocols.", "telemetry.decision_log", "telemetry.shadow_log", "telemetry.metrics_addr",
		"telemetry.usage_db", "telemetry.usage_retention",
	} {
		if path == prefix || strings.HasPrefix(path, prefix) {
			return true
		}
	}
	return false
}

func toAnyList(v any) ([]any, error) {
	data, err := yaml.Marshal(v)
	if err != nil {
		return nil, err
	}
	var out []any
	if err := yaml.Unmarshal(data, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func tailDecisionLog(path string, tail int, agent string) ([]map[string]any, error) {
	if tail <= 0 {
		tail = 20
	}
	out := make([]map[string]any, 0, tail)
	// 从文件末尾往前扫，攒够 tail 条（带 agent 过滤时是 tail 条匹配的）就停。
	// 决策日志的轮转阈值是 64 MiB，整读进来再切行会让每次 tail 都分配几十 MB，
	// 大文件下还可能 OOM。
	const maxRead = 64 << 20
	need := int64(40960)
	for {
		lines, start, err := readTailChunk(path, need)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return []map[string]any{}, nil
			}
			return nil, err
		}
		for i := len(lines) - 1; i >= 0 && len(out) < tail; i-- {
			line := strings.TrimSpace(lines[i])
			if line == "" {
				continue
			}
			var rec map[string]any
			if err := json.Unmarshal([]byte(line), &rec); err != nil {
				continue
			}
			if agent != "" && rec["agent"] != agent {
				continue
			}
			out = append(out, rec)
		}
		if len(out) >= tail || start == 0 || need >= maxRead {
			break
		}
		need *= 4
		if need > maxRead {
			need = maxRead
		}
	}
	// 反转回时间正序。
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out, nil
}

// readTailChunk 读文件末尾最多 size 字节并按行切开。
// 返回的行顺序与文件一致；start 是这一块的起始偏移（0 表示已到文件头）。
func readTailChunk(path string, size int64) ([]string, int64, error) {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, 0, os.ErrNotExist
	}
	if err != nil {
		return nil, 0, err
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return nil, 0, err
	}
	total := info.Size()
	if total == 0 {
		return nil, 0, nil
	}
	if size > total {
		size = total
	}
	buf := make([]byte, size)
	start := total - size
	end, err := f.ReadAt(buf, start)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, 0, err
	}
	text := strings.TrimRight(string(buf[:end]), "\n")
	if text == "" {
		return nil, start, nil
	}
	return strings.Split(text, "\n"), start, nil
}

func (s *Server) decodeBody(r *http.Request, dst any) error {
	limit := s.deps.Config.Get().Admin.MaxBodyBytes
	if limit <= 0 {
		limit = 1 << 20
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
	if err != nil {
		return fmt.Errorf("请求体读取失败: %w", err)
	}
	if int64(len(body)) > limit {
		return fmt.Errorf("请求体超过 %d 字节上限", limit)
	}
	if len(body) == 0 {
		return fmt.Errorf("请求体不能为空")
	}
	return json.Unmarshal(body, dst)
}

func writeAdminJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeAdminError(w http.ResponseWriter, status int, msg string) {
	writeAdminJSON(w, status, map[string]any{"error": msg})
}

// restoreFile 把文件原子地恢复成旧内容。
//
// 直接 os.WriteFile 不是原子的：进程崩在写一半时，磁盘上会留下半截配置，
// 下次启动校验直接失败，配置也就此丢失。写临时文件再 rename 才安全。
func restoreFile(path string, content []byte) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".restore-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer os.Remove(name)
	if _, err := tmp.Write(content); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(name, 0o644); err != nil {
		return err
	}
	return os.Rename(name, path)
}
