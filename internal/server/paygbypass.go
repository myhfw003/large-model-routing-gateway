package server

import (
	"sync"
	"time"
)

// 临时按量兜底开关（§6.5）。
//
// 用途：MiniMax 的 5 小时窗口用尽时，手上还有活要干，就临时放行按量模型
// （DeepSeek API），让活能继续干完，不必等窗口重置。
//
// 三重保险，忘关也不会一直烧钱：
//  1. 按量模型只在「订阅模型一个都接不了」时才进候选集（路由侧两遍评估），
//     额度充足时它们根本不参与竞争；
//  2. 到期自动失效（默认 2 小时，可指定）；
//  3. 订阅模型恢复可用后自动关闭。
//
// 状态只在内存里：进程重启即失效，落在安全的一侧（默认不花钱）。
type paygBypass struct {
	mu    sync.Mutex
	on    bool
	until time.Time
	now   func() time.Time
}

// newPaygBypass 创建临时开关。now 可在测试里替换。
func newPaygBypass() *paygBypass {
	return &paygBypass{now: time.Now}
}

// DefaultPaygTTL 是临时放行的默认时长。
//
// 取 2 小时的理由：正常的收尾是「窗口重置后自动关」（5 小时窗口，最多等 5 小时），
// 期限只是兜底——万一额度一直不恢复，别让按量调用一直开着。实测按量速率约
// 每小时几元，2 小时是「够干完一个长任务」与「最多多花十来块」之间的折中。
const DefaultPaygTTL = 2 * time.Hour

// Enable 打开临时放行，ttl 为 0 时用默认时长。
func (p *paygBypass) Enable(ttl time.Duration) {
	if ttl <= 0 {
		ttl = DefaultPaygTTL
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.on = true
	p.until = p.now().Add(ttl)
}

// Disable 关闭临时放行。
func (p *paygBypass) Disable() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.on = false
	p.until = time.Time{}
}

// Active 判断临时放行当前是否生效（到期即失效）。
func (p *paygBypass) Active() bool {
	if p == nil {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.on {
		return false
	}
	if !p.until.IsZero() && !p.now().Before(p.until) {
		p.on = false
		return false
	}
	return true
}

// Status 返回当前状态：是否打开、到期时间、剩余时长。
func (p *paygBypass) Status() (on bool, until time.Time, remaining time.Duration) {
	if p == nil {
		return false, time.Time{}, 0
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.on {
		return false, time.Time{}, 0
	}
	if !p.until.IsZero() && !p.now().Before(p.until) {
		p.on = false
		return false, time.Time{}, 0
	}
	return true, p.until, p.until.Sub(p.now())
}
