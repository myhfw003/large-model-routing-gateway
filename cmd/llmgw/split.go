package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"

	"github.com/myhfw003/large-model-routing-gateway/internal/config"
)

// cmdConfigSplit 把一份完整配置拆成「网关自身」与「上游厂商」两份 YAML。
//
// 用途：部署到系统级路径时，主配置与上游配置分开存放，主配置不再含
// providers / models / pricing / plans / model_aliases 这些上游段。
//
// 用法：
//   llmgw config split -c configs/config.yaml -o /etc/llmgw \
//     --server-addr 0.0.0.0:10007 --admin-addr 127.0.0.1:10008 --ui-addr 0.0.0.0:10009 \
//     --state-dir /var/lib/llmgw --log-dir /var/log/llmgw
func cmdConfigSplit(args []string) error {
	fs := flag.NewFlagSet("config split", flag.ContinueOnError)
	src := fs.String("c", "configs/config.yaml", "源配置文件")
	outDir := fs.String("o", ".", "输出目录")
	serverAddr := fs.String("server-addr", "", "业务面监听地址")
	adminAddr := fs.String("admin-addr", "", "管理面监听地址")
	uiAddr := fs.String("ui-addr", "", "看板监听地址")
	stateDir := fs.String("state-dir", "", "状态目录（用量库、管理覆盖、管理令牌）")
	logDir := fs.String("log-dir", "", "日志目录（决策日志、影子日志、审计日志）")
	if err := fs.Parse(args); err != nil {
		return err
	}

	// 用 LoadBase：只做结构校验。主配置里没有 models 段也属正常（模型在上游文件里）。
	cfg, err := config.LoadBase(*src)
	if err != nil {
		return &exitError{Code: 1, Msg: err.Error()}
	}

	confYAML, upstreamYAML, err := config.SplitForDeploy(cfg, config.SplitOptions{
		ServerAddr: *serverAddr,
		AdminAddr:  *adminAddr,
		UIAddr:     *uiAddr,
		StateDir:   *stateDir,
		LogDir:     *logDir,
	})
	if err != nil {
		return &exitError{Code: 1, Msg: err.Error()}
	}

	if err := os.MkdirAll(*outDir, 0o755); err != nil {
		return &exitError{Code: 1, Msg: err.Error()}
	}
	confPath := filepath.Join(*outDir, "config.yaml")
	upstreamPath := filepath.Join(*outDir, "upstream.yaml")
	if err := os.WriteFile(confPath, confYAML, 0o644); err != nil {
		return &exitError{Code: 1, Msg: err.Error()}
	}
	if err := os.WriteFile(upstreamPath, upstreamYAML, 0o644); err != nil {
		return &exitError{Code: 1, Msg: err.Error()}
	}

	fmt.Printf("已写出网关配置 %s\n", confPath)
	fmt.Printf("已写出上游配置 %s\n", upstreamPath)
	fmt.Printf("上游配置含 %d 个模型、%d 个厂商\n", len(cfg.Models), len(cfg.Providers))
	return nil
}
