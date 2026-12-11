package server

import (
	"context"
	"io"
	"net/http"
	"sync/atomic"
	"time"
)

// 流式响应的写侧保护。
//
// 长连接不能设全局 WriteTimeout（正常的 SSE 长回答会被掐断），
// 但「客户端停止读取又不断开」这种半断开状态会让写操作一直阻塞：
// 网关的 goroutine、上游连接、并发槽（全局上限）全被占住，
// 几十个这样的客户端就能把整个网关的并发打光。
//
// 这里用两层保护：
//  1. 写超时：每次写之前给连接设一个写期限，客户端不读时写操作会自己超时返回，
//     而不是永远挂着。写完后要把期限清掉，否则会影响到 keep-alive 连接的下一个请求。
//  2. 空闲看门狗：上游在首字节之后长时间不再输出时，取消上游调用。
//     （首字节之前由 first_byte_timeout 负责。）

// idleWriter 给流式写入加写期限。
type idleWriter struct {
	w       io.Writer
	flusher http.Flusher
	rc      *http.ResponseController
	timeout time.Duration
}

// Write 写前设置写期限。
func (d *idleWriter) Write(p []byte) (int, error) {
	d.setDeadline()
	return d.w.Write(p)
}

// setDeadline 设置写期限。中间件包过的 ResponseWriter 可能不支持，
// 那种情况忽略错误，退回无期限的旧行为。
func (d *idleWriter) setDeadline() {
	if d.timeout <= 0 {
		return
	}
	_ = d.rc.SetWriteDeadline(time.Now().Add(d.timeout))
}

// clearDeadline 清掉写期限。连接可能被复用，残留的过期期限会影响下一个请求。
func (d *idleWriter) clearDeadline() {
	if d.timeout <= 0 {
		return
	}
	_ = d.rc.SetWriteDeadline(time.Time{})
}

// Flush 刷新前同样要续上写期限：Flush 也会阻塞在 socket 缓冲上。
func (d *idleWriter) Flush() {
	d.setDeadline()
	d.flusher.Flush()
}

// newIdleWriter 返回带写期限的 writer。
func newIdleWriter(w http.ResponseWriter, flusher http.Flusher, timeout time.Duration) *idleWriter {
	return &idleWriter{w: w, flusher: flusher, rc: http.NewResponseController(w), timeout: timeout}
}

// idleWatchdog 看上游是否长时间不输出。
type idleWatchdog struct {
	lastWrite atomic.Int64 // UnixNano
	timedOut  atomic.Bool
	stop      chan struct{}
	done      chan struct{}
}

// startIdleWatchdog 起一个看门狗：距上次写出超过 timeout 就取消上游。
// timeout <= 0 时不启用。
func startIdleWatchdog(timeout time.Duration, now time.Time, cancel context.CancelFunc) *idleWatchdog {
	if timeout <= 0 {
		return nil
	}
	w := &idleWatchdog{stop: make(chan struct{}), done: make(chan struct{})}
	w.lastWrite.Store(now.UnixNano())
	interval := timeout / 4
	if interval < time.Second {
		interval = time.Second
	}
	go func() {
		defer close(w.done)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-w.stop:
				return
			case <-ticker.C:
				last := time.Unix(0, w.lastWrite.Load())
				if time.Since(last) > timeout {
					w.timedOut.Store(true)
					// 取消上游：它已经长时间没有输出，继续挂着只是白占连接。
					cancel()
					return
				}
			}
		}
	}()
	return w
}

// Touch 记录一次成功写出。
func (w *idleWatchdog) Touch() {
	if w == nil {
		return
	}
	w.lastWrite.Store(time.Now().UnixNano())
}

// TimedOut 表示是否因空闲超时而中止。
func (w *idleWatchdog) TimedOut() bool {
	return w != nil && w.timedOut.Load()
}

// Stop 停掉看门狗。
func (w *idleWatchdog) Stop() {
	if w == nil {
		return
	}
	select {
	case <-w.stop:
		return
	default:
	}
	close(w.stop)
	<-w.done
}
