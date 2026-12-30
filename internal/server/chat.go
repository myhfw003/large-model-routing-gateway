package server

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"time"

	"github.com/myhfw003/large-model-routing-gateway/internal/alert"
	"github.com/myhfw003/large-model-routing-gateway/internal/cache"
	"github.com/myhfw003/large-model-routing-gateway/internal/config"
	"github.com/myhfw003/large-model-routing-gateway/internal/cost"
	"github.com/myhfw003/large-model-routing-gateway/internal/protocol/chat"
	"github.com/myhfw003/large-model-routing-gateway/internal/protocol/ir"
	"github.com/myhfw003/large-model-routing-gateway/internal/protocol/messages"
	"github.com/myhfw003/large-model-routing-gateway/internal/protocol/responses"
	"github.com/myhfw003/large-model-routing-gateway/internal/provider"
	"github.com/myhfw003/large-model-routing-gateway/internal/router"
	"github.com/myhfw003/large-model-routing-gateway/internal/telemetry"
	"github.com/myhfw003/large-model-routing-gateway/internal/token"
)

func (s *Server) handleChat(w http.ResponseWriter, r *http.Request) {
	cfg := s.cfg.Get()
	if !cfg.Protocols.ChatCompletions.Enabled {
		writeErrorJSON(w, http.StatusNotFound, "not_found_error", "Chat Completions 协议未启用", "protocol_disabled")
		return
	}

	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, cfg.Server.MaxBodyBytes))
	if err != nil {
		writeErrorJSON(w, http.StatusRequestEntityTooLarge, "invalid_request_error", "请求体读取失败或超过大小限制", "body_too_large")
		return
	}
	req, err := chat.Decode(body)
	if err != nil {
		writeErrorJSON(w, http.StatusBadRequest, "invalid_request_error", err.Error(), "invalid_request")
		return
	}
	s.process(w, r, req, body, cfg)
}

// process 是三种协议共用的请求生命周期（§3.2）。
// body 是原始请求体，延迟任务需要原样保存并在空闲时段重放。
func (s *Server) process(w http.ResponseWriter, r *http.Request, req *ir.Request, body []byte, cfg *config.Config) {
	started := time.Now()
	req.RequestID = requestID(r)
	req.Hints = hintsFromHeaders(r)

	agents := s.agentRegistry()
	headerName := agents.IdentifyHeader()
	req.AgentProfile = agents.Identify(
		r.URL.Path,
		r.Header.Get(headerName),
		r.UserAgent(),
		r.Header.Get("anthropic-beta"),
	)

	var agentPin string
	if p, ok := agents.Get(req.AgentProfile); ok {
		agentPin = p.Pin
		if req.Hints.Quality == "" {
			req.Hints.Quality = p.DefaultHints.Quality
		}
	}
	clientPin := pinForClient(cfg, clientName(r))
	if clientPin == "" {
		if m := s.keyring().Managed(); m != nil {
			clientPin = m.PinFor(clientName(r))
		}
	}

	// 分时段调度：高峰期把可延迟请求入队，立即返回 202（§7.2）。
	if dec := s.decideDefer(r, req, body, cfg); dec.deferIt {
		if s.enqueueDeferred(w, r, req, body, cfg, dec) {
			s.metrics.DeferredTask("queued")
		}
		return
	} else if req.Hints.Deferrable && dec.skip != "" &&
		dec.skip != deferSkipDisabled && dec.skip != deferSkipReplay {
		// 客户端要求延迟但本次没有延迟：告知原因，便于脚本判断。
		w.Header().Set("X-GW-Deferred", dec.skip)
	}

	res, err := router.Resolve(cfg, router.ResolveInput{
		HeaderModel: r.Header.Get("X-GW-Model"),
		BodyModel:   req.Model,
		AgentPin:    agentPin,
		ClientPin:   clientPin,
		PinOff:      req.Hints.PinOff,
	})
	if err != nil {
		s.logFailure(r, req, nil, started, 0, err)
		writeRouterError(w, err, req.Protocol)
		return
	}
	req.Model = res.Target
	req.Pin = res.Pin

	// 会话粘性：记下上一轮实际调用的模型，路由据此给它一点加成，
	// 保住上游的自动前缀缓存（换模型要把整段上下文按全价重发）。
	// 会话键在裁剪上下文之前算：裁剪会丢掉最旧的消息，键会跟着变。
	sessionKey := cache.SessionKey(clientName(r), req.AgentProfile, req)
	// 客户端带了会话标识头就用它当会话键（参考 magpie 用原生会话头识别会话）：
	// 首条消息指纹遇到两段对话首句相同就会撞键。
	if sid := sessionHeader(r); sid != "" {
		sessionKey = cache.SessionKeyWithID(clientName(r), req.AgentProfile, sid)
	}
	r = r.WithContext(context.WithValue(r.Context(), ctxStickyKey, sessionKey))
	req.StickyModel = s.sticky.Get(sessionKey)
	// 传给上游的会话标识（如 OpenCode 的 X-Opencode-Session）：客户端自带会话头
	// 就用它，否则用会话键的哈希——会话键里有 NUL 分隔符，不能直接当 HTTP 头值。
	req.SessionID = upstreamSessionID(r, sessionKey)

	// 上下文超限时裁剪历史，而不是把长会话误判为不可服务（§4.13）。
	trimmed := s.trimForContext(req, cfg)

	// 前缀稳定性校验提前到 TPM 闸门之前：只有前缀稳定（上一轮的 system、工具定义、
	// 历史逐字未变）时，上一轮被上游缓存命中的部分这一轮才仍然命中，
	// TPM 才能按「新增 token」计（§4.14）。
	prefix := s.prefix.Check(clientName(r), req.AgentProfile, req, trimmed > 0)

	// 输入 token 只在裁剪后估算一次，TPM 预扣、额度预扣、用量估算与影子流量共用。
	// 之前 TPM 在裁剪前、其余在裁剪后各算一遍，长会话会被 TPM 用「裁剪前」的量
	// 误拒，而结算日志里记的却是「裁剪后」的量，两边对不上（§3.2 / §4.13）。
	estTokens := token.EstimateRequest(req)
	// TPM 按「新增 token」计：Claude Code 每轮重发整段对话，30 万输入 token 里
	// 99% 是上一轮已算过的内容，按全量计会在真实用量远没到上限时误拒。
	newTokens := estTokens
	if prefix.State == cache.PrefixStable {
		newTokens -= s.cached.Get(sessionKey)
		if newTokens < 0 {
			newTokens = 0
		}
	}
	// 临时按量兜底：订阅模型能接这次请求，说明额度已经恢复，开关自动关掉。
	// 判定用「够不够接一个较大请求」的口径（paygRecoveryProbeTokens），
	// 免得额度只剩一点点时，一个小请求就把开关关了，大请求随后又撞额度墙。
	if s.payg.Active() && s.subscriptionUsable(cfg, max(estTokens, paygRecoveryProbeTokens), time.Now()) {
		s.payg.Disable()
	}
	// 本次请求允许在「订阅模型接不了」时改用按量模型。
	req.AllowPaygFallback = cfg.Routing.AllowPaygFallback || s.payg.Active()

	tpm := cfg.Isolation.Limits.PerAgent.TPM
	tpmKey := limitKey(clientName(r), req.AgentProfile)
	// tpm_scope=session：每个会话（含 subagent）各自一个桶。默认按 client+agent
	// 共用一个桶，多 subagent 并发时几个大请求就能把整桶打满、互相挤占（§4.14）。
	if cfg.Isolation.Limits.PerAgent.TPMScope == config.TPMScopeSession && sessionKey != "" {
		tpmKey += "\x00" + sessionKey
	}
	if !s.limiter.AllowTokens(tpmKey, tpm, newTokens, time.Now()) {
		used := s.limiter.TokensUsed(tpmKey, time.Now())
		err := fmt.Errorf("请求 token 超过每分钟限额：本轮新增 %d，最近一分钟已用 %d，上限 %d",
			newTokens, used, tpm)
		s.logFailure(r, req, nil, started, 0, err)
		writeErrorFor(w, req.Protocol, http.StatusTooManyRequests, "rate_limit_exceeded",
			err.Error(), "rate_limit_exceeded")
		return
	}

	// 日/周 token 与费用预算（§4.14，参考 magpie 的 gateway-key limit）：防止某个
	// Agent 循环或多 subagent 把订阅窗口一口气烧光。按 (client, agent) 归组。
	// 进门按估算量做在途预留，logOutcome / logCacheHit 里按真实用量结算，
	// 重启后由用量库回填（见 SeedBudgets）。
	if bl := budgetLimits(cfg.Isolation.Limits.PerAgent); bl.Any() {
		res := s.limiter.ReserveBudget(req.RequestID, limitKey(clientName(r), req.AgentProfile), bl, int64(newTokens), 0, time.Now())
		if !res.Allowed {
			err := budgetDeniedError(res, bl)
			s.notifyAlert(alert.Event{
				Event:    "budget_denied",
				Severity: "warning",
				Message:  err.Error(),
				Client:   clientName(r),
				Agent:    req.AgentProfile,
			})
			s.logFailure(r, req, nil, started, 0, err)
			writeErrorFor(w, req.Protocol, http.StatusTooManyRequests, "rate_limit_exceeded",
				err.Error(), "rate_limit_exceeded")
			return
		}
	}

	// 辅助小请求（如 Claude Code 的 AgentSummary）：标注 Kind，按简单任务直接定档，
	// 不调用意图分类器（给它跑一次分类器比请求本身还贵）。
	if kind := detectHelperRequest(req); kind != "" {
		r = r.WithContext(context.WithValue(r.Context(), ctxHelperKind, kind))
		req.IntentHint = "simple"
	}
	// 意图分类器（§5.2）：启用时用小模型给当前任务判档，取代关键词打分。
	if helperKind(r) == "" {
		if hint := s.classifyIntent(r.Context(), clientName(r), req.AgentProfile, req, cfg); hint != "" {
			req.IntentHint = hint
		}
	}

	// L1 精确缓存：命中直接返回，不参与路由、不消耗推理与额度（§7.2）。
	cacheKey := ""
	if !req.Stream && s.cache != nil && cfg.Cache.L1Exact.Enabled && !req.Hints.CacheOff {
		cacheKey = cache.Key(clientName(r), req.AgentProfile, req)
		if entry, ok := s.cache.Get(r.Context(), cacheKey); ok {
			s.serveCached(w, r, req, entry, started)
			return
		}
	}

	decision, err := s.engine.Decide(req, cfg, s.health, routingGate{s}, time.Now(), estTokens)
	if err != nil {
		s.logFailure(r, req, decision, started, 0, err)
		writeRouterError(w, err, req.Protocol)
		return
	}
	decision.PinConflict = res.PinConflict

	// 固定模型的请求不走复杂度评分，决策里没有档位。思考强度要按任务强度定，
	// 这里补一次评分，让 adaptive 模式在固定模型时也有档位可用。
	if decision.Bucket == "" {
		decision.Bucket = router.ScoreComplexity(req, cfg, estTokens).Bucket
	}

	// 客户端点名模型导致绕过自动路由时计数（§17.4）。
	//
	// 这类请求不会经过复杂度评分与订阅加权，因此订阅额度不会被优先使用；
	// 计数让「额度闲置」这件事可见，避免只能靠翻决策日志才发现。
	if decision.Mode == "pinned" && decision.PinSource == router.PinSourceRequest {
		s.metrics.AutoRouteBypassed(clientName(r), req.AgentProfile, decision.Model)
	}

	// 稳定前缀校验的结论写入决策日志（§7）。校验本身已在 TPM 闸门之前做过。
	decision.PrefixState = prefix.State
	decision.PrefixBreak = prefix.Reason
	if prefix.State == cache.PrefixChanged {
		s.metrics.PrefixBreak(clientName(r), req.AgentProfile, prefix.Reason)
	}

	// 影子流量：命中抽样时在后台把同一请求另发强模型，只记录不返回（§8）。
	job := s.startShadow(r, req, decision, cfg)
	defer job.abandon()

	var outMessages []ir.Message
	var responseID string
	if req.Stream {
		outMessages, responseID = s.stream(w, r, req, decision, cfg, started, job)
	} else {
		outMessages, responseID = s.complete(w, r, req, decision, cfg, started, cacheKey, job)
	}

	if req.Protocol == "responses" && req.StoreResponse && responseID != "" {
		s.saveSession(r, req, responseID, outMessages)
	}
}

// saveSession 保存 Responses API 的展开历史与本轮输出，按 clientID 隔离（§4.6）。
func (s *Server) saveSession(r *http.Request, req *ir.Request, id string, output []ir.Message) {
	if s.responses == nil {
		return
	}
	msgs := make([]ir.Message, 0, len(req.Messages)+len(output))
	msgs = append(msgs, req.Messages...)
	msgs = append(msgs, output...)
	ttl := s.cfg.Get().Redis.ResponsesTTL.Std()
	s.responses.Put(r.Context(), clientName(r), responses.Session{ID: id, Messages: msgs}, ttl)
}

// complete 执行非流式调用，失败时按兜底链重试（§5.6）。
func (s *Server) complete(w http.ResponseWriter, r *http.Request, req *ir.Request,
	decision *router.Decision, cfg *config.Config, started time.Time, cacheKey string, job *shadowJob) ([]ir.Message, string) {

	ctx := r.Context()
	attempts := 0
	var resp *ir.Response
	var used config.ModelConfig
	var lastErr error
	var attemptErrs []string
	// deadPlans 记录因额度耗尽而作废的套餐。
	//
	// 额度是套餐级的：MiniMax-M3.1-Flash 被判额度耗尽时，同套餐的
	// MiniMax-M4 必然同样被拒。不跳过它，这一次请求就会把两次尝试
	// 都浪费在同一个耗尽的套餐上，兜底链上的 deepseek 永远轮不到。
	deadPlans := map[string]bool{}
	// overflowCtx 记录因上下文超长失败过的最大窗口；后续窗口不大于它的候选直接跳过
	// （同一个请求装不下小窗口，换同尺寸或更小的模型没有意义）。
	overflowCtx := 0
	// lastM / lastPayg 记录最后一次实际尝试的模型，用于最后候选的短暂重试。
	var lastM config.ModelConfig
	lastPayg := false

	for _, at := range attemptModels(cfg, decision) {
		m := at.model
		if m.Plan != "" && deadPlans[m.Plan] {
			continue
		}
		if overflowCtx > 0 && (m.ContextLimit == 0 || m.ContextLimit <= overflowCtx) {
			continue
		}
		if attempts >= maxAttempts(cfg) {
			break
		}
		var res *reservation
		var err error
		if !at.payg {
			// 按量兜底不使用订阅额度，跳过预扣（§6.5）。
			res, err = s.reserve(ctx, m, decision.EstimatedTokens, time.Now())
			if err != nil {
				lastErr = err
				continue
			}
		}
		if !s.admit(m.ID) {
			s.releaseReservation(ctx, res)
			lastErr = breakerOpenError(m.ID)
			continue
		}
		up, err := s.providers.UpstreamFor(m, m.Plan != "" && !at.payg)
		if err != nil {
			s.healthRelease(m.ID)
			s.releaseReservation(ctx, res)
			lastErr = err
			continue
		}
		// 思考开关与强度：adaptive 模式下由网关按任务复杂度档位定（§5.4）。
		up.Thinking, up.Effort = resolveThinking(m, decision.Bucket)
		attempts++
		lastM, lastPayg = m, at.payg
		resp, err = s.providers.Chat(ctx, up, req)
		if err == nil {
			s.settleReservation(ctx, res, resp.Usage)
			used = m
			s.healthSuccess(m.ID, time.Since(started))
			break
		}
		lastErr = err
		attemptErrs = append(attemptErrs, attemptErrorLine(m.ID, err))
		s.releaseReservation(ctx, res)
		s.markQuotaExhausted(ctx, m, err)
		if provider.IsQuotaExhausted(err) && m.Plan != "" {
			deadPlans[m.Plan] = true
		}
		if provider.IsContextOverflow(err) && m.ContextLimit > overflowCtx {
			overflowCtx = m.ContextLimit
		}
		s.noteAttemptFailure(ctx, m, err)
		if ctx.Err() != nil || (!provider.IsRetryable(err) && !provider.IsContextOverflow(err)) {
			break
		}
	}

	// 最后候选遇到限流/瞬时故障时，按 routing.retry 配置短暂等待再试同一模型
	// （默认重试 1 次，指数退避 + 抖动，有 Retry-After 时按它等并有上限）。
	if resp == nil && ctx.Err() == nil && lastM.ID != "" {
		for retry := 0; retry < cfg.Routing.Retry.EffectiveSameModelRetries(); retry++ {
			wait, ok := sameModelRetryDelay(lastErr, cfg.Routing.Retry, retry)
			if !ok || sleepWithContext(ctx, wait) != nil {
				break
			}
			res2, ok2 := s.retrySameModel(ctx, &lastM, lastPayg, decision, req, true)
			if !ok2 {
				break
			}
			attempts++
			if res2.err == nil {
				s.settleReservation(ctx, res2.res, res2.resp.Usage)
				resp, used = res2.resp, lastM
				s.healthSuccess(lastM.ID, time.Since(started))
				break
			}
			attemptErrs = append(attemptErrs, attemptErrorLine(lastM.ID, res2.err))
			lastErr = res2.err
			s.noteAttemptFailure(ctx, lastM, res2.err)
		}
	}

	if resp == nil {
		s.logFailure(r, req, decision, started, attempts, lastErr, attemptErrs...)
		switch {
		case isQuotaDenied(lastErr), provider.IsQuotaExhausted(lastErr):
			// 额度明细（剩余百分比、在途占比）只进决策日志：
			// 客户端拿到的只要知道「额度不足」即可。
			//
			// 上游回 2056（Token Plan 用量上限）同样归到这里：那是订阅额度耗尽，
			// 客户端该退避到窗口重置，而不是马上重试。
			// 没开按量兜底时这条尤其重要——按量端点不会被选中，
			// 再重试也只是再撞一次同样的额度墙。
			writeErrorFor(w, req.Protocol, http.StatusTooManyRequests, "insufficient_quota",
				"订阅额度不足，请稍后重试", router.CodeQuotaExhausted)
		case isBreakerOpen(lastErr):
			writeErrorFor(w, req.Protocol, http.StatusServiceUnavailable, "service_unavailable",
				"候选模型均处于熔断状态，请稍后重试", router.CodeModelUnavailable)
		case provider.IsContextOverflow(lastErr):
			writeErrorFor(w, req.Protocol, http.StatusBadRequest, "invalid_request_error",
				"输入过长：超过候选模型的上下文窗口", "context_length_exceeded")
		default:
			writeUpstreamError(w, lastErr, req.Protocol)
		}
		return nil, ""
	}

	applyActualModel(decision, used)
	s.noteModelSwitch(r, req, decision)
	w.Header().Set("X-GW-Decision", decisionHeader(decision, req.Hints.Trace))
	w.Header().Set("X-GW-Attempt", strconv.Itoa(attempts))

	job.setPrimary(s.shadowSide(ctx, cfg, used, resp.Usage, telemetry.OutputFromResponse(resp), time.Since(started), true))

	var data []byte
	var err error
	var outputMessages []ir.Message
	var responseID string
	switch req.Protocol {
	case "messages":
		data, err = messages.EncodeResponse(resp, req.ClientModel)
	case "responses":
		var encoded *responses.Encoded
		encoded, err = responses.EncodeResponse(resp, req)
		if err == nil {
			data = encoded.Body
			responseID = encoded.ID
			outputMessages = encoded.Messages
		}
	default:
		data, err = chat.EncodeResponse(resp, req.ClientModel)
	}
	if err != nil {
		s.logFailure(r, req, decision, started, attempts, err)
		writeErrorFor(w, req.Protocol, http.StatusInternalServerError, "server_error", "响应编码失败", "encode_error")
		return nil, ""
	}
	if cacheKey != "" {
		s.cache.Set(r.Context(), cacheKey, cache.Entry{Body: data, Decision: *decision}, cfg.Cache.L1Exact.TTL.Std())
		w.Header().Set("X-GW-Cache", "miss")
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)

	s.logSuccess(r, req, decision, started, resp.Usage, attempts, 0, attemptErrs...)
	return outputMessages, responseID
}

// stream 执行流式调用。上游在写出首字节前的失败可换候选；一旦开始转发不再 failover。
func (s *Server) stream(w http.ResponseWriter, r *http.Request, req *ir.Request,
	decision *router.Decision, cfg *config.Config, started time.Time, job *shadowJob) ([]ir.Message, string) {

	streamCtx, cancel := context.WithCancel(r.Context())
	defer cancel()

	// 影子对比需要主侧输出：旁路收集事件，不影响逐 chunk 透传。
	var collector telemetry.OutputCollector

	attempts := 0
	var ch <-chan ir.Event
	var used config.ModelConfig
	var lastErr error
	var res *reservation
	var attemptErrs []string
	// deadPlans 记录因额度耗尽而作废的套餐，理由同 complete（§6.5）。
	deadPlans := map[string]bool{}
	// overflowCtx 与 lastM / lastPayg 含义同 complete。
	overflowCtx := 0
	var lastM config.ModelConfig
	lastPayg := false

	for _, at := range attemptModels(cfg, decision) {
		m := at.model
		if m.Plan != "" && deadPlans[m.Plan] {
			continue
		}
		if overflowCtx > 0 && (m.ContextLimit == 0 || m.ContextLimit <= overflowCtx) {
			continue
		}
		if attempts >= maxAttempts(cfg) {
			break
		}
		if at.payg {
			// 按量兜底不使用订阅额度，跳过预扣（§6.5）。
			res = nil
		} else {
			res, lastErr = s.reserve(streamCtx, m, decision.EstimatedTokens, time.Now())
			if lastErr != nil {
				res = nil
				continue
			}
		}
		if !s.admit(m.ID) {
			s.releaseReservation(streamCtx, res)
			res = nil
			lastErr = breakerOpenError(m.ID)
			continue
		}
		up, err := s.providers.UpstreamFor(m, m.Plan != "" && !at.payg)
		if err != nil {
			s.healthRelease(m.ID)
			s.releaseReservation(streamCtx, res)
			res = nil
			lastErr = err
			continue
		}
		// 思考开关与强度：adaptive 模式下由网关按任务复杂度档位定（§5.4）。
		up.Thinking, up.Effort = resolveThinking(m, decision.Bucket)
		attempts++
		lastM, lastPayg = m, at.payg
		ch, err = s.providers.ChatStream(streamCtx, up, req)
		if err == nil {
			used = m
			break
		}
		s.releaseReservation(streamCtx, res)
		res = nil
		lastErr = err
		attemptErrs = append(attemptErrs, attemptErrorLine(m.ID, err))
		s.markQuotaExhausted(streamCtx, m, err)
		if provider.IsQuotaExhausted(err) && m.Plan != "" {
			deadPlans[m.Plan] = true
		}
		if provider.IsContextOverflow(err) && m.ContextLimit > overflowCtx {
			overflowCtx = m.ContextLimit
		}
		s.noteAttemptFailure(streamCtx, m, err)
		if r.Context().Err() != nil || (!provider.IsRetryable(err) && !provider.IsContextOverflow(err)) {
			break
		}
	}

	// 最后候选的短暂重试（同 complete）：流式尚未向客户端写任何字节，可以安全重试。
	if ch == nil && r.Context().Err() == nil && lastM.ID != "" {
		for retry := 0; retry < cfg.Routing.Retry.EffectiveSameModelRetries(); retry++ {
			wait, ok := sameModelRetryDelay(lastErr, cfg.Routing.Retry, retry)
			if !ok || sleepWithContext(streamCtx, wait) != nil {
				break
			}
			res2, ok2 := s.retrySameModel(streamCtx, &lastM, lastPayg, decision, req, false)
			if !ok2 {
				break
			}
			attempts++
			if res2.err == nil {
				ch, used = res2.ch, lastM
				res = res2.res
				break
			}
			attemptErrs = append(attemptErrs, attemptErrorLine(lastM.ID, res2.err))
			lastErr = res2.err
			s.noteAttemptFailure(streamCtx, lastM, res2.err)
		}
	}

	if ch == nil {
		s.logFailure(r, req, decision, started, attempts, lastErr, attemptErrs...)
		switch {
		case isQuotaDenied(lastErr), provider.IsQuotaExhausted(lastErr):
			// 额度明细（剩余百分比、在途占比）只进决策日志：
			// 客户端拿到的只要知道「额度不足」即可。
			//
			// 上游回 2056（Token Plan 用量上限）同样归到这里：那是订阅额度耗尽，
			// 客户端该退避到窗口重置，而不是马上重试。
			// 没开按量兜底时这条尤其重要——按量端点不会被选中，
			// 再重试也只是再撞一次同样的额度墙。
			writeErrorFor(w, req.Protocol, http.StatusTooManyRequests, "insufficient_quota",
				"订阅额度不足，请稍后重试", router.CodeQuotaExhausted)
		case isBreakerOpen(lastErr):
			writeErrorFor(w, req.Protocol, http.StatusServiceUnavailable, "service_unavailable",
				"候选模型均处于熔断状态，请稍后重试", router.CodeModelUnavailable)
		case provider.IsContextOverflow(lastErr):
			writeErrorFor(w, req.Protocol, http.StatusBadRequest, "invalid_request_error",
				"输入过长：超过候选模型的上下文窗口", "context_length_exceeded")
		default:
			writeUpstreamError(w, lastErr, req.Protocol)
		}
		return nil, ""
	}

	applyActualModel(decision, used)
	s.noteModelSwitch(r, req, decision)
	flusher, ok := w.(http.Flusher)
	if !ok {
		// 上游已经开流、预扣与探测名额都已占用，退出前必须还回去，
		// 否则额度闸门会把在途额度算高 10 分钟，半开探测名额也会被占住。
		s.logFailure(r, req, decision, started, attempts, fmt.Errorf("ResponseWriter 不支持 Flush"))
		s.releaseReservation(streamCtx, res)
		s.healthRelease(used.ID)
		writeErrorFor(w, req.Protocol, http.StatusInternalServerError, "server_error", "不支持流式响应", "stream_unsupported")
		return nil, ""
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.Header().Set("X-GW-Decision", decisionHeader(decision, req.Hints.Trace))
	w.Header().Set("X-GW-Attempt", strconv.Itoa(attempts))
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	// 写侧空闲保护：客户端停止读取又不断开时，写操作会一直阻塞，
	// 占住 goroutine、上游连接与并发槽。写期限让阻塞的写自己超时返回，
	// 看门狗负责「上游长时间不再输出」的情况。
	idle := newIdleWriter(w, flusher, cfg.Server.StreamIdleTimeout.Std())
	defer idle.clearDeadline()
	watchdog := startIdleWatchdog(cfg.Server.StreamIdleTimeout.Std(), started, cancel)
	defer watchdog.Stop()

	var enc streamEncoder
	switch req.Protocol {
	case "messages":
		enc = messages.NewStreamEncoder(idle, idle.Flush, req.ClientModel, decision.EstimatedTokens)
	case "responses":
		enc = responses.NewStreamEncoder(idle, idle.Flush, req)
	default:
		enc = chat.NewStreamEncoder(idle, idle.Flush, req.ClientModel)
	}

	// 首包超时：只统计上游第一个真实事件（start 由网关自己产生，不算）。
	timedOut := make(chan struct{}, 1)
	timer := time.AfterFunc(cfg.Server.FirstByteTimeout.Std(), func() {
		select {
		case timedOut <- struct{}{}:
		default:
		}
		cancel()
	})
	defer timer.Stop()

	var usage ir.Usage
	var ttft time.Duration
	firstByte := false

	for {
		select {
		case <-r.Context().Done():
			s.healthRelease(used.ID)
			s.settleIfUsed(streamCtx, res, usage)
			s.logCancelled(r, req, decision, started, attempts, usage, ttft)
			return nil, ""
		case ev, open := <-ch:
			if !open {
				// 上游流结束：若此前首包超时触发了取消，按失败处理。
				if watchdog.TimedOut() {
					s.healthRelease(used.ID)
					s.releaseReservation(streamCtx, res)
					s.logFailure(r, req, decision, started, attempts,
						fmt.Errorf("客户端长时间未读取，流已断开（空闲上限 %s）", cfg.Server.StreamIdleTimeout.Std()))
					writeStreamError(w, flusher, req.Protocol, "upstream_error", "客户端长时间未读取，流已断开")
					return nil, ""
				}
				if !firstByte {
					select {
					case <-timedOut:
						s.healthTimeout(used.ID)
						s.releaseReservation(streamCtx, res)
						timeoutErr := fmt.Errorf("上游首包超时（%s）", cfg.Server.FirstByteTimeout.Std())
						s.logFailure(r, req, decision, started, attempts, timeoutErr)
						writeStreamError(w, flusher, req.Protocol, "upstream_timeout", "上游首包超时")
						return nil, ""
					default:
					}
				}
				if err := enc.Close(); err != nil {
					s.healthRelease(used.ID)
					s.settleIfUsed(streamCtx, res, usage)
					s.logCancelled(r, req, decision, started, attempts, usage, ttft)
					return nil, ""
				}
				s.settleReservation(streamCtx, res, usage)
				s.healthSuccess(used.ID, time.Since(started))
				s.logSuccess(r, req, decision, started, usage, attempts, ttft, attemptErrs...)
				job.setPrimary(s.shadowSide(streamCtx, cfg, used, usage, collector.Output(), time.Since(started), true))
				if info, ok := enc.(interface {
					ResponseID() string
					StoredMessages() []ir.Message
				}); ok {
					return info.StoredMessages(), info.ResponseID()
				}
				return nil, ""
			}
			if job != nil {
				collector.Write(ev)
			}
			if ev.Kind == ir.EventStart {
				if err := enc.Write(ev); err != nil {
					// 与下面其它写失败路径保持一致：停上游、还预扣、释放探测名额。
					cancel()
					s.releaseReservation(streamCtx, res)
					s.healthRelease(used.ID)
					s.logCancelled(r, req, decision, started, attempts, usage, ttft)
					return nil, ""
				}
				continue
			}
			if !firstByte {
				firstByte = true
				timer.Stop()
				ttft = time.Since(started)
			}
			if ev.Kind == ir.EventError {
				s.releaseReservation(streamCtx, res)
				// 空闲看门狗主动取消上游时，上游并没有故障，不能记成上游失败，
				// 也不该让客户端看到「上游流式响应中断」。
				if watchdog.TimedOut() {
					s.healthRelease(used.ID)
					s.logFailure(r, req, decision, started, attempts,
						fmt.Errorf("客户端长时间未读取，流已断开（空闲上限 %s）", cfg.Server.StreamIdleTimeout.Std()))
					writeStreamError(w, flusher, req.Protocol, "upstream_error", "客户端长时间未读取，流已断开")
					return nil, ""
				}
				if r.Context().Err() == nil {
					s.healthFailure(used.ID)
				} else {
					s.healthRelease(used.ID)
				}
				s.logFailure(r, req, decision, started, attempts, ev.Err)
				writeStreamError(w, flusher, req.Protocol, "upstream_error", "上游流式响应中断")
				return nil, ""
			}
			if ev.Kind == ir.EventUsage && ev.Usage != nil {
				usage = *ev.Usage
			}
			if err := enc.Write(ev); err != nil {
				// 客户端断开或写失败：立即停止上游。
				cancel()
				s.healthRelease(used.ID)
				s.settleIfUsed(streamCtx, res, usage)
				s.logCancelled(r, req, decision, started, attempts, usage, ttft)
				return nil, ""
			}
			watchdog.Touch()
		}
	}
}

func writeStreamError(w http.ResponseWriter, flusher http.Flusher, protocol, typ, msg string) {
	if protocol == "responses" {
		out := map[string]any{
			"type": "response.failed",
			"response": map[string]any{
				"status": "failed",
				"error":  map[string]string{"code": typ, "message": msg},
			},
		}
		data, _ := json.Marshal(out)
		_, _ = fmt.Fprintf(w, "event: response.failed\ndata: %s\n\n", data)
		flusher.Flush()
		return
	}
	if protocol == "messages" {
		var out anthropicErrorResponse
		out.Type = "error"
		out.Error.Type = anthropicErrorType(http.StatusBadGateway)
		out.Error.Message = msg
		data, _ := json.Marshal(out)
		_, _ = fmt.Fprintf(w, "event: error\ndata: %s\n\n", data)
		flusher.Flush()
		return
	}
	data, _ := json.Marshal(errorResponse{Error: errorDetail{Message: msg, Type: typ, Code: typ}})
	_, _ = fmt.Fprintf(w, "data: %s\n\n", data)
	flusher.Flush()
}

// streamEncoder 是协议无关的流式编码接口。
type streamEncoder interface {
	Write(ir.Event) error
	Close() error
}

// attempt 是一次上游尝试的目标：模型 + 是否改用按量 Key（§6.5）。
type attempt struct {
	model config.ModelConfig
	payg  bool
}

// attemptModels 生成「首选 + 兜底链」。
//
// 这里不按 max_attempts 截断：被跳过的候选（同套餐额度耗尽、熔断打开、
// 预扣失败）并不消耗真正的上游调用次数，截在候选上会让兜底链够不着
// 下一个可用的厂商。次数上限由调用方按实际调用数控制（见 maxAttempts）。
//
// 只有首选可能带 payg 标记；兜底链一律按正常计费方式调用。
func attemptModels(cfg *config.Config, decision *router.Decision) []attempt {
	refs := append([]string{decision.Provider + "/" + decision.Model}, decision.Fallback...)
	out := make([]attempt, 0, len(refs))
	seen := make(map[string]bool, len(refs))
	for i, ref := range refs {
		p, id, ok := config.ParseRef(ref)
		if !ok {
			continue
		}
		m, ok := cfg.ModelByRef(p, id)
		if !ok || seen[m.Ref()] {
			continue
		}
		seen[m.Ref()] = true
		// 自动兜底不走按量计费的模型：订阅额度用尽时不该自动花钱（§6.5）。
		// 第一跳不受限——客户端点名或全局 pin 到按量模型是显式意图。
		if i > 0 && cost.BillablePayg(m, cfg.Pricing) && !cfg.Routing.AllowPaygFallback {
			continue
		}
		out = append(out, attempt{model: m, payg: i == 0 && decision.Payg})
	}
	return out
}

// paygRecoveryProbeTokens 是「订阅恢复了吗」的判定口径：按 12.8 万 token 估。
//
// 相当于一次中等偏大的 Claude Code 回合。额度剩个位数百分比时，这个尺度的
// 请求仍然接不了，开关就该继续开着。
const paygRecoveryProbeTokens = 128_000

// subscriptionUsable 判断订阅模型现在能不能接这次请求。
//
// 额度闸门放行即为可用：额度恢复、冷却结束、快照同步回来都走这一条路。
// 没有额度子系统时视为可用（没有额度就不会有额度耗尽的问题）。
func (s *Server) subscriptionUsable(cfg *config.Config, estTokens int, now time.Time) bool {
	if s.quota == nil {
		return true
	}
	for _, m := range cfg.Models {
		if m.Plan == "" || !m.IsEnabled() {
			continue
		}
		if ok, _ := s.quota.Allowed(m, estTokens, now); ok {
			return true
		}
	}
	return false
}

// maxAttempts 返回一次请求允许的最大上游调用次数。
func maxAttempts(cfg *config.Config) int {
	if cfg.Routing.MaxAttempts < 1 {
		return 1
	}
	return cfg.Routing.MaxAttempts
}

// attemptErrorLine 汇总一次上游尝试的失败原因。
//
// 兜底成功时决策日志原本只记最终结果，第一跳错在哪完全看不见：
// 2026-12-14 15:55 到 16:01 那一段（MiniMax-M3.1-Flash 连续失败、
// MiniMax-M4 兜底成功）就因此无法判断第一跳报的是 429 还是超时。
// 带上模型名与上游响应头里的限速信息，才能定位到具体是哪条限制。
func attemptErrorLine(modelID string, err error) string {
	if err == nil {
		return ""
	}
	line := modelID + ": " + err.Error()
	var ue *provider.UpstreamError
	if errors.As(err, &ue) {
		if info := ue.RateLimitInfo(); info != "" {
			line += " [" + info + "]"
		}
	}
	if len(line) > 300 {
		line = line[:300] + "…"
	}
	return line
}

func applyActualModel(decision *router.Decision, used config.ModelConfig) {
	if decision.Model == used.ID && decision.Provider == used.Provider {
		return
	}
	original := decision.Model
	decision.Model = used.ID
	decision.Provider = used.Provider
	decision.Tier = used.Tier
	// 兜底模型不走按量 Key，清除首选的 payg 标记。
	decision.Payg = false
	decision.Reason = fmt.Sprintf("%s；首选 %s 失败，已兜底到 %s", decision.Reason, original, used.ID)
}

// decisionHeader 生成 X-GW-Decision 头的值。
//
// 完整决策里有候选模型清单、效用打分、预估成本、拒绝原因、兜底链——
// 这些是给运维看的内部信息。虚拟 Key 是分发给局域网里每个使用者的，
// 拿到任意一把就能枚举模型池与成本结构，所以默认只回「谁服务的」这一层，
// 完整决策要客户端显式要求（X-GW-Trace）才给。细节始终在决策日志里。
func decisionHeader(d *router.Decision, trace bool) string {
	out := *d
	if !trace {
		out.Reason = ""
		out.Scores = nil
		out.Fallback = nil
		out.EstimatedCost = 0
		out.EstimatedTokens = 0
		out.Complexity = 0
		out.Bucket = ""
		out.TaskHint = ""
		out.Features = nil
		// PrefixState/PrefixBreak 说的是「这次请求的前缀有没有变」，
		// 与模型池无关，客户端看得懂也有用，保留。
	}
	data, err := json.Marshal(&out)
	if err != nil {
		return ""
	}
	return base64.StdEncoding.EncodeToString(data)
}

func hintsFromHeaders(r *http.Request) ir.Hints {
	h := ir.Hints{
		Quality:    r.Header.Get("X-GW-Quality"),
		CacheOff:   r.Header.Get("X-GW-Cache") == "off",
		Deferrable: truthy(r.Header.Get("X-GW-Deferrable")),
		Trace:      truthy(r.Header.Get("X-GW-Trace")),
		PinOff:     r.Header.Get("X-GW-Pin") == "off",
		ShadowOff:  r.Header.Get("X-GW-Shadow") == "off",
	}
	if v := r.Header.Get("X-GW-Max-Cost"); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil && f > 0 {
			h.MaxCost = f
		}
	}
	return h
}

func truthy(v string) bool {
	return v == "1" || v == "true" || v == "TRUE"
}

func pinForClient(cfg *config.Config, client string) string {
	if client == "" {
		return ""
	}
	for _, k := range cfg.Server.APIKeys {
		if k.Name == client {
			return k.Pin
		}
	}
	return ""
}

func (s *Server) logSuccess(r *http.Request, req *ir.Request, decision *router.Decision,
	started time.Time, usage ir.Usage, attempts int, ttft time.Duration, attemptErrs ...string) {
	s.logOutcome(r, req, decision, started, usage, attempts, ttft, "ok", "", attemptErrs...)
}

func (s *Server) logFailure(r *http.Request, req *ir.Request, decision *router.Decision,
	started time.Time, attempts int, err error, attemptErrs ...string) {
	msg := ""
	if err != nil {
		msg = err.Error()
	}
	s.logOutcome(r, req, decision, started, ir.Usage{}, attempts, 0, "error", msg, attemptErrs...)
}

func (s *Server) logCancelled(r *http.Request, req *ir.Request, decision *router.Decision,
	started time.Time, attempts int, usage ir.Usage, ttft time.Duration, attemptErrs ...string) {
	s.logOutcome(r, req, decision, started, usage, attempts, ttft, "cancelled", "client cancelled", attemptErrs...)
}

func (s *Server) logOutcome(r *http.Request, req *ir.Request, decision *router.Decision,
	started time.Time, usage ir.Usage, attempts int, ttft time.Duration, status, errMsg string,
	attemptErrs ...string) {

	if decision == nil {
		decision = &router.Decision{RequestedModel: req.ClientModel, Reason: errMsg}
	}
	cfg := s.cfg.Get()
	now := time.Now()
	// listCost 是按挂牌价估算的费用（订阅模型也按 pricing 折算），费用预算按它计；
	// costYuan 是实际支出：payg 或没有订阅套餐的模型才算钱，订阅模型记 0（§6.5）。
	listCost := 0.0
	priced := false
	m, hasModel := cfg.ModelByRef(decision.Provider, decision.Model)
	if hasModel {
		if v, ok := cost.EffectiveCostFor(m, cfg.Pricing, s.engine.Schedule(cfg), now, usage, true); ok {
			listCost = v
			priced = true
		}
	}
	// 成功调用了没用价目表的模型：费用未知，汇总里单列「未计价」次数，不按免费处理。
	unpriced := status == "ok" && (usage.InputTokens+usage.OutputTokens) > 0 && !priced
	costYuan := 0.0
	if status == "ok" && (decision.Payg || (hasModel && m.Plan == "")) {
		costYuan = listCost
	}
	// 预算结算：用真实 usage 替换进门时的估算预留，并记录模型预算用量。
	s.settleBudgets(req.RequestID, decision.Provider, decision.Model, usage, listCost, started)

	// 记住本轮被上游缓存命中的 token 数：下一轮 TPM 按「新增 token」计时要用它抵扣。
	if status == "ok" && usage.CacheReadTokens > 0 {
		s.cached.Put(stickyKey(r), usage.CacheReadTokens)
	}

	rec := telemetry.DecisionRecord{
		TS:             now,
		RequestID:      req.RequestID,
		Client:         clientName(r),
		Agent:          req.AgentProfile,
		Protocol:       req.Protocol,
		RequestedModel: req.ClientModel,
		Decision:       *decision,
		Attempts:       attempts,
		InputTokens:    usage.InputTokens,
		OutputTokens:   usage.OutputTokens,
		CacheRead:      usage.CacheReadTokens,
		TotalTokens:    usage.TotalTokens,
		UsageEstimated: usage.Estimated,
		TTFTMs:         ttft.Milliseconds(),
		DurationMs:     time.Since(started).Milliseconds(),
		Cost:           costYuan,
		ListCost:       listCost,
		Unpriced:       unpriced,
		Status:         status,
		Error:          errMsg,
		AttemptErrors:  attemptErrs,
		PinConflict:    decision.PinConflict,
		PrefixHash:     cache.PrefixHash(req),
		Session:        sessionHash(r),
		Kind:           helperKind(r),
		Absorbed:       req.Absorbed,
	}
	if err := s.decisions.Log(rec); err != nil {
		log.Printf("写决策日志失败: %v", err)
	}
	if s.usage != nil {
		s.usage.Record(rec)
	}
	if s.metrics != nil {
		client := clientName(r)
		s.metrics.ObserveRequest(req.Protocol, client, req.AgentProfile, decision.Model, decision.Tier,
			status, time.Since(started), ttft)
		if status == "ok" {
			s.metrics.ObserveUsage(client, decision.Model, usage)
			s.metrics.ObserveCost(client, decision.Model, decision.Provider, costYuan)
		}
	}
}
