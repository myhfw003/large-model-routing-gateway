package telemetry

import (
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/myhfw003/large-model-routing-gateway/internal/rotate"
)

// JSONLWriter 串行追加 JSON Lines 文件。并发安全。
//
// 支持按大小轮转与按保留期清理（§17.3 第 14 项）：
// 写入前检查当前文件大小，超限则改名备份并重新打开；
// 每次写入后按间隔清理超过保留期的备份文件。
type JSONLWriter struct {
	mu   sync.Mutex
	f    *os.File
	path string
	pol  rotate.Policy
	now  func() time.Time
	// cleanupInterval 是两次清理备份之间的最小间隔。
	cleanupInterval time.Duration
	// lastCleanup 是上次清理备份的时间，用于限制清理频率。
	lastCleanup time.Time
	// broken 表示日志文件当前不可写（轮转失败且无法重新打开）。
	// 此时句柄已关闭，不能再往里写；要定时尝试恢复，不能就此静默断流。
	broken      bool
	brokenErr   error
	lastRecover time.Time
	// mode 是新建与重新打开文件时用的权限。
	mode os.FileMode
}

// JSONLOptions 是 JSONLWriter 的可选参数。
type JSONLOptions struct {
	// Policy 是轮转与保留策略；零值表示只追加不轮转。
	Policy rotate.Policy
	// CleanupInterval 是两次清理之间的最小间隔；0 表示每次写入都检查。
	CleanupInterval time.Duration
	// Mode 是新建文件的权限；0 表示 0644。
	//
	// 含完整 prompt 与输出的文件（影子日志、原始上游流）要用 0600。
	Mode os.FileMode
}

// NewJSONLWriter 打开（必要时创建）日志文件。
func NewJSONLWriter(path string) (*JSONLWriter, error) {
	return NewJSONLWriterWithOptions(path, JSONLOptions{})
}

// NewJSONLWriterWithOptions 按给定策略打开日志文件。
func NewJSONLWriterWithOptions(path string, opts JSONLOptions) (*JSONLWriter, error) {
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, err
		}
	}
	mode := opts.Mode
	if mode == 0 {
		mode = 0o644
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, mode)
	if err != nil {
		return nil, err
	}
	w := &JSONLWriter{
		f: f, path: path, pol: opts.Policy, now: time.Now,
		cleanupInterval: opts.CleanupInterval, mode: mode,
	}
	w.lastCleanup = w.now()
	return w, nil
}

// Write 追加一行 JSON。nil writer 是合法的空操作，便于测试与未配置场景。
func (w *JSONLWriter) Write(v any) error {
	if w == nil {
		return nil
	}
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	data = append(data, '\n')

	w.mu.Lock()
	defer w.mu.Unlock()
	if w.broken {
		// 上一轮轮转失败且文件没能重新打开：先试着恢复，恢复不了就明确报错，
		// 不能拿着已关闭的句柄继续写（那样每次都失败，且看不出原因）。
		if !w.tryRecoverLocked() {
			return fmt.Errorf("日志文件 %s 不可用: %w", w.path, w.brokenErr)
		}
	}
	if err := w.rotateIfNeeded(); err != nil {
		return err
	}
	if _, err := w.f.Write(data); err != nil {
		return err
	}
	w.cleanupIfDue()
	return nil
}

// rotateIfNeeded 在文件超过上限时轮转并重新打开。调用方持有锁。
func (w *JSONLWriter) rotateIfNeeded() error {
	if w.pol.MaxBytes <= 0 {
		return nil
	}
	info, err := w.f.Stat()
	if err != nil {
		return fmt.Errorf("统计日志文件 %s: %w", w.path, err)
	}
	if info.Size() < w.pol.MaxBytes {
		return nil
	}
	// 关闭旧句柄再改名，否则 Windows 上改名会失败。
	if err := w.f.Close(); err != nil {
		return fmt.Errorf("关闭日志文件 %s: %w", w.path, err)
	}
	if _, err := rotate.Rotate(w.path, w.pol); err != nil {
		// 轮转失败时重新打开原文件，保证写入不中断。
		if reopenErr := w.reopenLocked(); reopenErr != nil {
			w.broken = true
			w.brokenErr = err
			return fmt.Errorf("轮转 %s 失败且无法重新打开: %w", w.path, reopenErr)
		}
		return err
	}
	f, err := os.OpenFile(w.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, w.mode)
	if err != nil {
		w.broken = true
		w.brokenErr = err
		return fmt.Errorf("重新打开日志文件 %s: %w", w.path, err)
	}
	w.f = f
	return nil
}

// reopenLocked 重新打开当前日志文件。
func (w *JSONLWriter) reopenLocked() error {
	f, err := os.OpenFile(w.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, w.mode)
	if err != nil {
		return err
	}
	w.f = f
	w.broken = false
	w.brokenErr = nil
	return nil
}

// tryRecoverLocked 尝试恢复已损坏的日志文件。最多每分钟试一次。
// 调用方持有 w.mu。
func (w *JSONLWriter) tryRecoverLocked() bool {
	now := w.now()
	if !w.lastRecover.IsZero() && now.Sub(w.lastRecover) < time.Minute {
		return false
	}
	w.lastRecover = now
	if err := w.reopenLocked(); err != nil {
		return false
	}
	log.Printf("日志文件 %s 已恢复写入", w.path)
	return true
}

// cleanupIfDue 按间隔清理过期的备份文件。调用方持有锁。
func (w *JSONLWriter) cleanupIfDue() {
	if w.pol.Retention <= 0 {
		return
	}
	now := w.now()
	if w.cleanupInterval > 0 && now.Sub(w.lastCleanup) < w.cleanupInterval {
		return
	}
	w.lastCleanup = now
	_, _ = rotate.Cleanup(w.path, w.pol)
}

// Close 关闭文件。
func (w *JSONLWriter) Close() error {
	if w == nil {
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.f.Close()
}

// Path 返回日志文件路径。
func (w *JSONLWriter) Path() string {
	if w == nil {
		return ""
	}
	return w.path
}
