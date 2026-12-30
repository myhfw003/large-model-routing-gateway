# llmgw 局域网实例部署（Debian 12/13，系统级）

新机器上跑一套独立的 llmgw，只用免费额度，供局域网里的 Claude Code、桌面版 agent
等客户端接入。服务只提供给局域网用，不对公网开放。

## 形态

| 项 | 位置 |
|---|---|
| 二进制 | `/usr/bin/llmgw`（0755，任意目录都能执行 `llmgw`） |
| 网关配置 | `/etc/llmgw/config.yaml`（0644 root:root）——监听、路由权重、缓存、遥测 |
| 上游配置 | `/etc/llmgw/upstream.yaml`（0644 root:root）——厂商、模型池、定价 |
| 密钥 | `/etc/llmgw/llmgw.env`（0600 root:root，systemd 以 root 读后注入环境变量） |
| 状态 | `/var/lib/llmgw/`（用量库、管理覆盖、管理令牌） |
| 日志 | `/var/log/llmgw/`（决策日志、影子日志、审计日志） |
| 更新脚本 | `/usr/local/bin/llmgw-update`（一条命令更新，见第 6 节） |
| 下载器 | `/usr/local/bin/llmgw-fetch`（查版本、下载、校验，安装与更新脚本共用） |
| 服务 | `llmgw.service`，以专用系统用户 `llmgw` 运行 |

全部在系统路径下，没有任何东西落在家目录里。

配置分成两个文件：网关自己怎么跑在上游配置之外，改上游厂商不用翻网关配置。
上游文件只允许 `providers` / `models` / `pricing` / `plans` / `model_aliases` 五个段，
写错段名或字段名会在启动时报错，不会被静默忽略。

## 端口

沿用原有约定，与本机那套实例一致（不同机器，不冲突）：

| 端口 | 用途 | 绑定 | 说明 |
|---|---|---|---|
| 10007 | 业务面 | 0.0.0.0 | OpenAI / Anthropic / Responses 三个兼容入口，局域网客户端连这个 |
| 10008 | 管理面 | 127.0.0.1 | CLI 与管理 API。**不要**暴露到局域网，配置校验也只允许回环 |
| 10009 | Web 看板 | 0.0.0.0 | 浏览器看用量、额度、模型池，需管理令牌登录 |
| 9090 | Prometheus 指标 | 127.0.0.1 | 只绑回环 |

## 1. 安装

先把这几个文件弄到机器上，两种方式：

**从发行版压缩包**（下载后解压即可，里面已经带了本目录）：

```bash
# 国内走 Gitee
curl -LO https://gitee.com/myhfw003/large-model-routing-gateway/releases/download/v0.7.1/llmgw_0.7.1_linux_amd64.tar.gz
tar -xzf llmgw_0.7.1_linux_amd64.tar.gz
cd llmgw_0.7.1_linux_amd64/deploy/debian

# 或者直接克隆仓库
git clone https://gitee.com/myhfw003/large-model-routing-gateway.git
cd large-model-routing-gateway/deploy/debian
```

然后一条命令装完：

```bash
sudo ./install.sh
```

脚本会从发行版下载对应的二进制（自动选源：国内 Gitee、国外 GitHub），
下载后校验 sha256，再做四件事，幂等，重复执行只补齐缺的东西：

1. 建系统用户 `llmgw`，建 `/etc/llmgw`、`/var/lib/llmgw`、`/var/log/llmgw`
2. 把二进制装到 `/usr/bin/llmgw`，配置铺到 `/etc/llmgw/config.yaml`
   与 `/etc/llmgw/upstream.yaml`
3. 生成密钥文件 `/etc/llmgw/llmgw.env`：所有 `change-me-` 占位值换成随机值，
   包括管理令牌；虚拟 Key 改为启动后在管理端页面或 `llmgw key create` 创建
4. 装 systemd 单元与更新脚本，`enable --now llmgw`

### 安装脚本的其它用法

```bash
sudo ./install.sh --source gitee               # 指定下载源
sudo ./install.sh --version 0.7.0              # 指定版本
sudo ./install.sh --upstream /path/to/up.yaml  # 用指定的上游配置（默认用包内的）
sudo ./install.sh /path/to/llmgw               # 用现成的二进制，跳过下载
sudo ./install.sh --from-source /path/to/repo  # 在本机从源码构建
```

### 没有发行版时的两条路

发行版还没发布到这个源时，脚本会明确报错，这时有两条路：

**从源码构建**（需要 Go 1.27.4 及以上；Debian 12/13 自带的 `golang-go` 版本都偏低，
得先装官方 Go）：

```bash
curl -LO https://go.dev/dl/go1.27.4.linux-amd64.tar.gz
sudo rm -rf /usr/local/go && sudo tar -C /usr/local -xzf go1.27.4.linux-amd64.tar.gz
export PATH=/usr/local/go/bin:$PATH

git clone https://gitee.com/myhfw003/large-model-routing-gateway.git
cd large-model-routing-gateway/deploy/debian
sudo ./install.sh --from-source ../..
```

**交叉编译后拷过去**（新机器不用装 Go）：

```bash
export PATH="$HOME/sdk/go1.27.4/go/bin:$PATH"
cd large-model-routing-gateway

TARGET=linux/amd64     # Debian 12/13 常见是 amd64；ARM 机器用 linux/arm64
os=${TARGET%/*}; arch=${TARGET#*/}
CGO_ENABLED=0 GOOS=$os GOARCH=$arch go build -trimpath -ldflags "-s -w" -o llmgw-$os-$arch ./cmd/llmgw

scp llmgw-$os-$arch 新机器:/tmp/llmgw
# 新机器上：
sudo ./install.sh /tmp/llmgw
```

## 2. 填上游密钥

脚本生成的是管理令牌与上游厂商占位符，**上游厂商密钥是空的**，要去注册后填：

```bash
sudo nano /etc/llmgw/llmgw.env
```

要填的四个（注册入口见文末）：

```
SILICONFLOW_API_KEY=...
ZHIPU_API_KEY=...
GROQ_API_KEY=...
OPENROUTER_API_KEY=...
```

填完重启并自检：

```bash
sudo systemctl restart llmgw
sudo llmgw doctor -c /etc/llmgw/config.yaml --upstream /etc/llmgw/upstream.yaml
```

自检全 OK 才算就绪。

## 3. 局域网接入

假设新机器地址是 `192.168.1.50`。

### Claude Code（CLI 与 IDE 扩展）

Anthropic Messages 协议，`base_url` 填裸 origin，不要加 `/v1`：

```bash
export ANTHROPIC_BASE_URL=http://192.168.1.50:10007
export ANTHROPIC_AUTH_TOKEN=<虚拟 Key>       # 看板或 llmgw key create 创建的 Key
export ANTHROPIC_MODEL=auto
export ANTHROPIC_DEFAULT_SONNET_MODEL=auto
export ANTHROPIC_DEFAULT_OPUS_MODEL=auto
export ANTHROPIC_DEFAULT_HAIKU_MODEL=auto:cheap
export CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1
```

客户端硬编码的模型名（`claude-sonnet-4-6`、`claude-opus-4-1`、`claude-haiku-4-5`、
`gpt-5-codex`、`gpt-5.1`）在 `model_aliases` 里都映射到了 `auto`，不用改。

装好之后在网关机器上可以直接生成现成的片段：

```bash
llmgw agent snippet claude-code    # 按当前监听地址输出
llmgw agent snippet ccs             # ccs / cc-switch 的 profile JSON
```

### Codex CLI（Responses 协议）

```toml
# ~/.codex/config.toml，顶层字段必须写在所有 [表]之前
model = "auto"
model_provider = "gateway"

[model_providers.gateway]
name = "llmgw"
base_url = "http://192.168.1.50:10007/v1"
env_key = "LLMGW_API_KEY"      # 环境变量名，值填管理端页面或 CLI 创建的虚拟 Key
wire_api = "responses"
```

### OpenAI 兼容客户端（Cline、Roo Code、Cursor、OpenCode、Continue、Goose、WorkBuddy 等）

```bash
base_url=http://192.168.1.50:10007/v1
api_key=<虚拟 Key>
```

### 桌面版 agent

- Cline 桌面版、Roo Code、Continue、Chatbox 等走上面的 OpenAI 兼容入口，
  在客户端的「OpenAI Compatible / 自定义提供方」里填 base_url 与 key。
- 官方 Claude 桌面版目前没有自定义 API 端点的设置入口，接不了本网关；
  能接的是 Claude Code（CLI 与 IDE 扩展）这条线。

### Web 看板

浏览器打开 `http://192.168.1.50:10009`，用管理令牌登录：

```bash
sudo grep '^GW_ADMIN_TOKEN=' /etc/llmgw/llmgw.env | cut -d= -f2
```

### 防火墙

```bash
sudo ufw allow 10007/tcp   # 业务面
sudo ufw allow 10009/tcp   # 看板
# 10008 与 9090 不要放行
```

## 4. 管理 CLI

`/usr/bin/llmgw` 对所有用户可执行，任意目录都能跑。管理面在 127.0.0.1:10008，
CLI 默认就连这个地址，唯一要补的是管理令牌：

```bash
export GW_ADMIN_TOKEN=$(sudo grep '^GW_ADMIN_TOKEN=' /etc/llmgw/llmgw.env | cut -d= -f2)

llmgw status
llmgw usage --group-by client
llmgw quota
llmgw model list
llmgw config get routing.mode
```

CLI 只在设置了 `GW_ADMIN_TOKEN`、或当前目录里有 `configs/config.yaml` 时才知道连哪个管理地址，
默认地址本身就是 127.0.0.1:10008，所以不存在路径问题，只是令牌要备好。

`llmgw model disable/enable/pin`、给 Agent 或虚拟 Key 设 pin 这类「只改一项」的操作，
写进覆盖文件 `/var/lib/llmgw/overrides.yaml` 的 `patches` 段，而不是把整个 `models`
数组抄进去。这样改一个模型后，`config.yaml` / `upstream.yaml` 里对同一数组的其它修改
仍然生效；删掉对应补丁即恢复基线。`llmgw config diff` 会标出哪些值来自补丁。

看板（10009）用管理令牌登录，会话表落在 `/var/lib/llmgw/ui-sessions.json`，
所以网关重启、升级之后登录状态还在，不会反复弹令牌框；`ui.session_ttl`
是登录有效期（默认 720h），活跃使用会自动续期。

## 5. 上线前要核实的三件事

免费模型的能力必须如实声明，否则要么被网关硬过滤掉，要么在上游报 400：

1. **模型 ID 是否存在**：拿到 key 后逐个核对，
   `curl -H "Authorization: Bearer $KEY" <base_url>/models`。
   OpenRouter 的免费模型 ID 结尾必须是 `:free`。
2. **上下文长度**：`config.yaml` 里 `context_limit` 现在写的是保守值，实测后调大；
   填小了会被网关按「上下文超限」剔除，填大了则上游报 400。
3. **工具调用能力**：`capabilities` 里的 `tools` 声明了才接带工具的请求。
   Claude Code 全程带工具，所以这一条最关键：声明了但上游不支持，
   请求会 400 并计入熔断，表现为「Claude Code 用着用着就报 502」。

配置里 `models` 段只放了三个按官方价格页核过存在性的免费模型。
Groq 与 OpenRouter 的免费模型要等 key 到位后补进 `models` 与 `pricing` 两段。

## 6. 更新版本

一条命令搞定，源自动选：国内走 Gitee，国外走 GitHub。

```bash
sudo llmgw-update                    # 自动选源
sudo llmgw-update --source gitee     # 强制 Gitee
sudo llmgw-update --source github    # 强制 GitHub
sudo llmgw-update --from-source      # 从源码拉最新提交重新构建（需要 Go）
sudo llmgw-update --version 0.7.0    # 指定版本
```

脚本做的事：查最新发行版 → 下载 → 校验 sha256 → 备份旧二进制 →
装到 `/usr/bin/llmgw` → 重启服务 → 探活；探活不过就自动回滚到旧二进制并重启。

自动选源的判断依据是两边发行版 API 的响应耗时，谁快用谁。
GitHub 目前没有发布发行版（`/releases` 返回空列表），所以在 GitHub 侧会提示改用
`--from-source`；Gitee 上的 v0.6.1 可以直接下载更新。

源码路径要求机器上有 Go 1.27.4 及以上，仓库会克隆到 `/opt/llmgw-src`。

## 7. 免费额度与限速

| 厂商 | 免费形式 | 每日刷新 | 备注 |
|---|---|---|---|
| 硅基流动 | 定价 ¥0 的模型（GLM-Z1-9B-0414、Hunyuan-MT-7B 等） | 是，没有次数配额 | 只有账户级限速 |
| Groq | 免费层按模型给 RPM/TPM/RPD | 是，日配额随日窗口重置 | 具体数值以控制台为准 |
| OpenRouter | `:free` 模型 | 是 | 未累计购买 10 美元时 20 次/分钟、50 次/天；≥10 美元时 20 次/分钟、1000 次/天 |
| 智谱 | GLM-4-Flash 调用计 0 元 | 是 | 受账户级限速，无公开统一每日 token 配额 |
| 阿里百炼 | 每模型 100 万 token、90 天有效、需实名 | 否，一次性 | 不满足「每天都有」 |

免费层的 429 错误体（Groq 的 "Rate limit reached"、OpenRouter 的 "Rate limit exceeded"）
不含网关识别的额度关键词，所以不会被当成「额度耗尽」，而是计入熔断
（连续 5 次失败冷却 30 秒）并自动换模型。这是期望行为，决策日志里会看到大量重试。

## 8. 安全边界

- 网关不做 TLS，局域网内是明文 HTTP。**不要**做端口转发到公网。
- 虚拟 Key 一人一把，泄露了在看板撤销并重建；管理令牌同样。
- 管理面 10008 与指标 9090 只绑回环，不要改配置暴露出去。
- 局域网之外要用，走 SSH 隧道或 WireGuard。

## 9. 注册入口

- 硅基流动 <https://cloud.siliconflow.cn/> —— 手机号注册
- 智谱开放平台 <https://open.bigmodel.cn/> —— 手机号加实名
- Groq <https://console.groq.com/> —— 邮箱注册，不需要绑卡
- OpenRouter <https://openrouter.ai/> —— 邮箱注册；充值 10 美元后免费模型额度从每天 50 次提到 1000 次
