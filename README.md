# llmgw —— 大模型路由网关

Go 单进程网关：对内提供 OpenAI Chat Completions、Anthropic Messages、OpenAI Responses
三个兼容入口，按订阅额度、成本与质量在 MiniMax / DeepSeek / 任意 OpenAI 兼容模型池中
自动选择模型；管理面只有 CLI + loopback 管理 API，不做 Web UI。

- 单个 Go 二进制，无 CGO，Linux / macOS / Windows 下载即用
- Claude Code、Codex CLI、Cline、OpenCode、WorkBuddy 等客户端可直接接入
- 自动选模、有序兜底、熔断、限流、L1 精确缓存、订阅额度预扣、用量统计
- 密钥只从环境变量读取，配置与日志都留在本机

完整设计见 [DESIGN.md](DESIGN.md)。

跳转：[下载与安装](#下载与安装) · [快速上手](#快速上手) · [客户端接入](#客户端接入) · [CLI 管理](#cli-管理)

## 下载与安装

### 方式一：下载预编译二进制（推荐）

发行版发布在 GitHub，国内走码云 Gitee 镜像（文件命名与校验方式完全相同）：

- GitHub：<https://github.com/myhfw003/large-model-routing-gateway/releases>
- Gitee：<https://gitee.com/myhfw003/large-model-routing-gateway/releases>

每个版本提供以下产物（`<版本>` 形如 `0.7.2`，不带 `v`）：

| 平台 | 文件 |
|---|---|
| Linux x86_64 | `llmgw_<版本>_linux_amd64.tar.gz` |
| Linux ARM64 | `llmgw_<版本>_linux_arm64.tar.gz` |
| macOS Intel | `llmgw_<版本>_darwin_amd64.tar.gz` |
| macOS Apple Silicon | `llmgw_<版本>_darwin_arm64.tar.gz` |
| Windows x86_64 | `llmgw_<版本>_windows_amd64.zip` |
| 校验和 | `llmgw_<版本>_checksums.txt` |

压缩包内包含可执行文件、`README.md`、`LICENSE`、参考配置 `config.example.yaml`
与 Debian 部署包 `deploy/debian/`（安装脚本、配置、systemd 单元、更新脚本），
解压后 `cd deploy/debian && sudo ./install.sh` 就能装成系统级服务。

#### Linux / macOS

以 Linux x86_64、版本 `0.7.2` 为例。macOS 把 `OS` 改成 `darwin`；
Apple Silicon 同时把 `ARCH` 改成 `arm64`：

```bash
VERSION=0.7.2          # 替换为最新版本
OS=linux               # linux 或 darwin
ARCH=amd64             # amd64 或 arm64
BASE=https://github.com/myhfw003/large-model-routing-gateway/releases/download/v${VERSION}
# 国内换成 Gitee 镜像：
# BASE=https://gitee.com/myhfw003/large-model-routing-gateway/releases/download/v${VERSION}

curl -LO "${BASE}/llmgw_${VERSION}_${OS}_${ARCH}.tar.gz"
curl -LO "${BASE}/llmgw_${VERSION}_checksums.txt"

# 校验下载完整性（macOS 用 shasum -a 256 -c -）
grep "llmgw_${VERSION}_${OS}_${ARCH}.tar.gz" llmgw_${VERSION}_checksums.txt | sha256sum -c -

tar -xzf "llmgw_${VERSION}_${OS}_${ARCH}.tar.gz"
sudo install -m 0755 "llmgw_${VERSION}_${OS}_${ARCH}/llmgw" /usr/local/bin/llmgw
```

也可以不安装，直接运行解压目录里的 `./llmgw_${VERSION}_${OS}_${ARCH}/llmgw`。
不想用 `sudo` 时，装到用户目录并加入 `PATH`：

```bash
mkdir -p ~/.local/bin
install -m 0755 "llmgw_${VERSION}_${OS}_${ARCH}/llmgw" ~/.local/bin/llmgw
export PATH="$HOME/.local/bin:$PATH"   # 建议写进 ~/.bashrc 或 ~/.zshrc
```

macOS 提示：从浏览器下载的二进制会被 Gatekeeper 标记隔离，首次运行可能被拦截。
用上面的 `curl` 下载通常不带该标记；若仍被拦截，执行
`xattr -d com.apple.quarantine /usr/local/bin/llmgw`。

#### Windows

下载 `llmgw_<版本>_windows_amd64.zip` 后解压，得到 `llmgw.exe`。PowerShell 中：

```powershell
Expand-Archive .\llmgw_0.6.1_windows_amd64.zip -DestinationPath .
.\llmgw_0.6.1_windows_amd64\llmgw.exe version
```

把 `llmgw.exe` 放到 `PATH` 中的任意目录（或把所在目录加入 `PATH`），之后即可直接运行
`llmgw`。

### 方式二：从源码构建

需要 Go 1.27.4 或更高版本（`go.mod` 要求）。纯 Go，无需 CGO：

```bash
git clone https://github.com/myhfw003/large-model-routing-gateway.git
cd large-model-routing-gateway
make install          # 装到 ~/.local/bin/llmgw（命令行与服务用同一个）
```

`make install` 默认装到 `~/.local/bin`，需要装到别处用 `make install BINDIR=/usr/local/bin`。
不想装只想临时跑：`make build` 会在仓库根目录生成 `./llmgw`（仅供本地验证，
systemd 服务不要指向它，否则命令行和服务会变成两套版本）。

### 验证安装

```bash
llmgw version
```

能打印版本号与 Go 版本即安装成功。

### 升级

重复上面的下载步骤，用新版本二进制替换旧的 `llmgw` 即可。配置与环境变量沿用，
一般不需要重新 `llmgw init`；升级后先跑一次 `llmgw doctor -c configs/config.yaml`，
按提示处理配置字段变化。出问题时可以用旧版本二进制回退。

系统级部署有一条命令的更新脚本（`deploy/debian/llmgw-update`，安装到
`/usr/local/bin/llmgw-update`）：自动选源（国内 Gitee、国外 GitHub），
下载后校验 sha256、备份旧二进制、重启服务、探活，探活不过自动回滚：

```bash
sudo llmgw-update                    # 自动选源
sudo llmgw-update --source gitee     # 强制 Gitee
sudo llmgw-update --source github    # 强制 GitHub
sudo llmgw-update --from-source      # 从源码拉最新提交重新构建（需要 Go）
```

从源码仓库更新时用 `make deploy`：编译 → 装到 `/usr/bin/llmgw` → 重启 systemd 服务。

## 快速上手

### 1. 生成配置

```bash
llmgw init
```

交互式运行会依次询问厂商和计费方式，并打印需要设置的环境变量。常用非交互用法：

```bash
llmgw init --provider deepseek,minimax -o configs/config.yaml
llmgw init --provider minimax --minimax-mode payg
llmgw init --provider custom \
  --custom-name myvendor --custom-base-url https://api.example.com/v1 \
  --custom-model my-model --custom-key-env MY_API_KEY
```

默认生成 `configs/config.yaml`（已加入 `.gitignore`，不会误提交）。仓库自带的
`configs/config.example.yaml` 是包含全部字段的参考示例；生成的配置比它更短，只包含
你选择的厂商和模型。已有配置时 `init` 会先备份为 `.bak-时间戳` 再覆盖；日常微调用
`llmgw config set` 或直接编辑，不要重复生成。

**上游厂商配置可以单独放一个文件。** 厂商、模型池、定价这些「谁家的模型、多少钱」
的内容，用 `--upstream` 指向一个独立文件，与网关自身的配置分开：

```bash
llmgw serve -c /etc/llmgw/config.yaml --upstream /etc/llmgw/upstream.yaml
```

上游文件只允许 `providers`、`models`、`pricing`、`plans`、`model_aliases` 五个顶层段，
写错段名或字段名会在启动时报错，不会被静默忽略。合并规则：上游段覆盖主配置里的同名段，
`models` 按 id 合并（上游同 id 的模型整体覆盖主配置那条，主配置独有的模型保留），
运行时覆盖文件优先级最高。完整示例见 [`deploy/debian/upstream.yaml`](deploy/debian/upstream.yaml)。

### 2. 设置密钥

`GATEWAY_API_KEY` 是网关自己的虚拟 Key，由你自定义，客户端用它访问网关；
其余是上游厂商密钥，供网关调用模型：

```bash
export GATEWAY_API_KEY=sk-...      # 网关虚拟 Key（自己定）
export DEEPSEEK_API_KEY=sk-...     # 选了 deepseek 时
export MINIMAX_SUB_KEY=sk-...      # 选了 minimax 订阅时
export MINIMAX_PAYG_KEY=sk-...     # MiniMax 按量 Key（可选）
export MINIMAX_API_KEY=sk-...      # 选了 minimax 按量时
export REDIS_ADDR=127.0.0.1:6379   # 可选；额度与会话状态用 Redis 持久化
```

管理 API Token 可选：不设置 `GW_ADMIN_TOKEN` 时，`llmgw serve` 首次启动会自动生成
一个随机 token 并写入 `~/.llmgw/admin-token`（权限 0600），后续 `llmgw usage` /
`status` 等 CLI 命令会自动读取，无需手动 export。token 文件默认放在用户级目录，
因此在任何工作目录下执行 CLI 都能读到同一个 token。读取优先级为：
环境变量 `GW_ADMIN_TOKEN`（可用 `admin.token_env` 改名）> `admin.token_file`。

### 3. 自检并启动

```bash
llmgw doctor -c configs/config.yaml    # 启动前自检
llmgw serve -c configs/config.yaml     # 启动网关
```

默认端口：

| 用途 | 地址 |
|---|---|
| 业务 API | `127.0.0.1:10007` |
| 管理 API | `127.0.0.1:10008` |
| Prometheus 指标 | `:9090`，访问 `http://127.0.0.1:9090/metrics` |

端口都大于 1024，普通用户无需 root 或 `CAP_NET_BIND_SERVICE`。未设置任何虚拟 Key
且 `server.allow_anonymous: false` 时网关拒绝启动。

## 第一个请求

网关启动后，用 curl 验证（`GATEWAY_API_KEY` 为上一步设置的值）：

```bash
curl -sS http://127.0.0.1:10007/v1/chat/completions \
  -H "Authorization: Bearer $GATEWAY_API_KEY" -H 'content-type: application/json' \
  -d '{"model":"auto","stream":false,"max_tokens":64,
       "messages":[{"role":"user","content":"只回复 OK"}]}'
```

`model` 填 `auto` 即由网关自动选模；也可以单次固定模型：

```bash
curl -sS http://127.0.0.1:10007/v1/chat/completions \
  -H "Authorization: Bearer $GATEWAY_API_KEY" \
  -H "X-GW-Model: deepseek/deepseek-v4-pro" -H 'content-type: application/json' \
  -d '{"model":"auto","max_tokens":64,
       "messages":[{"role":"user","content":"只回复 OK"}]}'
```

能拿到 `choices` 响应即整条链路打通。接下来按实际使用的客户端接入，见下节。

## 长期运行（systemd）

网关要 24x7 跑着时，用 systemd 托管。分两种形态，**二进制位置要和服务保持一致**：

### 开发机 / 自用（用户级单元）

不需要 root，服务和命令行 `llmgw` 用**同一个二进制**（`~/.local/bin/llmgw`）：

```bash
# 1. 编译安装
make install                    # 装到 ~/.local/bin/llmgw

# 2. 准备配置与密钥
mkdir -p ~/.config/llmgw
cp configs/config.example.yaml configs/config.yaml   # 本机私有配置，不进仓库
install -m 0600 deploy/systemd/llmgw.env ~/.config/llmgw/llmgw.env
vi ~/.config/llmgw/llmgw.env   # 填入密钥

# 3. 启用服务
cp deploy/systemd/llmgw.user.service ~/.config/systemd/user/llmgw.service
systemctl --user daemon-reload
systemctl --user enable --now llmgw.service
systemctl --user status llmgw
```

之后每次更新版本，只要一条命令：

```bash
make deploy    # make install + systemctl --user restart，并打印新版本号
```

### 正式部署（系统级单元）

二进制装在 `/usr/bin/llmgw`，任意用户任意目录都能执行；配置在 `/etc/llmgw`，
状态在 `/var/lib/llmgw`，日志在 `/var/log/llmgw`，没有任何东西落在家目录里。

Debian 12/13 有一键安装脚本（[`deploy/debian/install.sh`](deploy/debian/install.sh)），
一条命令就能装上：从发行版下载二进制（自动选源：国内 Gitee、国外 GitHub），
校验 sha256，然后建系统用户与目录、装二进制、铺配置与密钥、注册 systemd 服务：

```bash
sudo ./deploy/debian/install.sh                          # 从发行版下载安装
sudo ./deploy/debian/install.sh --source gitee           # 指定下载源
sudo ./deploy/debian/install.sh --version 0.7.0          # 指定版本
sudo ./deploy/debian/install.sh /path/to/llmgw           # 用现成的二进制
sudo ./deploy/debian/install.sh --from-source .          # 在本机从源码构建
```

装完的目录：

| 位置 | 内容 |
|---|---|
| `/usr/bin/llmgw` | 二进制 |
| `/etc/llmgw/config.yaml` | 网关自身配置（监听、路由权重、缓存、遥测） |
| `/etc/llmgw/upstream.yaml` | 上游厂商配置（厂商、模型池、定价） |
| `/etc/llmgw/llmgw.env` | 密钥（0600 root:root，systemd 以 root 读后注入环境变量） |
| `/var/lib/llmgw/` | 用量库、管理覆盖、管理令牌 |
| `/var/log/llmgw/` | 决策日志、影子日志、审计日志 |

手工部署的话：

```bash
# 1. 编译安装到 /usr/bin
make install-system

# 2. 准备配置与密钥
sudo mkdir -p /etc/llmgw /var/lib/llmgw /var/log/llmgw
sudo cp configs/config.example.yaml /etc/llmgw/config.yaml
sudo cp deploy/debian/upstream.yaml  /etc/llmgw/upstream.yaml
sudo cp deploy/systemd/llmgw.env /etc/llmgw/llmgw.env
sudo chmod 600 /etc/llmgw/llmgw.env
sudo vi /etc/llmgw/llmgw.env   # 填入密钥

# 3. 启用服务
sudo cp deploy/debian/llmgw.service /etc/systemd/system/
sudo systemctl daemon-reload
sudo systemctl enable --now llmgw
systemctl status llmgw
```

服务单元带 `--upstream /etc/llmgw/upstream.yaml`，所以上游配置单独放一个文件，
改厂商与模型不用碰网关自身的配置。

已经跑着用户级单元的机器要转成系统级，用迁移脚本（它会拆配置、改端口、
迁数据、装系统服务）：

```bash
sudo ./deploy/debian/migrate-from-user.sh
```

**关于 Redis。** 三种模式的差别是持久性，不是可用性：

| `quota.mode` | 触发条件 | 后果 |
|---|---|---|
| `redis` | 设了 `REDIS_ADDR` 且连得上 | 额度在途预扣、会话状态、缓存、延迟任务都持久化，重启不丢 |
| `memory` | 没设 `REDIS_ADDR` | 同上，但都存在进程内存里，**重启即丢** |
| `unavailable` | 设了 `REDIS_ADDR` 但**连不上** | **额度闸门拒绝所有订阅模型**，流量全部退化成按量计费 |

只有第三种才是花钱的场景。规避方式二选一：要么修好 Redis，要么**不配
`REDIS_ADDR`** 让它走 `memory`——不配 Redis 反而更安全，不会因为一个外部进程
挂掉就导致额度失效。配 Redis 的收益只是跨重启保留状态。

下面两段说的是**系统级单元** `deploy/systemd/llmgw.service`。

单元文件里用 `Requires=redis-server.service` 把 Redis 绑成同一组，是为了
「配了 Redis 就别让它悄悄挂掉」：Redis 挂掉时网关跟着停，而不是让网关活着
却只能按量计费。**不用 Redis 的话把 `Requires=` 与 `After=` 里的
`redis-server.service` 删掉即可。** 如果你的 Redis 跑在 Docker 里，把
`Requires=` 换成对应的容器服务。

单元文件做了基础加固（`ProtectSystem=strict`、`NoNewPrivileges`、
`RestrictAddressFamilies` 等），只放开 `/var/lib/llmgw` 可写。业务日志
（决策日志、影子日志、审计日志）仍由网关自己写 JSONL，systemd 只接管
进程的标准输出。

## 配置厂商与模型

`llmgw init` 内置三套预设，选择后直接生成可运行的配置：

| 预设 | 生成内容 | 需要的环境变量 |
|---|---|---|
| `deepseek` | `deepseek-v4-pro`（strong）+ `deepseek-flash`（light），含峰谷价 | `DEEPSEEK_API_KEY` |
| `minimax`（默认订阅） | `MiniMax-M4`（strong）+ `MiniMax-M3.1-Flash`（light），绑定 5 小时套餐窗口 | `MINIMAX_SUB_KEY`，按量兜底再设 `MINIMAX_PAYG_KEY` |
| `minimax --minimax-mode payg` | 同两个模型，不绑定套餐，按 `pricing` 计费 | `MINIMAX_API_KEY` |
| `custom` | 任意 OpenAI 兼容厂商与一个模型 | `--custom-key-env` 指定的变量 |

手动添加厂商或模型时，只需要同时改三处：

```yaml
providers:                 # 1. 厂商地址与密钥环境变量
  myvendor:
    base_url: "https://api.example.com/v1"
    api_key_env: MY_API_KEY
    timeout: 120s

pricing:                   # 2. 按量价格（订阅套餐模型可省略）
  models:
    my-model: { peak: { in: 1.0, out: 3.0, cache_hit: 0.1 },
                off:  { in: 0.5, out: 1.5, cache_hit: 0.05 } }

models:                    # 3. 加入模型池，tier 决定参与 strong 还是 light 档
  - id: my-model
    provider: myvendor
    tier: strong
    quality: 0.90          # 0~1，路由打分用；没有测量依据时给个占位值
    capabilities: [tools, json]
    context_limit: 128000
```

改完运行 `./llmgw doctor -c configs/config.yaml` 自检；启动网关后可用
`./llmgw model list` 确认模型已进入模型池。`routing.fallback` 里写的是模型 ID（不带厂商前缀），
新增 strong 模型后记得把它加进去。客户端始终请求 `auto` / `auto:strong` / `auto:cheap`，
由网关按 `tier`、质量、成本、额度与健康状态选择具体模型。

价格留 0 不会阻止启动，但该模型的成本指标会记为 0；请按厂商价目表填写。
MiniMax 订阅模型的费用体现为套餐窗口百分比，不走 `pricing`。

## 客户端接入

### Claude Code / Anthropic 兼容客户端

Anthropic 系客户端（Claude Code / MiniMax Code）使用裸 origin：

```bash
curl -sS http://127.0.0.1:10007/v1/messages \
  -H "x-api-key: $GATEWAY_API_KEY" -H "anthropic-version: 2023-06-01" \
  -H 'content-type: application/json' \
  -d '{"model":"auto","max_tokens":64,
       "messages":[{"role":"user","content":"只回复 OK"}]}'
```

Claude Code 的典型环境变量：

```bash
export ANTHROPIC_BASE_URL=http://127.0.0.1:10007
export ANTHROPIC_AUTH_TOKEN=<网关虚拟 Key>
export ANTHROPIC_MODEL=auto
export ANTHROPIC_DEFAULT_SONNET_MODEL=auto
export ANTHROPIC_DEFAULT_OPUS_MODEL=auto
export ANTHROPIC_DEFAULT_HAIKU_MODEL=auto:cheap
export CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1
```

`llmgw agent snippet claude-code` 会按当前监听地址生成同样的片段。
官方声明：Claude Code 经网关路由到非 Claude 模型「可用但不受官方支持」。

用 ccs / cc-switch 在多个服务商之间切换时，把网关当成一个普通的 Anthropic
兼容服务商即可。cc-switch 1.x 的配置放在 `~/.claude/profiles/<id>.json`，
新增 `~/.claude/profiles/llmgw.json`：

```json
{
  "id": "llmgw",
  "name": "llmgw",
  "description": "本地大模型路由网关",
  "config": {
    "env": {
      "ANTHROPIC_BASE_URL": "http://127.0.0.1:10007",
      "ANTHROPIC_AUTH_TOKEN": "<网关虚拟 Key>",
      "ANTHROPIC_MODEL": "auto",
      "ANTHROPIC_DEFAULT_SONNET_MODEL": "auto",
      "ANTHROPIC_DEFAULT_OPUS_MODEL": "auto",
      "ANTHROPIC_DEFAULT_HAIKU_MODEL": "auto:cheap",
      "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC": "1"
    }
  }
}
```

然后 `ccs list`、`ccs use llmgw`，新开终端启动 Claude Code。其他 ccs 版本如果
没有 profiles 目录，把同样的 `env` 键值写进 `~/.claude/settings.json` 的 `env` 字段。

三个要点：

- `ANTHROPIC_BASE_URL` 填裸 origin `http://127.0.0.1:10007`，不要加 `/v1`；
  Claude Code 会自己拼 `/v1/messages`，加了会变成 `/v1/v1/messages`。
- `ANTHROPIC_AUTH_TOKEN` 必须与网关 `server.api_keys` 引用的环境变量值一致。
  每个 Agent 用一个独立虚拟 Key，还能在 `llmgw usage --group-by client` 里分开统计。
- 切换前先确认网关在运行；切换只影响之后启动的 Claude Code 进程，切回官方配置用
  `ccs use <官方配置名>`。

`llmgw agent snippet ccs` 会按当前监听地址输出可直接保存的完整 JSON。

### OpenAI 兼容客户端

WorkBuddy / Cline / OpenCode / Qwen Code 等客户端：

```bash
curl -sS http://127.0.0.1:10007/v1/chat/completions \
  -H "Authorization: Bearer $GATEWAY_API_KEY" -H 'content-type: application/json' \
  -d '{"model":"auto","stream":false,"max_tokens":64,
       "messages":[{"role":"user","content":"只回复 OK"}]}'
```

- base_url 必须带 `/v1`；`model` 填 `auto` / `auto:strong` / `auto:cheap`。
- 未预置的模型名默认按 `auto` 路由（`agents.unknown_model: route`），不会 404。
- 单次请求固定模型：`-H "X-GW-Model: deepseek/deepseek-v4-pro"`，
  或把 `model` 写成 `provider/model`。

### Codex CLI

Codex CLI 使用 Responses 协议，base_url 带 `/v1`：

```toml
# ~/.codex/config.toml，顶层字段必须写在所有 [表] 之前
model = "auto"
model_provider = "gateway"

[model_providers.gateway]
name = "llmgw"
base_url = "http://127.0.0.1:10007/v1"
env_key = "GATEWAY_API_KEY"
wire_api = "responses"
```

`llmgw agent snippet codex` 会按当前监听地址生成同样片段。

## 额度耗尽策略

订阅额度不可用时默认由路由改选其他模型。希望保持模型不变时改为按量 Key：

```yaml
routing:
  on_subscription_exhausted: payg
providers:
  minimax:
    subscription_key_env: MINIMAX_SUB_KEY
    payg_key_env: MINIMAX_PAYG_KEY
pricing:
  models:
    MiniMax-M4: { peak: { in: 10, out: 30, cache_hit: 0.5 }, off: { in: 5, out: 15, cache_hit: 0.25 } }
```

启动校验会要求：每个订阅模型所属厂商都配置 `payg_key_env`，且该模型在 `pricing` 下有
按量价格；缺任何一项都拒绝启动，避免额度耗尽时静默按 0 成本计账。启用后，额度闸门
拒绝的订阅模型会带 `payg` 标记保留在候选集里，执行时跳过订阅预扣、改用按量 Key，
决策头 `X-GW-Decision` 与决策日志记录 `payg: true`，成本按按量价格计算。

## 分时段调度

打开 `scheduling.enabled` 后，高峰期（按 `pricing.peak_hours` 判定）带
`X-GW-Deferrable: true` 的**非流式**请求不会立即执行：网关把它入队并返回 202，
客户端用任务 ID 轮询，空闲时段由后台 worker 执行。

```bash
# 高峰期提交：返回 202 与任务 ID
curl -sS -D - http://127.0.0.1:10007/v1/chat/completions \
  -H "Authorization: Bearer $GATEWAY_API_KEY" -H "X-GW-Deferrable: true" \
  -H 'content-type: application/json' \
  -d '{"model":"auto","messages":[{"role":"user","content":"整理这份日志"}]}'

# 轮询：排队中返回 202，完成后回放原协议响应
curl -sS http://127.0.0.1:10007/v1/tasks/task_xxx \
  -H "Authorization: Bearer $GATEWAY_API_KEY"
```

行为约定：

- 流式请求立即执行，响应头 `X-GW-Deferred: stream` 说明未延迟。
- 请求体超过 `scheduling.max_task_bytes` 时直接执行（`X-GW-Deferred: body_too_large`）。
- 队列满返回 503 `deferral_queue_full`，不会按高峰价静默执行。
- 排队阶段不调用上游、不预扣额度；执行时走完整的路由、额度与日志链路。
- 任务按虚拟 Key 隔离，其他 Key 轮询返回 404；结果保留 `scheduling.task_ttl`。

## 用量明细（SQLite）

决策日志 JSONL 仍是主记录；`telemetry.usage_db` 非空时，同一条决策记录会异步复制到
SQLite，便于长期对账与任意维度查询。写入在后台批量进行，队列满时丢弃并计入
`llmgw_usage_dropped` 对应的进程内计数（日志可见），不影响请求。

```bash
# 最近 24 小时按客户端与模型汇总
sqlite3 data/usage.db "
  SELECT client, model, COUNT(*) AS n, SUM(total_tokens) AS tokens, ROUND(SUM(cost), 6) AS yuan
  FROM usage_records WHERE ts >= (strftime('%s','now','-1 day')*1000)
  GROUP BY client, model ORDER BY n DESC;"

# 前缀变化最多的会话
sqlite3 data/usage.db "
  SELECT client, agent, prefix_break, COUNT(*) AS n
  FROM usage_records WHERE ts >= (strftime('%s','now','-7 day')*1000)
    AND prefix_break != ''
  GROUP BY client, agent, prefix_break ORDER BY n DESC;"
```

不想手写 SQL 时，可以直接用内置命令查询同一份数据：

```bash
llmgw usage                          # 当前自然日：今天 00:00:00 ~ 23:59:59
llmgw usage --since 24h              # 滚动 24 小时（跨日界）
llmgw usage --since 7d --group-by client
llmgw usage --since 1h --group-by agent --json
```

**不传 `--since` 时统计当前自然日**（今天 00:00:00 到 23:59:59），这是「今天花了多少」
的口径。滚动窗口（`--since 24h`）跨了日界，早上看会含昨天的量，两者数字不一样。

`--since` 支持 `90m`、`24h`、`7d`、`1w`；`--group-by` 可选 `model` / `provider` / `client` / `agent`。

按天、周、月汇总每个模型的用量用 `--by`：

```bash
llmgw usage --by day                 # 最近 30 天，每天每个模型一行
llmgw usage --by week                # 最近 12 周
llmgw usage --by month               # 最近 12 个月
llmgw usage --by day --since 7d      # 只看最近 7 天
llmgw usage --by month --since 2026-06-01 --json
```

`--by` 可选 `day` / `week` / `month`，周期按本地时区切分，周以周一为起点。输出按周期倒序
（最新在上），周期内按调用数倒序，末尾的「合计」行是整个时间窗的总和。`--since` 在
`--by` 模式下除了时长还可以传绝对日期 `2026-11-01` 或 `2026-11`，起点会对齐到所在周期的
起点；不传时按上面的默认周期数回看。`--group-by` 同样可用，例如 `--by week --group-by agent`
看每个 Agent 每周的用量。

表 `usage_records` 以 `request_id` 为主键（重复写入覆盖），字段与决策日志一一对应：
`ts`（Unix 毫秒）、`client` / `agent` / `protocol`、`requested_model` / `model` / `provider` /
`tier` / `mode` / `complexity`、`input_tokens` / `output_tokens` / `cache_read_tokens` /
`total_tokens` / `cost`、`status` / `error` / `attempts`、`ttft_ms` / `duration_ms`、
`usage_estimated` / `cache_hit`、`prefix_hash` / `prefix_state` / `prefix_break`、
`shadow_model`、`absorbed`（JSON）。`usage_retention` 大于 0 时启动与每日清理旧记录。

## 日志轮转与保留

决策日志、影子对比日志、管理审计日志三处 JSONL 都按同一套策略自动轮转与清理，
不需要外部 logrotate：

```yaml
telemetry:
  log_rotation:
    max_bytes: 67108864      # 单文件上限 64 MiB，写满后轮转；0 = 不按大小轮转
    max_files: 5             # 保留的备份份数；0 = 只留当前文件
    retention: 720h          # 备份文件保留期；0 = 不按时间清理
    shadow_retention: 168h   # 影子日志单独保留期（默认 7 天）
    audit_retention: 720h    # 审计日志单独保留期（默认同 retention）
```

省略某个字段时套用默认值；显式写 `0` 表示关闭对应行为
（`max_bytes: 0` = 不按大小轮转，`max_files: 0` = 不留备份，`retention: 0` = 不按时间清理）。

轮转后的文件是 `<原路径>.1`、`.2`、`.3`……，超出 `max_files` 的最旧备份直接删除；
超过 `retention` 的备份按修改时间清理。影子日志含完整 prompt 与两份输出，
是隐私敏感文件，默认保留期比决策日志短（7 天 vs 30 天）。

保留期只作用于**备份文件**，当前文件不会被清理。要彻底清空历史记录，直接删掉
`logs/` 下的文件即可。

## Prometheus 看板

`deploy/grafana/llmgw-dashboard.json` 是随仓库交付的 Grafana 看板（需要 Grafana 10+）：

1. 先让 Prometheus 抓取网关的 `telemetry.metrics_addr`（默认 `:9090`）的 `/metrics`。
2. Grafana → Dashboards → New → Import → 上传该 JSON，选择 Prometheus 数据源。

看板含 7 组共 28 个面板：概览、流量分布、延迟、Token 与成本、额度与健康（含前缀变化）、
影子流量与分时段调度、路由绕过（订阅额度闲置的根因）；顶部可按虚拟 Key / Agent / 模型过滤。
`internal/metrics` 的测试会校验看板引用的每个指标名与标签都在代码中注册，且每个已注册
指标都出现在看板里，新增指标漏改看板时 `go test` 会失败。

## Web 看板（只读）

浏览器里看用量、额度、模型池与最近活动，不需要敲命令。

- 地址：`http://127.0.0.1:10009`（`ui.addr` 可改；绑 `0.0.0.0` 时同网段可用手机访问）。
- 登录：填管理令牌，即 `GW_ADMIN_TOKEN` 的值，或 `~/.llmgw/admin-token` 文件里的内容
  （服务首次启动未设环境变量时自动生成）。令牌只在本机校验，不下发浏览器。
- 内容：默认按**自然日**统计（今天 00:00 至 23:59，与 `llmgw usage` 同口径），可切到昨天、
  最近 1 小时、7 天、30 天。看板上可看调用数、错误率、token、成本、缓存命中率，订阅额度余量
  与重置时间，模型池状态与熔断情况，最近 30 条请求记录。
- 数字用**万分位**分组，每四位一组（总 token 显示 2,4574,8637，输出 138,5097）；鼠标停在图表
  上会显示该时间桶各模型的数值与合计。
- **只读**：网页里不能改配置。改配置仍走 `llmgw config set` / `llmgw model enable` 等 CLI。
- 数据源是 SQLite 用量库（明细到单条请求），不是 Prometheus；长期趋势与告警用上面的
  Grafana 看板。

```bash
# 确认服务在跑
curl -s http://127.0.0.1:10009/ | head -5
```

## 质量回归脚本

`scripts/` 下四个 Python 脚本只依赖标准库，通过网关自身的 `/v1/chat/completions` 调用，
因此只需要一个网关虚拟 Key，不需要任何上游密钥。

```bash
export GATEWAY_API_KEY=<网关虚拟 Key>

# 1. 影子流量报表：读 logs/shadow.jsonl，盲评后输出质量保持率与成本削减率
python3 scripts/shadow_report.py --log logs/shadow.jsonl --output results.jsonl
python3 scripts/shadow_report.py --log logs/shadow.jsonl --no-judge        # 只看成本与用量
python3 scripts/shadow_report.py --log logs/shadow.jsonl --min-quality-keep 0.95

# 2. 回归集：逐条跑 auto 与 auto:strong，盲评后出同口径报表
python3 scripts/regression.py --cases regression/cases.jsonl --decision-log logs/decision.jsonl

# 3. 质量校准：用锚点法给各模型打绝对质量分，替换配置里的占位值
python3 scripts/quality_calibrate.py --cases regression/cases.jsonl --dry-run
python3 scripts/quality_calibrate.py --cases regression/cases.jsonl --output calibration.jsonl
```

回归集是 JSON Lines，每行一条：

```json
{"id": "case-001", "prompt": "用 Python 写一个二分查找"}
{"id": "case-002", "messages": [{"role": "user", "content": "..."}], "tools": [], "max_tokens": 1024}
```

口径：质量保持率 =（主路由胜 + 0.5 × 平局）/ 已评审数，附带自助法 95% 置信区间；
A/B 位置按用例 ID 决定是否交换，消除位置偏置且可复现。评审调用本身走网关并可命中
L1 缓存，重复跑同一批日志不会重复计费。订阅额度内模型的按量成本记 0，所以报表同时
给出「窗口消耗削减率」。退出码：0 正常，1 未达门槛，2 输入或配置错误。

### 质量校准（`quality_calibrate.py`）

路由的效用打分里 quality 占 0.45，是权重最大的一项，但配置里的 quality 原本
全是占位值。校准脚本用**锚点法**给出有测量依据的质量分：

1. 每条用例，每个模型独立作答（`temperature=0`、`reasoning_effort=low`、
   关闭 L1 缓存）；
2. 选一个锚点模型（默认 `deepseek-v4-pro`）作为参照系；
3. 每个模型的输出与锚点输出做**盲评**（位置按用例 ID 哈希交换，消除位置偏置）；
4. 得到每个模型相对锚点的胜率：keep =（胜 + 0.5 × 平）/ 已评审数；
5. 映射成 quality 分：锚点固定 1.00，其余按
   `anchor_floor + keep × (1.00 - anchor_floor)`，`anchor_floor` 默认 0.50。

两个必须知道的坑：

- **上游的 `max_tokens` 覆盖「输出 + 思维链」**。实测 MiniMax-M4 在
  `max_tokens=8192` 时思维链吃掉 37738 字符、`content` 为空、`finish_reason=length`。
  脚本因此给足预算并统一压低推理档位，否则比的是推理风格而不是能力。
- **评审失败率超过 20% 时退出码为 1**，那轮数据不可用于改配置。

退出码：0 正常，1 评审失败率过高，2 输入或配置错误。

## CLI 管理

```bash
llmgw init                              # 生成配置（新增厂商/模型时重新生成）
llmgw status                            # token 自动来自 ~/.llmgw/admin-token（或 GW_ADMIN_TOKEN）
llmgw model list
llmgw model pin deepseek/deepseek-v4-pro --agent codex   # 持久 pin，立即生效
llmgw model pins
llmgw config set routing.alpha 0.75                      # 写 overrides 并热生效
llmgw config set routing.alpha 0.70 --base               # 原地修改基线，保留注释
llmgw config set models.0.quality 0.9 --upstream         # 写上游配置文件（厂商/模型/定价段）
llmgw config get routing.mode
llmgw config diff                                        # 有效值 vs 基线差异
llmgw agent snippet claude-code
llmgw decision tail -n 20 --agent codex
llmgw usage                            # 当前自然日（今天 00:00:00 ~ 23:59:59）
llmgw usage --since 24h --group-by model       # 滚动 24 小时，按模型汇总
llmgw usage --since 7d --group-by client --json
llmgw usage --by day                           # 按天汇总每个模型（另有 --by week / month）
llmgw usage --by month --since 2026-06-01
llmgw quota status
llmgw quota set 72                       # 按控制台读数手动校准剩余百分比
llmgw quota cooldown clear               # 清除额度耗尽冷却
```

退出码：0 成功、1 参数/校验错误、2 管理 API 不可达、3 未授权。

## 功能与实现范围（M1 ~ M4 + P1 部分）

<details>
<summary>展开查看已实现能力</summary>

已实现：

- L1 精确缓存：缓存键含 clientID + agent + 规范化请求；命中直接返回，不消耗推理与额度；
  `X-GW-Cache: off` 可绕过，响应头 `hit` / `miss`
- 上下文裁剪：请求超过上下文上限时从最旧 user 轮次裁剪并清理孤立 tool 消息，
  裁剪动作写入决策日志 `absorbed`
- 决策日志记录 `prefix_hash` 与 `absorbed`，可对照上游 `cache_read_tokens` 验证稳定前缀
- 稳定前缀校验：按会话记住上一轮的 system、工具定义与历史消息指纹，逐轮比对；
  结论 `prefix_state`（`first` / `stable` / `changed`）与变化原因 `prefix_break`
  （`system` / `tools` / `history` / `trimmed`）写入决策日志与 `X-GW-Decision`，
  指标 `llmgw_prefix_breaks_total` 按原因计数
- Prometheus 指标：请求数/耗时/TTFT、token、成本、缓存命中、额度余量、熔断状态、
  影子流量（`llmgw_shadow_*`）、延迟任务（`llmgw_deferred_tasks_total`）、
  前缀变化（`llmgw_prefix_breaks_total`）、熔断半开（`llmgw_circuit_half_open`），
  请求类指标带 client（虚拟 Key）与 agent 维度，独立监听 `telemetry.metrics_addr`
  （默认 `:9090`）；配套 Grafana 看板见上
- 分时段调度：高峰期带 `X-GW-Deferrable: true` 的非流式请求入队并返回 202 + 任务 ID，
  空闲时段执行，`GET /v1/tasks/{id}` 轮询结果；队列 Redis 持久化，结果按 client 隔离
- 影子流量：主路由落到非 strong 档且非固定模型时，按 `telemetry.shadow_traffic_ratio`
  抽样把同一请求另发强模型，只记录不返回；结果写入独立的 `telemetry.shadow_log`
  （含 prompt 与两份输出），`X-GW-Shadow: off` 单次关闭，`shadow_store_content: false`
  时只记元数据与哈希
- 订阅额度三层：官方 `remains` 快照同步、百分比闸门、在途预扣 + 结算/回滚、
  EWMA 在线校准、额度耗尽冷却；Redis Lua 原子预扣，未配置 Redis 时退回进程内存储
- 额度耗尽策略：`routing.on_subscription_exhausted: payg` 时保持模型不变、改用该厂商的
  按量 Key（跳过订阅预扣，按 `pricing` 下的按量价格计费）；默认 `route` 改选其他模型
- 熔断与健康：连续失败、连续首包超时、滑动窗口失败率（默认关闭，可配）三类信号；
  熔断到期进入半开，只放行一个探测请求，其余请求走兜底链；探测失败立即重新熔断，
  探测超时自动释放名额；参数见 `health.*`，全部热生效
- 限流：按 `(clientID, agent)` 的 RPM / TPM 滑动窗口与并发上限（`isolation.limits`）
- Responses 会话按 client 隔离保存：Redis 实现，未配置 Redis 时进程内存储
- `POST /v1/chat/completions` 与并列别名 `POST /chat/completions`（裸 origin 客户端兜底）
- `POST /v1/messages` 与 `POST /v1/messages/count_tokens`（Claude Code / MiniMax Code）
- `POST /v1/responses`（Codex CLI）：`instructions` / `input` items / function 与 custom tool /
  `reasoning.effort` / `previous_response_id` 会话展开 / `store`
- Responses 流式事件：`response.created`、`response.in_progress`、`output_item.added`、
  `content_part.added`、`output_text.delta/done`、`function_call_arguments.delta/done`、
  `custom_tool_call_input.delta/done`、`output_item.done`、`response.completed`
- 非 Anthropic 上游无法复现的 `reasoning.encrypted_content` 入站丢弃、出站不生成
- 非流式与 SSE 流式；Chat 与 Anthropic 两套事件序列；上游 `ping` 原样转发
- Anthropic 完整流式序列：`message_start` → `content_block_start/delta/stop` →
  `message_delta` → `message_stop`，不输出 `[DONE]`
- Claude Code 字段吸收：`cache_control`（IR 保真、不转发）、`thinking.adaptive`、
  `output_config.effort`、`context_management`、`tool_reference`、`advisor` 工具、
  `tool.strict` / `tool.defer_loading`、中段 `role: system` 转 user 前缀、
  历史 `thinking` 的文本回传为 `reasoning_content`、签名不转发（DeepSeek / MiniMax 的
  thinking 模式要求工具调用后回传上一轮思考，否则报 400）；`redacted_thinking` 是加密块，仍丢弃
- Anthropic 错误体形状、`anthropic-version` 校验、`retry-after` 整数秒
- 统一 IR + Chat Completions 编解码（文本 / 图像 / 工具调用 / tool_result / reasoning_content）
- 上游适配：DeepSeek 与 MiniMax 的 OpenAI 兼容端点；订阅 Key 与按量 Key 分离
- 路由引擎：`complexity` 模式（默认，按复杂度分档，C0/C1 优先 light 档）、`auto:strong` = strong 档、
  `auto:cheap` = light 档、硬过滤（档位 / 质量 / 能力 / 上下文 / 健康 / 预算）、效用打分、有序兜底链
- 固定模型：`X-GW-Model`、请求体 `provider/model`、别名、Agent / 虚拟 Key / 全局 pin；
  `X-GW-Pin: off` 跳过持久 pin；`X-GW-Model` 不转发上游
- 模型别名与 `GET /v1/models`（内置档位 + 模型池 + `provider/model` + 全量别名）
- 虚拟 Key 认证（`x-api-key` / `Authorization: Bearer`，冲突 401，常量时间比较）
- 决策日志 JSONL、`X-GW-Decision` / `X-GW-Attempt` 响应头、`/healthz`、`HEAD /api/hello`
- 用量明细可选落 SQLite（`telemetry.usage_db`）：异步批量写入、WAL、队列满时丢弃并计数，
  不影响请求；`usage_retention` 控制保留期，`0` 表示永久保留
- 管理面：loopback 管理 API + `llmgw` CLI
  - `status`、`config get|set|unset|reload|diff`、`model list|show|enable|disable|pin|unpin|pins`
  - `config set --base` 用 yaml.Node 原地修改基线并保留注释；`config diff` 对比有效值与基线
  - `quota status`（如实返回 M4 未接入）、`agent list|snippet`、`decision tail`、`key list`
  - `usage` 按模型 / 厂商 / 客户端 / Agent 汇总调用数、token 与成本；数据来自 SQLite 用量库
  - `usage --by day|week|month` 按天 / 周 / 月汇总每个模型的用量（周期按本地时区，周一起）
  - 基线 `config.yaml` ⊕ `data/overrides.yaml` 分层，原子写入，校验失败回滚，审计日志
- SIGHUP 与 CLI 共用的热加载（需重启项不被热采纳）

**绕过自动路由的可见性**：客户端在请求体里点名具体模型时，网关按固定模型处理，
不参与订阅额度优先——这是订阅额度闲置的常见原因。`llmgw status` 会报出这类请求的
总数与按模型明细（`绕过自动路由: N 个请求`），也可以看 Prometheus 指标
`llmgw_auto_route_bypassed_total`。

**尚未实现**（按 DESIGN 路线图，均为 P2）：

- L2 语义缓存、分类器路由、级联升级

</details>

## 发布版本

发布由 **tag 触发**（不是每次 push 都发），这样版本号才有意义。
主仓库是 GitHub，发行版由托管流水线自动发布；码云 Gitee 作为镜像可同步发布。

产物平台：`linux/amd64`、`linux/arm64`、`darwin/amd64`、`darwin/arm64`、
`windows/amd64`（纯 Go，`modernc.org/sqlite` 无 CGO，可静态交叉编译）。

### GitHub（主仓库，全自动）

推送 `v*` tag 后，`.github/workflows/release.yml` 自动交叉编译并创建
GitHub Release、挂载二进制附件与校验和，无需人工干预：

```bash
git tag -a v0.7.0 -m "发布 v0.7.0"
git push origin v0.7.0        # 触发 Actions → 自动发布
```

Actions 默认的 `GITHUB_TOKEN` 即可创建 Release，无需额外密钥。

### 码云 Gitee（镜像，本地脚本，一行命令）

Gitee 没有等价的托管流水线，需要本地构建后调 Gitee API 上传附件：

```bash
scripts/build-dist.sh v0.7.0                        # 交叉编译 → dist/
GITEE_TOKEN=<私人令牌> scripts/release-gitee.sh v0.7.0   # 创建发行版 + 上传附件
```

`GITEE_TOKEN` 在 Gitee「设置 → 私人令牌」生成，需具备仓库读写权限。
脚本依据 Gitee Open API 5.4.93 官方 swagger 实现（创建发行版
`POST /repos/{owner}/{repo}/releases`、上传附件
`POST /repos/{owner}/{repo}/releases/{id}/attach_files`），认证用
`Authorization: token <令牌>` 头，令牌不进 URL。发行版已存在时自动复用、只补传附件。

### 一次发两个平台

```bash
VERSION=v0.7.0
git tag -a $VERSION -m "发布 $VERSION"
git push origin $VERSION                      # 推 tag → 触发 GitHub 自动发布
scripts/build-dist.sh $VERSION                # 本地构建给 Gitee 用
GITEE_TOKEN=<令牌> scripts/release-gitee.sh $VERSION    # 补 Gitee 发行版
```

## 代码结构

```
cmd/llmgw/             init / serve / version / doctor / 管理 CLI
scripts/                质量回归脚本（shadow_report / regression / gwjudge）+ 发版脚本
deploy/grafana/         Grafana 看板 JSON
deploy/systemd/         systemd 服务单元与环境变量模板
internal/config/       配置加载、校验、分层 overrides、原子快照
internal/identity/     虚拟 Key 与认证头归一化
internal/protocol/ir/  统一内部表示
internal/protocol/chat Chat Completions 解码 / 编码 / SSE
internal/protocol/messages Anthropic Messages 解码 / 编码 / SSE 事件序列
internal/protocol/responses OpenAI Responses 解码 / 编码 / SSE / 会话存储
internal/provider/     上游 Chat Completions 客户端与错误分类
internal/router/       别名与 pin 解析、复杂度、硬过滤、效用打分
internal/cost/         峰谷定价与成本计算
internal/health/       熔断状态机（连续失败/超时/失败率）、半开探测与延迟窗口
internal/quota/        额度快照同步、Redis/内存后端、预扣结算、校准、冷却
internal/limit/        RPM / TPM / 并发限流
internal/cache/        L1 精确缓存、稳定前缀哈希与前缀稳定性跟踪
internal/tasks/        分时段调度的延迟任务队列（memory / redis）
internal/metrics/      Prometheus 指标
internal/agent/        Agent Profile 识别
internal/server/       业务 HTTP 面与请求生命周期
internal/admin/        loopback 管理 API 与审计
internal/webui/        Web 只读看板（会话鉴权、看板接口、内联静态资源）
internal/telemetry/    决策日志、影子对比日志、JSONL 写入
internal/rotate/       日志按大小轮转与按保留期清理
internal/usage/        SQLite 用量明细（异步批量写入与保留期清理）
```

## 已知限制

- token 估算为启发式（CJK 按字、ASCII 按 4 字符），仅用于复杂度与预估值；
  实际计费以响应 usage 为准。
- 未设置 `REDIS_ADDR` 时额度与会话状态走进程内存储，仅适合单进程；重启会丢失在途预扣。
  配置了 Redis 但连接失败时进入 `unavailable` 模式，额度闸门拒绝订阅模型（不盲目放行）。
- 上游额度耗尽类 429 的识别按关键词保守判断，需用真实响应继续校准。
- 额度内订阅模型 `EffectiveCost=0`；实际扣减以官方百分比快照为准，本地只做在途估算与校准。
- `quota.mode` 会出现在 `llmgw status` 与 `/admin/status`：`redis` / `memory` / `unavailable`。
- 冻结前缀依赖上游自动前缀缓存；网关只能保证自己不改写前缀（golden 用例断言），
  客户端自己改写 system 或工具定义时网关只能记录 `prefix_break`，无法阻止。
- 前缀校验用「虚拟 Key + Agent + 首条 user 消息」区分会话：首条消息相同的两个对话会被
  当成同一个，偶发一次误报；首轮请求记为 `first`，没有结论。
- Anthropic `tool_choice` 与 server-side tool 在网关侧吸收并记入 `Absorbed`，不转发上游。
- thinking 块只回传文本、不带真实签名（非 Anthropic 上游无法生成）。
  历史 thinking 的文本会作为 `reasoning_content` 发回上游：DeepSeek / MiniMax 的
  thinking 模式在工具调用后要求上一轮思考原样回传，剥离会直接导致 400。
- Responses 的 reasoning 事件只转发 summary 文本；custom tool 的流式输入在网关侧缓冲后在完成时一次输出。
- Responses 会话状态按 client 隔离；内存实现重启即丢，`previous_response_id` 会明确报错而不是静默重开。
- L1 缓存只缓存非流式成功响应；流式请求不写缓存。缓存命中仍受 RPM/TPM 限流约束。
- 缓存不区分 `temperature > 0`，同一规范化请求会复用上一次响应；需要多样性时用 `X-GW-Cache: off`。
- 影子日志含完整 prompt 与两份输出，是「不记录完整 prompt」的唯一例外；
  已按 `telemetry.log_rotation` 自动轮转与清理（影子日志默认保留 7 天），
  敏感场景仍建议用 `X-GW-Shadow: off` 或 `shadow_store_content: false`。
- 影子调用不写健康状态、不占限流名额，但真实消耗额度与费用；`shadow_max_concurrent`
  只限制并发数，不限制累计花费。
- 影子日志按字段上限截断（prompt 20 万字符、单侧输出 10 万字符），超长 Agent 上下文
  的评审结论会基于截断后的内容。
- 回归脚本的成本取自决策日志（按 `request_id` 关联）；未传 `--decision-log` 时成本列为 0。
- `routing.mode: complexity` 下 `auto` 是否真的落到 light 档取决于模型池：按量 light 档在
  默认权重下常被质量分压过，订阅 light 档因订阅加权更容易胜出。回归报表会提示
  「路由与基线同模型」的用例数。
- 未配置 Redis 时延迟任务队列走进程内存储，重启丢失排队任务；已执行的结果同理会丢。
- 延迟任务不保存认证头，只保存虚拟 Key 名称；回放不经过认证与限流中间件。
  提交时的 RPM 与并发限制已生效，回放不再做 TPM 预检。
- Responses 协议的延迟任务在空闲时段重新解码，`previous_response_id` 按执行时刻的
  会话状态展开；会话已过期时该任务返回 400 并作为结果保存。
- 延迟任务执行结果完整保存在队列后端（含响应体），大响应会占用 Redis 内存。
- 用量库写入是异步的：进程被强杀时最多丢失 250ms 内的记录；队列满（4096 条）时
  新记录被丢弃，可结合决策日志补账。
- SQLite 使用 WAL，运行时同目录会出现 `usage.db-wal` / `usage.db-shm` 文件，属正常现象。
- `request_id` 为主键：同一请求先记成功再记失败时会覆盖，只保留最后一条。
- 缓存命中的记录 `prefix_state` 为空：命中不经过上游，不复用原始请求的前缀结论。
- `payg` 兜底只作用于自动路由的首选模型；固定模型仍按 `pin.on_quota_exhausted`
  的 `fail` / `fallback` 处理，兜底模型也不走按量 Key。
- `payg` 模式下按量调用不占用订阅在途额度，也不计入 `llmgw_quota_remaining_percent`；
  费用体现在成本指标与决策日志。
- 指标带 client 维度后时间序列基数随虚拟 Key 数量增长；建议每个 Agent 一个虚拟 Key，
  不需要的 Key 不要配置。
- 熔断器状态保存在进程内存，重启后清零；多进程部署时各进程独立判定。
- 失败率熔断默认关闭（`health.failure_rate_threshold: 0`）：它会放大间歇性错误、
  把流量提前切走，属于路由行为变化，需要观察明确后再开启。
- 半开状态只放行一个探测请求，其余请求走兜底链；探测请求本身可能失败并让渠道重新熔断，
  这是预期行为，不是故障放大。

## 许可证

[MIT](LICENSE)
