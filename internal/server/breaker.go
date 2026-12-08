package server

import (
	"errors"
	"fmt"
	"time"
)

// 熔断器与上游调用之间的衔接（DESIGN §5.3 / §5.6）。
//
// 路由硬过滤只看「是否可选」，真正调用上游前还要向熔断器申请许可：
// 半开状态下只放行一个探测请求，其余请求改走兜底链。
// 每次申请成功都必须以 success / failure / timeout / release 之一收尾。

// errBreakerOpen 表示熔断器拒绝放行（打开，或半开探测名额已被占用）。
var errBreakerOpen = errors.New("熔断器打开")

func isBreakerOpen(err error) bool { return errors.Is(err, errBreakerOpen) }

func (s *Server) admit(model string) bool {
	return s.health == nil || s.health.Admit(model, time.Now())
}

func (s *Server) healthRelease(model string) {
	if s.health != nil {
		s.health.Release(model)
	}
}

func (s *Server) healthSuccess(model string, latency time.Duration) {
	if s.health != nil {
		s.health.RecordSuccess(model, latency)
	}
}

func (s *Server) healthFailure(model string) {
	if s.health != nil {
		s.health.RecordFailure(model, time.Now())
	}
}

func (s *Server) healthTimeout(model string) {
	if s.health != nil {
		s.health.RecordTimeout(model, time.Now())
	}
}

func breakerOpenError(model string) error {
	return fmt.Errorf("%s: %w", model, errBreakerOpen)
}
