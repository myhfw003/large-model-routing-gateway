// Package freemodels 自动发现并定期刷新「免费模型」。
//
// 某些套餐渠道（如 OpenCode Go）会限时提供价格 0 的贡献者模型，名单随时可能变化。
// 这里按配置定期拉取 OpenAI 风格的 /models 接口，把 input/output 价格都为 0 的
// chat 模型写入配置快照的动态模型叠加层（config.Store.SetDynamicModels）。
// 这些模型没有计划（plan 为空）、不占订阅额度，路由在订阅额度用尽时才自然落到它们。
package freemodels

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/myhfw003/large-model-routing-gateway/internal/config"
)

const (
	fetchTimeout   = 30 * time.Second
	retryOnFailure = 5 * time.Minute
	pollEvery      = time.Minute
	// maxResponseBytes 防止异常响应撑爆内存。
	maxResponseBytes = 4 << 20
)

// Syncer 按配置轮询免费模型来源并写入配置快照。
type Syncer struct {
	store  *config.Store
	getenv func(string) string
	client *http.Client
	now    func() time.Time
	logf   func(format string, args ...any)

	mu     sync.Mutex
	next   map[string]time.Time // 来源键 -> 下次允许拉取的时间
	sig    map[string]string    // 来源键 -> 上次成功结果签名，用于只在变化时打日志
	srcSig map[string]string    // 来源键 -> 上次使用的来源配置签名，配置一变立即重拉
}

// New 创建同步器。client 为 nil 时使用带超时的默认客户端。
func New(store *config.Store, getenv func(string) string, client *http.Client) *Syncer {
	if getenv == nil {
		getenv = func(string) string { return "" }
	}
	if client == nil {
		client = &http.Client{Timeout: fetchTimeout}
	}
	return &Syncer{
		store:  store,
		getenv: getenv,
		client: client,
		now:    time.Now,
		logf:   log.Printf,
		next:   map[string]time.Time{},
		sig:    map[string]string{},
		srcSig: map[string]string{},
	}
}

// Run 阻塞运行同步循环，直到 ctx 取消。启动时立即拉取一次。
func (s *Syncer) Run(ctx context.Context) {
	s.Tick(ctx)
	t := time.NewTicker(pollEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.Tick(ctx)
		}
	}
}

// Tick 检查所有到期来源并拉取一次（每分钟调一次即可）。
func (s *Syncer) Tick(ctx context.Context) {
	cfg := s.store.Get()
	if cfg == nil || !cfg.FreeModels.FreeModelsEnabled() {
		return
	}
	for _, src := range cfg.FreeModels.Sources {
		key := src.Provider + "|" + src.ModelsURL
		curSrcSig := sourceSig(src)
		s.mu.Lock()
		if prev, ok := s.srcSig[key]; ok && prev != curSrcSig {
			// 来源配置变了（如 allow_training 打开），不必等间隔，立即重拉。
			s.next[key] = time.Time{}
		}
		s.srcSig[key] = curSrcSig
		due := s.next[key]
		s.mu.Unlock()
		now := s.now()
		if !due.IsZero() && now.Before(due) {
			continue
		}
		models, err := s.fetch(ctx, cfg, src)
		s.mu.Lock()
		if err != nil {
			s.next[key] = now.Add(retryOnFailure)
			s.mu.Unlock()
			s.logf("免费模型同步（%s）失败，保留上次结果: %v", src.Provider, err)
			continue
		}
		interval := src.Interval.Std()
		if interval <= 0 {
			interval = 6 * time.Hour
		}
		s.next[key] = now.Add(interval)
		sig := modelsSig(models)
		oldSig, seen := s.sig[key]
		changed := !seen || oldSig != sig
		s.sig[key] = sig
		s.mu.Unlock()

		s.store.SetDynamicModels(src.Provider, models)
		if changed {
			names := make([]string, 0, len(models))
			for _, m := range models {
				names = append(names, m.ID)
			}
			s.logf("免费模型同步（%s）：%d 个（%s），每 %s 刷新一次",
				src.Provider, len(models), strings.Join(names, ", "), interval)
		}
	}
}

func sourceSig(src config.FreeModelSource) string {
	return fmt.Sprintf("%s|%s|%s|%s|%v|%v|%v|%v|%v",
		src.Provider, src.ModelsURL, src.KeyEnv, src.Tier, src.Interval.Std(),
		src.Quality, src.Priority, src.Capabilities, src.AllowTraining)
}

func modelsSig(models []config.ModelConfig) string {
	parts := make([]string, 0, len(models))
	for _, m := range models {
		parts = append(parts, fmt.Sprintf("%s:%d:%d:%.3f:%d", m.ID, m.ContextLimit, m.MaxOutput, m.Quality, m.Priority))
	}
	return strings.Join(parts, "|")
}

func (s *Syncer) fetch(ctx context.Context, cfg *config.Config, src config.FreeModelSource) ([]config.ModelConfig, error) {
	if _, ok := cfg.Providers[src.Provider]; !ok {
		return nil, fmt.Errorf("provider %q 未在 providers 中定义", src.Provider)
	}
	keyEnv := src.KeyEnv
	if keyEnv == "" {
		keyEnv = cfg.Providers[src.Provider].APIKeyEnv
	}
	key := ""
	if keyEnv != "" {
		key = s.getenv(keyEnv)
	}
	reqCtx, cancel := context.WithTimeout(ctx, fetchTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, src.ModelsURL, nil)
	if err != nil {
		return nil, fmt.Errorf("构造模型列表请求: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("请求模型列表: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return nil, fmt.Errorf("读取模型列表: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("模型列表返回 HTTP %d", resp.StatusCode)
	}
	return ParseFreeModels(src, body)
}

type modelsResponse struct {
	Data []modelEntry `json:"data"`
}

type modelEntry struct {
	ID   string `json:"id"`
	Type string `json:"type"`
	Cost *struct {
		Text *struct {
			Input  *priceEntry `json:"input"`
			Output *priceEntry `json:"output"`
		} `json:"text"`
	} `json:"cost"`
	Limit struct {
		Context int `json:"context"`
		Output  int `json:"output"`
	} `json:"limit"`
	Capabilities struct {
		Tools struct {
			Supported bool `json:"supported"`
		} `json:"tools"`
		StructuredOutput bool `json:"structured_output"`
	} `json:"capabilities"`
	Modalities struct {
		Input []string `json:"input"`
	} `json:"modalities"`
	Go *struct {
		Training       bool `json:"training"`
		LimitedRegions bool `json:"limited_regions"`
	} `json:"go"`
}

type priceEntry struct {
	Price *float64 `json:"price"`
}

// ParseFreeModels 从模型列表响应中挑出价格 0 的 chat 模型并转换成网关的模型配置。
// 价格字段缺失的模型不当作免费（无法确认价格就不自动加入）。
func ParseFreeModels(src config.FreeModelSource, body []byte) ([]config.ModelConfig, error) {
	var in modelsResponse
	if err := json.Unmarshal(body, &in); err != nil {
		return nil, fmt.Errorf("解析模型列表: %w", err)
	}
	out := make([]config.ModelConfig, 0, 4)
	for _, e := range in.Data {
		if e.ID == "" || (e.Type != "" && e.Type != "chat") {
			continue
		}
		if !isZeroPrice(e) {
			continue
		}
		// 标了地区限制的免费模型在当前部署地区不可用（调用会 403 RegionError），不纳入。
		if e.Go != nil && e.Go.LimitedRegions {
			continue
		}
		// 需要训练授权（数据用于训练）的模型，未显式放行时不纳入。
		if e.Go != nil && e.Go.Training && !src.AllowTraining {
			continue
		}
		caps := append([]string(nil), src.Capabilities...)
		if e.Capabilities.Tools.Supported {
			caps = addCap(caps, "tools")
		}
		if e.Capabilities.StructuredOutput {
			caps = addCap(caps, "json")
		}
		for _, m := range e.Modalities.Input {
			if strings.EqualFold(m, "image") {
				caps = addCap(caps, "vision")
				break
			}
		}
		out = append(out, config.ModelConfig{
			ID:           e.ID,
			Provider:     src.Provider,
			Tier:         src.Tier,
			Plan:         "",
			Quality:      src.Quality,
			Priority:     src.Priority,
			Capabilities: caps,
			ContextLimit: e.Limit.Context,
			MaxOutput:    e.Limit.Output,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

func isZeroPrice(e modelEntry) bool {
	if e.Cost == nil || e.Cost.Text == nil || e.Cost.Text.Input == nil || e.Cost.Text.Output == nil {
		return false
	}
	return e.Cost.Text.Input.Price != nil && *e.Cost.Text.Input.Price == 0 &&
		e.Cost.Text.Output.Price != nil && *e.Cost.Text.Output.Price == 0
}

func addCap(caps []string, c string) []string {
	for _, x := range caps {
		if x == c {
			return caps
		}
	}
	return append(caps, c)
}
