# llmgw —— 大模型路由网关

单进程网关，对内提供 OpenAI Chat Completions、Anthropic Messages、OpenAI Responses
三个兼容入口，按订阅额度、成本与质量自动挑选上游模型。

- 一个 Go 二进制，无 CGO，Linux / macOS / Windows 下载即用
- Claude Code、Codex CLI、Cline、OpenCode、WorkBuddy 等客户端直接接入
- 自动选模、有序兜底、熔断、限流、精确缓存、订阅额度预扣、用量统计
- 密钥只从环境变量读取，配置与日志都留在本机

设计原理、算法口径与实现边界见 [DESIGN.md](DESIGN.md)。

[![CI](https://github.com/myhfw003/large-model-routing-gateway/actions/workflows/ci.yml/badge.svg)](https://github.com/myhfw003/large-model-routing-gateway/actions/workflows/ci.yml)
[![Release](https://github.com/myhfw003/large-model-routing-gateway/actions/workflows/release.yml/badge.svg)](https://github.com/myhfw003/large-model-routing-gateway/releases)

---

## 一、在新电脑上安装

### 方式一：Debian 12/13 一键安装（推荐）

发行版压缩包里自带安装脚本，下载、解压、跑一条命令：

```bash
# 国内走 Gitee（快）；国外把 gitee.com 换成 github.com
curl -LO https://gitee.com/myhfw003/large-model-routing-gateway/releases/download/v0.7.4/llmgw_0.7.4_linux_amd64.tar.gz
tar -xzf llmgw_0.7.4_linux_amd64.tar.gz
cd llmgw_0.7.4_linux_amd64/deploy/debian
sudo ./install.sh
```

脚本会自动：下载对应平台的二进制并校验 sha256 → 建系统用户 `llmgw` 与
`/etc/llmgw`、`/var/lib/llmgw`、`/var/log/llmgw` → 把二进制装到 `/usr/bin/llmgw` →
生成配置与随机密钥 → 注册并启动 systemd 服务。重复执行幂等，不会覆盖已有配置与密钥。

其它用法：

```bash
sudo ./install.sh --source gitee       # 指定下载源
sudo ./install.sh --version 0.7.4      # 指定版本
sudo ./install.sh --upstream <文件>    # 用指定的上游配置
sudo ./install.sh /path/to/llmgw       # 用现成的二进制
sudo ./install.sh --from-source .      # 在本机从源码构建
```

### 方式二：只下载二进制

macOS、Windows 或不想用 systemd 时：

```bash
# 各平台产物：linux/darwin × amd64/arm64、windows × amd64
curl -LO https://gitee.com/myhfw003/large-model-routing-gateway/releases/download/v0.7.4/llmgw_0.7.4_linux_amd64.tar.gz
curl -LO https://gitee.com/myhfw003/large-model-routing-gateway/releases/download/v0.7.4/llmgw_0.7.4_checksums.txt
grep "linux_amd64" llmgw_0.7.4_checksums.txt | sha256sum -c -
tar -xzf llmgw_0.7.4_linux_amd64.tar.gz
install -m 0755 llmgw_0.7.4_linux_amd64/llmgw ~/.local/bin/
```

发行版页面：<https://gitee.com/myhfw003/large-model-routing-gateway/releases>（镜像）
· <https://github.com/myhfw003/large-model-routing-gateway/releases>（主仓库）

### 方式三：从源码构建

需要 Go 1.27.4 以上（Debian 12/13 自带的 `golang-go` 版本偏低，要装官方 Go）：

```bash
git clone https://gitee.com/myhfw003/large-model-routing-gateway.git
cd large-model-routing-gateway
make install          # 装到 ~/.local/bin；系统级用 make install-system
```

---

## 二、装完要做的三件事

### 1. 填上游厂商密钥

```bash
sudo nano /etc/llmgw/llmgw.env
```

```bash
# 上游厂商密钥
SILICONFLOW_API_KEY=...
ZHIPU_API_KEY=...
GROQ_API_KEY=...
OPENROUTER_API_KEY=...
```

密钥只从环境变量读取，配置文件与日志里都不保存密钥。

**网关虚拟 Key 不在这里配**：启动后在 Web 管理端（`http://<主机>:10008/console/`，
默认只绑 `127.0.0.1:10008`，远程走 SSH 隧道或反向代理）登录创建，或执行
`llmgw key create <名称>`。管理端首次启动会创建管理员账号 `admin` 并生成随机初始密码，
只在启动日志打印一次（`journalctl -u llmgw | grep 初始密码`），登录后可在页面改密码。
创建/撤销/设到期都即时生效，不用重启。没有创建 Key 时网关能正常启动，但业务面请求一律
返回 401。每台主机或每个人建一把，用量就按这把 Key 归属（看板「按 Key 用量」、
`llmgw usage --group-by client`）。

### 2. 确认上游配置

上游厂商（谁家的模型、什么能力、多少钱）在独立文件 `/etc/llmgw/upstream.yaml`，
网关自身的配置在 `/etc/llmgw/config.yaml`，两者分开：

```bash
sudo nano /etc/llmgw/upstream.yaml
```

这个文件只允许 `providers`、`models`、`pricing`、`plans`、`model_aliases` 五个顶层段，
写错段名或字段名会在启动时报错。改厂商与模型只动这个文件，不用翻网关配置。

想从现有一份配置拆分，用网关自己的子命令：

```bash
llmgw config split -c 旧配置.yaml -o /etc/llmgw \
  --server-addr 0.0.0.0:10007 --admin-addr 127.0.0.1:10008 --ui-addr 0.0.0.0:10009 \
  --state-dir /var/lib/llmgw --log-dir /var/log/llmgw
```

### 3. 自检并启动

```bash
sudo llmgw doctor -c /etc/llmgw/config.yaml --upstream /etc/llmgw/upstream.yaml
sudo systemctl restart llmgw
sudo systemctl status llmgw
```

`doctor` 会逐项检查配置、虚拟 Key、上游密钥、日志路径与管理令牌，全 OK 才算就绪。

---

## 三、客户端接入

假设本机局域网地址是 `192.168.1.50`。

### Claude Code（CLI 与 IDE 扩展）

Anthropic Messages 协议，`base_url` 填**裸 origin**，不要加 `/v1`：

```bash
export ANTHROPIC_BASE_URL=http://192.168.1.50:10007
export ANTHROPIC_AUTH_TOKEN=<虚拟 Key>
export ANTHROPIC_MODEL=auto
export ANTHROPIC_DEFAULT_SONNET_MODEL=auto
export ANTHROPIC_DEFAULT_OPUS_MODEL=auto
export ANTHROPIC_DEFAULT_HAIKU_MODEL=auto:cheap
export CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1
```

客户端硬编码的模型名（`claude-sonnet-4-6`、`gpt-5-codex` 等）在 `model_aliases` 里
都映射到了 `auto`，不用改。

### Codex CLI（Responses 协议）

```toml
# ~/.codex/config.toml，顶层字段必须写在所有 [表] 之前
model = "auto"
model_provider = "gateway"

[model_providers.gateway]
name = "llmgw"
base_url = "http://192.168.1.50:10007/v1"
env_key = "LLMGW_API_KEY"      # 环境变量名，值填管理端页面或 CLI 创建的虚拟 Key
wire_api = "responses"
```

### OpenAI 兼容客户端（Cline、Roo Code、Cursor、OpenCode、Continue、WorkBuddy 等）

```bash
base_url=http://192.168.1.50:10007/v1
api_key=<虚拟 Key>
```

### 桌面版 agent

Cline 桌面版、Roo Code、Continue、Chatbox 等走上面的 OpenAI 兼容入口，在客户端的
「自定义提供方」里填 base_url 与 key。官方 Claude 桌面版没有自定义 API 端点的设置入口，
接不了本网关；能接的是 Claude Code 这条线。

### Web 看板（只读）

浏览器打开 `http://192.168.1.50:10009`，用管理令牌登录：

```bash
sudo grep '^GW_ADMIN_TOKEN=' /etc/llmgw/llmgw.env | cut -d= -f2
```

看板上能看用量、额度余量、模型池与趋势。

### 防火墙

```bash
sudo ufw allow 10007/tcp   # 业务面
sudo ufw allow 10009/tcp   # 看板
# 10008 是管理面、9090 是指标，只绑回环，不要放行
```

---

## 四、端口与目录

| 端口 | 用途 | 绑定 |
|---|---|---|
| 10007 | 业务面（三个兼容入口） | `0.0.0.0`，局域网客户端连这个 |
| 10008 | 管理面（CLI 与管理 API） | `127.0.0.1`，只绑回环 |
| 10009 | Web 看板 | `0.0.0.0`，需管理令牌登录 |
| 9090 | Prometheus 指标 | `127.0.0.1` |

| 路径 | 内容 |
|---|---|
| `/usr/bin/llmgw` | 二进制，任意用户任意目录都能执行 |
| `/etc/llmgw/config.yaml` | 网关自身配置 |
| `/etc/llmgw/upstream.yaml` | 上游厂商配置 |
| `/etc/llmgw/llmgw.env` | 密钥（0600 root:root） |
| `/var/lib/llmgw/` | 用量库、管理覆盖、管理令牌 |
| `/var/log/llmgw/` | 决策日志、影子日志、审计日志 |

---

## 五、更新版本

### 一条命令

```bash
sudo llmgw-update                  # 自动选源：国内 Gitee、国外 GitHub
sudo llmgw-update --source gitee   # 强制 Gitee
sudo llmgw-update --source github  # 强制 GitHub
sudo llmgw-update --version 0.7.4  # 指定版本
sudo llmgw-update --from-source    # 从源码拉最新提交重新构建（需要 Go）
```

脚本会：查最新发行版 → 下载 → 校验 sha256 → 备份旧二进制 → 装到 `/usr/bin/llmgw` →
重启服务 → 探活；探活不过自动回滚到旧二进制并再次重启。

### 从源码更新

```bash
git pull
make deploy        # 构建 → 装到 /usr/bin/llmgw → 重启 systemd 服务
```

`make deploy` 需要 `sudo` 装到 `/usr/bin`。改完配置后 `systemctl restart llmgw` 生效。

---

## 六、日常运维

```bash
export GW_ADMIN_TOKEN=$(sudo grep '^GW_ADMIN_TOKEN=' /etc/llmgw/llmgw.env | cut -d= -f2)

llmgw status                  # 服务概况
llmgw usage                   # 当前自然日用量
llmgw usage --since 7d --group-by model
llmgw quota status            # 订阅额度余量
llmgw model list              # 模型池
llmgw config get routing.mode
llmgw config diff             # 生效值与基线的差异
llmgw agent snippet claude-code   # 生成客户端接入片段
llmgw payg on                     # 临时放行按量模型（MiniMax 额度用尽时用 DeepSeek 顶上）
llmgw payg off                    # 关回去
```

命令行需要管理令牌，来源依次是：环境变量 `GW_ADMIN_TOKEN` → `/etc/llmgw/config.yaml`
里配置的 token 文件 → 用户级的 `~/.llmgw/admin-token`。

令牌文件默认对**所有本地用户可读**（文件 0644、目录 0755）：网关是机器级服务，
本机任何用户、任何目录执行 `llmgw status`、`llmgw payg on` 都不需要 sudo。
要收回这个权限，把配置里的 `admin.token_shared` 改成 `false` 再重启，
令牌文件会变回 0600、目录 0700。

**补丁（patches）**：`llmgw model disable/enable/pin`、给 Agent 或虚拟 Key 设 pin
这类「只改一项」的操作，写进覆盖文件的 `patches` 段（`model_patches` /
`agent_patches` / `key_patches`），而不是把整个 `models` 数组抄进覆盖文件。
这样改一个模型后，`config.yaml` 与 `upstream.yaml` 里对同一数组的其它修改
（加模型、调能力、换 Key）仍然生效。删掉一条补丁即恢复基线，不需要反向补丁。
`llmgw config diff` 会标出哪些生效值是补丁造成的（`overridden`）。

**看板登录状态**：会话表按 `ui.session_file` 落盘（默认与管理令牌同目录），
网关重启、升级、改配置之后不用重新输令牌；`ui.session_ttl` 是登录有效期，
活跃使用会自动续期。想立刻作废所有看板会话，换掉管理令牌即可。

服务相关：

```bash
systemctl status llmgw
journalctl -u llmgw -f
sudo llmgw doctor -c /etc/llmgw/config.yaml --upstream /etc/llmgw/upstream.yaml
```

日志会按 `telemetry.log_rotation` 自动轮转与清理：决策日志随请求量线性增长，
影子日志含完整 prompt 与两份输出，都不该无限增长。敏感场景可用请求头
`X-GW-Shadow: off` 关掉影子调用。

---

## 七、免费额度怎么用

只跑免费额度时，往 `/etc/llmgw/upstream.yaml` 里放这些厂商的模型，价格写 0：

| 厂商 | 免费形式 | 每天刷新 | 注册入口 |
|---|---|---|---|
| 硅基流动 | 定价 ¥0 的模型 | 是，无次数配额，只有账户级限速 | <https://cloud.siliconflow.cn/> |
| 智谱 | GLM-4-Flash 调用计 0 元 | 是，受账户级限速 | <https://open.bigmodel.cn/> |
| Groq | 免费层按模型给 RPM/TPM/RPD | 是，日配额随日窗口重置 | <https://console.groq.com/> |
| OpenRouter | `:free` 模型 | 是，20 次/分钟；未充值 50 次/天，充值 10 美元后 1000 次/天 | <https://openrouter.ai/> |
| 阿里百炼 | 每模型 100 万 token、90 天有效 | 否，一次性 | <https://bailian.console.aliyun.com/> |

免费层的限速对 Agent 类客户端偏紧，建议按 tier 分层：把能力强的放 `strong` 档、
小模型放 `light` 档，让网关按任务复杂度分档选。改完记得 `llmgw doctor` 确认
`capabilities` 与 `context_limit` 与上游实际一致——声明了上游不支持的能力，
请求会 400 并触发熔断。

---

## 八、注意事项

- 网关不做 TLS，局域网内是明文 HTTP。**不要**做端口转发到公网；要在外网用，
  走 SSH 隧道或 WireGuard。
- 只提供局域网使用；每台主机/每个人一把虚拟 Key（管理端页面或 `llmgw key create` 创建），
  便于限流与归因，泄露了在看板撤销即可。
- 单进程单实例，不做多副本与集群。配置了 `REDIS_ADDR` 但连不上时，额度闸门会
  拒绝订阅模型、流量退化成按量计费——不配 Redis 反而更安全。
- 用量库是异步写入，进程被强杀时最多丢 250ms 内的记录。
- 熔断器状态在进程内存，重启清零。

---

## 九、文档

| 文档 | 内容 |
|---|---|
| [DESIGN.md](DESIGN.md) | 设计原理、路由算法、额度口径、实现边界与已知限制 |
| [deploy/debian/README.md](deploy/debian/README.md) | Debian 部署包详解：安装、接入、更新、安全边界 |
| [configs/config.example.yaml](configs/config.example.yaml) | 全部配置字段的参考示例（含注释） |

---

## 许可证

[MIT](LICENSE)
