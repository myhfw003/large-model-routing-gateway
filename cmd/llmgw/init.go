package main

import (
	"bufio"
	"bytes"
	"crypto/rand"
	_ "embed"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"text/template"
	"time"

	"github.com/myhfw003/large-model-routing-gateway/internal/config"
)

//go:embed init_template.yaml
var initTemplate string

// initOptions 是生成配置所需的全部输入。厂商与模型清单内置在模板里，
// 用户只选择用哪一家；自定义厂商通过参数补齐。
type initOptions struct {
	GeneratedAt     string
	ServerAddr      string
	AdminAddr       string
	GatewayKeyEnv   string
	DeepSeek        bool
	MiniMax         bool
	MiniMaxMode     string // subscription | payg
	Custom          bool
	CustomName      string
	CustomBaseURL   string
	CustomModel     string
	CustomKeyEnv    string
	CustomTier      string
	CustomQuality   float64
	CustomContext   int
	CustomMaxOutput int
	CustomPriceIn   float64
	CustomPriceOut  float64
	CustomPriceHit  float64
	Fallback        []string
}

var namePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]*$`)

// genGatewayKey 生成随机虚拟 Key（16 字节，十六进制 32 位）。
//
// 与 install.sh 生成网关虚拟 Key 的做法一致：它是客户端访问网关用的凭据，
// 不对应任何上游平台账号，自己随机一把最省事。
func genGatewayKey() (string, error) {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

func cmdInit(args []string) error {
	return runInit(args, os.Stdin, os.Stdout)
}

func runInit(args []string, in io.Reader, out io.Writer) error {
	fs := flag.NewFlagSet("init", flag.ContinueOnError)
	fs.SetOutput(out)
	outPath := fs.String("o", "configs/config.yaml", "生成的配置文件路径")
	providerList := fs.String("provider", "", "启用哪些厂商，逗号分隔：deepseek,minimax,custom")
	minimaxMode := fs.String("minimax-mode", "", "MiniMax 计费方式：subscription（订阅套餐，默认）或 payg（按量 Key）")
	gatewayKeyEnv := fs.String("gateway-key-env", "GATEWAY_API_KEY", "网关虚拟 Key 的环境变量名")
	serverAddr := fs.String("server-addr", "127.0.0.1:10007", "网关业务监听地址")
	adminAddr := fs.String("admin-addr", "127.0.0.1:10008", "管理 API 监听地址（必须回环）")

	customName := fs.String("custom-name", "custom", "自定义厂商名称")
	customBaseURL := fs.String("custom-base-url", "", "自定义厂商的 OpenAI 兼容 base_url（通常带 /v1）")
	customModel := fs.String("custom-model", "", "自定义厂商的模型 ID")
	customKeyEnv := fs.String("custom-key-env", "CUSTOM_API_KEY", "自定义厂商密钥的环境变量名")
	customTier := fs.String("custom-tier", "strong", "自定义模型档位：strong 或 light")
	customContext := fs.Int("custom-context", 128000, "自定义模型上下文上限")
	customMaxOutput := fs.Int("custom-max-output", 0, "自定义模型最大输出 token；0 表示不声明")
	customPriceIn := fs.Float64("custom-price-in", 0, "自定义模型输入价格（元/百万 token）")
	customPriceOut := fs.Float64("custom-price-out", 0, "自定义模型输出价格（元/百万 token）")
	customPriceHit := fs.Float64("custom-price-cache-hit", 0, "自定义模型缓存命中价格（元/百万 token）")
	force := fs.Bool("force", false, "覆盖已有配置（先备份为 .bak-时间戳）")
	noInput := fs.Bool("no-input", false, "不进入交互，全部使用参数或默认值")
	printOnly := fs.Bool("print", false, "只把配置打印到标准输出，不写文件")
	if err := fs.Parse(args); err != nil {
		return err
	}

	interactive := !*noInput && isTerminal(in)
	reader := bufio.NewReader(in)

	var selected map[string]bool
	if strings.TrimSpace(*providerList) != "" {
		var err error
		selected, err = parseProviders(*providerList)
		if err != nil {
			return err
		}
	} else if interactive {
		fmt.Fprintln(out, "可选厂商：deepseek（DeepSeek 按量）、minimax（MiniMax 订阅/按量）、custom（任意 OpenAI 兼容）")
		answer, err := prompt(reader, out, "启用哪些厂商（逗号分隔）", "deepseek")
		if err != nil {
			return err
		}
		var parseErr error
		selected, parseErr = parseProviders(answer)
		if parseErr != nil {
			return parseErr
		}
	} else {
		return errors.New("未选择厂商：请用 --provider deepseek,minimax,custom，或去掉 --no-input 进入交互")
	}
	if len(selected) == 0 {
		return errors.New("至少要选择一个厂商")
	}

	mode := strings.ToLower(strings.TrimSpace(*minimaxMode))
	if mode == "" {
		if selected["minimax"] && interactive {
			answer, err := prompt(reader, out, "MiniMax 计费方式（1=订阅套餐 2=按量 Key）", "1")
			if err != nil {
				return err
			}
			switch strings.TrimSpace(answer) {
			case "2", "payg", "按量":
				mode = "payg"
			default:
				mode = "subscription"
			}
		} else {
			mode = "subscription"
		}
	}
	if mode != "subscription" && mode != "payg" {
		return fmt.Errorf("--minimax-mode 只能是 subscription 或 payg，当前为 %q", mode)
	}

	opt := &initOptions{
		GeneratedAt:     time.Now().Format("2006-01-02 15:04"),
		ServerAddr:      strings.TrimSpace(*serverAddr),
		AdminAddr:       strings.TrimSpace(*adminAddr),
		GatewayKeyEnv:   strings.TrimSpace(*gatewayKeyEnv),
		DeepSeek:        selected["deepseek"],
		MiniMax:         selected["minimax"],
		MiniMaxMode:     mode,
		Custom:          selected["custom"],
		CustomName:      strings.TrimSpace(*customName),
		CustomBaseURL:   strings.TrimSpace(*customBaseURL),
		CustomModel:     strings.TrimSpace(*customModel),
		CustomKeyEnv:    strings.TrimSpace(*customKeyEnv),
		CustomTier:      strings.ToLower(strings.TrimSpace(*customTier)),
		CustomContext:   *customContext,
		CustomMaxOutput: *customMaxOutput,
		CustomPriceIn:   *customPriceIn,
		CustomPriceOut:  *customPriceOut,
		CustomPriceHit:  *customPriceHit,
	}

	if opt.ServerAddr == "" {
		return errors.New("--server-addr 不能为空")
	}
	if opt.GatewayKeyEnv == "" {
		return errors.New("--gateway-key-env 不能为空")
	}
	if opt.Custom {
		if interactive {
			if opt.CustomBaseURL == "" {
				v, err := prompt(reader, out, "自定义厂商 base_url（通常以 /v1 结尾）", "")
				if err != nil {
					return err
				}
				opt.CustomBaseURL = v
			}
			if opt.CustomModel == "" {
				v, err := prompt(reader, out, "自定义厂商的模型 ID", "")
				if err != nil {
					return err
				}
				opt.CustomModel = v
			}
		}
		if !namePattern.MatchString(opt.CustomName) {
			return fmt.Errorf("--custom-name 只能包含字母、数字、下划线和连字符，当前为 %q", opt.CustomName)
		}
		if opt.CustomName == "deepseek" || opt.CustomName == "minimax" {
			return fmt.Errorf("--custom-name %q 与内置厂商重名，请换一个", opt.CustomName)
		}
		if opt.CustomBaseURL == "" || opt.CustomModel == "" || opt.CustomKeyEnv == "" {
			return errors.New("自定义厂商需要同时提供 --custom-base-url、--custom-model、--custom-key-env")
		}
		if opt.CustomTier != config.TierStrong && opt.CustomTier != config.TierLight {
			return fmt.Errorf("--custom-tier 只能是 strong 或 light，当前为 %q", opt.CustomTier)
		}
		if opt.CustomContext <= 0 {
			return errors.New("--custom-context 必须大于 0")
		}
		if opt.CustomTier == config.TierStrong {
			opt.CustomQuality = 0.90
		} else {
			opt.CustomQuality = 0.75
		}
	}

	opt.Fallback = fallbackModels(opt)
	if len(opt.Fallback) == 0 {
		return errors.New("当前选择没有 strong 档模型：请至少启用一个 strong 档模型（自定义模型可用 --custom-tier strong）")
	}

	body, err := renderInitTemplate(opt)
	if err != nil {
		return err
	}
	cfg, err := config.Parse([]byte(body))
	if err != nil {
		return fmt.Errorf("生成的配置未通过校验（这是程序缺陷，请反馈）: %w", err)
	}

	if *printOnly {
		_, err := io.WriteString(out, body)
		return err
	}

	if _, err := os.Stat(*outPath); err == nil {
		if !*force {
			if !interactive {
				return fmt.Errorf("配置文件 %s 已存在；用 --force 覆盖（会先备份）", *outPath)
			}
			answer, err := prompt(reader, out, fmt.Sprintf("%s 已存在，是否覆盖", *outPath), "n")
			if err != nil {
				return err
			}
			if !isYes(answer) {
				fmt.Fprintln(out, "已取消，未修改任何文件")
				return nil
			}
		}
		backup := fmt.Sprintf("%s.bak-%s", *outPath, time.Now().Format("20060102150405"))
		if err := os.Rename(*outPath, backup); err != nil {
			return fmt.Errorf("备份旧配置失败: %w", err)
		}
		fmt.Fprintf(out, "已备份旧配置到 %s\n", backup)
	}

	if dir := filepath.Dir(*outPath); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("创建目录 %s: %w", dir, err)
		}
	}
	if err := os.WriteFile(*outPath, []byte(body), 0o644); err != nil {
		return fmt.Errorf("写入 %s: %w", *outPath, err)
	}

	printInitSummary(out, opt, cfg, *outPath)
	return nil
}

func parseProviders(value string) (map[string]bool, error) {
	selected := make(map[string]bool)
	for _, raw := range strings.Split(value, ",") {
		name := strings.ToLower(strings.TrimSpace(raw))
		if name == "" {
			continue
		}
		switch name {
		case "deepseek":
			selected["deepseek"] = true
		case "minimax":
			selected["minimax"] = true
		case "custom", "openai", "openai-compatible":
			selected["custom"] = true
		default:
			return nil, fmt.Errorf("未知厂商 %q；可选 deepseek、minimax、custom", name)
		}
	}
	return selected, nil
}

func fallbackModels(opt *initOptions) []string {
	var out []string
	if opt.MiniMax {
		out = append(out, "MiniMax-M4")
	}
	if opt.DeepSeek {
		out = append(out, "deepseek-v4-pro")
	}
	if opt.Custom && opt.CustomTier == config.TierStrong {
		out = append(out, opt.CustomModel)
	}
	return out
}

func renderInitTemplate(opt *initOptions) (string, error) {
	tmpl, err := template.New("config").Funcs(template.FuncMap{
		"join": strings.Join,
	}).Parse(initTemplate)
	if err != nil {
		return "", fmt.Errorf("解析内置模板: %w", err)
	}
	var buf bytes.Buffer
	if err := tmpl.Execute(&buf, opt); err != nil {
		return "", fmt.Errorf("渲染配置模板: %w", err)
	}
	return buf.String(), nil
}

func printInitSummary(out io.Writer, opt *initOptions, cfg *config.Config, path string) {
	strong, light := 0, 0
	for _, m := range cfg.Models {
		if m.Tier == config.TierStrong {
			strong++
		} else {
			light++
		}
	}
	fmt.Fprintf(out, "\n已生成 %s\n", path)
	fmt.Fprintf(out, "  模型池: %d 个（strong %d / light %d）\n", len(cfg.Models), strong, light)
	fmt.Fprintf(out, "  兜底链: %s\n", strings.Join(opt.Fallback, " -> "))

	envs := []struct{ name, desc string }{{opt.GatewayKeyEnv, "网关虚拟 Key"}, {"GW_ADMIN_TOKEN", "管理 API Token（可选，未设置时自动生成到 data/admin-token）"}}
	if opt.DeepSeek {
		envs = append(envs, struct{ name, desc string }{"DEEPSEEK_API_KEY", "DeepSeek 密钥"})
	}
	if opt.MiniMax && opt.MiniMaxMode == "payg" {
		envs = append(envs, struct{ name, desc string }{"MINIMAX_API_KEY", "MiniMax 按量密钥"})
	} else if opt.MiniMax {
		envs = append(envs,
			struct{ name, desc string }{"MINIMAX_SUB_KEY", "MiniMax 订阅密钥"},
			struct{ name, desc string }{"MINIMAX_PAYG_KEY", "MiniMax 按量密钥（可选）"})
	}
	if opt.Custom {
		envs = append(envs, struct{ name, desc string }{opt.CustomKeyEnv, "自定义厂商密钥"})
	}
	fmt.Fprintln(out, "\n需要设置的环境变量（本文件不保存密钥）:")
	for _, e := range envs {
		state := "未设置"
		if os.Getenv(e.name) != "" {
			state = "已设置"
		}
		// 网关虚拟 Key 由网关自己生成并打印出来：它不是上游厂商的凭据，
		// 不需要用户去任何平台注册。没有它服务起不来（server.allow_anonymous 默认 false），
		// 让人自己编一个反而是多余的步骤。
		if e.name == opt.GatewayKeyEnv && os.Getenv(e.name) == "" {
			if key, err := genGatewayKey(); err == nil {
				fmt.Fprintf(out, "  export %s=%s    # 已生成，直接用这串\n", e.name, key)
				continue
			}
		}
		fmt.Fprintf(out, "  export %s=<%s>    # %s\n", e.name, e.desc, state)
	}

	origin := "http://" + opt.ServerAddr
	fmt.Fprintf(out, `
下一步:
  llmgw doctor -c %s
  llmgw serve  -c %s

Agent 接入地址:
  Claude Code / ccs（裸 origin，不要加 /v1）: %s
  OpenAI 兼容客户端（base_url 带 /v1）:       %s/v1
  管理 CLI 地址:                              http://%s
`, path, path, origin, origin, opt.AdminAddr)
}

func prompt(r *bufio.Reader, out io.Writer, label, def string) (string, error) {
	if def != "" {
		fmt.Fprintf(out, "%s [%s]: ", label, def)
	} else {
		fmt.Fprintf(out, "%s: ", label)
	}
	line, err := r.ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	value := strings.TrimSpace(line)
	if value == "" {
		value = def
	}
	return value, nil
}

func isYes(value string) bool {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "y", "yes", "是":
		return true
	}
	return false
}

func isTerminal(r io.Reader) bool {
	f, ok := r.(*os.File)
	if !ok {
		return false
	}
	info, err := f.Stat()
	return err == nil && info.Mode()&os.ModeCharDevice != 0
}
