package main

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"

	"github.com/myhfw003/large-model-routing-gateway/internal/config"
)

// defaultAdminConfigPath 是 CLI 侧自动发现管理连接参数的默认配置文件路径，
// 与 serve 的默认 -c 保持一致。找不到时回退到内置默认值 + 环境变量。
const defaultAdminConfigPath = "configs/config.yaml"

// systemAdminConfigPath 是系统级部署的配置文件位置。
//
// 优先级高于仓库内的 configs/config.yaml：系统级部署时命令行要连的是
// /etc/llmgw 跑着的那个服务，而在仓库目录里执行命令会读到仓库里的旧配置，
// 端口与管理地址都对不上。
const systemAdminConfigPath = "/etc/llmgw/config.yaml"

// expandHome 展开路径开头的 "~/" 为当前用户主目录，其余原样返回。
func expandHome(path string) string {
	if path == "~" {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			return home
		}
		return path
	}
	if strings.HasPrefix(path, "~/") {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			return filepath.Join(home, path[2:])
		}
	}
	return path
}

// loadAdminConfig 尽力加载默认配置文件以发现 admin 连接参数。
// 加载失败（不存在、语法错误等）返回 nil，调用方回退到内置默认值。
// 只做结构校验：模型可能定义在上游配置文件里，主配置里没有 models 段也属正常。
//
// 先找系统级配置（/etc/llmgw/config.yaml），再找仓库内的 configs/config.yaml：
// 系统级部署时服务读的是前者，命令行也得连同一个。
func loadAdminConfig() *config.Config {
	if cfg, err := config.LoadBase(systemAdminConfigPath); err == nil {
		return cfg
	}
	cfg, err := config.LoadBase(defaultAdminConfigPath)
	if err != nil {
		return nil
	}
	return cfg
}

// generateAdminToken 生成 32 字节随机数并十六进制编码（64 字符）。
func generateAdminToken() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

// loadAdminTokenFile 读取 token 文件，返回 (token, 是否存在, error)。
// 文件不存在返回 exists=false 且无 error；文件存在但为空视为错误。
func loadAdminTokenFile(path string) (string, bool, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", false, nil
		}
		return "", false, err
	}
	token := strings.TrimSpace(string(data))
	if token == "" {
		return "", false, fmt.Errorf("token 文件 %s 为空", path)
	}
	return token, true, nil
}

// tokenFileMode 返回 token 文件与所在目录的权限。
//
// shared=true（默认）：文件 0644、目录 0755 —— 本机任何用户都能用 llmgw 命令。
// shared=false：文件 0600、目录 0700 —— 只有 root 与服务用户能读。
func tokenFileMode(shared bool) (dirMode, fileMode os.FileMode) {
	if shared {
		return 0o755, 0o644
	}
	return 0o700, 0o600
}

// persistAdminToken 以指定权限原子写入 token 文件（先写临时文件再 rename）。
func persistAdminToken(path, token string, shared bool) error {
	dirMode, fileMode := tokenFileMode(shared)
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, dirMode); err != nil {
		return err
	}
	// MkdirAll 不会改已存在目录的权限，这里补一次。
	_ = os.Chmod(dir, dirMode)
	tmp, err := os.CreateTemp(dir, ".admin-token-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)

	if _, err := tmp.WriteString(token + "\n"); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(fileMode); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}

// ensureAdminToken 解析 serve 侧管理 token，优先级：环境变量 > token 文件 > 生成并落盘。
// 环境变量命中时也会尽力镜像到 token 文件，保证「任意目录执行 CLI」时读到同一个 token。
//
// shared 决定 token 文件的权限（见 tokenFileMode）。
func ensureAdminToken(envName, tokenFile string, shared bool) (string, error) {
	tokenFile = expandHome(tokenFile)
	if t := os.Getenv(envName); t != "" {
		mirrorAdminToken(envName, tokenFile, t, shared)
		ensureAdminTokenMode(tokenFile, shared)
		return t, nil
	}
	if token, ok, err := loadAdminTokenFile(tokenFile); err != nil {
		return "", fmt.Errorf("读取 %s: %w", tokenFile, err)
	} else if ok {
		// 文件已存在：按当前配置校正权限，改了 token_shared 后重启即生效。
		ensureAdminTokenMode(tokenFile, shared)
		return token, nil
	}
	token, err := generateAdminToken()
	if err != nil {
		return "", fmt.Errorf("生成随机 token: %w", err)
	}
	if err := persistAdminToken(tokenFile, token, shared); err != nil {
		return "", fmt.Errorf("写入 %s: %w", tokenFile, err)
	}
	return token, nil
}

// ensureAdminTokenMode 把 token 文件与所在目录的权限调整到配置要求的状态。
//
// 只调整权限，不动内容；失败只记日志——权限不对顶多让部分用户用不了 CLI，
// 不该拦住网关启动。
func ensureAdminTokenMode(path string, shared bool) {
	dirMode, fileMode := tokenFileMode(shared)
	dir := filepath.Dir(path)
	if err := os.Chmod(dir, dirMode); err != nil {
		log.Printf("告警: 调整 %s 权限失败: %v", dir, err)
	}
	if _, err := os.Stat(path); err != nil {
		return
	}
	if err := os.Chmod(path, fileMode); err != nil {
		log.Printf("告警: 调整 %s 权限失败: %v", path, err)
	}
}

// mirrorAdminToken 若文件缺失或内容不一致，则把 env 命中到的 token 镜像到 token 文件。
// 镜像失败不影响启动（env token 仍然有效），仅记日志。
func mirrorAdminToken(envName, tokenFile, token string, shared bool) {
	if existing, ok, err := loadAdminTokenFile(tokenFile); err == nil && ok && existing == token {
		return
	}
	if err := persistAdminToken(tokenFile, token, shared); err != nil {
		log.Printf("告警: 无法把 %s 镜像到 %s: %v（CLI 在未设置该环境变量的 shell 中将无法自动读 token）", envName, tokenFile, err)
	}
}

// readAdminToken 解析 CLI 侧管理 token，优先级：环境变量 > 配置文件里的 token 文件 > 用户级 token 文件。
//
// 用户级那份（~/.llmgw/admin-token）是系统级部署的兜底：服务以专用用户运行时，
// 系统路径下的 token 文件只有 root 与服务用户能读，而管理员自己的家目录里通常也有一份。
// 注意读不到（权限不足）与不存在一样，都继续往下试。
func readAdminToken(envName, tokenFile string) (string, error) {
	tokenFile = expandHome(tokenFile)
	if t := os.Getenv(envName); t != "" {
		return t, nil
	}
	var firstErr error
	if token, ok, err := loadAdminTokenFile(tokenFile); err != nil {
		firstErr = err
	} else if ok {
		return token, nil
	}
	if userToken := config.DefaultAdminTokenFile(); userToken != tokenFile {
		if token, ok, err := loadAdminTokenFile(userToken); err == nil && ok {
			return token, nil
		}
	}
	if firstErr != nil {
		return "", &exitError{Code: 3, Msg: fmt.Sprintf(
			"读取管理 token 文件 %s: %v（也找不到 %s）\n"+
				"修法：sudo cp %s %s 后重试，或 export %s=<token>；\n"+
				"也可以把 admin.token_shared 设为 true 让本机任何用户都能用 llmgw 命令。",
			tokenFile, firstErr, config.DefaultAdminTokenFile(),
			tokenFile, config.DefaultAdminTokenFile(), envName)}
	}
	return "", &exitError{Code: 3, Msg: fmt.Sprintf(
		"环境变量 %s 未设置，且 %s 不存在（请先启动 llmgw serve 自动生成，或手动设置 %s）",
		envName, tokenFile, envName)}
}
