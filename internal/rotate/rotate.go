// Package rotate 实现 JSONL 日志的按大小轮转与按保留期清理。
//
// 网关有三处只追加、不轮转的日志：决策日志、影子对比日志、管理审计日志。
// 决策日志随请求量线性增长；影子日志含完整 prompt 与两份输出，是隐私敏感文件。
// 本包给这三处日志提供统一的轮转与保留策略，不引入外部依赖（logrotate）。
//
// 轮转方式：写满 max_bytes 后把当前文件改名为 <path>.1，旧的 .1 依次改为 .2、.3……
// 直到 max_files 为止，多余的直接删除。单进程单写者，无需处理并发改名。
//
// 保留期：按文件的修改时间判断，超过 retention 的备份文件被删除。
// 保留期为 0 表示只按份数保留，不按时间清理。
package rotate

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Policy 描述一个日志文件的轮转与保留策略。
type Policy struct {
	// MaxBytes 是单个文件写满后触发轮转的字节数；0 表示不按大小轮转。
	MaxBytes int64
	// MaxFiles 是保留的备份份数（当前文件不算）；0 表示只保留当前文件，不留备份。
	MaxFiles int
	// Retention 是备份文件的保留期；0 表示不按时间清理。
	Retention time.Duration
	// SuffixTemplate 是备份文件名的编号模板，必须含 "%d"；空表示 ".%d"。
	//
	// 备份文件名为 <原路径><模板>，例如 logs/decision.jsonl.1、logs/decision.jsonl.2。
	SuffixTemplate string
}

// backupSuffix 返回第 n 份备份的编号后缀。
func (p Policy) backupSuffix(n int) string {
	tpl := p.SuffixTemplate
	if tpl == "" {
		tpl = ".%d"
	}
	return fmt.Sprintf(tpl, n)
}

// Rotate 在文件超过 MaxBytes 时轮转。调用方负责并发控制。
//
// 返回是否发生了轮转。文件不存在或为空时不轮转。
func Rotate(path string, p Policy) (bool, error) {
	if p.MaxBytes <= 0 {
		return false, nil
	}
	info, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, fmt.Errorf("统计日志文件 %s: %w", path, err)
	}
	if info.Size() < p.MaxBytes {
		return false, nil
	}
	if err := rotateFiles(path, p); err != nil {
		return false, err
	}
	return true, nil
}

// rotateFiles 把当前文件挪到备份位，并把旧的备份依次后移。
func rotateFiles(path string, p Policy) error {
	if p.MaxFiles <= 0 {
		// 不留备份：直接截断当前文件。
		if err := os.Truncate(path, 0); err != nil {
			return fmt.Errorf("清空日志文件 %s: %w", path, err)
		}
		return nil
	}

	// 从最旧的备份开始删除，避免覆盖。
	oldest := p.backupSuffix(p.MaxFiles)
	if err := os.Remove(path + oldest); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("删除旧日志 %s: %w", path+oldest, err)
	}
	// 依次后移：.N-1 -> .N, …… , .1 -> .2
	for i := p.MaxFiles - 1; i >= 1; i-- {
		from := path + p.backupSuffix(i)
		to := path + p.backupSuffix(i+1)
		if _, err := os.Stat(from); err != nil {
			continue
		}
		if err := os.Rename(from, to); err != nil {
			return fmt.Errorf("轮转日志 %s -> %s: %w", from, to, err)
		}
	}
	// 当前文件 -> .1
	if err := os.Rename(path, path+p.backupSuffix(1)); err != nil {
		return fmt.Errorf("轮转日志 %s: %w", path, err)
	}
	return nil
}

// Cleanup 删除超过保留期的备份文件。返回被删除的文件数。
func Cleanup(path string, p Policy) (int, error) {
	if p.Retention <= 0 {
		return 0, nil
	}
	entries, err := listBackups(path, p)
	if err != nil {
		return 0, err
	}
	cutoff := time.Now().Add(-p.Retention)
	removed := 0
	for _, e := range entries {
		if !e.modTime.Before(cutoff) {
			continue
		}
		if err := os.Remove(e.path); err != nil && !os.IsNotExist(err) {
			return removed, fmt.Errorf("删除过期日志 %s: %w", e.path, err)
		}
		removed++
	}
	return removed, nil
}

// backupFile 是一个备份日志文件。
type backupFile struct {
	path    string
	modTime time.Time
}

// listBackups 列出当前日志的备份文件，按修改时间从旧到新排序。
func listBackups(path string, p Policy) ([]backupFile, error) {
	dir := filepath.Dir(path)
	base := filepath.Base(path)
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("读取日志目录 %s: %w", dir, err)
	}

	var out []backupFile
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		// 只认「基名 + 数字后缀」或「基名 + 模板后缀」的形式。
		if !strings.HasPrefix(name, base) {
			continue
		}
		suffix := strings.TrimPrefix(name, base)
		if suffix == "" {
			continue
		}
		if _, err := strconv.Atoi(strings.TrimPrefix(suffix, ".")); err != nil {
			// 模板后缀（如 ".bak"）无法解析成编号，跳过。
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		out = append(out, backupFile{path: filepath.Join(dir, name), modTime: info.ModTime()})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].modTime.Before(out[j].modTime) })
	return out, nil
}
