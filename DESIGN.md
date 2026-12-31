# 大模型网关（LLM Gateway）设计文档

| 项目 | 内容 |
|---|---|
| 状态 | v0.5 已按补充确认修订；待 M0 事实校准后进入实现 |
| 版本 | v0.5 / 2026-12-07 |
| 技术栈 | Go 1.23+ / Redis / YAML 配置 / 单进程部署 |
| 已确认决策 | ① 先落设计文档再编码 ② 单进程 + Redis + YAML ③ 第一阶段兼容 OpenAI Chat Completions、Anthropic Messages、OpenAI Responses API 三套协议 ④ 额度改为「官方余量百分比闸门 + 在途估算 + 在线校准」三层 ⑤ P0 阶段 `auto` 默认等价 `auto:strong`（`auto:cheap` 例外，走 light 档），影子数据达标后再放开复杂度路由 ⑥ Agent 落地优先级：Claude Code > Codex > WorkBuddy > 其他 ⑦ 不做 Web UI，全部设置为单二进制 `llmgw` 的 CLI 子命令，经 loopback 管理 API 生效 ⑧ 支持 `provider/model` 形式固定指定某个厂商的某个模型，可按请求、按 Agent、按虚拟 Key 或全局锁定 ⑨ 固定模型额度耗尽默认 fail，切回 auto 或 unpin 后才由路由改选仍有额度的模型 ⑩ 全局 pin 默认不接管 `auto:cheap`，后台小任务保留 light 档 ⑪ 管理 API 默认监听 `127.0.0.1:10008` ⑫ 不做 admin token 轮换命令，token 优先读 `GW_ADMIN_TOKEN`，其次读 `~/.llmgw/admin-token`（serve 首次启动自动生成并落盘），更换时删文件或改环境变量并重启 |

---

## 0. 摘要

网关对业务侧与 Agent 客户端呈现为一个「会自动选模型的模型服务」：客户端只改 `base_url` 并把 `model` 设为 `auto`（Agent 沿用自带模型名时由网关做别名解析），网关按请求的复杂度、当前订阅额度、厂商分时价格与缓存命中情况，在 MiniMax 与 DeepSeek 的模型池里选出成本最低且质量达标的模型，并以**与原请求相同的协议**返回结果。

五个核心决策逻辑：

1. **P0 质量优先**：P0 阶段 `auto` 等价 `auto:strong`，只在 `tier=strong` 的模型（`MiniMax-M4` / `deepseek-v4-pro`）里选；复杂度分档只写日志，不参与选型。
2. **复杂度路由（待影子数据解锁）**：C2 硬约束为 `tier=strong` 且质量分达标；C0/C1 才允许 `deepseek-flash` / `MiniMax-M3.1-Flash`。
3. **订阅额度优先**：MiniMax 订阅额度内有效边际成本记为 0 并叠加订阅权重，自然排在按量付费的 DeepSeek 之前；额度按「官方余量百分比闸门 + 在途估算 + 在线校准」管理（§6），闸门不过则从候选集硬过滤，自动回落到 DeepSeek。
4. **主流 Agent 即插即用**：Claude Code、Codex、WorkBuddy、MiniMax Code 及 Cline / Cursor / OpenCode / Qwen Code 等，只需把自定义 `base_url` 指向网关；模型名硬编码、认证头差异、专有端点由 Agent 兼容层吸收（§4.7~§4.13）。
5. **按官方兼容指南实现**：Claude Code 的端点、透传头、完整流式事件序列、错误体原样转发等要求，以 Anthropic 官方《Claude Code gateway compatibility guide》为准（§4.11）。

管理面不提供 Web UI：路由模式、模型启停、固定模型、额度校准、决策查询等全部通过单二进制 `llmgw` 的 CLI 子命令，经 loopback 管理 API 校验后原子生效，并写审计日志（§10）。客户端可用 `model=<provider>/<model-id>` 或 `X-GW-Model` 头固定调用某厂商的某个模型；也可用 CLI 做全局或按 Agent 的持久固定（§5.7）。

---

## 1. 需求与边界

### 1.1 目标

- 业务侧零改动接入，支持三种主流客户端协议，含流式（SSE）。
- **兼容国际国内主流 Coding Agent**：Claude Code、Codex、WorkBuddy、MiniMax Code，以及所有支持自定义 `base_url` 的 OpenAI / Anthropic 兼容 Agent；不要求修改 Agent 本身。
- 按请求粒度自动路由，决策**可解释、可回放、可热调参**。
- 精确感知订阅额度（5 小时窗口的剩余百分比与重置时间），额度内优先消耗，耗尽自动切换。
- 在保证质量的前提下降低 token 消耗与账单成本，成本可归因、可度量。
- 高可用：健康检查、熔断、首包超时、有序 failover、客户端取消联动。
- **管理操作零 Web 依赖**：启动、自检、配置切换、模型启停、固定模型、额度校准、决策查询都由 CLI 完成，适合个人主机与远程 SSH 场景。
- **固定模型**：可把某厂商的某个模型固定为全局、按 Agent、按虚拟 Key 或单次请求的目标，显式绕过自动路由，且失败语义明确、不静默降级。

### 1.2 定位与边界（2026-12-08 确认，作为本项目的正式取舍）

**一句话定位**：llmgw 是**个人与小团队自用**的大模型路由网关。单进程部署、CLI + loopback
管理面，靠「订阅额度感知 + 峰谷价格 + 复杂度选模」把大模型账单压下来，同时保证 Agent
客户端零改动接入。

**部署形态（写死，不做多副本）**：

```
llmgw 单进程  +  Redis 单实例  +  本机文件系统
```

- **llmgw 永远是单进程**。限流滑动窗口（`internal/limit/limiter.go`）与熔断状态
  （`internal/health/registry.go`）都在进程内存，多副本时各进程独立判定。
  **本项目不做多副本 Redis 化**——除非出现「开始有别人依赖这个网关」的信号。
  注意：Redis 是**存储后端**而非进程编排，多副本时它解决的是共享状态，
  不解决「每个副本都有一套限流窗口」的问题。
- **Redis 是「推荐依赖」，不是「启动依赖」**（2026-12-09 修正，实测依据见下）。未设置
  `REDIS_ADDR` 时网关用进程内存储启动，`quota.mode` 为 `memory`，功能完整：
  额度预扣、响应会话、缓存、延迟任务都在进程内工作。
  三种模式的差别是**持久性与跨重启**，不是可用性：

  | 模式 | 触发条件 | 后果 |
  |---|---|---|
  | `redis` | 设了 `REDIS_ADDR` 且连得上 | 额度在途预扣、会话状态、缓存、延迟任务都持久化，重启不丢 |
  | `memory` | 没设 `REDIS_ADDR` | 同上，但都存在进程内存里，**重启即丢**（在途预扣、排队任务、会话） |
  | `unavailable` | 设了 `REDIS_ADDR` 但**连不上** | **额度闸门拒绝所有订阅模型**，流量全部退化成按量计费 |

  只有第三种才是花钱的场景，而且它只在「配了 Redis 却连不上」时发生。
  规避方式二选一：要么修好 Redis，要么**不配 `REDIS_ADDR`** 让它走 `memory`。
  绝不配 Redis 是更安全的默认——它不会因为一个外部进程挂掉就导致额度失效。
  配了 Redis 的收益只是跨重启保留状态。
- **数据留在本机**。配置、日志、SQLite 用量库都在本机目录，密钥只从环境变量读取。

**够用的规模**（实测依据：2026-12-08 决策日志，最忙一分钟 34 个请求）：

| 场景 | 结论 |
|---|---|
| 个人单机，1 到 4 个 Agent 并发 | 够用，余量两到三倍（`global.concurrent: 64`） |
| 家庭多台设备共用一台主机 | 够用，每设备一个虚拟 Key 即可（`client` 维度隔离） |
| 3 到 5 人小团队共享 | 够用（仍是单进程），需要 Key 命名规范、每 Key 预算、审计可查 |
| 24x7 无人值守 | 够用，systemd 自动重启 + 日志轮转 |
| 横向扩容 / 多副本 | **不够**，需限流与熔断 Redis 化；触发条件是「有外部依赖者」 |
| 公网直接暴露 | **不覆盖**，属于安全模型变更，需要反代 + TLS + 认证，见下 |

**明确不做**（本项目定位之外，写入文档以免反复讨论）：

- 多副本、集群、水平扩容；Kubernetes CRD 控制面、Helm chart、Wasm 插件体系
  （属 Higress / Envoy AI Gateway 定位）。
- 管理面远程化：TLS、RBAC、OIDC/SSO。管理 API 强制绑回环
  （`internal/config/validate.go` 校验），需要远程访问时**走 SSH 隧道或反向代理**，
  不在网关内实现。
- 虚拟 Key 的哈希入库：能读到进程内存的攻击者也能读到 `data/` 下的
  文件，存哈希换不来实际安全收益。Key 的价值是**归因与限流**，不是认证强度。
  替代做法是「每人一个 Key + 每 Key 预算上限」。（管理端/CLI 创建的托管 Key 同样以明文存
  0600 文件 `server.key_file`；过期与撤销可用，见 §4.10。）
- 多租户充值 / 兑换码 / 计费商城（属 One API、New API 定位）。
- 训练复杂度分类器（先用规则 + 影子流量积累数据）。
- 面向公网的多租户 Web 后台：本地**只读**看板已提供（§10.8），但面向公网的账号体系、权限、告警不在本项目定位内。
- 链路追踪（OpenTelemetry）、灰度分流与 A/B、请求/响应钩子（guardrails）、
  embeddings / rerank / images / audio / batch 等无路由语义的协议扩展。

### 1.3 关键事实（2026-12 查证，直接决定架构）

| 事实 | 对设计的影响 |
|---|---|
| `deepseek-v4-pro`、`deepseek-flash`（V4.1-Flash）、`MiniMax-M4`、`MiniMax-M3.1-Flash` 均提供 OpenAI 兼容接口 | **上游协议固定为 Chat Completions**，只需一套上游适配器，三套入站协议统一转换为内部表示 |
| DeepSeek 纯按量计费，分「高峰 / 空闲」时段价，**缓存命中价也分峰谷**（flash 命中 0.04 / 0.02 元、未命中 2 / 1 元；pro 命中 0.30 / 0.15 元、未命中 9 / 4.5 元；输出 flash 8 / 4、pro 27 / 13.5，均为每百万 token）。高峰为北京时间工作日 9:00–12:00、14:00–18:00，不含法定节假日。两模型均 1M 上下文、最大输出 384K；flash 支持图像理解，pro 不支持 | 成本模型必须带时段与缓存命中维度，`cache_hit` 也要拆峰谷；「稳定前缀」是投入产出比最高的降本手段；能力匹配必须按 vision 过滤 |
| DeepSeek 与 MiniMax 的 OpenAI 兼容端点都是**自动前缀缓存**，不接受 `cache_control` 标记 | 前缀是否逐字稳定是唯一可控变量（§7）；`cache_control` 无法映射到上游，只能在 IR 保真并记日志。v0.1 中「断言 `cache_control` 到达上游」的要求作废 |
| MiniMax 现行 M Plan 为 5 小时 + 7 天两个**滚动窗口**（均从首次使用起算），M4 只消耗周额度、M3.1 Flash 同时消耗两者；官方 FAQ 提供余量查询接口 `GET https://www.minimax.cn/v1/token_plan/remains`（Bearer 订阅 Key）与 `mmx quota` 命令 | M Plan 的窗口规则与本账号不同（本账号是旧 Token Plan，见下一行）；余量接口是两套套餐共用的，额度管理以官方百分比为闸门（§6.2） |
| 本项目账号为**旧 Token Plan Max 月度会员**（已停售，保持自动续费可原价续订）。M0 实测：`remains` 接口可用；文本模型共用「通用」5 小时窗口（按整点对齐，实测 15:00 至 20:00 北京时间），接口只给整数剩余百分比；周窗口为自然周（周一 00:00 起）且无限制；M3.1 Flash 每 5 小时约 150M token，M4 只有十几 M token | 额度闸门改为官方百分比，窗口上限不能写成固定 token 数，窗口边界取接口的 `start_time` / `end_time`；消耗速率按模型在线校准（§6）；订阅 Key 与按量 Key 分开配置 |
| MiniMax-M4 支持 1M 上下文（用户确认）；thinking 常开，`reasoning_effort` 支持 low / medium / high / xhigh / max | `context_limit: 1000000`；`GenParams.ReasoningEffort` 档位扩展到 max |
| Codex CLI 自 0.95 起只支持 `wire_api=responses`（0.94 及以前保留 `chat` 但已弃用） | Responses API 是 P0 必做项，不能降级为 chat |
| Claude Code 官方《gateway compatibility guide》规定了端点、必须透传的头、完整流式事件序列、`ping` 事件、错误体原样转发、模型发现超时等要求 | Agent 兼容层按官方指南实现，见 §4.11；官方同时声明不支持通过网关把 Claude Code 路由到非 Claude 模型（可用但不受官方支持） |

> 所有价格、型号、额度均为配置数据。DeepSeek 价格已与官方定价页核对一致（2026-12-07）；MiniMax 额度数值与 `max_output` 等仍待 M0 校准。

---

## 2. 业界方案调研与借鉴

| 项目 | 语言 / 定位 | 本设计借鉴 |
|---|---|---|
| [Bifrost](https://github.com/maximhq/bifrost) | Go，单二进制高性能 AI Gateway | **主骨架**：OpenAI 兼容入口、复杂度识别路由、按预算切换、自动 failover、语义缓存、Virtual Key、可解释决策 |
| [One API](https://github.com/songquanpeng/one-api) / [New API](https://github.com/QuantumNous/new-api) | Go，渠道 + 令牌 + 额度分发 | Channel / Ability 模型、配额预扣与结算、模型映射、渠道健康检测与权重、分组倍率 |
| [RouteLLM](https://arxiv.org/abs/2406.18665)（LMSYS，ICLR 2025） | 强弱模型路由算法 | 复杂度阈值 `α`、规则→分类器渐进路线、**只调用一次模型不做多答案择优**。论文数据：MT-Bench 上 GPT-4 对 Mixtral，成本削减 85%、保持 95% 质量，强模型调用占 14%（数据增强后）或 26%；MMLU 成本削减 45%、GSM8K 35%；2026 年有独立复现只测到约 31.7%。结论：收益高度依赖任务类型，编程 Agent 流量不可照搬（§8） |
| [Higress AI 网关](https://higress.ai) / Envoy AI Gateway（现 Agent Router） | 云原生网关 | 请求链路顺序、SSE 首包超时触发被动健康检测 + fallback、Token 级限流、流式零缓冲透传 |
| [GPTCache](https://github.com/zilliztech/GPTCache) 及语义缓存实践 | 语义缓存 | 三层缓存 L1 精确哈希 → L2 语义 → L3 厂商前缀缓存；阈值按场景分档（代码类 ≥0.90） |
| [LiteLLM](https://github.com/BerriAI/litellm) | Python，多 Provider 事实标准 | 统一字段口径与各家 `usage` 字段差异清单 |
| [Magpie](https://usemagpie.co/zh) / Router One / FreeLLMAPI | **本地 Agent 网关**，同时讲 Chat / Responses / Messages / Gemini 并在其间互译，接管 29+ 终端 Agent | **Agent 兼容层的直接参照**：一个入口多协议、按 Agent 读写各自配置、动态生成模型目录、`127.0.0.1` 本机网关形态；印证「三协议 + 统一 IR」的架构方向 |
| Claude Code / Codex CLI / MiniMax 官方接入文档 | 客户端事实标准 | Agent 层需吸收的模型名硬编码、`x-api-key` / Bearer 双认证、`count_tokens`、`cache_control`、`wire_api=responses`、root 与 `/v1` 两种 base_url 形状（详见 §4.12）。其中 Claude Code 以官方《gateway compatibility guide》为权威依据 |

**选型结论**：自研轻量网关，不直接二次开发 One API（它是「分发/计费」定位，路由是配角），也不引入 Higress 全家桶（K8s 前置过重）。按 Bifrost 的「Gateway」骨架 + One API 的配额模型 + RouteLLM 的路由算法组合，用 Go 单进程实现；协议层按 Magpie 的思路做成「一个入口、多协议、统一 IR」，并额外叠加本项目的成本/额度感知路由。

---

## 3. 总体架构

### 3.1 分层视图

```mermaid
flowchart TB
    C["业务应用 / SDK / Agents<br/>model=auto"] --> P["协议层 + Agent 兼容层<br/>Chat Completions / Messages / Responses"]
    P --> IR["统一内部表示 IR<br/>Request / Event / Usage"]
    IR --> A["接入准入<br/>认证 · 限流 · L1 缓存"]
    A --> R["路由引擎<br/>特征 → 复杂度 → 候选过滤 → 效用打分"]
    R --> E["执行层<br/>Provider 适配器 · 熔断 · failover"]
    E --> U["上游厂商<br/>DeepSeek / MiniMax / 其他"]
    U --> S["结算层<br/>token · 成本 · 额度回写 · 决策日志"]
    S --> P
    Q[("Redis<br/>配额 / 限流 / 缓存 / Responses 会话")] -.-> A
    Q -.-> R
    Q -.-> S
    Y["config.yaml ⊕ overrides.yaml<br/>热加载快照"] -.-> R
    M["Prometheus / JSON 日志"] -.-> S
    CLI["llmgw CLI<br/>status · config · model pin · quota"] --> ADM["管理 API<br/>loopback + admin token"]
    ADM --> Y
    ADM --> R
    ADM --> S
```

### 3.2 请求生命周期（顺序不可颠倒）

| # | 阶段 | 关键动作 |
|---|---|---|
| 1 | 协议解码 | 识别端点 → 转为 IR Request；解析扩展头与逃生舱 |
| 2 | 准入 | 虚拟 Key 校验、按「请求模型」维度的 RPM/TPM 限流（实际模型维度的限流在结算阶段回写，见 §4.14）、L1 精确缓存查询（命中直接返回，不消耗推理） |
| 3 | 特征提取 | 估算 prompt token、轮数、工具、多步关键词、时段、质量档位 |
| 4 | 路由决策 | 命中固定模型（pin）时跳过分档与打分，直接校验能力 / 额度；否则复杂度分档 → 硬过滤 → 效用打分 → 生成 Decision + fallback 链（§5.7） |
| 5 | 额度预扣 | 对选中模型的订阅窗口执行 `Reserve`；失败则顺延 fallback 链 |
| 6 | 上游执行 | IR → Chat Completions 请求；`context` 贯穿；SSE 逐 chunk 透传；首包超时监控 |
| 7 | 流式编码 | IR Event → 原协议事件流；客户端断开立即取消上游 |
| 8 | 结算 | 按 `usage` 修正额度、计算成本、写决策日志、更新健康指标、按「实际模型」维度回写限流计数 |

> 缓存必须排在 Prompt 处理与路由之前；限流与额度结算排在响应之后；SSE 必须逐 chunk 透传，整包缓冲会让首 token 延迟翻倍。

### 3.3 进程内依赖

- **Redis**：配额窗口原子计数、限流滑动窗口、L1/L2 缓存索引、Responses API 会话状态。单进程但配额逻辑仍走 Lua 原子操作，为将来多实例留好接口。
- **config.yaml + overrides.yaml**：模型池、定价、额度窗口、路由权重、协议开关；有效配置 = 基线 ⊕ CLI 覆盖。支持 `SIGHUP` / fsnotify / CLI 热加载，`atomic.Pointer[Config]` 整体替换。
- **管理 API / CLI**：独立 loopback 监听，admin token 鉴权；所有运行时变更经同一套校验与审计，见 §10。
- **决策日志**：JSON Lines 写本地文件 + Prometheus 指标；用量明细可选落 SQLite（`modernc.org/sqlite`，纯 Go 无 CGO）。已实现（2026-12-08）：`telemetry.usage_db` 非空时异步复制决策记录到 `usage_records` 表，WAL + 单写连接，250ms 或 100 条批量提交；队列满丢弃不阻塞请求；`usage_retention` 控制保留期（0 = 永久）。JSONL 仍是主记录，SQLite 仅用于对账与多维查询。

---

## 4. 协议层设计（三协议兼容）

### 4.1 设计原则：一套 IR，两套编解码方向

三套客户端协议的差异集中在「请求形状」「流式事件」「usage 字段名」。网关内部**只存在一种 IR**，因此：

- **入站**：3 个 Decoder（Chat / Messages / Responses）→ IR Request。
- **出站**：3 个 Encoder，按「入站协议」对称返回（Chat 请求回 Chat 响应，Messages 请求回 Messages 事件流）。
- **上游**：固定只发 OpenAI Chat Completions（DeepSeek / MiniMax 原生兼容），Provider 适配器只做少量字段映射。将来接 Anthropic 原生上游时，只需再加一个 Provider 适配器，不动路由与 IR。

这样三协议兼容的成本收敛在编解码层，不扩散到路由、额度、成本、日志。

### 4.2 端点矩阵

| 端点 | 方法 | 入站协议 | 出站协议 | 备注 |
|---|---|---|---|---|
| `/v1/chat/completions` | POST | OpenAI Chat Completions | 同协议 | 主链路，含 `stream`；OpenAI 兼容 Agent 的 base_url 带 `/v1` |
| `/v1/messages` | POST | Anthropic Messages | 同协议 | Claude Code / MiniMax Code；校验 `anthropic-version`，兼容 `?beta=true` |
| `/v1/messages/count_tokens` | POST | Anthropic Messages | 同协议 | **Agent 专有（官方标注为可选端点）**：本地估算 token，不调上游、不计费、不扣额度；缺失时 Claude Code 会退化为按字符估算 |
| `/v1/responses` | POST | OpenAI Responses API | 同协议 | Codex CLI；需处理 `previous_response_id` 状态 |
| `/v1/models` | GET | OpenAI 风格 | 同协议 | 列出 `auto`、模型池**及全部别名**（Codex / Claude Code 会做模型发现）。Claude Code 以 `?limit=1000` 请求、3 秒超时、任何重定向都视为失败；条目需含 `id`，可选 `display_name` / `description` |
| `/v1/tasks/{id}` | GET | 网关自有 | JSON | 分时段调度的结果轮询（§7.2）：排队中返回 202，完成后回放原协议的响应体与 `X-GW-*` 头；任务按 client 隔离 |
| `/admin/status` | GET | 管理 API | JSON | 版本、路由模式、各作用域 pin、额度、熔断、在途（§10.5） |
| `/admin/config` | GET/PUT/POST | 管理 API | JSON | 读有效配置 / 写运行时覆盖 / 重新加载（§10.5） |
| `/admin/models` | GET/POST | 管理 API | JSON | 模型池、启停、能力与定价元数据 |
| `/admin/pin` | GET/PUT/DELETE | 管理 API | JSON | 全局 / 按 Agent / 按虚拟 Key 的固定模型（§5.7） |
| `/admin/quota` | GET/PUT/POST | 管理 API | JSON | 查看、手动校准、清除冷却 |
| `/admin/agents` | GET | 管理 API | JSON | 各 Agent Profile 的识别统计与接入片段生成 |
| `/admin/decisions` | GET | 管理 API | JSON | 决策日志尾部查询 |
| `/admin/usage/summary` | GET | 管理 API | JSON | 按模型 / 厂商 / 客户端 / Agent 汇总时间窗用量 |
| `/admin/usage/series` | GET | 管理 API | JSON | 按时间分桶的用量序列，供趋势图使用 |
| `/healthz` | GET | 公开 | JSON | 存活与上游健康摘要 |
| `/api/hello` | HEAD | 内部 | 空响应 | Claude Code 的连接预热探测（best-effort），直接返回 200，不参与认证与限流 |

> **监听面分离**：`/v1/*` 与 `/api/hello` 在 `server.addr` 上对外服务；`/admin/*` 只注册在 `admin.addr`（默认 `127.0.0.1:10008`），必须绑定回环并校验 admin token，**不**出现在业务端口。管理 API 的完整契约与 CLI 命令见 §10。

> **base_url 形状差异（最高频的接入故障）**：Claude Code / MiniMax Code 走 Anthropic 协议，客户端会自行拼接 `/v1/messages`，因此 `ANTHROPIC_BASE_URL` 必须是**裸 origin**（如 `http://127.0.0.1:10007`）；Codex、Cline、OpenCode、WorkBuddy 等 OpenAI 兼容客户端的 base_url 必须**带 `/v1`**。网关在同一端口同时提供两类路径，不做路径重写，避免 `/v1/v1/messages` 式 404。

> **WorkBuddy 的容错路径**：其界面明示「仅支持 OpenAI 兼容协议 API」，按 OpenAI 惯例填 `http://127.0.0.1:10007/v1`。但部分桌面客户端把 base_url 当作裸 origin、自行拼 `chat/completions`（不带 `v1`），因此网关额外注册 `POST /chat/completions` 作为 `/v1/chat/completions` 的**并列别名**——两条精确路径指向同一 handler，**不做前缀重写**，所以不会破坏 Anthropic 裸 origin 语义，也不会掩盖 `/v1/v1/...` 这类真实配置错误。启动自检同时打印两种示例地址。

> **认证头差异**：`ANTHROPIC_AUTH_TOKEN` 发 `Authorization: Bearer`，`ANTHROPIC_API_KEY` / Anthropic SDK 发 `x-api-key`，`apiKeyHelper` 两者都发。网关统一归一化（§4.10）。

### 4.3 统一内部表示（Go 契约）

```go
package ir

type Role string
const (RoleSystem Role = "system"; RoleUser Role = "user"; RoleAssistant Role = "assistant"; RoleTool Role = "tool")

type CacheControl struct {
    Type string `json:"type"`           // "ephemeral"
    TTL  string `json:"ttl,omitempty"`  // "5m" | "1h"
}

type Part struct {
    Kind       string // text | image | thinking | tool_use | tool_result
    Text       string
    MediaType  string
    Data       []byte
    ToolCallID string
    ToolName   string
    Input      json.RawMessage
    Output     json.RawMessage
    Signature  string        // thinking 块的签名；转 Chat Completions 时不转发（上游无法验证）。思考文本作为 reasoning_content 回传（§4.11）
    CacheControl *CacheControl // Anthropic prompt caching 标记：IR 保真并记日志；上游为自动前缀缓存，不转发（§4.11）
}

type Message struct { Role Role; Parts []Part; Name string }

type Tool struct {
    Name, Description string
    Parameters        json.RawMessage // JSON Schema
}

type GenParams struct {
    Temperature     *float64
    TopP            *float64
    MaxOutputTokens int
    ReasoningEffort string // "" | low | medium | high | xhigh | max；来源：reasoning_effort / output_config.effort / thinking 档位
    ThinkingType    string // "" | enabled | adaptive（Claude Code 对未知模型名会发 adaptive）
    ThinkingBudget  int    // Anthropic thinking.budget_tokens
    StopSequences   []string
    JSONMode        bool
}

type Request struct {
    RequestID    string
    Protocol     string // chat | messages | responses
    AgentProfile string // claude-code | codex | minimax-code | workbuddy | openai-generic | ""
    ClientModel  string // Agent 原始模型名，响应中原样回写
    Model        string // 别名解析后：auto | auto:cheap | auto:strong | provider/model | 内部模型 ID
    Pin          *Pin   // 非 nil 表示固定模型，跳过复杂度评分与效用打分（§5.7）
    System       []Part
    Messages     []Message
    Tools        []Tool
    Params       GenParams
    Stream       bool
    Beta         bool   // /v1/messages?beta=true
    Hints        Hints  // 扩展头 / ANTHROPIC_CUSTOM_HEADERS 归一化结果
    Absorbed     []string // 被兼容层吸收或剥离的字段/特性名（如 thinking.adaptive、context_management、defer_loading），写入决策日志
    RawProtocol  any    // 原请求原文：未知字段不得静默丢弃，先经 §4.11 吸收规则，再决定是否透传
}

type Hints struct {
    Quality     string  // high | balanced | cheap
    MaxCost     float64 // 元，0 = 不限
    CacheOff    bool
    Deferrable  bool
    Trace       bool
}

type Pin struct {
    Provider string // 厂商名：deepseek | minimax
    Model    string // 模型 ID：deepseek-v4-pro | MiniMax-M4
    Source   string // header | request | alias | agent | client | global
}

type Usage struct {
    InputTokens, OutputTokens, CacheReadTokens, CacheWriteTokens int
    TotalTokens int
}

type Event struct {
    Kind       string // start | text_delta | thinking_delta | tool_call_delta | usage | ping | done | error
    Text       string
    ToolCallID string
    ToolName   string
    ArgsDelta  string
    Usage      *Usage
    FinishReason string
    Err        error
}

type Response struct {
    Messages     []Message
    Usage        Usage
    FinishReason string
    Model        string
}
```

### 4.4 字段映射表

**Chat Completions → IR**

| 外部字段 | IR |
|---|---|
| `messages[].role=system/developer` | `System` |
| `messages[].content` (string / parts) | `Message.Parts`（text / image_url） |
| `tools`, `tool_calls`, `tool` role | `Tools` / `Part{Kind:tool_use|tool_result}` |
| `temperature`, `top_p`, `max_tokens`, `stop`, `response_format` | `GenParams` |
| `reasoning_effort`（各家扩展） | `GenParams.ReasoningEffort` |
| `stream`, `stream_options.include_usage` | `Stream` + 强制携带 usage |

**Anthropic Messages → IR**

| 外部字段 | IR |
|---|---|
| 顶层 `system`（string / blocks） | `System` |
| `messages[].content` blocks: `text` / `image` / `tool_use` / `tool_result` / `thinking` | `Message.Parts` |
| `tools[].input_schema` | `Tool.Parameters` |
| `max_tokens`（必填） | `GenParams.MaxOutputTokens` |
| `thinking: {type, budget_tokens}` | `GenParams.ReasoningEffort` + `Part{Kind:thinking}` |
| `stop_sequences` | `GenParams.StopSequences` |
| `stop_reason` ↔ `finish_reason` | 出站时反向映射（end_turn / tool_use / max_tokens） |

**Responses API → IR**

| 外部字段 | IR |
|---|---|
| `instructions` | `System` |
| `input`（string / item[]：`message`、`function_call`、`function_call_output`） | `Messages` / `Part{Kind:tool_*}` |
| `tools`（含 `function`） | `Tools` |
| `reasoning.effort` / `max_output_tokens` / `temperature` | `GenParams` |
| `previous_response_id` | **展开历史**（见 4.6） |
| `store: false` | 不写会话状态 |
| output items / `output_text` | `Response.Messages` |
| `usage.input_tokens` / `output_tokens` / `input_tokens_details.cached_tokens` | `Usage` |

### 4.5 流式事件映射

| IR Event | Chat Completions | Anthropic Messages | Responses API |
|---|---|---|---|
| `start` | 首个 `chat.completion.chunk` | `message_start` | `response.created` + `response.in_progress` + `response.output_item.added` + `response.content_part.added` |
| `text_delta` | `choices[0].delta.content` | `content_block_delta{text_delta}` | `response.output_text.delta` |
| `thinking_delta` | `delta.reasoning_content`（厂商扩展） | `content_block_delta{thinking_delta}` | `response.reasoning_text.delta` / `response.reasoning_summary_text.delta`（以 Codex 实际解析为准） |
| `tool_call_delta` | `delta.tool_calls[]` | `content_block_start` + `content_block_delta{input_json_delta}` + `content_block_stop` | `response.function_call_arguments.delta` |
| `usage` | 末 chunk 的 `usage` | `message_delta.usage` | `response.completed.usage` |
| `ping` | 上游注释行 `:` 原样透传 | `event: ping` | 注释行 `:` |
| `done` | `finish_reason` + `[DONE]` | `message_delta` + `message_stop` | `response.output_text.done` + `response.content_part.done` + `response.output_item.done` + `response.completed` |
| `error` | SSE error 对象 | `error` 事件 | `response.failed` / `error` 事件 |

> **官方兼容指南的硬性要求**：流式响应必须按顺序发完整个事件序列，直到最后的 `message_delta` 与 `message_stop`；若在某个 content block 开始之后、最终 `message_delta` 之前干净地结束，Claude Code 会把这次响应当作连接被丢弃。长时间思考期间，上游的 SSE `ping` 事件可能是流上唯一的字节，网关不得剥离或缓冲，否则会触发 Claude Code 的流式空闲看门狗。Responses API 的事件名以 Codex 实际解析为准，M3 联调时抓包核对。

> 三套协议都要求流式结束时拿到 usage。网关统一在上游请求注入 `stream_options.include_usage=true`；若上游不返回，则本地按 tokenizer 估算并标记 `usage_estimated=true`，成本统计按估算口径记录。

### 4.6 Responses API 的有状态语义

Responses API 原生由服务端维护会话（`previous_response_id`），而 DeepSeek / MiniMax 的 Chat Completions 是无状态的。网关处理策略：

1. 每次成功响应生成 `resp_<id>`，把**展开后的 messages + 本次输出**写入 Redis（`gateway:resp:{clientID}:<id>`，TTL 可配，默认 30 天），并在 `usage` 上累计会话 token。
2. 收到 `previous_response_id` 时，从 Redis 取出历史，拼到本次 `input` 之前，再走正常路由。
3. `store: false` 时不写状态；找不到 `previous_response_id` 时返回明确错误，不静默丢弃。
4. 会话历史参与复杂度评分与上下文裁剪，避免长会话把 C2 任务误判为轻量任务。
5. 只持久化「展开后的 input items + 本次 output items」，**不持久化 `instructions`**：Responses API 语义下 `previous_response_id` 不继承上一轮的 `instructions`，网关继承会悄悄改变系统提示。
6. Codex 默认以 `store: false` 搭配 `include: ["reasoning.encrypted_content"]` 发送（M3 抓包确认）：此时网关不存状态，Codex 每轮自带全量历史，网关退化为纯协议翻译。`reasoning` item 的 `encrypted_content` 无法由非 OpenAI 上游复现，入站丢弃、出站不生成。
7. custom tool（`custom_tool_call` / `custom_tool_call_output`，如 Codex 的 `apply_patch` 自由文本或 grammar 工具）映射为普通 function（合成「单个自由文本参数」的 JSON Schema），响应时还原为 custom tool 输出。
8. 同一 `previous_response_id` 的并发请求按独立分支处理，各自生成新的 `resp_<id>`，互不覆盖，日志标记 `forked=true`。

> 这是三协议里唯一需要网关自持状态的部分，也是 P0 的重点风险项，需在测试中覆盖「多轮 + 工具调用 + 客户端中途断开 + 同一会话并发」。Redis 丢失会话时返回明确错误，不静默重开新会话。

### 4.7 为什么需要独立的 Agent 兼容层

支持 Agent 不等于「多开几个端点」。Agent 客户端与裸 SDK 的行为差异是结构性的：

| 差异维度 | 裸 SDK | Coding Agent | 网关对策 |
|---|---|---|---|
| 协议 | 业务自选 | 各 Agent **固定一种**且不互通 | 三协议 Decoder/Encoder（§4.1） |
| 模型名 | 业务指定 `auto` | **硬编码** `claude-sonnet-4-6`、`MiniMax-M4[1m]`、`gpt-5-codex` | 模型别名 + 未知名兜底路由（§4.9） |
| 认证 | `Authorization: Bearer` | Bearer / `x-api-key` / `apiKeyHelper` 双发 | 认证头归一化（§4.10） |
| 专有端点 | 无 | `count_tokens`、`?beta=true`、`/v1/models` 发现 | 补齐端点（§4.11） |
| base_url 形状 | 带 `/v1` | Claude Code **必须裸 origin**，OpenAI 系必须带 `/v1` | 双形状并存，不重写路径（§4.2） |
| 专有字段 | 少 | `cache_control`、`thinking`、`tool_use`、1M 上下文，以及 Claude Code 的预发布字段（adaptive thinking、`context_management`、`defer_loading` 等） | IR 保真 + 吸收规则（§4.3 / §4.11） |
| 重试与中断 | 业务控制 | Agent 自带重试、每轮重发全量对话、用户随时 Esc | 幂等、取消联动、成本口径（§4.13 / §12） |

因此协议层之上增加一层 **Agent Profile**：把「这个请求来自哪个客户端、它认为模型叫什么、它期待什么端点和字段」在协议解码之前识别出来，注入 IR，后续路由、额度、成本、日志全部基于 IR 工作，不因新增 Agent 而改动。

### 4.8 Agent Profile 抽象（Go 契约）

```go
package agent

type Features struct {
    CountTokens, Beta, Thinking, CacheControl, ToolUse bool
    ModelDiscovery, StreamRequired, PreviousResponseID bool
    LongContext bool
}

type Profile struct {
    Name         string            // claude-code | codex | workbuddy | minimax-code | openai-generic | anthropic-generic
    Protocol     string            // messages | responses | chat
    AuthHeaders  []string          // 识别优先级，如 ["x-api-key","authorization"]
    BaseURLHint  string            // "origin" | "v1"，用于生成接入文档与启动自检
    ModelAliases map[string]string // 客户端硬编码名 → 内部模型 / 档位
    Pin          string            // "<provider>/<model>"：该 Agent 的固定模型，空表示不固定（§5.7）
    Features     Features
    DefaultHints ir.Hints          // 该 Agent 的默认路由偏好
}

func Identify(r *http.Request) *Profile // 按 path + header 组合识别，未命中回落 generic
```

`Identify` 在协议解码之前执行，结果挂到 `ir.Request.AgentProfile`。识别依据优先级：`/v1/messages*` → Anthropic 系（再由 `anthropic-beta` / User-Agent 细分 Claude Code 与 MiniMax Code）；`/v1/responses` → Codex；`/v1/chat/completions` → OpenAI 系；显式 `X-GW-Agent` 头可覆盖识别结果，便于调试与自定义 Agent 接入。

WorkBuddy 已确认走 OpenAI 兼容 Chat Completions，与 Cline / OpenCode 同落 `/v1/chat/completions`，仅靠 `X-GW-Agent: workbuddy`（或 User-Agent）细分 Profile，用于归因与默认 Hints。**识别失败不影响请求正确性**：回落 `openai-generic` 仍能完整服务，这是 OpenAI 兼容客户端相比 Anthropic 系最省事的地方。

### 4.9 模型别名与 `/v1/models`（Agent 接入第一道坎）

Agent 会发送它自己认定的模型名，网关**不能**返回 404。解析顺序：

1. `X-GW-Model: <provider>/<model-id>` 头 → 请求级固定模型，优先级最高（§5.7）。
2. `model` 为 `<provider>/<model-id>`（如 `deepseek/deepseek-v4-pro`）→ 固定模型（§5.7）。provider 必须是已配置厂商；否则按第 5 条当未知模型处理，避免误伤 OpenRouter 风格的第三方名字。
3. 命中 `model_aliases` → 映射到 `auto` / 档位 / `provider/model` / 内部模型 ID，例如 `claude-sonnet-4-6 → auto:strong`、`claude-haiku-4-5 → auto:cheap`、`MiniMax-M4[1m] → minimax/MiniMax-M4`、`gpt-5-codex → auto:strong`。别名映射到 `provider/model` 时同样视为固定模型。
4. `model` 为 `auto` / `auto:cheap` / `auto:strong`（含别名映射到的档位）→ 先按 §5.7 的优先级检查 Agent / 虚拟 Key / 全局 pin；未命中再走路由。
5. 未命中的未知模型名 → **默认按 `auto` 路由**（可配 `unknown_model: route | reject | passthrough`）。这是兼容未预置 Agent 的关键。

裸模型 ID（如 `MiniMax-M4`）继续可用：只要它在模型池中全局唯一，就等价于固定到其 `provider`；跨厂商重名时返回 400 并提示改用 `provider/model`。

`/v1/models` 必须返回 Agent 配置里可能写死的名字（Codex 会校验 `model` 在目录中，Claude Code 也会做发现），因此目录 = 内部模型池 ∪ `provider/model` 固定形式 ∪ 别名表 ∪ `auto*`，并附 `capabilities` / `context_window` / `tier` 元数据。

别名解析位于 IR 之后、路由之前；**响应的 `model` 字段回写客户端原始名称**（部分 Agent 会校验），实际调用模型只记在决策日志与 `X-GW-Decision`。

### 4.10 认证头归一化

| 客户端变量 / 方式 | 实际 header | 网关处理 |
|---|---|---|
| `ANTHROPIC_AUTH_TOKEN` | `Authorization: Bearer <key>` | 接受 |
| `ANTHROPIC_API_KEY` / Anthropic SDK | `x-api-key: <key>` | 接受 |
| `apiKeyHelper` | 两者都发 | 两者都给时**以 `x-api-key` 为准**；值不一致则 401 |
| Codex `env_key` / OpenAI SDK | `Authorization: Bearer <key>` | 接受 |
| `ANTHROPIC_CUSTOM_HEADERS` | 自定义头（如租户、路由标记） | 透传为 `ir.Hints`，可携带 `X-GW-Quality` / `X-GW-Model` / `X-GW-Pin`；后两者是网关控制头，解析后**不转发**上游（§5.7） |
| `anthropic-version` / `anthropic-beta` | 版本与 beta 头 | 校验并透传，**不吞掉** |

统一收口到一个虚拟 Key 校验器，输出 `ClientIdentity`。Agent 只持有网关虚拟 Key，厂商真实密钥永远不出网关。本机 Agent 场景建议默认监听 `127.0.0.1` 且仍要求虚拟 Key，避免局域网裸奔。

**虚拟 Key 的两种来源（2026-12-30 新增）**：默认只使用管理端页面（§10.9）与 CLI 创建、撤销的**托管 Key**，落盘在 `server.key_file`（默认 `data/virtual-keys.json`，权限 0600）；`server.api_keys` 仍可从环境变量注入（保留给需要 systemd 注入的进阶场景，可选）。两者按名称合并，名称不得重复；托管 Key 明文存储——它是归因与限流凭据而非认证强度（§1.2），存哈希换不来实际安全收益，反而让管理端无法再次展示。托管 Key 的增删即时生效（不需重启或热加载），撤销后同一进程内立刻认证失败；到期语义与 `expires_at` 一致。**每台主机/每个人一个 Key** 即得到按 `client` 维度的用量归属（`llmgw usage --group-by client`、看板「按 Key 用量」）。配置文件里的 Key 在管理端只读，撤销需改配置。

**零 Key 启动（2026-12-30）**：网关不再要求启动时至少有一把虚拟 Key，也不再生成/要求 `GATEWAY_API_KEY` 之类的默认自举 Key。没有任何可用 Key 时服务照常启动，业务面所有请求返回 401 并提示先创建 Key（`server.allow_anonymous: true` 时仍按匿名放行）；在看板或 `llmgw key create` 创建第一把 Key 后立即生效，无需重启。`llmgw init` 与 Debian 安装脚本不再生成默认客户端 Key，`llmgw doctor` 把「尚无虚拟 Key」列为正常提示而不是失败。

### 4.11 Agent 专有端点与字段保真

| 端点 / 字段 | 来源 | 实现要求 |
|---|---|---|
| `POST /v1/messages/count_tokens` | Claude Code | 本地 tokenizer 估算，返回 `{"input_tokens": N}`；**不调上游、不计费、不扣额度** |
| `POST /v1/messages?beta=true` | Claude Code | 保留 query 但按标准 Messages 处理，不因未知 beta 报错 |
| `GET /v1/models` | Claude Code / Codex / Cline | 返回模型池 + 别名（§4.9） |
| `cache_control: {type:"ephemeral", ttl?}` | Claude Code 的 system / content / tools | **必须在 IR `Part.CacheControl` 保真并记入日志**；上游为自动前缀缓存，**不转发**该字段（命中由 §7 稳定前缀保证） |
| `thinking: {type:"enabled", budget_tokens}` | Claude Code | → `GenParams.ThinkingBudget` / `ReasoningEffort`；thinking token 计入输出 |
| `thinking: {type:"adaptive"}` | Claude Code 对未知模型名（含 `auto`）默认发送 | 按 `output_config.effort` 或默认档位映射为 `reasoning_effort`，剥离 `adaptive` |
| `output_config.effort` | Claude Code | → `GenParams.ReasoningEffort` |
| `context_management` | Claude Code（beta） | 剥离；上下文裁剪由网关 §7 负责 |
| messages 中的 `role: "system"` | Claude Code 的提醒与附件文本 | 转为 user 消息前缀（不并入最前面的 system，避免破坏前缀稳定） |
| 工具字段 `strict` / `defer_loading`、`tool_reference` blocks | Claude Code（beta） | 剥离；tool search 在网关后不可用 |
| advisor 工具类型 | Claude Code（beta） | 剥离该工具条目 |
| 历史中的 `thinking` blocks | Claude Code 回传 | **文本作为 `reasoning_content` 回传上游，签名不转发**。DeepSeek / MiniMax 的 thinking 模式在工具调用后要求上一轮思考原样回传，整块剥离会导致上游 400（2026-12-09 修正） |
| 历史中的 `redacted_thinking` blocks | Claude Code 回传 | 仍是加密块，无法解密也无法回传，丢弃并记 `Absorbed` |
| `anthropic-beta` / `anthropic-version` | Claude Code | 校验并记录，**不转发**到 Chat Completions 上游；建议客户端设 `CLAUDE_CODE_DISABLE_EXPERIMENTAL_BETAS=1` |
| 错误响应体 | 官方要求原样转发 | 网关自产错误用 Anthropic 错误形状；上游错误保留原 body |
| `retry-after` / `x-should-retry` / `anthropic-ratelimit-unified-*` | 官方要求 | `retry-after` 用整数秒；其余透传或按规则生成 |
| system 归因块 | Claude Code 在 system 首位插入 | 保持为独立数组项，**不得把 system 数组合并为单个字符串** |
| `tool_use` / `tool_result` blocks | Claude Code | → IR `Part` → 上游 `tool_calls` / `tool` message；往返必须保序、ID 不变 |
| `CLAUDE_CODE_EFFORT_LEVEL=max`、长上下文自动压缩 | MiniMax Code | 视为 C2 强信号；上下文超过模型 `context_limit` 时触发裁剪而非 400 |
| `previous_response_id` / `store` | Codex | §4.6 会话状态 |
| `reasoning: {effort}` | Codex / Responses | → `GenParams.ReasoningEffort` |

> **关于 `cache_control` 的修正（v0.2）**：v0.1 假设「`cache_control` 被静默丢弃会让账单翻倍」，并要求 P0 断言该字段到达上游。核查后：DeepSeek 与 MiniMax 的 OpenAI 兼容端点都是**自动前缀缓存**，不接受 `cache_control` 标记，所以该断言无法实现，剥离它也不会多计费。真正决定账单的是**前缀是否逐字稳定**（§7）。IR 仍保留该字段，用于决策日志、命中分析，以及将来接入 Anthropic 原生上游时直接转发。P0 集成测试改为断言「上游请求的 messages 前缀与客户端一致：无重排、无注入、无 system 合并」。

> **对所有 Agent 都成立**：既然上游是自动前缀缓存，客户端打不打 `cache_control` 都不影响命中。网关必须自己保证 system prompt / 工具定义逐字不变且置于最前（§7 稳定前缀），并在决策日志记录 `prefix_hash` 与实际 `cache_read_tokens`；否则享受不到 flash 输入 2 元 → 0.04 元/百万（高峰）的 50 倍价差。Claude Code 的 system 归因块自 v2.1.181 起在同一会话内稳定，可以作为前缀的一部分。

> **上游把工具调用吐成正文文本时的转换（2026-12-15 实测，v0.7.11）**：MiniMax-M3.1-Flash 在长会话 + 多工具的场景下，有时不返回结构化 `tool_calls`，而是把整次调用写成正文：元素之间夹着形如 `]<]<U+200B>minimax[>[` 的特殊标记，工具名在 `<invoke name="X">` 里，参数名当标签用（`<old_string>…</old_string>`），收尾标签还经常与开标签对不上。Claude Code 收到的是普通 assistant 文本，照原样显示，回合以 `stop_reason=stop` 结束，**Agent 循环直接断掉**。
>
> 网关侧的处理（`internal/provider/texttool.go`，开关 `providers.<name>.text_tool_call`，默认关闭）：流式正文只压住末尾一小段（可能是「标记 + 工具名标签」开头的那几个字符），确认后缓冲到流结束再解析；正常文本逐字立刻转发，不受影响。转换门槛有意设高，缺一不可：正文里有 MiniMax 特殊标记、工具名在请求的 `tools` 声明里、至少解析出一个声明过的参数。任一不满足就原样当文本返回——误转的代价是客户端真的去执行一次没打算执行的调用，转不出来只是维持现状。参数值不去首尾空白（`old_string` / `new_string` 要与文件逐字相同），参数值里的 XML 与泛型尖括号（`Func<RunInstance, Task>`）原样保留；`replace_all` 这类按 schema 转成布尔。转换后补一个合成的调用 ID，结束原因改为 `tool_use`，并记一行日志「文本形态工具调用已转换」。

### 4.12 主流 Agent 接入矩阵（验收清单）

| Agent | 协议 | base_url 形状 | 客户端配置要点 | 网关侧要点 |
|---|---|---|---|---|
| **Claude Code** | Messages | **裸 origin** | `ANTHROPIC_BASE_URL=http://127.0.0.1:10007`；`ANTHROPIC_AUTH_TOKEN=<虚拟Key>`；`ANTHROPIC_MODEL=auto`；`ANTHROPIC_DEFAULT_HAIKU_MODEL=auto:cheap`（后台小任务；旧变量 `ANTHROPIC_SMALL_FAST_MODEL` 未在官方指南中提及）；`ANTHROPIC_DEFAULT_SONNET_MODEL` / `ANTHROPIC_DEFAULT_OPUS_MODEL` 也指向 `auto`，避免内部路径去请求真实 Claude 模型；`~/.claude.json` 加 `hasCompletedOnboarding:true`；`CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1`；建议 `CLAUDE_CODE_DISABLE_EXPERIMENTAL_BETAS=1` | 支持 `x-api-key` / Bearer、`count_tokens`（可选）、beta、`cache_control`、`thinking`；按 §4.11 吸收预发布字段；`/status` 应显示网关地址。官方声明：不支持通过网关把 Claude Code 路由到非 Claude 模型（可用但不受官方支持） |
| **Codex CLI** | Responses | **带 `/v1`** | `~/.codex/config.toml` 顶层 `model = "auto"`、`model_provider = "gateway"`（须写在所有 `[表]` 之前）；`[model_providers.gateway]` 填 `base_url="http://127.0.0.1:10007/v1"`、`env_key="GATEWAY_API_KEY"`、`wire_api="responses"` | 自 0.95 起**只支持 `responses`**（0.94 及以前保留 `chat` 但已弃用；新版里 `wire_api="chat"` 是配置加载错误）；`/v1/models` 必须列出 `auto`；`previous_response_id` 状态；custom tool 与 reasoning item 策略见 §4.6；注意客户端自带 `request_max_retries` |
| **MiniMax Code / MiniMax 系工具** | Messages（官方 `/anthropic` 兼容） | **裸 origin** | 把官方 `ANTHROPIC_BASE_URL=https://api.minimax.cn/anthropic` 换成网关 root；模型名保持 `MiniMax-M4[1m]` 或改 `auto`；官方配置常用 `ANTHROPIC_DEFAULT_SONNET/OPUS/HAIKU_MODEL` 全部指向同一模型 | 别名 `MiniMax-M4[1m]` → `MiniMax-M4`；`effort=max` 视为 C2 强信号；1M 上下文，超过 `context_limit` 时裁剪 |
| **WorkBuddy / 桌面 Agent** | **OpenAI 兼容 Chat Completions**（界面明示「仅支持 OpenAI 兼容协议 API」） | **带 `/v1`** | 「添加模型」→ 自定义供应商：`base_url=http://127.0.0.1:10007/v1`、API Key = 网关虚拟 Key、模型 ID 填 `auto`（或 `auto:cheap` / `auto:strong` 锁档）；认证为 `Authorization: Bearer` | 走最薄的主链路：**不发** `x-api-key` / `anthropic-version` / `cache_control` / `thinking`，工具调用为 OpenAI `tool_calls` 形态；`/v1/models` 需含 `auto`；**网关须自行构造稳定前缀**（§4.11 末注记） |
| **Cline / Cursor / OpenCode / Qwen Code / Gemini CLI / Goose / Continue / Roo** | OpenAI 兼容 Chat | 带 `/v1` | 注册自定义 OpenAI Compatible provider，`baseURL=http://127.0.0.1:10007/v1`，模型填 `auto` | 自动兼容；Cursor 的 Tab 补全与订阅模式不走自定义 API，属明确边界 |

每个 Agent 的冒烟用例（以 Claude Code 为例）：

```bash
curl -sS -X POST http://127.0.0.1:10007/v1/messages \
  -H "x-api-key: $GATEWAY_API_KEY" -H "anthropic-version: 2023-06-01" \
  -H 'content-type: application/json' \
  -d '{"model":"auto","max_tokens":64,"messages":[{"role":"user","content":"只回复 OK"}]}'
```

WorkBuddy（OpenAI 兼容）冒烟用例：

```bash
curl -sS -X POST http://127.0.0.1:10007/v1/chat/completions \
  -H "Authorization: Bearer $GATEWAY_API_KEY" \
  -H 'content-type: application/json' \
  -d '{"model":"auto","stream":false,"max_tokens":64,"messages":[{"role":"user","content":"只回复 OK"}]}'
```

> **已确认事实（2026-12-07，用户提供）**：WorkBuddy「添加模型」界面明示 **「仅支持 OpenAI 兼容协议 API」**。因此 WorkBuddy 固定走 `/v1/chat/completions`，认证仅 `Authorization: Bearer`，**不需要** Anthropic Messages / Responses 分支，也不发 `x-api-key`、`anthropic-version`、`cache_control`、`thinking`；工具调用为 OpenAI `tool_calls` 形态，流式是标准 SSE `data: {...}` + `[DONE]`。它与 Cline / OpenCode 共用最薄的主链路，差异仅在 `agent_profile` 归因与默认 Hints。唯一仍需首次连接验证的是 `base_url` 是否带 `/v1`，已由 §4.2 的并列路径别名兜底，不阻塞实现。

**落地优先级（已确认）**：Claude Code（M2）> Codex（M3）> WorkBuddy（随 M1 主链路自然支持）> MiniMax Code 及其他 OpenAI 兼容客户端。

验收标准：三协议各跑通「非流式 / 流式 / 一次工具调用 / 客户端中断」四种，决策日志中出现 `agent_profile`、别名解析结果、`Absorbed` 字段列表与 `cache_control` 保真标记；Claude Code 用例额外断言完整事件序列、`ping` 透传与错误体形状；WorkBuddy 用例额外断言响应 `model` 回写为客户端原名、`X-GW-Decision` 含实际调用模型。

### 4.13 Agent 流量对成本模型的影响

- **意图分类器 `routing.complexity.classifier`（2026-12-28 新增，参考 magpie 的 intent classifier）**：启用后由一个小模型（配置指定的优先；未配时取启用的 light 档订阅模型，能关思考的排在强制思考的前面）读当前任务文本，输出 `simple / standard / complex` 直接定档，取代关键词打分；关键词分数仍计算并写进决策日志。同一条任务文本按哈希缓存 1 小时（agent 循环里同一任务会重复几十轮，只调一次模型）；指令过期的回合不调用模型，直接判 `standard`。调用失败或认不出档位时回退到关键词打分。旁路调用的成本控制（2026-12-28，参考 magpie 的旁路小模型约定）：对 `thinking` 为 auto/disabled/adaptive 的模型显式发 `disabled`，被上游拒绝时去掉 thinking 字段重试一次；跳过熔断中或额度闸门不允许的模型；每次调用按实际 usage 记入决策日志（`kind=classifier`）、用量库、按挂牌价计费，并计入 (client, agent) 预算与模型预算。
- **决策回放 `llmgw decision replay`（2026-12-28 新增，参考 magpie 的最近请求回放）**：拿决策日志里最近请求的复杂度特征，按当前权重/阈值重算分档，看改配置后它们会被分到哪一档（默认回放 500 条，支持 `--json`）。
- **会话标识头（2026-12-28 新增）**：请求带 `X-GW-Session`（或 `X-Conversation-ID`）时用它当会话键（`client + agent + id:<值>`），首条消息指纹只在没带时兜底；两段首句相同的对话不再撞键。粘性、TPM 会话桶、缓存键都跟着用它。
- **额度耗尽预测（2026-12-28 新增）**：`quota status` 按最近同步窗口的剩余跌幅估算消耗速度（百分点/小时，EWMA），给出预计耗尽时间；窗口 30 分钟内重置且还剩 ≥30% 时提醒「用不完会作废」。
- **额度压力降档 `routing.quota_pressure`（默认关闭，2026-12-28 新增）**：套餐 5 小时窗口剩余百分比低于 `min_remaining_pct`（默认 20）时，强档任务也把 `Tier` 约束放松为 light 优先（`MinQuality` 降到 C1 档，理由里带 `quota_pressure`），避免强模型在窗口快用完时把最后一点额度一口气烧光。参考开源网关 magpie 的 `pace` 路由（按「每小时还剩多少额度」挑账号）的思路，单订阅场景下退化为「额度紧时降档」。
- **指令过期判定 `routing.complexity.stale_instruction_turns`（默认 2，2026-12-28 新增）**：最后一条带正文的用户消息之后 assistant 回合达到阈值，就认为当前在「执行中」——任务文本里的重任务/多步/长输出关键词与 complex/simple 任务提示都不再作数，只按 prompt 规模、工具循环、回合数打分。原因：All-Agent 循环里一条「设计一套课程/重构模块」的指令会被后面几十轮例行执行回合一直沿用作复杂度依据，全判 C2 走强模型（247 实测一轮 24 万 token 扣 1.9% 窗口，是 light 档的 7.8 倍）。刚下指令的回合仍按关键词判档。

- Agent 每轮**重发全量对话**（含工具结果），输入 token 随轮次线性增长 → 稳定前缀与上下文裁剪的收益被放大，但也更容易把 C0 任务误判成 C2。复杂度评分中 `prompt_tokens` 应按「增量 token」做衰减，或与 `turns` 分别归一，避免长会话一律走强模型。
- Agent 自带重试（`request_max_retries` / `stream_max_retries`），网关侧 `max_attempts` 需与客户端错开，避免 2×2=4 次调用；响应头返回 `X-GW-Attempt`，日志按 `request_id` 去重。
- 用户随时中断 → `r.Context()` 取消必须立即中止上游推理，否则继续烧输出 token（§12）。
- 1M 长上下文可能超过模型 `context_limit`，应压缩/裁剪而非直接 400，动作写入决策日志（`context_compressed:N` / `context_trimmed:N`）。注意 Claude Code 对它不认识的模型名默认按 200K 窗口工作，可用 `CLAUDE_CODE_AUTO_COMPACT_WINDOW` 等变量调整。
- **上下文压缩与裁剪（2026-12-24 重写）**：`context.compress_ratio`（默认 0.30）是软阈值——估算输入超过 `(context_limit − max_output) × 比例` 就把「最近 `keep_recent_messages`（默认 8）条之外」的旧工具结果压成「头 400 字符 + 省略标记 + 尾 200 字符」，不等超限（247 的实测会话里工具结果占内容 90%、thinking 占 9%、正文 0.4%，不压的话每轮重发的整段上下文都按全量扣订阅窗口）；压缩结果只取决于该工具结果自身，前缀大部分稳定、上游缓存仍能命中。压缩不删消息、不动 tool_call 配对；仍然超预算才从最旧的 user 回合整轮丢弃（丢前把最近的工具结果也压了）。丢弃后要清掉开头的不完整残段（孤立的工具结果与领先的 assistant）：Anthropic 协议的 `tool_result` 装在 user 消息里（parts 为 `PartToolResult`），裁剪点落在它上面时配对的 assistant `tool_calls` 已被裁掉，留着会被上游 400 拒绝（DeepSeek「Messages with role 'tool' must be a response to a preceding message with 'tool_calls'」、MiniMax「tool result's tool id(...) not found」）。2026-12-22 247 上 70 条此类 400 全是裁剪造成的。
- 建议为每个 Agent Profile 设默认 `DefaultHints`（如 Claude Code 默认 `quality=balanced`、后台小模型走 `auto:cheap`），让路由偏好可配置而非散落在代码里。

### 4.14 多 Agent 并发共存（同一主机同时接入）

**目标形态**：一个网关进程、一个监听端口（本机 `127.0.0.1:10007`），Claude Code、Codex、WorkBuddy、MiniMax Code、Cline 等**同时连接、并发请求**，互不干扰；共享同一份 MiniMax 订阅额度、模型健康状态与缓存，但成本与决策按 Agent / 虚拟 Key 归因。

**请求级隔离**：链路全程无共享可变状态——

```
HTTP 请求 → Identify(Profile) → Auth(ClientIdentity) → 独立 IR Request
          → 独立 Decision → 独立 reserveToken → 独立 SSE writer → 独立 DecisionRecord
```

每个请求只持有自己的 `context.Context`、自己的 `http.Flusher`、自己的 `reserveToken`。路由引擎实现为**无状态纯函数**（输入 IR + 配置快照 + 健康快照 → Decision），可安全并发。**禁止**用包级全局变量保存「当前模型 / 当前会话 / 当前额度」，也禁止多个连接复用同一个响应缓冲。

| 共享资源 | 并发风险 | 机制 |
|---|---|---|
| MiniMax 订阅额度 | 多 Agent 同时预扣导致**超发** | Redis Lua 原子 `Reserve`（§6.4）+ 官方余量同步（§6.2），`reserveToken` 幂等 + TTL 自动回收；这是多 Agent 场景下 Redis 不可省的核心原因 |
| 模型健康 / 延迟统计 | 并发更新数据竞争 | `sync.RWMutex` 保护滑动窗口，或单 goroutine 聚合 channel |
| 配置热加载 | 逐字段改导致读到半新半旧 | `atomic.Pointer[Config]` 整体替换快照 |
| L1 精确缓存 | 不同用户 / Agent 命中彼此结果，造成**内容泄露** | 缓存 key = `hash(clientID + agent + 规范化 prompt)`，**必须含 clientID** |
| Responses 会话状态 | 跨 Agent / 跨 Key **串会话** | Redis key = `gateway:resp:{clientID}:{id}`，读取时校验归属；`previous_response_id` 只在同 client 内可解析 |
| 决策日志 / 指标 | 并发写串行化 | 单 goroutine 落盘或带锁 writer；Prometheus 客户端本身并发安全 |
| SSE 长连接 | 全局写超时 / 共享缓冲互相阻塞 | `write_timeout=0`；每连接独立 `Flusher` + 独立缓冲；客户端 A 断开不得影响 B |

**限流与公平性**：按 `(clientID, agent, model)` 三维滑动窗口限流（RPM / TPM / 并发数），避免某个 Agent 的循环把订阅额度打满后其余 Agent 集体降级。

**日/周预算 `isolation.limits.per_agent.daily_tokens` / `weekly_tokens` / `daily_cost` / `weekly_cost`**（2026-12-28 新增，参考 magpie 的 gateway-key limit / budget）：按 `(client, agent)` 累计，日预算按本地零点、周预算按本地周一零点重置，到达上限后新请求直接 429（「今日 token 预算已用完：已用 X，上限 Y」）。用来兜底「某个 Agent 循环或多 subagent 把订阅窗口一口气烧光」。每分钟 TPM 仍保留。口径（2026-12-28 按 magpie 补齐）：
- token 按「未命中缓存的输入 + 输出」结算（与 TPM 新增口径一致），费用按 `pricing` 挂牌价估算（订阅模型也折算，便于给 OpenCode 这类按挂牌价计量额度的套餐设上限）；决策日志与用量库新增 `list_cost` 列记录挂牌价成本，`cost` 仍只记实际支出。
- 进门按估算输入做在途预留，请求结束时用上游返回的真实 usage 结算（`logOutcome` / `logCacheHit`），缓存命中与失败前未到上游的请求只释放预留不记账；在途预留计入已用，并发请求不会一起冲过上限。一笔用量记在发起时所在窗口，跨零点结算不算进次日。
- 重启后由启动流程从用量库（SQLite）汇总当日/本周用量回填，预算不归零；用量库未配置时只在进程内有效。

**旁路调用标记 `kind`（2026-12-28 新增）**：决策日志与用量库新增 `kind` 字段，标记网关自身发起的调用或识别出的辅助请求——`classifier` 是意图分类器调用；`agent_summary` 是识别出的 Claude Code AgentSummary 辅助请求（Messages 协议且最后一条用户消息以 "Describe your most recent action in 3-5 words" 开头）；普通请求留空。`agent_summary` 这类辅助请求直接按 simple 定档、不调用意图分类器（给它跑分类器比请求本身还贵），仍照常计入用量与预算（参考 magpie 对 Claude Code helper requests 的 inferredKind）。

**未计价调用单列（2026-12-28 新增，参考 magpie 的 What a model costs）**：模型在 `pricing.models` 里没有价格时，成功调用记 `unpriced`（决策日志与用量库同名字段），费用保持 0 但 `usage`/看板汇总里有 `UNPRICED` 列单独计数，不把未知成本假装成免费（参考 magpie 把没价格的调用称作 unpriced 并从金额合计外单列）。

**报表别名 `usage_aliases`（2026-12-28 新增，参考 magpie 的 usageAliases）**：顶层 `usage_aliases` 把同一模型的不同 id 在用量报表（`/admin/usage/*`、`llmgw usage`、看板）里合并成一行显示（键是模型 ID，值是显示名；仅按模型分组时生效，汇总/周期/时间序列都合并，数值相加、均值按调用数加权）。只影响展示，计价、预算、请求列表仍按各自 id。本次配置里 `minimax/DeepSeek-Flash` 与 `opencode/deepseek-v4.1-flash` 都是同一个上游模型，可合并为一行看总消耗。

**管理查询参数严格校验（2026-12-28 新增，参考 magpie 的用量接口）**：`/admin/usage/summary|period|series` 遇到不认识的查询参数直接 400 并点名参数，不静默忽略（避免 `bucket` 传给 summary 却拿到默认窗口这类误判）；`group_by` 支持 `model / provider / client / agent / session`。

**按会话汇总（2026-12-28 新增，参考 magpie 的会话用量聚合）**：决策日志与用量库新增 `session` 字段，值为会话键（`client + agent + id:<X-GW-Session>` 或首条消息指纹）的 16 位 SHA-256 短哈希——不含消息正文，也不暴露客户端自带的会话标识原文。`llmgw usage --group-by session` 可看整段对话跨模型、跨 Agent 的成本与 token（会话粘性让多数轮次在同一模型上，切模型轮次的高价开销也能看出来）。

**按模型预算与暂停时段 `isolation.limits.per_model`**（2026-12-28 新增）：`model` 支持 `provider/model`、`provider/*`、纯模型 ID；同一模型跨所有 Agent 汇总日/周 token 与挂牌价费用。路由阶段检查（`router.ModelBudgetGate`，由闸门实现），到上限的模型被硬过滤并把原因写进决策日志（「模型规则未通过：…」），请求改走其他候选；模型维度不预留在途，并发可能略超。典型用法是给 `minimax/MiniMax-M4` 单独设日上限，作为 `routing.quota_pressure` 之外的第二道闸。

**模型暂停时段 `pause_hours` / `pause_after_tokens`（2026-12-28 新增，参考 magpie 的 pause 规则）**：`pause_hours` 语法同 `pricing.peak_hours`（如 `"Mon-Fri 08:30-17:30 Asia/Shanghai"`，见 `internal/schedule`）。时段内该模型从候选里拿掉：没配 `pause_after_tokens` 时整个时段暂停；配了就只在该模型本时段内已用 token（从当前时段起点算，`Limiter.ModelTokensSince`）达到阈值后暂停，时段结束自动恢复。判断不使用 pricing 的节假日豁免。

**并发排队 `isolation.limits.queue_wait_ms`**（2026-12-28 新增，参考 magpie 的并发 lane）：并发槽位满时最多排队等待这么多毫秒（20ms 轮询申请，响应 ctx 取消），等不到才 429；0 表示立即拒绝（原行为）。只对并发排队，RPM/TPM/预算超限不排队。

**TPM 归组 `isolation.limits.per_agent.tpm_scope`**（2026-12-24 新增）：`agent`（默认）同一 client+agent 共用一个 TPM 桶；`session` 让每个会话（含 subagent，键取裁剪前的会话指纹）各自一个桶——并发跑十多个 subagent 时不再互相挤占。RPM 仍按 agent 计。参考 Bifrost 的做法：限额按最小归组维度切分、超限即拒，不做排队。247 上曾因共用桶 + 单请求 30~85 万 token（裁剪后新增 token 按全量计）触发 1790 次 TPM 拒绝。

> **TPM 按「新增 token」计（2026-12-16 实现）**：Agent 每轮把整段对话重发一次，一次请求 30 万输入 token 里 99% 是上一轮已经算过的内容，上游按缓存价计费、也不产生新的推理成本。TPM 若按整段请求计，闸门会在真实用量远没到上限时就误拒——2026-12-15 在 247 上就是这么把正常请求挡掉的（8 次请求、实际 250 万 token，第 9 次被拒）。现在的口径是：`新增 = 估算输入 − 上一轮被上游缓存命中的部分`，且**只有前缀稳定时**（上一轮的 system、工具定义、历史逐字未变）才抵扣；前缀变了缓存必然失效，整段都算新增。抵扣用的缓存命中量取自上游 `usage.prompt_cache_hit_tokens`（实测口径，不是估算值），按会话记住 30 分钟。

> **token 估算口径已按上游校准（2026-12-16）**：估算器原按「1 个汉字 1 个 token」算，实测同一份 9 万汉字的请求体网关估 85,504、上游实报 51,074，高估 1.67 倍。改成「1 字 ≈ 0.6 token」后与上游基本对齐。这个估算同时用于 TPM 闸门、额度预扣与复杂度特征，高估会让网关提前误拒，也会让额度预扣多占在途额度。`model` 维度分两段：准入阶段按客户端请求的模型名（含别名）限流，结算阶段按实际调用的模型回写（§3.2）；可选 `agents.profiles[].quota_share` 为关键 Agent 预留订阅额度比例（默认不预留，先到先得）。额度耗尽时**所有 Agent 一致回落** DeepSeek，不出现「部分 Agent 能用 MiniMax、部分不能」的不确定状态。

**归因**：决策日志、`/admin/stats` 与 Prometheus label 均带 `agent` / `client` 维度，可回答「本月 Codex 与 Claude Code 各消耗多少订阅额度、各命中多少次缓存」。

隔离相关配置项（完整示例见 §9）：

```yaml
server:
  addr: "127.0.0.1:10007"
  max_concurrent_streams: 64
  api_keys:                       # 可选：每 Agent 一个虚拟 Key，便于隔离与归因
    - { name: claude-code, env: GW_KEY_CLAUDE }
    - { name: codex,       env: GW_KEY_CODEX }
    - { name: workbuddy,   env: GW_KEY_WORKBUDDY }
isolation:
  cache_key_include_client: true
  response_state_namespace: client
  limits:
    per_agent: { rpm: 120, tpm: 200000, concurrent: 16 }   # tpm 按「新增 token」计，见 §4.14；tpm_scope: agent(默认)|session
    global:    { concurrent: 64 }
```

> 多个虚拟 Key 是**可选**的：单 Key 也能并发，只是无法做按 Agent 的独立限流与成本归因。推荐至少给「交互式 Agent」与「后台批量任务」各一个 Key。

**并发验收**：`go test -race` 下用 N 个 goroutine 模拟三协议混合并发，断言：订阅额度不超发、Responses 会话不串、SSE 不串流、客户端 A 断开不影响 B、决策日志条数与请求数一致且 `agent` 标签正确。

---

## 5. 路由引擎

### 5.1 五步流水线

```mermaid
flowchart LR
    S1["提取特征<br/>token · 轮数 · 工具 · 时段"] --> S2["复杂度评分<br/>阈值 α → C0 / C1 / C2"]
    S2 --> S3["硬过滤<br/>质量下限 · 能力 · 健康 · 额度 · 预算"]
    S3 --> S4["效用打分<br/>质量 − 成本 + 订阅加权 − 时延"]
    S4 --> S5["决策输出<br/>可解释 + fallback 链"]
```

### 5.2 特征与复杂度评分

`score ∈ [0,1]`，加权求和后按阈值分档。参考 RouteLLM：`α` 调高 → 更多请求走便宜模型（省钱）；调低 → 更多请求走强模型（保质量）。

| 特征 | 权重示例 | 说明 |
|---|---|---|
| 当前任务 token 数（分桶） | 0.20 | `<512 → 0`、`512~4K → 0.4`、`4K~32K → 0.7`、`>32K → 1.0`；只算当前任务文本，不算整段历史 |
| 代码 / 数学关键词 | 0.20 | 正则命中：算法、证明、重构、debug、复杂度分析等；英文用词边界 |
| 工具循环强度 | 0.15 | 未声明 tools → 0；只声明 → 0.4；最近三条消息出现 `tool_use` / `tool_result` → 1 |
| 多步 / 规划关键词 | 0.15 | 短语级命中："先…再…"、"第 N 步"、"设计"、"对比并给出方案" |
| 消息轮数 | 0.10 | 弱信号：`≤2` 轮为 0，之后每轮 0.05，封顶 1 |
| 显式 `reasoning_effort=high` | 0.10 | 客户端显式声明 |
| 期望长输出 | 0.10 | 只看"详细/完整/全面/in depth"等显式表达；**不采信 `max_tokens`** |

分档：`score < 0.35 → C0`、`0.35 ≤ score < 0.70 → C1`、`≥ 0.70 → C2`。全部阈值与权重配置化。

**2026-12-08 精度修订**：特征只取「当前任务文本」——最近一条带正文的用户消息；系统提示与整段历史不参与关键词匹配，避免 Claude Code 等 Agent 的系统提示和长会话把简单请求恒定判成 C2。Agent 循环里最后一条用户消息通常只有 `tool_result`，此时向前找最近一条带正文的用户消息；纯「继续」类追问沿用上一条任务文本。另有两类显式覆盖：命中重任务短语（重构、从零实现、系统设计、根因分析等）时分数抬到 `c1` 阈值以上；命中简单任务短语（问候、翻译、总结、改写、格式化、什么是等）、任务文本不超过 1K token 且不含重任务 / 多步信号时压到 `c0` 阈值一半以下。任务类型写入 `Decision.task_hint`（simple / standard / complex）。

### 5.3 硬过滤（保证质量底线的关键）

按顺序剔除候选：

1. **质量下限**：C2 任务仅保留 `tier=strong` 且 `Quality ≥ 0.90` 的模型；C1 保留 `Quality ≥ 0.75`；C0 全放行。→ 防止为省钱把复杂推理塞给 flash。
2. **能力匹配**：`vision` / `tools` / `json` / `contextLimit` / `maxOutput` 必须满足 IR Request。
3. **健康状态**：熔断器打开、连续失败率超阈值、首包超时超阈值的渠道剔除。
4. **订阅额度**：按 §6.2 的闸门预检，`pct_remaining - inflight_pct - safety_pct < est_pct` 即剔除该订阅模型。
5. **成本预算**：单次 `EstimatedCost > X-GW-Max-Cost` 或日预算耗尽则剔除。
6. **兜底链同规则**：§5.6 的 fallback 链必须经过同一套 1~5 过滤，C2 任务不得 failover 到 `tier=light` 模型。
> **能力声明必须实测确认（2026-12-17）**：`capabilities` 里有没有 `vision`，直接决定带图请求会不会落到按量模型。MiniMax-M3.1-Flash 与 MiniMax-M4 实测都接受 `image_url` 输入并能正确描述图片内容，但配置里一直没声明 `vision`（示例配置上还留着「是否支持 vision 待核实」），于是带图请求被硬过滤到唯一声明了 vision 的 deepseek-flash——也就是每次都在为订阅模型本可以做的事付按量的钱。**配置里的能力声明要拿真实请求验过**：一次失败的下标不足以定性，先确认请求本身是否合法（例如 1×1 的 PNG 会被上游以 `invalid params` 拒掉，那是图片本身的问题，不是能力问题）。

7. **按量计费模型（两遍评估）**：「没有订阅套餐、且 `pricing` 里配了非零价格」的模型（DeepSeek API 这类）不参与常规选型。路由先只算订阅模型与免费模型；**只有它们一个都接不了**（额度用尽、能力不够、质量不达标）时，才在允许按量兜底的前提下把它们放进来再算一遍。免费模型池同样没有套餐，但价格在 `pricing` 里是 0，不受影响。客户端点名某个模型、全局 pin 到按量模型走的不是自动路由，仍然照用（§6.5）。

   > 两遍评估的意义：按量模型每 token 都掏钱，订阅是每月付过钱的、边际成本为零。额度充足时按量模型根本不进候选集，**开关开着也不会多花钱**；它只在订阅真的接不了时顶上来。

**成本优先的档位选择（2026-12-08）**：`mode: complexity` 且分档为 C0/C1 时，先不限定档位取全部候选，再按 tier 分区：light 有可用候选就选 light；light 全部被硬过滤才回退 strong。兜底链按「其余 light → strong」排列，首选失败仍可升档保质量。C2 始终 strong。`X-GW-Quality: high` 与 `auto:strong` 直接强制 strong，不受该规则影响。

**失败分类与重试（2026-12-28 新增，参考 magpie 的失败行为约定）**：上游错误按性质区别对待——(1) 请求类 4xx（除 408/429）是请求本身的问题，不重试、不计入熔断，直接回给客户端；(2) 上下文超长（400/413/422 且文案命中 context length / prompt too long / 输入过长 等，见 `provider.IsContextOverflow`）不计熔断，路由跳过窗口不大于失败模型的候选、换窗口更大的候选重试，全都不行才回 400 `context_length_exceeded`（「输入过长」）；(3) 额度耗尽走套餐冷却、不重试同模型；(4) 429 普通限流、5xx、408、网络错误计入渠道失败并换候选；(5) 最后一个候选遇到瞬时错误时，按 `Retry-After`（无则 500ms，上限 8 秒，超过上限不重试直接返回 429）短暂等待后对同一模型再试一次，`X-GW-Attempt` 计入这次重试。客户端取消一律不计失败。实现见 `server/attempt_retry.go`、`provider/errors.go`。

### 5.4 效用打分

```
utility = wq·Quality − wc·EffectiveCost + ws·QuotaRemainRatio − wl·LatencyP95 − wr·HealthRisk
```

- `EffectiveCost`：订阅额度内返回 **0**（只扣配额窗口），按量模型按 `in·missPrice + hit·hitPrice + out·outPrice` 折算，并乘以当前时段系数（DeepSeek 空闲时段半价）。
- `QuotaRemainRatio`：剩余比例越高权重越大；订阅窗口临近重置时略提高权重（额度过期作废，应优先消耗）。
- `LatencyP95` / `HealthRisk`：来自近期滑动窗口统计。
- 默认权重：`{quality:0.45, cost:0.25, subscription:0.20, latency:0.07, risk:0.03}`，全部可热加载。

**结果示例**：C1 任务、`MiniMax` 额度余量 72% → `MiniMax-M4` 因 `EffectiveCost=0 + 订阅加权` 排第一；额度耗尽后该模型被硬过滤，`deepseek-flash`（空闲时段）升为首选。

**快续期套餐优先 `routing.renewal`（默认关闭，2026-12-28 新增，参考 magpie 的 smart 配方）**：订阅套餐的 5 小时窗口到点后剩余额度作废。开启后给「窗口将要重置」的订阅模型加 utility 附加分：`w.Subscription × 0.5 × urgency`，`urgency = 1 − 距重置小时数 / window_hours`（默认 6 小时，超过即 0，到点前 1 小时为 0.83，封顶 1）。只在同一 tier、同一 priority 的候选之间起作用（priority 仍先比较），窗口剩余为 0、没有快照或快照过期（>10 分钟）时不加分；重置时间取自额度快照的 `reset_at`。附加分写进决策日志的打分（`renewal_bonus`）与理由。

**同档优先级 `models[].priority`（默认 0，2026-12-28 新增）**：同一 tier 内通过全部硬过滤的候选先按 `priority` 降序、再按 utility 降序排序，用于指定先消耗哪个套餐的额度（例如 OpenCode Go 的 `deepseek-v4.1-flash` 配 `priority: 1`，MiniMax 的 light 模型保持 0，就能先用 OpenCode 额度；OpenCode 窗口用尽被额度闸门拦下后自然落到 MiniMax）。priority 只影响同档排序，不绕过能力、质量下限、熔断、额度闸门等任何硬过滤；strong 与 light 仍先按 tier 分区，不跨档。

**`strong_only` 质量优先模式（保留为可选项）**：`routing.mode: strong_only` 时，`auto` 与 `auto:strong` 等价 strong 档，复杂度分档只写入日志，不参与选型。适用场景是 `quality` 尚无测量依据、宁可保守的场景。

**2026-12-08 决策：默认切到 `complexity`**：复杂度分类器与成本优先档位选择已按上述精度修订实现，基线配置 `configs/config.yaml`、`configs/config.example.yaml` 与 `llmgw init` 模板的 `routing.mode` 均改为 `complexity`。依据是决策日志实测——`complexity` 模式运行 73 条请求，72 条成功，选型分布 `MiniMax-M3.1-Flash` 54 / `deepseek-flash` 12 / `deepseek-v4-pro` 7（C0 17 / C1 50 / C2 6），总成本 0.0115 元。C2 档仍强制 strong 档，兜底链为「其余 light → strong」，首选取失败时仍能升档保质量。`strong_only` 保留为配置项，需要时可通过 `routing.mode` 热切换回退。

**`auto:cheap` 不受 mode 影响**：`auto:cheap` 始终映射到 light 档（M3.1 Flash / `deepseek-flash`）。理由有二：这是客户端对后台小任务的显式选择（Claude Code 的 `ANTHROPIC_DEFAULT_HAIKU_MODEL`）；M0 实测 M3.1 Flash 的额度消耗速率约为 M4 的十分之一，让后台任务走 light 档能显著延长 5 小时窗口的可用时间（§6.5）。

### 5.5 决策与可解释性

每次请求输出 `Decision` 并写入日志与响应头 `X-GW-Decision`（Base64 JSON，避免 header 注入）：

```go
type Decision struct {
    Model, Provider, Tier string
    Mode          string     // strong_only | complexity | pinned
    PinSource     string     // header | request | alias | agent | client | global | ""
    RequestedModel string    // 客户端原始模型名，响应 model 字段原样回写
    Complexity    float64
    Reason        string     // "MiniMax 额度剩余 72%，边际成本 0，质量满足 C1"
    Scores        []ModelScore // 含每个候选的得分明细与落选原因；pin 时为空
    Fallback      []string   // 有序兜底链；pin 默认为空
    EstimatedCost float64
}
```

`ModelScore.RejectReason` 必须记录硬过滤在哪一步被剔除，便于回放与调参。

### 5.6 failover 与重试

- 兜底链由配置给出有序列表，默认 `["MiniMax-M4", "deepseek-v4-pro"]`，并**经过 §5.3 同一套硬过滤**后裁剪；`deepseek-flash` 只出现在 C0/C1 任务的兜底链里。
- 只重试**未产出输出 token** 的失败：连接失败、首包超时、429、5xx；401/400 参数错误不重试。
- 429 要区分两类：**限流类**按退避重试；**额度耗尽类**（响应体或 `anthropic-ratelimit-*` 指示套餐额度用尽）不重试，把该窗口标记为冷却（§6.5），直接切按量模型。
- 重试带指数退避 + jitter，`max_attempts` 默认 2；每次重试记录日志，防止重复计费口径混淆。
- 首包超时（可配，默认 30s）触发被动健康检测，连续超阈值则熔断该渠道。已实现（2026-12-08）：
  - 状态机：`closed → open`（连续失败 / 连续首包超时 / 窗口失败率）→ `cooldown` 到期 → `half-open` → 探测成功回 `closed`，探测失败立即重新 `open`。
  - 半开只放行**一个**探测请求（`health.Admit`），其余请求由硬过滤排除、走兜底链；探测超时自动释放名额，防止泄漏。客户端取消、密钥缺失等非渠道故障只归还名额，不计入失败。
  - 参数全部配置化（`health.*`）且热生效；失败率信号默认关闭（`failure_rate_threshold: 0`），避免新增信号在用户不知情时改变路由行为。
- **固定模型默认不跨模型 failover**：`pin.on_quota_exhausted` / `pin.on_unhealthy` 为 `fail` 时直接返回明确错误；只有配成 `fallback` 才在同档位内按 §5.3 过滤出兜底链（§5.7）。

### 5.7 固定模型直连（pin）

用于「明确要用某个厂商的某个模型」的场景，例如联调、对比评测、或订阅额度只想给单一模型用。固定模型**绕过自动路由**，但不绕过质量与能力底线。

**入口与优先级（从高到低）**

| # | 入口 | 形态 | 作用域 |
|---|---|---|---|
| 1 | 请求头 `X-GW-Model` | `deepseek/deepseek-v4-pro` | 单次请求；覆盖 body |
| 2 | 请求体 `model` | `provider/model` | 单次请求 |
| 3 | 别名表命中 | `model_aliases` 的值是 `provider/model` | 单次请求（按客户端写法） |
| 4 | Agent Profile `pin` | `agents.profiles[].pin` | 该 Agent 的所有请求 |
| 5 | 虚拟 Key `pin` | `server.api_keys[].pin` | 该 Key 的所有请求 |
| 6 | 全局 `routing.pin.model` | 例 `deepseek/deepseek-v4-pro` | 所有解析为 `auto*` 的请求 |

- 请求头与请求体同时指定且不一致时，以请求头为准，并在决策日志记录 `pin_conflict`。
- 全局 pin **默认不接管** `auto:cheap`：后台小任务仍走 light 档，避免 M4 这类高消耗模型把 5 小时窗口打满。需要连后台任务一起固定时设 `routing.pin.apply_to_cheap: true`。
- `X-GW-Pin: off` 对单次请求跳过 Agent / 虚拟 Key / 全局 pin，临时恢复自动路由；请求级显式 pin（`X-GW-Model` / `model=provider/model`）仍优先。
- 解析顺序在 Agent Profile 识别与别名解析之后、复杂度评分之前执行。

**语义**

1. **跳过复杂度分档与效用打分**，`Decision.Mode = pinned`，`Decision.Scores` 为空。
2. **仍做存在性与能力校验**：`provider` 必须已配置且模型在模型池中属于该厂商；`context_limit` / `vision` / `tools` / `json` 不满足时返回 `400 capability_mismatch` 或 `400 model_not_found`，**不静默降级**。provider 未知时按 §4.9 第 5 条当作未知模型名处理，不会误判为固定模型。
3. **仍做订阅额度闸门**：pin 到 MiniMax 订阅模型时照常 `Reserve`；默认额度不足直接 `429 quota_exhausted`，**不自动切换**。可配 `pin.on_quota_exhausted: fail | fallback`，默认 `fail`。
4. **仍看健康状态**：熔断打开时返回 `503 model_unavailable`，默认不切模型。可配 `pin.on_unhealthy: fail | fallback`。
5. `fallback` 的兜底链只允许同档位模型（strong 只能落 strong），并经 §5.3 硬过滤。
6. 固定模型照常计费、扣额度、写决策日志；响应 `model` 字段回写客户端原始名称，实际模型见 `X-GW-Decision`。
7. `X-GW-Model` 是网关控制头，**绝不**转发到上游；上游请求里不得出现该头。
8. pin 变更热生效；已发出的请求保持其解析时的决定，不中途换模型。

> **额度耗尽后的手动恢复**：默认 `fail` 不会自动换模型。操作者把模型切回 `auto`（请求级固定时）或执行 `llmgw model unpin`（持久 pin 时），自动路由会按 §5.3 的额度闸门过滤掉已耗尽的订阅模型，改选仍有额度的模型（如 DeepSeek 按量）。全局 pin 存在时客户端发 `model=auto` 仍会被 pin 接管，应使用 `llmgw model unpin` 或单次请求 `X-GW-Pin: off`。

**示例**

```bash
# 单次请求固定到 DeepSeek 的 pro 模型
curl -sS http://127.0.0.1:10007/v1/chat/completions \
  -H "Authorization: Bearer $GATEWAY_API_KEY" -H 'content-type: application/json' \
  -d '{"model":"deepseek/deepseek-v4-pro","messages":[{"role":"user","content":"只回复 OK"}]}'

# Agent 写死的模型名不方便改时，用头覆盖
curl -sS http://127.0.0.1:10007/v1/messages \
  -H "x-api-key: $GATEWAY_API_KEY" -H "anthropic-version: 2023-06-01" \
  -H "X-GW-Model: minimax/MiniMax-M4" -H 'content-type: application/json' \
  -d '{"model":"auto","max_tokens":64,"messages":[{"role":"user","content":"只回复 OK"}]}'
```

**CLI**

```bash
llmgw model pin deepseek/deepseek-v4-pro                    # 全局固定
llmgw model pin minimax/MiniMax-M4 --agent claude-code     # 只固定 Claude Code
llmgw model pin deepseek/deepseek-v4-pro --client codex    # 按虚拟 Key（api_keys[].name）
llmgw model unpin --agent claude-code
llmgw model pins                                           # 列出所有作用域的 pin
```

> 典型用法：Claude Code 固定 `minimax/MiniMax-M4` 消耗订阅额度，Codex 固定 `deepseek/deepseek-v4-pro` 走按量；全局 pin 用于临时把整个网关切到某一个模型。回到自动路由用 `llmgw model unpin`，或对单次请求加 `X-GW-Pin: off`（全局 pin 存在时，`model=auto` 仍会被 pin 接管）。

**对 `/v1/models` 的影响**：模型目录同时列出 `provider/model`（如 `minimax/MiniMax-M4`）与裸 ID（如 `MiniMax-M4`），并把全局 / 按 Agent 的 pin 结果通过 `description` 标注，便于 Agent 配置模型名时直接选用固定形式。

---

## 6. 订阅额度管理器

### 6.1 额度形态（按 M0 实测修正）

旧 Token Plan Max 账号的 `remains` 原始响应（快照时间 2026-12-07 16:47 北京时间）解析结果：

| 字段（`model_name: "general"`） | 值 | 含义 |
|---|---|---|
| `start_time` / `end_time` | 1796626800000 / 1796644800000 | 5 小时窗口为 2026-12-07 15:00 至 20:00（北京时间），**按整点对齐**，不是从首次使用起算的任意滚动 |
| `remains_time` | 11533694 ms | 距窗口重置的倒计时，等于 `end_time - 当前时间` |
| `current_interval_remaining_percent` | 34 | 5 小时窗口剩余百分比（整数）。与前一次快照（面板显示 45%、重置 3h 18m）相隔约 6 分钟，降了 11 个百分点 |
| `current_interval_total_count` / `current_interval_usage_count` | 0 / 0 | 文本模型不走次数口径，不能用这两个字段做除法 |
| `weekly_start_time` / `weekly_end_time` | 1796572800000 / 1797177600000 | 周窗口为周一 00:00 至下周一 00:00（北京时间），自然周 |
| `current_weekly_remaining_percent` | 100 | 周额度无限制 |
| `current_interval_status` / `current_weekly_status` | 1 / 3 | 语义未验证，网关不依赖 |
| `base_resp.status_code` | 0 | 0 表示成功，非 0 一律按同步失败处理 |

- `model_remains` 数组里还有 `model_name: "video"`（窗口为自然日 00:00 至 24:00），与网关无关，忽略。
- 消耗速率按模型不同：M3.1 Flash 每 5 小时约 150M token，M4 只有十几 M token。同一个百分比下，M4 的 token 预算约为 M3.1 Flash 的十分之一。
- 结论：窗口上限**不能写成固定 token 数**。本地计数只能做在途估算，真正的闸门是官方百分比；窗口边界直接取接口的 `start_time` / `end_time`，网关不自己推算。

```go
type RemainsEntry struct {
    ModelName       string  `json:"model_name"`
    StartTime       int64   `json:"start_time"`                          // ms
    EndTime         int64   `json:"end_time"`                            // ms
    RemainsTime     int64   `json:"remains_time"`                        // ms
    IntervalPercent float64 `json:"current_interval_remaining_percent"`
    WeeklyStartTime int64   `json:"weekly_start_time"`
    WeeklyEndTime   int64   `json:"weekly_end_time"`
    WeeklyPercent   float64 `json:"current_weekly_remaining_percent"`
}
type RemainsResponse struct {
    ModelRemains []RemainsEntry `json:"model_remains"`
    BaseResp     struct {
        StatusCode int    `json:"status_code"`
        StatusMsg  string `json:"status_msg"`
    } `json:"base_resp"`
}
type QuotaSnapshot struct {
    PctRemaining float64   // 通用 5 小时窗口剩余百分比，0~100
    WindowStart  time.Time // = start_time
    ResetAt      time.Time // = end_time
    SyncedAt     time.Time
}
```

### 6.2 三层：官方百分比闸门 + 在途估算 + 在线校准

| 层 | 作用 | 机制 |
|---|---|---|
| 官方快照（Remote） | 闸门：剩余百分比与窗口边界 | 后台 goroutine 按 `interval`（默认 30s）调 `GET https://www.minimax.cn/v1/token_plan/remains`，`Authorization: Bearer <订阅Key>`；取 `model_name == "general"` 的条目，把 `pct_remaining`、`window_start`、`reset_at` 写入 Redis `quota:remote:{plan}`，带 `synced_at` |
| 在途估算（Inflight） | 挡住两次同步之间的并发超发 | 每个在途请求按 `est_pct = est_tokens / tokens_per_window[model]` 预扣；`tokens_per_window` 是「100% 窗口对应多少 token」的校准值 |
| 在线校准（Calibration） | 修正 `tokens_per_window` | 每次结算后若已有更新的快照，计算 `tokens_used / pct_delta` 作为观测值，用 EWMA 更新该模型的校准值；跨重置点的观测丢弃 |

**在途的口径：只含「已预扣未结算」的请求**（2026-12-09 修正）。结算时释放预扣占用，
已结算的消耗不再留在在途里。原因是官方快照是权威，每 30 秒同步一次，已经把这笔消耗
算进剩余百分比；本地再留一份，闸门判据「剩余 - 在途 - 安全余量」会把同一笔消耗
扣两次。实测当日上午在途一度高达 23%（等于近 10 分钟的已结算消耗），而官方剩余只有
26%，可用额度被算成 3%，订阅模型大面积误拒，流量全落到按量计费，3.5 小时多花 15 元。

代价是官方快照同步前存在一个同步周期（约 30 秒）的超发窗口，按当时 2.3%/分钟 的
消耗速率约 1.2% 的窗口额度，取舍可接受。

判定规则：

1. 同步新鲜（`now - synced_at < stale_after`，默认 2 分钟）：`pct_remaining - inflight_pct - safety_pct >= est_pct` 才放行。自用场景把余量设为 0，订阅额度要全部用完。
2. 同步过期：同样不留余量（`stale_safety_pct = 0`）；超过 10 分钟未同步则不再放行订阅模型，回落 DeepSeek。
3. 接口认证失败或返回「无有效套餐」：告警并停止放行订阅模型，不盲目放行。
4. 订阅费已沉没，额度内 `EffectiveCost=0`；闸门不过则硬过滤，路由自动切 DeepSeek，无需人工干预。

> **关于消耗速率校准**：百分比是整数，M4 的 1% 约 15 万 token，单个小请求测不出变化，所以**不做合成请求校准**（既浪费额度又不可靠）。改为上线后用真实流量在线校准（第三层），初值取用户实测的 M4 约 15M、M3.1 Flash 约 150M。缓存命中 token 是否按全额计入窗口，同样靠在线校准的观测值判断。

### 6.3 预扣 → 结算 → 回滚

| 操作 | 时机 | 动作 |
|---|---|---|
| `Reserve(ctx, modelID, estTokens)` | 路由选中订阅模型、发上游前 | Lua 原子检查「远程百分比 - 在途 - 安全余量」并预扣 `est_pct`，返回 `reserveToken` |
| `Settle(ctx, token, usage)` | 成功拿到 usage | 释放在途占用（消耗交由官方快照反映，不在本地重复计入）；把 `(tokens, 时间)` 记入校准样本 |
| `Release(ctx, token)` | 上游失败 / 客户端取消 / 参数错误 | 在途值全额回滚 |

### 6.4 Redis Lua 原子预扣（示意）

```lua
-- KEYS[1]: quota:remote:{plan}     官方快照的剩余百分比（0~100）
-- KEYS[2]: quota:inflight:{plan}   在途预扣百分比
-- ARGV[1]: est_pct                 本次预扣
-- ARGV[2]: safety_pct              安全余量
-- ARGV[3]: ttl（秒）
local est = tonumber(ARGV[1])
local safety = tonumber(ARGV[2])
local rem = tonumber(redis.call('GET', KEYS[1]) or '0')
local inf = tonumber(redis.call('GET', KEYS[2]) or '0')
if rem - inf - safety < est then return 0 end
redis.call('INCRBYFLOAT', KEYS[2], est)
redis.call('EXPIRE', KEYS[2], ARGV[3])
return 1
```

> 生产实现需补充：在途值用明细（每条预扣带 `reserveToken` 与 TTL，Lua 内求和）而不是单个累加 key，否则进程崩溃后预扣无法回收；`reserveToken` 幂等；快照过期与 Redis 不可用时的降级（默认：**拒绝订阅模型，回落按量模型**，绝不盲目放行导致超额）。

### 6.5 额度耗尽、冷却与分配

- 上游返回额度耗尽类 429（§5.6）：立即触发一次同步；把窗口写入 `quota:cooldown:{plan}`，TTL 取 `reset_at - now`；冷却期内直接判为耗尽，不再重复撞上游。
- 5 小时窗口会重置，用不完就作废：`pct_remaining` 高时尽量用订阅（边际成本 0）。
- `pct_remaining` 低且重置还远时，订阅额度应留给高价值请求：`auto:cheap` 走 light 档（M3.1 Flash，消耗速率约为 M4 的十分之一）；复杂度路由解锁后 C0/C1 也走 light 档。
- `/admin/quota` 提供手动校准（把 `pct_remaining` 设为控制台读数）与冷却清除，写回 Redis 并记审计日志。
- **同模型按量 Key 切换（已实现，2026-12-08）**：`routing.on_subscription_exhausted: payg` 时，额度闸门拒绝的订阅模型不会被硬过滤，而是带 `payg` 标记保留在候选集（不享受订阅加权、效用按按量成本计算）；执行层跳过订阅预扣，改用该厂商 `payg_key_env` 的 Key，成本按 `pricing` 下的按量价格计入决策日志与成本指标。默认值 `route` 保持原行为（改选其他模型）。启用 payg 时启动校验要求每个订阅模型的厂商都配置 `payg_key_env`、且模型有按量价格；固定模型仍按 `pin.on_quota_exhausted` 处理，不参与 payg。

**临时放行按量兜底（2026-12-17，`llmgw payg on`）**：额度用尽时手上还有活要干，用 `llmgw payg on` 临时放行按量模型（默认 2 小时后自动失效，也可用 `llmgw payg on 30m` 指定），活干完 `llmgw payg off` 关掉。开关状态只在内存里，进程重启即失效（默认不花钱）。三重保险：按量模型只在订阅接不了时进候选集（§5.3 两遍评估）、到期自动失效、**订阅额度恢复后自动关闭**（判定口径是「够不够接一个 12.8 万 token 的请求」，免得额度只剩一点点时被一个小请求误关）。

**默认不自动用按量模型（2026-12-16，`routing.allow_payg_fallback`）**：默认关闭。额度用尽时网关直接返回「订阅额度不足」，不自动改选 DeepSeek 这类按量端点；`on_subscription_exhausted: payg`（同模型改用按量 Key）同样属于自动花钱，一并关闭。上游回 2056（Token Plan 用量上限）时，客户端拿到的也是 `insufficient_quota`（429），而不是笼统的「上游限流」——按量兜底关着时，再重试也只是再撞一次同样的额度墙。

> **为什么默认关闭**：2026-12-16 排查 DeepSeek 扣费时发现，MiniMax 的 5 小时窗口一用完，网关就把流量自动切到 DeepSeek 的按量端点——决策日志里 211 实例 12-08 到 12-14 有 1422 次 DeepSeek 调用、约 54 元，247 实例 12-11 到 12-16 有 464 次、约 22 元，全部是额度闸门硬过滤掉订阅模型后的自动改选，用户完全不知情。开关打开即恢复旧行为。

**周/月限额与免费模型自动兜底（2026-12-31）**：

- 额度闸门此前只看 5 小时（rolling）窗口，周/月窗口只同步展示。现在周/月任一窗口见底（剩余 <=1%）或官方状态非 ok，该套餐模型同样被硬过滤，路由器自动改选其他可用模型。
- 新增 `free_models` 配置：定期请求 provider 的 `/models` 接口（如 OpenCode Go `https://opencode.ai/inference/go/v1/models`），把 `cost.text.input/output.price == 0` 的 chat 模型加入模型池（无套餐、无定价，即免费池，不占订阅额度）。名单会变化，默认 6h 重拉（可配 `interval`，失败后 5 分钟重试并保留上次结果），结果写入 `config.Store` 的动态模型叠加层，热加载/重启后保留。
- 免费模型带 `tier/quality/priority`（来自配置，接口没有质量信息）。与 opencode 订阅模型同优先级时，订阅模型有订阅加权，额度充足时仍优先订阅；5 小时/周/月任一窗口见底后订阅模型被硬过滤，请求按 priority 落到免费模型（例如 OpenCode 免费的 contributor 模型），不需要人工干预。
- 接口缺 `cost` 字段的模型一律不当作免费；价格字段用指针区分「缺失」与「0」。
- 接口标了 `go.limited_regions: true` 的免费模型不纳入（部署地区不可用，调用会 403）；标了 `go.training: true` 的默认不纳入，需配置 `allow_training: true` 且账号已在提供方控制台开启「允许用于训练的端点」才纳入。

**2026-12-15 补充（额度耗尽链路的实现细节）**：

- **按文案判定，不按 `error.type`**：MiniMax 额度耗尽的响应体是 `{"error":{"type":"rate_limit_error","message":"已达到 Token Plan 用量上限…… (2056)"}}`，`type` 与普通限流相同。按类型判会把普通限流也当成额度耗尽，把整个订阅冷却到窗口重置。
- **收到后先同步一次，再决定冷却长度**：官方快照每 30 秒才更新一次，窗口见底的那段时间里请求会继续照发并被拒（2026-12-14 10:37 连丢 4 个请求即此）。因此上游报额度耗尽时立刻同步一次，以最新读数为准：窗口确实空了才冷却到 `reset_at`；读数仍然充足说明触发的是速率，短冷却（30 秒）即可，不把订阅封到下一个窗口。
- **同一次请求的兜底链跳过同套餐的其它模型**：额度是套餐级的，MiniMax-M3.1-Flash 判耗尽时同套餐的 MiniMax-M4 必然同样被拒。跳过它，第二次尝试才能落到另一个厂商；被跳过的候选不计入 `max_attempts`（该上限按真实上游调用次数计）。
- **逐跳记录上游错误**：兜底成功时最终错误为空，光看它无法判断第一跳错在哪。决策日志新增 `attempt_errors`，记录每次尝试的模型名与错误摘要（含上游限速响应头）。

---

## 7. 成本模型与降本策略

### 7.1 成本计算

```go
func EffectiveCost(m ModelSpec, u Usage, now time.Time, hitRatio float64) float64 {
    if m.PlanID != "" { return 0 } // 订阅额度内，只扣窗口
    p := m.Pricing.At(now)          // 按高峰/空闲选价（缓存命中价同样分峰谷）
    in := float64(u.InputTokens-u.CacheReadTokens) * p.InputMiss / 1e6
    hit := float64(u.CacheReadTokens) * p.CacheHit / 1e6
    out := float64(u.OutputTokens) * p.Output / 1e6
    return in + hit + out
}
```

`Pricing` 全部配置化，含高峰/空闲时段定义（北京时间工作日 9:00–12:00、14:00–18:00 为高峰）。

### 7.2 降本手段（按投入产出排序）

| 优先级 | 手段 | 预期收益 | 阶段 |
|---|---|---|---|
| P0 | **稳定前缀**：固定 system prompt / 工具定义逐字不变并置于最前，命中厂商前缀缓存 | DeepSeek flash 输入 2 元 → 0.04 元/百万（50×），零额外组件 | P0 内置规范 |
| P0 | L1 精确缓存（规范化 prompt 哈希） | 重复请求零成本、零误判 | P1 |
| P0 | 上下文裁剪（滑动窗口 + 超阈值摘要、去重 system、按档位限 `max_tokens`） | 直接减少输入/输出 token | P1 |
| P1 | 分时段调度：`X-GW-Deferrable` 离线任务延到空闲时段 | DeepSeek 半价 | P1 |
| P1 | L2 语义缓存（embedding + 余弦 ≥0.90；`temperature>0` / 工具调用时跳过） | 相似问法复用，需防误命中 | P2 |
| P2 | 级联升级（小模型先答、置信度低升强模型） | 只在延迟容忍场景开，防成本翻倍 | P2 |

> **分时段调度（已实现，2026-12-08）**：请求带 `X-GW-Deferrable: true` 且当前处于高峰时段时，网关把原始请求体入队并立即返回 `202` 与任务 ID（`Location: /v1/tasks/{id}`，带 `Retry-After`）；空闲时段由后台 worker 取出，按原协议重新解码并走与在线请求相同的生命周期，结果保存后用同一端点轮询回放。
>
> - 只延迟非流式请求；流式请求立即执行并在响应头 `X-GW-Deferred: stream` 说明原因。请求体超过 `scheduling.max_task_bytes` 时直接执行（`X-GW-Deferred: body_too_large`），避免把巨大的 Agent 上下文塞进队列。
> - 队列满时返回 `503 deferral_queue_full`，**不**静默按高峰价执行；全天都是高峰时同样直接执行。
> - 认证头（`Authorization` / `x-api-key` / `Cookie`）不入队，只保存 client 名称与白名单请求头；回放时注入身份，不经过认证与 RPM/并发中间件，也不再消耗 TPM 预检额度。
> - 队列后端与额度一致：配置 Redis 用 Redis（重启保留），否则进程内存储（重启丢失排队任务）。
> - 结果与任务按 client 隔离，其他虚拟 Key 轮询同一任务返回 404。

> **稳定前缀校验（已实现，2026-12-08）**：
> - **golden 断言**：`internal/server/prefix_test.go` 对三套协议断言上游收到的 messages 与工具定义和客户端发出的顺序、内容逐字一致（无重排、无注入、system 数组不合并、工具参数逐字透传），且下一轮的上游请求必须以上一轮为前缀。
> - **运行时校验**：`cache.Tracker` 按会话（虚拟 Key + Agent + 首条 user 消息）记住上一轮的 system、工具定义与每条历史消息的哈希，逐轮比对；结论 `prefix_state`（`first` / `stable` / `changed`）与原因 `prefix_break`（`system` / `tools` / `history` / `trimmed`）写入决策日志与 `X-GW-Decision`，指标 `llmgw_prefix_breaks_total` 按原因计数。不转发上游的字段（thinking、`cache_control`、工具参数的 key 顺序）不参与比对。
> - **局限**：chat / messages 没有会话 ID，首条消息相同的两个对话会被当成同一个，偶发一次误报；网关自己裁剪上下文时记为 `trimmed`；缓存命中不经过上游，不复用原始请求的结论，记录中 `prefix_state` 为空。

> **稳定前缀规范**（上游是自动前缀缓存，前缀逐字稳定是唯一可控变量）：网关不得重排 messages、不得在 system 前注入时间戳或随机 ID、不得把 system 数组合并为单个字符串（Claude Code 归因块要求独立数组项）；工具定义的顺序与 JSON 序列化必须确定（Go map 统一按 key 排序）；历史消息里的 `reasoning_content` 等扩展字段不得回写到上游（是否触发 400 在 M1 实测）。缓存键按「规范化后的完整 prompt」计算；`X-GW-Cache: off` 可显式关闭。前缀命中率必须用 `cache_read_tokens` 实测验证，不能只看厂商文档。

> **会话粘性与换模型代价（已实现，2026-12-15）**：上游的自动前缀缓存**按模型存**，换模型就要把整段上下文按全价重发。实测同一段对话里，连续用同一个模型的请求缓存命中率 96.8%（未命中输入每次约 3 千 token），换模型的请求只有 58.8%（未命中输入每次约 3.3 万 token，是前者 10 倍）。
> - **粘性**：`routing.sticky` 打开后，上一段对话（会话键 = 虚拟 Key + Agent + 首条 user 消息，与前缀追踪同一个键）上一轮实际用过的模型获得 `bonus`（默认 0.02）的效用加成。**只影响排序**：额度闸门、熔断、质量下限、上下文上限一律照常生效，粘性不能把不可用的模型选回来。
> - **不跨档位**：订阅模型跨档位（M4 与 M3.1-Flash）按实测差 10 倍窗口消耗（1 个百分点 = 12.8 万 M4 token = 124 万 M3.1-Flash token），那不是缓存能换回来的，因此粘性只在同一档位内生效；档位分层与「C0/C1 优先 light 档」的省额度规则不受影响。
> - **可见化**：决策日志新增 `sticky_model` / `sticky` / `switched` / `switched_from`，用量明细新增 `switched_from` / `sticky_hit` 两列，汇总接口给出 `switched`（换模型请求数）与 `switched_uncached`（这些请求未命中缓存的输入 token，即「因为换模型而多付的钱」的量级），CLI 用量表与看板各有一列/一项。
> - **L1 精确缓存的定位**：它只服务**非流式**请求（`chat.go` 里 `!req.Stream` 才查缓存），Claude Code 全部走流式，所以看板上的 L1 命中率长期为 0 属正常，不是故障；看板上已标注。真正省钱的是上游的前缀缓存。

> RouteLLM 的省成本前提是**只调用一次模型**；本设计不做「多模型生成再择优」，也不默认开启级联。

---

## 8. 质量保障与可观测

- **影子流量**：按比例把同一请求额外发给强模型，只记录不返回，对照计算「质量保持率」。P0 阶段 `auto` 默认走 strong，不需要影子，默认比例 **0**；打开复杂度路由后设为 2%。已确认的实现口径（2026-12-07）：
  - **抽样条件**：仅当主路由落到非 strong 档且不是固定模型（pin）时抽样；按 `request_id` 哈希做确定性抽样，同一请求可复现；`X-GW-Shadow: off` 单次关闭。
  - **基线模型**：`telemetry.shadow_model` 显式指定，否则在满足能力与健康约束的 strong 档里取 `quality` 最高者，优先额度闸门放行的模型。
  - **执行隔离**：影子调用走独立 context 与超时，不受客户端断开影响；不写健康状态、不占限流名额（另有 `shadow_max_concurrent` 上限）；但真实消耗额度与费用，因此同样走额度预扣与结算，并计入独立指标 `llmgw_shadow_*`。
  - **留存原文**：影子日志（`telemetry.shadow_log`）单独文件，保存渲染后的 prompt、工具定义与两份输出，按字段上限截断；这是 §12「不记录完整 prompt」的唯一例外，需单独设保留期。`shadow_store_content: false` 时只记元数据与 `prompt_hash`。
  - **质量判定**：LLM 盲评。`scripts/shadow_report.py` 用强模型对两份输出做 A/B 盲评（按 `request_id` 决定是否交换位置以消除位置偏置），质量保持率 =（主路由胜 + 0.5 × 平局）/ 已评审数，并给出自助法 95% 置信区间。
  - **成本口径**：订阅额度内模型 `EffectiveCost=0`，按量口径的成本削减率会偏高，因此同时报告「窗口消耗削减率」（按 token 折算到 5 小时窗口的百分比）。
- **回归集**：保留 200~500 条真实 prompt，定期跑「全强模型基线」与「路由结果」对比。P0 阶段只观测，不设硬承诺。参考口径：RouteLLM 在 MT-Bench 上是质量保持 95%、成本削减 85%，但 MMLU 只有 45%、GSM8K 只有 35%，2026 年独立复现约 31.7%；编程 Agent 流量的任务分布不同，不可照搬。打开复杂度路由的门槛由实测数据决定。`scripts/regression.py` 对回归集逐条跑 `auto` 与 `auto:strong`，盲评后出同口径报表；路由与基线选中同一模型的用例会在报表中单列提示。
- **质量下限硬约束**（§5.3 第 1 条）是保质量的主要机制；`X-GW-Quality: high` 可强制走 strong 档。
- **决策日志字段**：`request_id`、时间戳、协议、决策与理由、provider/model、复杂度分、候选中各模型得分与落选原因、`input/output/cache tokens`、TTFT、总耗时、`EffectiveCost`（元）、额度扣减、fallback 次数、缓存命中、usage 是否估算。
- **Prometheus 指标**：请求数（按协议/虚拟 Key/Agent/模型/档位/状态）、TTFT / 总延迟直方图（按协议/虚拟 Key/Agent）、token 与成本计数器（按虚拟 Key/模型）、缓存命中率、额度余量 gauge、熔断状态、路由决策分布、影子流量与延迟任务计数。配套看板 `deploy/grafana/llmgw-dashboard.json`（6 组 31 面板，顶部按虚拟 Key / Agent / 模型过滤）；`internal/metrics` 的测试通过 `Describe` 枚举全部采集器，校验看板引用的指标名与标签均已注册、且已注册指标都出现在看板中（不能用 `Gather()`：未被观测过的 Vec 不会出现在 Gather 结果里）。
- **热加载**：`α`、权重、定价、模型池、fallback 链、pin 通过 `SIGHUP`、fsnotify 或 `llmgw config set` 生效，改配置不改代码、不重启丢连接（§10.4）。

---

## 9. 配置规范（config.yaml）

### 9.0 两层配置：网关自身与上游厂商

配置分两层，可以放在两个文件里：

| 层 | 文件 | 内容 |
|---|---|---|
| 网关自身 | `config.yaml` | server / admin / ui / isolation / health / redis / protocols / agents / routing / cache / scheduling / telemetry |
| 上游厂商 | `upstream.yaml` | providers / models / pricing / plans / model_aliases |

`llmgw serve -c <主配置> --upstream <上游配置>`（`--upstream` 可给多次，按顺序叠加）。

上游文件只允许那五个顶层段，写别的段直接报错——避免「以为改了上游、其实改的是网关」。
段内字段与主配置同一标准严格校验。合并规则：

- providers / pricing / plans / model_aliases 是映射，深度合并：同名条目上游覆盖基线，基线独有的保留；
- models 是列表，**按 id 合并**而非整体替换——整体替换会让基线里 `routing.fallback` 引用的模型凭空消失，校验直接失败；
- 运行时覆盖文件（`data/overrides.yaml`）优先级最高。

依赖模型池的校验（模型池非空、fallback 与固定模型引用的模型存在）必须等合并之后再做，
所以单独校验主配置时跳过这一组检查（`config.LoadBase`）。

CLI 的 `config set --base` 按路径自动归属：上游段的路径写上游文件，其余写主配置；
`--upstream` 可显式指定。

### 9.1 主配置字段

```yaml
server:
  addr: "127.0.0.1:10007"    # 本机 Agent 场景默认只监听 loopback
  read_timeout: 30s
  write_timeout: 0s          # SSE 长连接，不设全局写超时
  first_byte_timeout: 30s
  max_body_bytes: 10485760
  max_concurrent_streams: 64
  api_keys: []               # 虚拟 Key 默认在看板/CLI 创建（存入 server.key_file）
  key_file: "data/virtual-keys.json"  # 托管 Key 落盘位置（JSON，0600）
  # 可选：从环境变量注入时再写；可加 expires_at 到期轮换、pin 固定模型
  # - { name: batch, env: GW_KEY_BATCH, pin: "deepseek/deepseek-v4-pro" }

admin:                       # 管理面：CLI 与 loopback 管理 API，见 §10
  enabled: true
  addr: "127.0.0.1:10008"     # 必须回环；不要暴露到 0.0.0.0
  token_env: GW_ADMIN_TOKEN  # 未设置时读 token_file，仍无则 serve 自动生成并落盘
  token_file: "~/.llmgw/admin-token"
  token_shared: true          # 令牌文件对所有本地用户可读（默认）：本机任何用户都能用 llmgw 命令
                              # 置 false 收紧为 0600/0700，此时其他用户需自己复制令牌或设 GW_ADMIN_TOKEN
  overrides_file: "data/overrides.yaml"   # CLI config set 的持久化覆盖
  audit_log: "logs/admin-audit.jsonl"
  max_body_bytes: 1048576
  # allow_non_loopback: false             # 默认禁止；非回环必须显式开启并接受高危告警

ui:                           # Web 只读看板，见 §10.8
  enabled: true
  addr: "127.0.0.1:10009"    # 绑 0.0.0.0 可在局域网用手机访问；须用管理令牌登录
  session_ttl: 12h
  read_only: true            # 只读看板；不开放配置写接口

isolation:                   # 多 Agent 并发共存，见 §4.14
  cache_key_include_client: true
  response_state_namespace: client   # previous_response_id 按 client 隔离
  limits:
    per_agent: { rpm: 120, tpm: 200000, concurrent: 16 }
    global:    { concurrent: 64 }

health:                      # 熔断与健康判定（§5.3 / §5.6），全部热生效
  failure_threshold: 5       # 连续失败达到该次数即熔断
  cooldown: 30s              # 熔断持续时长，到期后进入半开（只放行一个探测）
  probe_timeout: 30s         # 半开探测超过该时长未归还则自动释放名额
  timeout_threshold: 3       # 连续首包超时达到该次数即熔断
  failure_rate_threshold: 0  # 窗口失败率达到该值即熔断；0 = 关闭该信号（默认）
  failure_rate_window: 50    # 失败率滑动窗口大小（请求数）
  failure_rate_min_samples: 20
  latency_window: 50         # 延迟滑动窗口样本数（用于效用打分的 P95）

redis:
  addr_env: REDIS_ADDR
  password_env: REDIS_PASSWORD
  db: 0
  pool_size: 32
  responses_ttl: 720h        # Responses API 会话状态保留期

protocols:
  chat_completions: { enabled: true }
  anthropic_messages: { enabled: true, version: "2023-06-01" }
  responses: { enabled: true }

agents:                          # Agent Profile，见 §4.8 / §4.12
  identify_header: "X-GW-Agent" # 显式覆盖识别结果，便于自定义 Agent 与调试
  unknown_model: route          # route | reject | passthrough；未知模型名默认按 auto 路由
  auth_headers: ["x-api-key", "authorization"]   # 都给时以第一个为准
  profiles:
    - name: claude-code
      protocol: messages
      base_url_hint: origin     # 必须裸 origin，客户端自行拼 /v1/messages
      # pin: minimax/MiniMax-M4          # 可选：该 Agent 固定模型，见 §5.7
      features: { count_tokens: true, beta: true, thinking: true, cache_control: true, tool_use: true, model_discovery: true }
      default_hints: { quality: balanced }
    - name: codex
      protocol: responses
      base_url_hint: v1
      # pin: deepseek/deepseek-v4-pro    # 可选：该 Agent 固定模型，见 §5.7
      features: { model_discovery: true, previous_response_id: true, tool_use: true, stream_required: true }
      default_hints: { quality: balanced }
    - name: minimax-code
      protocol: messages
      base_url_hint: origin
      features: { thinking: true, cache_control: true, tool_use: true, long_context: true }
      default_hints: { quality: high }
    - name: workbuddy           # 已确认：界面标注「仅支持 OpenAI 兼容协议 API」
      protocol: chat            # 固定 Chat Completions，非 messages / responses
      base_url_hint: v1
      # 仅 Bearer 认证；Anthropic 专有字段（x-api-key / cache_control / thinking）均不适用
      features: { tool_use: true, model_discovery: true, stream_required: true }
      default_hints: { quality: balanced }
    - name: openai-generic      # Cline / Cursor / OpenCode / Qwen Code / Goose / Continue / Roo
      protocol: chat
      base_url_hint: v1
      features: { tool_use: true, model_discovery: true }

model_aliases:                  # 客户端硬编码名 → 内部模型 / 档位，见 §4.9
  claude-sonnet-4-6: auto:strong
  claude-opus-4-1: auto:strong
  claude-haiku-4-5: auto:cheap
  "MiniMax-M4[1m]": MiniMax-M4
  MiniMax-M2.7: MiniMax-M4
  gpt-5-codex: auto:strong
  gpt-5.1: auto
  qwen3.7-max: auto:strong

providers:
  deepseek:
    base_url: "https://api.deepseek.com"
    api_key_env: DEEPSEEK_API_KEY
    timeout: 120s
  minimax:
    base_url: "https://api.minimax.cn/v1"
    subscription_key_env: MINIMAX_SUB_KEY   # 订阅 Key，用于套餐额度与 remains 接口
    payg_key_env: MINIMAX_PAYG_KEY          # 按量 Key，用于额度耗尽后的按量调用；两者不可互换
    timeout: 120s
    text_tool_call: true                    # 上游把工具调用写成正文文本时由网关转回结构化工具调用（默认 false）

pricing:                     # 2026-12-07 与 DeepSeek 官方定价页核对一致；单位 元/百万 token
  peak_hours: "Mon-Fri 09:00-12:00,14:00-18:00 Asia/Shanghai"   # 不含中国法定节假日
  deepseek-v4-pro: { peak: {in: 9.0, out: 27.0, cache_hit: 0.30}, off: {in: 4.5, out: 13.5, cache_hit: 0.15} }
  deepseek-flash:  { peak: {in: 2.0, out: 8.0,  cache_hit: 0.04}, off: {in: 1.0, out: 4.0,  cache_hit: 0.02} }

plans:
  minimax_tokenplan_max:        # 旧 Token Plan Max 月度会员（已停售，需保持自动续费）
    sync:
      enabled: true
      url: "https://www.minimax.cn/v1/token_plan/remains"
      key_env: MINIMAX_SUB_KEY
      interval: 30s
      stale_after: 2m
      # 响应字段映射待拿到原始 JSON 后填写，确认前不写死
    window:                     # 文本模型共用的「通用」5 小时窗口，接口只给剩余百分比
      name: general_5h
      api_model_name: general   # remains 响应里 model_remains[].model_name
      safety_pct: 0             # 不留余量：订阅额度要全部用完，不用就浪费
      stale_safety_pct: 0       # 同步过期时也不留余量；仍受 hard_stop_after 兜底
      hard_stop_after: 10m      # 超过这个时长未同步则不再放行订阅模型
    week: unlimited             # 控制台显示「无限制」
    ignore: [video]             # 视频额度与网关无关
    consumption:                # tokens_per_window：100% 窗口对应多少 token；初值来自实测，运行时在线校准
      MiniMax-M4: 15000000          # 「十几 M」
      MiniMax-M3.1-Flash: 150000000 # 「将近 150M」

models:                       # quality 全部是占位值，没有测量依据；M4 之后用影子流量与回归集校准
  # 引用形式：<provider>/<id>（如 minimax/MiniMax-M4，用于固定模型）；裸 id 在全局唯一时等价
  - id: MiniMax-M4
    provider: minimax
    tier: strong
    plan: minimax_tokenplan_max   # 消耗「通用」5 小时窗口；周额度无限制
    quality: 0.92             # 占位
    capabilities: [reasoning, code, tools, json, vision]   # 2026-12-17 实测：支持图片输入
    context_limit: 1000000    # 用户确认：1M
    max_output: 262144        # 第三方目录口径，待核实
  - id: MiniMax-M3.1-Flash
    provider: minimax
    tier: light
    plan: minimax_tokenplan_max   # 同上；消耗速率约为 M4 的十分之一
    quality: 0.78             # 占位
    capabilities: [tools, json, vision]
    context_limit: 1000000    # 待核实
  - id: DeepSeek-Flash         # MiniMax 上的三方模型 DeepSeek V4.1 Flash（1214）
    provider: minimax
    tier: light
    plan: minimax_tokenplan_max
    quality: 0.80             # 占位；高于 M3.1-Flash 的 0.78，light 档首选
    thinking: adaptive       # 模型级思考开关，见下
    thinking_effort:         # C0 不思考、C1 低强度、C2 高强度
      c0: off
      c1: low
      c2: high
    capabilities: [vision, tools, json]
    context_limit: 1000000
    max_output: 393216        # 实测上限
  - id: deepseek-v4-pro
    provider: deepseek
    tier: strong
    quality: 0.95
    capabilities: [reasoning, code, tools, json]
    context_limit: 1000000
    max_output: 384000
  - id: deepseek-flash
    provider: deepseek
    tier: light
    quality: 0.80
    capabilities: [vision, tools, json]
    context_limit: 1000000
    max_output: 384000
```

**报表显示前缀 `providers[].display_prefix` / `models[].display_name`（2026-12-29 新增）**：只影响看板与用量报表里显示的模型名，不改模型 ID、请求名与上游调用。显示名 = `display_prefix + "-" + (display_name 或模型 ID)`，例如 opencode 的 `deepseek-v4.1-flash` 显示为 `oc-deepseek-v4.1-flash`、`deepseek-v4-pro-oc` 用 `display_name: deepseek-v4-pro` 显示为 `oc-deepseek-v4-pro`，minimax 渠道显示 `mm-...`，deepseek 按量渠道显示 `dp-...`。用量接口（`/admin/usage/*`）、`llmgw usage` 与 Web 看板的模型池/用量/最近记录都按显示名输出；`llmgw model list` 与配置仍用真实 ID。

**上游模型名 `models[].upstream_model`（可选，2026-12-29 新增）**：模型 ID 在整个模型池里必须唯一，定价、额度折算与用量都按 ID 记；同一上游模型经不同厂商渠道接入时（例如 DeepSeek 按量渠道的 `deepseek-v4-pro` 与 OpenCode Go 套餐的 `deepseek-v4-pro-oc`），用 `upstream_model` 指定真正发给上游的模型名，ID 只在本网关上用。

**模型级思考开关 `models[].thinking`**（2026-12-18，MiniMax 的 `DeepSeek-Flash` 实测）：

| 取值 | 行为 |
|---|---|
| 省略 | 网关不发 `thinking` 字段，保持旧行为 |
| `auto` | 跟随客户端：客户端 thinking 为 `enabled` / `adaptive`，或 `reasoning_effort` 非空就开，否则关 |
| `enabled` / `disabled` | 强制开 / 关；关时不再发 `reasoning_effort` |
| `adaptive` | 网关按任务复杂度档位自己定：C0 不思考、C1 低强度、C2 高强度；客户端的 `thinking` 与 `reasoning_effort` 在这个模式下不作数 |

`models[].thinking_effort`（仅 `adaptive` 模式生效）按档位指定强度，键为 `c0` / `c1` / `c2`，
值为 `low` / `medium` / `high` / `off`；缺省阶梯是 C0 不思考、C1 低强度、C2 高强度。
档位来自复杂度评分（§5.2），固定模型的请求也会补一次评分。

- 上游 `thinking.type` 只认 `enabled` / `disabled`，其它值 400；`thinking=disabled` 与 `reasoning_effort=high` 同时给出时以上游 `thinking` 为准。
- MiniMax-M4 与 M3.1-Flash 强制自适应思考，收到 `disabled` 直接 400，所以这两个模型只能省略。
- Claude Code 2.1.337 对模型名 `auto` 默认发送 `thinking={type:adaptive, display:omitted}` + `output_config.effort=high`，因此 `auto` 对 Claude Code 等于常开；要省 token 必须写 `disabled`。

```yaml
routing:
  mode: complexity           # complexity（默认，按复杂度分档，C0/C1 优先 light 档）| strong_only（auto 等价 auto:strong）
  alpha: 0.62
  pin:                       # 固定模型：绕过自动路由，见 §5.7
    model: ""                # 例 "deepseek/deepseek-v4-pro"；空表示不固定
    apply_to_cheap: false    # 默认后台小任务（auto:cheap）仍走 light 档；true 则连后台任务一起固定
    on_quota_exhausted: fail # fail（默认，明确报 429）| fallback（同档位内兜底）
    on_unhealthy: fail       # fail（默认，明确报 503）| fallback
  complexity:
    weights: { prompt_tokens: 0.20, code_math_kw: 0.20, has_tools: 0.15,
               multi_step_kw: 0.15, turns: 0.10, reasoning_effort: 0.10, long_output: 0.10 }
    thresholds: { c0: 0.35, c1: 0.70 }
  min_quality: { c0: 0.00, c1: 0.75, c2: 0.90 }
  weights: { quality: 0.45, cost: 0.25, subscription: 0.20, latency: 0.07, risk: 0.03 }
  fallback: ["MiniMax-M4", "deepseek-v4-pro"]   # 经 §5.3 硬过滤后裁剪；light 档只进 C0/C1 的兜底链
  max_attempts: 3                              # 真实上游调用次数上限；被跳过的候选不计入（§6.5）
  sticky:                                      # 会话粘性（§7.2）：同一段对话沿用上一轮的模型
    enabled: true
    bonus: 0.02                                # 效用加成；只影响排序，档位与硬过滤照常生效
    ttl: 30m
  on_subscription_exhausted: route            # route（改选其他模型，默认）| payg（同模型改用按量 Key，§6.5）
  allow_payg_fallback: false                 # 订阅额度用尽时是否自动改用按量计费模型（DeepSeek API 等）。
                                            # 默认关闭：直接返回「订阅额度不足」，不自动花钱；
                                            # 客户端点名某个按量模型不受影响（§6.5）

cache:
  l1_exact: { enabled: true, ttl: 24h }
  l2_semantic: { enabled: false, threshold: 0.90 }   # P2 开启
  stable_prefix: true                                 # 禁止重排 / 注入随机前缀

scheduling:                    # 分时段调度：高峰期把可延迟任务排到空闲时段（§7.2）
  enabled: false               # 打开后，带 X-GW-Deferrable 的请求在高峰期返回 202 + 任务 ID
  workers: 2                   # 空闲时段的并发执行数
  max_queue: 1000              # 队列上限；满时返回 503，不按高峰价静默执行
  task_ttl: 168h               # 任务与结果的保留期
  poll_interval: 30s           # 后台检查峰谷的间隔
  max_task_bytes: 1048576      # 超过该大小的请求体不延迟，直接执行

telemetry:
  decision_log: "logs/decision.jsonl"
  # 影子流量：按比例把同一请求额外发给强模型，只记录不返回（§8）
  shadow_traffic_ratio: 0.00                          # P0 为 0；打开复杂度路由后设 0.02
  shadow_log: "logs/shadow.jsonl"                     # 含完整 prompt 与两份输出，属敏感文件，需设保留期
  shadow_model: ""                                    # 影子基线 provider/model；空 = 自动选 quality 最高的 strong 档
  shadow_store_content: true                          # false 时只记元数据与 prompt_hash，不落原文
  shadow_max_concurrent: 2                            # 并发影子调用上限，防止挤占上游配额
  shadow_timeout: 120s                                # 单次影子调用与等待主请求结果的超时
  metrics_addr: ":9090"
  usage_db: "data/usage.db"                          # SQLite 用量明细；留空则关闭
  usage_retention: 0                                 # 保留期，如 720h；0 = 永久保留
  # 原始上游流落盘：把上游返回的 SSE 原文逐行写下来（默认关闭）。
  # 排查「模型把工具调用吐成正文文本」这类问题时用——决策日志与用量明细都不含正文，
  # 只看它们分不清乱码来自上游还是网关。文件含完整模型输出，属敏感文件：
  # 权限 0600，按影子日志的短保留期轮转。
  raw_upstream: false
  raw_upstream_path: "logs/upstream-raw.jsonl"
```

---

## 10. 管理面：CLI + 管理 API + 只读看板

### 10.1 形态与原则

- 单二进制 `llmgw`：`llmgw serve` 启动网关，其余子命令是管理客户端。不另做 `gatewayctl`，避免版本漂移。
- **运行时设置仍全部走 CLI → loopback 管理 API**；CLI 不直接改运行进程内存，也不与 `SIGHUP` 并发写同一个文件。
- **看板只读，不承担设置职责**（§10.8）：面向人的查询在浏览器里看，改配置仍在 CLI 完成，避免一个网页就能改掉网关配置。
- 管理 API 独立监听 `admin.addr`（默认 `127.0.0.1:10008`），与业务端口分离，**必须绑定回环地址**。
- 管理 token 优先读 `admin.token_env`（默认 `GW_ADMIN_TOKEN`），未设置则读 `admin.token_file`（默认 `~/.llmgw/admin-token`）；`llmgw serve` 首次启动发现两者都没有时自动生成随机 token 并落盘，仍失败（如目录不可写）才不启动管理 API（fail-safe）。
- 每次变更走同一条链路：**全量校验 → 写临时文件并原子 rename → `atomic.Pointer[Config]` 整体替换 → 写审计日志**。校验失败不落盘、不生效；持久化失败不切换内存配置。
- CLI 输出默认人类可读，`--json` 输出机器可读；退出码：0 成功、1 参数/校验错误、2 服务不可达、3 未授权。

### 10.2 命令表

| 命令 | 作用 |
|---|---|
| `llmgw init [-o configs/config.yaml] [--provider deepseek,minimax,custom]` | 交互式生成配置：内置 DeepSeek、MiniMax（订阅/按量）、任意 OpenAI 兼容预设，生成后自校验并打印所需环境变量 |
| `llmgw serve [-c configs/config.yaml]` | 启动网关（默认前台；生产建议交给 systemd） |
| `llmgw version` | 版本、构建时间、Go 版本 |
| `llmgw doctor [--json]` | 自检：配置校验、虚拟 Key、上游密钥（至少一个厂商可用即通过）、决策日志可写、admin token（可选） |
| `llmgw status [--json]` | 版本、路由模式、各作用域 pin、额度余量、熔断状态、在途请求数 |
| `llmgw config get <path> [--file]` | 读有效配置（含 override）；`--file` 只读基线文件 |
| `llmgw config set <path> <value> [--base]` | 默认写 overrides 并热生效；`--base` 修改 `config.yaml`（保留注释） |
| `llmgw config unset <path>` | 删除 override，回落到基线 |
| `llmgw config reload` | 重新读取基线 + overrides（等价 `SIGHUP`） |
| `llmgw config diff` | 输出「有效值 vs 基线值」的差异，定位 CLI 改过什么 |
| `llmgw model list [--json]` | 模型池：`provider/model`、档位、质量、上下文、启停、能力 |
| `llmgw model show <provider/model>` | 单模型详情（定价、额度窗口、健康） |
| `llmgw model enable\|disable <provider/model>` | 热启停模型，参与 / 退出候选集 |
| `llmgw model pin <provider/model> [--agent NAME] [--client NAME]` | 固定模型：默认全局，可限定到 Agent Profile 或虚拟 Key（§5.7） |
| `llmgw model unpin [--agent NAME] [--client NAME]` | 取消对应作用域的 pin |
| `llmgw model pins [--json]` | 列出全局 / 各 Agent / 各 Key 的 pin |
| `llmgw quota status [--json]` | 5 小时窗口剩余百分比、重置时间、在途、校准值、冷却状态 |
| `llmgw quota set <pct>` | 手动校准剩余百分比（写回 Redis + 审计） |
| `llmgw quota cooldown clear` | 清除额度耗尽冷却 |
| `llmgw agent list` | Profile 列表与识别统计 |
| `llmgw agent snippet <name>` | 输出该 Agent 的接入片段（env / config.toml / 表单字段，见 §4.12） |
| `llmgw decision tail [-n 20] [--agent NAME] [--json]` | 查看决策日志尾部，含 pin、落选原因、成本 |
| `llmgw usage [--since 24h] [--group-by model] [--json]` | 按模型 / 厂商 / 客户端 / Agent 汇总时间窗内的调用数、token 与成本。**不传 `--since` 时统计当前自然日**（今天 00:00:00 ~ 23:59:59）；传 `--since 24h` 则是跨日界的滚动窗口 |
| `llmgw key list` | 虚拟 Key 列表：名称、来源（配置文件 / 托管）、环境变量或备注、到期与状态 |
| `llmgw key create <名称> [--note 备注] [--expires YYYY-MM-DD]` | 创建托管虚拟 Key，打印一次明文密钥供复制到客户端 |
| `llmgw key revoke <名称>` | 撤销托管虚拟 Key（即时生效；配置文件里的 Key 需改配置） |
| `llmgw payg on [时长]` | 临时放行按量兜底（默认 2h）：订阅额度用尽时允许改用按量模型。到期自动失效，额度恢复后自动关（§6.5） |
| `llmgw payg off` | 关闭临时按量兜底 |
| `llmgw payg status` | 查看临时按量兜底状态与剩余时长 |

**CLI 的认证**：`llmgw` 命令连的是 loopback 上的管理 API，认证用 `admin.token_file` 里的令牌。令牌文件默认对所有本地用户可读（`admin.token_shared: true`），因此本机任何用户、任何目录执行 `llmgw status` / `llmgw payg on` 都不需要 sudo；令牌读不到时按 `环境变量 GW_ADMIN_TOKEN → 配置里的 token_file → 用户级 ~/.llmgw/admin-token` 的顺序回退。

> `config set` 的 `<path>` 用点号路径（如 `routing.alpha`、`routing.pin.model`、`cache.l1_exact.enabled`）；`<value>` 按 YAML 标量/flow 解析。数组与多行结构建议用 `--base` 编辑基线文件，避免命令行转义问题。模型启停与 pin 有专用子命令，不需要手写路径。

### 10.3 配置分层与持久化

有效配置 = **基线 `config.yaml`** ⊕ **CLI 覆盖 `data/overrides.yaml`** ⊕ **运行期 pin**。

| 层 | 来源 | 是否入库 | 说明 |
|---|---|---|---|
| 基线 | `config.yaml` | 是 | 人工维护、可评审；保留注释 |
| 覆盖 | `data/overrides.yaml` | 否（建议忽略） | CLI `config set` 写入的结构化差异；不含注释 |
| pin | overrides / 基线中的 `routing.pin`、`agents.profiles[].pin`、`api_keys[].pin` | 视来源 | 按 §5.7 优先级解析 |
| 请求级 | `X-GW-Model` / `model=provider/model` | 否 | 只影响该次请求 |

- 启动顺序：加载基线 → 套 overrides → 全量校验 → 生效；overrides 校验失败**拒绝启动**并打印差异，避免「以为 CLI 改的生效了」。
- `config set` 默认只写 overrides，不重写基线，因此不会丢注释；`--base` 用 `yaml.Node` 原地修改并保留注释。
- 覆盖与基线同时存在的键，以覆盖为准；`config unset` 删掉覆盖后回落基线。
- `overrides.yaml` 只由管理 API 单写者写入（进程内串行化 + 文件锁），避免 CLI 并发写坏文件。

### 10.4 热生效与重启边界

| 设置 | 生效方式 |
|---|---|
| `routing.mode` / `alpha` / 权重 / `min_quality` / `fallback` / `pin.*` | 热生效，原子替换配置快照 |
| `models[].enabled` / `quality` / `capabilities` / `context_limit` / `max_output` / `thinking` | 热生效 |
| `pricing.*` / `plans.*` / `cache.*` / `isolation.limits.*` | 热生效 |
| `server.api_keys` | 热生效（下一次请求起使用新密钥集合） |
| `server.key_file` | 需重启（托管 Key 文件路径在启动时打开；文件内容本身的增删即时生效） |
| `admin.addr` / `admin.token_env` / `server.addr` / `redis.*` / `protocols.*` / `telemetry.decision_log` / `telemetry.shadow_log` / `telemetry.metrics_addr` | 需重启；`config set` 返回 `restart_required: true`，写入覆盖但不立即应用 |
| `telemetry.shadow_traffic_ratio` / `shadow_model` / `shadow_store_content` / `shadow_max_concurrent` / `shadow_timeout` | 热生效（影子日志文件在启动时打开，路径不变） |
| `scheduling.*` | 热生效（队列后端在启动时确定：有 Redis 用 Redis，否则进程内存储） |
| `health.*` | 热生效（已有熔断状态保留，按新阈值继续判定） |
| `telemetry.usage_db` / `telemetry.usage_retention` | 需重启（数据库连接与清理周期在启动时确定） |

> 热更新只替换整个配置快照，禁止逐字段修改共享结构体（§4.14）。进行中的请求继续使用其解析时的配置与决策。

### 10.5 管理 API

认证：`Authorization: Bearer <GW_ADMIN_TOKEN>`，常量时间比较；仅接受回环来源；不设 CORS（无浏览器客户端）。管理 API 与虚拟 Key 是两套凭据，不互通。

| 方法 | 路径 | 说明 |
|---|---|---|
| GET | `/admin/status` | 运行摘要（等价 `llmgw status`） |
| GET | `/admin/keys` | 虚拟 Key 列表（配置声明 + 托管 Key，含来源、备注、到期、状态） |
| POST | `/admin/keys` | body `{name, note?, expires_at?}`；创建托管 Key 并返回明文密钥 |
| DELETE | `/admin/keys/{name}` | 撤销托管 Key（即时生效）；配置声明的 Key 返回 400 |
| GET | `/admin/config?path=routing.mode` | 读有效配置；不带 path 返回有效配置摘要 |
| PUT | `/admin/config` | body `{path, value, persist}`；`persist=override\|base` |
| POST | `/admin/config/reload` | 重新加载基线 + overrides |
| GET | `/admin/models` | 模型池与状态 |
| POST | `/admin/models/{provider}/{id}` | body `{enabled: bool}` |
| GET | `/admin/pin` | 各作用域 pin |
| PUT | `/admin/pin` | body `{scope, model}`；scope = `global` / `agent:<name>` / `client:<name>` |
| DELETE | `/admin/pin?scope=...` | 取消 pin |
| GET | `/admin/quota` | 额度快照、在途、冷却 |
| PUT | `/admin/quota` | body `{pct_remaining}` 手动校准 |
| POST | `/admin/quota/cooldown/clear` | 清除冷却 |
| GET | `/admin/agents` | Profile 与识别统计 |
| GET | `/admin/decisions?tail=20&agent=codex` | 决策日志尾部查询 |
| GET | `/admin/usage/summary?since=24h&group_by=model` | 用量汇总；`group_by` 可选 `model` / `provider` / `client` / `agent`。省略 `since` 时按当前自然日（今天 00:00:00 ~ 23:59:59）统计 |
| GET | `/admin/usage/series?since=1h&bucket=1m&group_by=model` | 用量时间序列；`bucket` 默认按时间窗自动选择 |

```bash
# 把 Codex 固定到 DeepSeek pro，并立即生效
curl -sS -X PUT http://127.0.0.1:10008/admin/pin \
  -H "Authorization: Bearer $GW_ADMIN_TOKEN" -H 'content-type: application/json' \
  -d '{"scope":"agent:codex","model":"deepseek/deepseek-v4-pro"}'

# 热切换到复杂度路由
curl -sS -X PUT http://127.0.0.1:10008/admin/config \
  -H "Authorization: Bearer $GW_ADMIN_TOKEN" -H 'content-type: application/json' \
  -d '{"path":"routing.mode","value":"complexity","persist":"override"}'
```

### 10.6 审计与安全

- 审计日志 `logs/admin-audit.jsonl`：`ts`、`remote`、`command`、`path`、`old`、`new`、`result`、`error`。
- 管理 API 只绑回环；如显式配置非回环地址，启动时打印高危告警并要求 `admin.allow_non_loopback: true` 二次确认。
- 管理 token 优先从环境变量 `GW_ADMIN_TOKEN` 读取，其次从 `~/.llmgw/admin-token` 文件读取；认证用常量时间比较；CLI 不打印 token，也不把 token 写进 shell history。
- `config get` 只显示环境变量名（如 `DEEPSEEK_API_KEY`），绝不解析或显示其值。
- 未授权请求返回 401 且不泄露配置结构；审计日志记录失败尝试。
- 管理 API 请求体上限独立配置（默认 1 MiB），不复用业务端点的 10 MiB。
- 不提供 admin token 轮换命令：单机回环场景下静态 token 足够；更换 token 时删除 `~/.llmgw/admin-token` 并重启（或改 `GW_ADMIN_TOKEN` 并重启），CLI 侧自动读取同一来源。若将来管理 API 需要暴露到局域网，再补轮换机制。

### 10.7 启动自检与接入片段

- `llmgw doctor` 在启动前逐项检查：YAML 语法与语义校验、端口占用、Redis PING、`remains` 接口认证、上游 Key 是否缺失、日志目录可写、overrides 是否可解析、admin token 是否设置。
- `llmgw agent snippet claude-code` 输出可直接复制的 `ANTHROPIC_BASE_URL` / `ANTHROPIC_AUTH_TOKEN` / 模型变量；`codex` 输出 `config.toml` 片段；`workbuddy` 输出「添加模型」表单字段。片段随当前 `server.addr` 与 pin 配置动态生成，避免文档与配置漂移。
- 启动日志打印两类 base_url 示例（裸 origin 与带 `/v1`）以及「已固定的模型 / 作用域」，与 §4.2 的接入坑位对应。

### 10.8 Web 只读看板（2026-12-09 起）

面向不敲命令的人：浏览器里看用量、额度、模型池与最近活动。**只读**，不承担配置写入；虚拟 Key 等管理操作在管理端页面（§10.9）。

**形态**

- 随二进制交付：`internal/webui` 用 `go:embed` 内联静态资源，不引外部 CDN（网关常跑在内网或无外网环境，拉不到外部脚本就白屏）。
- 独立监听 `ui.addr`（默认 `127.0.0.1:10009`），与业务面、管理面分端口。绑 `0.0.0.0` 时同网段可用手机访问，启动日志打高危告警。
- 数据源是 **SQLite 用量库**（`usage_records`），不是 Prometheus：汇总接口只有聚合数，SQLite 能到单条请求，排查「刚才那几条失败在哪」要看明细。Prometheus 那条线留给 Grafana 做长期趋势与告警。

**口径与交互**

- **默认自然日**：看板与 `llmgw usage` 同口径，不传窗口参数时统计今天 00:00:00 至 23:59:59.999。滚动 24 小时会含昨天的量，说「今天花了多少」却混着昨天的数会让对账出错。可选窗口：今天、昨天、最近 1 小时、7 天、30 天。
- **数字用「万分位」分组**：每四位一组、逗号隔开（244021520 显示为 2,4402,1520，10000 显示为 1,0000）。这是用户明确指定的中文分组写法，与常见的千分位（每三位一组）不同，实现上是自己写的 `group4`，不能直接用 `toLocaleString`。小数部分不分组，成本保留三位小数。坐标轴刻度空间有限，大数用「万 / 亿」作单位缩写，精确数值在悬停提示里给。
- 静态资源带 ETag 与 `Cache-Control: no-cache`：可以缓存，但每次都要回源校验，命中就回 304。不用无条件强缓存，否则网关升级后用户看到的还是旧界面；也不用 `no-store`，那样每次都要重下全部资源。首页额外标出界面版本号，用户能一眼看出自己看的是不是新版。
- 图表按容器实际宽度重绘，`viewBox` 宽度等于渲染宽度，`preserveAspectRatio` 用 `xMidYMid meet`。**不能用 `none`**：那会让 SVG 把坐标系强行拉伸填满容器，横向拉长、纵向不变，文字和柱子一起变形。容器尺寸变化时重画一次。
- **三个核心指标**固定在最上方：调用次数、token 消耗（请求 / 输出拆分）、费用估算。其余指标降为辅助指标行，避免七个等大卡片让人找不到重点。
- 分类色用固定顺序分配给模型，**颜色跟随模型本身**，不随排名或时间窗变化；超过 7 个模型时尾部折叠成「其他」，不生成第 9 种色相。色板取自项目可视化规范的暗色步进值，已用 `validate_palette.js` 对 `#191919` 表面校验，亮度带、彩度、相邻色盲区分度、常规区分度、对比度五项全通过。
- 柱形不超过 24px 厚，数据端 4px 圆角、基线端直角；堆叠段之间与相邻柱之间统一留 2px 表面色间隔，不画描边。网格与轴用实线发丝线，不用虚线。
- 每个图表配表格视图，键盘左右键可移动十字线，提示内容与悬停一致。提示框里的数值在前、标签在后，文本一律走 `textContent`（模型名与错误原文是不可信数据）。
- 桶足够宽时用堆叠柱状图，窄到柱子挤成一团时改用堆叠面积图；判断依据是每个桶能分到的像素宽度，不是桶数。
- 图表支持悬停提示：鼠标停在任意位置显示该时间桶各模型的数值与合计。不用 SVG 原生 `<title>`，原生提示出现慢、样式不可控，且会与自定义提示重叠。

**鉴权**

- 浏览器要能登录，所以用会话 cookie，不走管理 API 的 Bearer token。登录时校验管理令牌（`admin.token_env` / `admin.token_file`，与管理 API 同一个值），令牌只在本机留存，不下发前端。
- 会话表在进程内存，重启即失效；cookie 为 `HttpOnly` + `SameSite=Strict`，登录接口按来源限流（10 次 / 5 分钟）。
- 页面与接口同源，不设 CORS：跨源页面读不到响应，写操作靠 `SameSite=Strict` 拦住。

**接口**

| 方法 | 路径 | 说明 |
|---|---|---|
| GET | `/` | 看板页面（含登录框；页面本身不含数据） |
| GET | `/ui/app.css`、`/ui/app.js` | 静态资源 |
| POST | `/ui/api/login` | body `{token}`，校验通过下发会话 cookie |
| POST | `/ui/api/logout` | 注销会话 |
| GET | `/ui/api/session` | 报告浏览器是否已登录 |
| GET | `/ui/api/dashboard?since=24h` | 看板全量数据：运行状态、额度、用量汇总（按模型与按 Key）与时间序列、模型池、最近活动 |

**边界**

- 不暴露任何写接口（虚拟 Key 创建/撤销在管理端页面，§10.9）。
- 不做多租户、告警规则。面向公网的后台不在本项目定位内（§1.2）。

### 10.9 Web 管理端（2026-12-30 起）

给管理员用的写操界面：虚拟 Key 创建/撤销、模型启停、固定模型（pin）、额度校准与清冷却、临时按量兜底、配置读写/差异/热加载/历史恢复、决策日志查询与回放、用量汇总、Agent Profile 查看、修改管理员密码。

**形态与鉴权**

- 不新开端口：管理端页面挂在管理面端口 `admin.addr`（默认 `127.0.0.1:10008`）的 `/console/` 路径下；`/admin/*` 仍是 Bearer token 的管理 API。`/console/*` 与管理 API 共用回环来源限制（`admin.allow_non_loopback` 放行非回环时一起放行），但走自己的登录。
- 单管理员账号（用户名 + 密码）：密码只存 bcrypt 哈希，存 `admin_ui.credentials_file`（默认与 `admin.token_file` 同目录的 `admin-console.json`，0600），不落配置。文件不存在时启动自动创建账号 `admin` 并生成随机初始密码，只在启动日志打印一次；登录后可在「账号」页修改密码。默认会话 12 小时（`admin_ui.session_ttl`），会话表落盘 `admin_ui.session_file`，重启保留登录。
- 登录成功下发 `HttpOnly` + `SameSite=Strict` 会话 cookie；登录接口按来源限流（10 次 / 5 分钟）；来源 IP 在回环反代场景取 `X-Forwarded-For` 最右项。
- 外部访问与看板一致：由反向代理（Caddy 等）从回环转发到管理面端口，例如 `gw.9ihub.com/console/* → 127.0.0.1:10008`。
- 管理端的所有管理操作都由服务端代理到本机 `/admin/*`：浏览器调用 `/console/api/admin/*`，服务端注入 Bearer 管理令牌转发；管理令牌不下发浏览器。前端不得直接拿到管理令牌。

**接口**

| 方法 | 路径 | 说明 |
|---|---|---|
| GET | `/console/` | 管理端页面 |
| GET | `/console/app.css`、`/console/app.js` | 静态资源（相对路径，便于反代加前缀） |
| POST | `/console/api/login` | body `{username, password}` |
| POST | `/console/api/logout` | 注销会话 |
| GET | `/console/api/session` | 报告登录状态 |
| POST | `/console/api/password` | body `{old_password, new_password}`；校验原密码后改密码 |
| * | `/console/api/admin/*` | 需登录会话；服务端注入令牌转发到 `/admin/*` |

**边界**

- 单管理员账号，不做多账号/RBAC；管理端只经回环或反向代理访问，自身不做 TLS。
- 前端静态资源与看板一样内联进二进制（`internal/console` 用 `go:embed`），不引外部 CDN。

---

## 11. 工程结构与技术选型

```
llm-gateway/
├── cmd/llmgw/           serve / version / doctor / status / config / model / quota / agent / decision / key
├── configs/config.yaml
├── go.mod
├── internal/
│   ├── server/          HTTP 路由、中间件链、SSE 写回、客户端取消联动
│   ├── admin/           管理 API、admin token 鉴权、overrides 持久化、审计日志
│   ├── webui/           Web 只读看板：会话鉴权、看板接口、内联静态资源（§10.8）
│   ├── cli/             CLI 子命令实现与输出格式（标准库 flag，不引 cobra）
│   ├── agent/           Profile 识别、模型别名、认证归一化、接入片段生成
│   ├── identity/        虚拟 Key 校验、ClientIdentity、(client,agent,model) 三维限流
│   ├── protocol/
│   │   ├── ir/          统一内部表示（Request / Response / Event / Usage / Pin）
│   │   ├── chat/        Chat Completions Decoder + Encoder
│   │   ├── messages/    Anthropic Messages Decoder + Encoder
│   │   ├── responses/   Responses API Decoder + Encoder + 会话状态
│   │   └── codec/       公共映射、usage 归一化、错误码映射
│   ├── provider/        deepseek.go / minimax.go / registry.go / health.go
│   ├── router/          features / complexity / filter / score / engine / decision / pin
│   ├── quota/           window / redis_lua / reserve_settle / admin
│   ├── cache/           exact / semantic / stable_prefix
│   ├── tasks/           分时段调度的延迟任务队列（memory / redis）
│   ├── cost/            pricing / estimator
│   ├── health/          breaker / probe / latency_window
│   ├── config/          load / validate / merge(overrides) / watch(SIGHUP, fsnotify)
│   └── telemetry/       decision_log / shadow / jsonl
├── scripts/             shadow_report.py / regression.py / gwjudge.py（质量回归脚本，Python 标准库）
└── test/                集成用例、故障注入、协议 golden 用例、CLI/管理 API 用例
```

| 用途 | 选型 | 说明 |
|---|---|---|
| HTTP | 标准库 `net/http` + `github.com/go-chi/chi/v5` | 轻量，SSE 可控；不上 Gin |
| CLI | 标准库 `flag` + 子命令分派 | 不引 cobra；`internal/cli` 只依赖管理 API 契约，便于测试 |
| 配置 | `gopkg.in/yaml.v3` | 支持热加载、`yaml.Node` 保留注释、严格校验与 overrides 合并 |
| Redis | `github.com/redis/go-redis/v9` | Lua 原子配额、限流、会话状态 |
| 指标 | `github.com/prometheus/client_golang` | 标准 Prometheus 口径 |
| Token 计数 | `github.com/pkoukk/tiktoken-go`（中文按字符估算兜底） | 最终以响应 `usage` 为准，估算需打标。首次使用会联网下载 BPE 文件，离线环境需预置或改用离线 loader |
| 用量明细 | `modernc.org/sqlite`（纯 Go，无 CGO） | 可选，便于长期对账 |
| 熔断 | 自实现 | 需按「首包超时」定制，第三方库反而碍事 |

**依赖安装**（定稿实现时执行）：

```bash
go mod init github.com/yourorg/llm-gateway
go get github.com/go-chi/chi/v5@latest gopkg.in/yaml.v3@latest \
       github.com/redis/go-redis/v9@latest \
       github.com/prometheus/client_golang@latest \
       github.com/pkoukk/tiktoken-go@latest modernc.org/sqlite@latest
```

---

## 12. 并发、可靠性与安全检查清单

实现前立规矩，逐项在 Code Review 中核对：

- **goroutine 泄漏**：每个上游调用 `context.WithTimeout` + `defer cancel()`；`r.Context()` 取消必须联动取消上游推理；后台 goroutine（健康探测、配额清理）有 `done` 通道与退出路径。
- **SSE**：逐 chunk 透传，禁止整包缓冲；`Stream.Close()`、`resp.Body` 一律 `defer Close()`；写回失败立即终止上游。
- **channel**：流式事件通道必须有消费者或有 `select { case <-ctx.Done(): return }` 退出路径；不在无人接收的通道上阻塞发送。
- **context**：从 HTTP handler 到 Provider 层层传递，不在中间另起 `context.Background()`；超时按首包/整体分别设置。
- **锁与数据竞争**：共享的健康状态、滑动窗口、配置快照用 `sync.RWMutex` / `atomic` 保护；**不复制含锁结构体**；配置热加载用 `atomic.Pointer[Config]` 整体替换，避免逐字段改。
- **资源释放**：Redis 连接、`resp.Body`、`sql.Rows`、文件句柄全部 `defer Close()`。
- **原子性**：Reserve / Settle / Release 由 Lua 保证；`reserveToken` 带 TTL 自动回收，防止进程崩溃后额度永久占用；多 Agent 并发预扣不得超发。
- **多 Agent 隔离**：缓存 key 与 Responses 会话 key 含 `clientID` 并校验归属；每连接独立 `http.Flusher` 与缓冲；不设全局写超时；路由引擎为无状态纯函数；配置用 `atomic.Pointer[Config]` 整体替换（§4.14）。
- **管理面**：admin listener 只绑回环；admin token 常量时间比较；未设 token 不启动管理 API；变更先全量校验再原子落盘与替换；CLI 不打印密钥值；所有写操作落审计日志（§10）。
- **管理令牌对本地用户可读（2026-12-17）**：网关是机器级服务，本机任何用户都应当能用 `llmgw` 命令管理它（不必 sudo）。令牌文件默认 0644、所在目录 0755；`admin.token_shared: false` 收回为 0600/0700。共享意味着本机任何用户都拿到了管理权限（改配置、开关模型、读决策日志），共享机器上要收紧就关掉它。
- **固定模型**：pin 不绕过能力校验；`X-GW-Model` 不进上游请求；pin 在额度不足 / 熔断时的行为必须明确（默认 fail，不静默切模型）；`provider/model` 解析失败返回 400 而非悄悄回落（§5.7）。
- **安全**：密钥只从环境变量读，配置仅存变量名；日志脱敏，不记录完整 prompt 与密钥；错误响应不泄露上游返回体；虚拟 Key 存哈希比对。
- **验证**：`go test -race ./...` 必跑；`go vet` / `gofmt` / `golangci-lint` 纳入 CI。

---

## 13. 测试策略

| 层次 | 内容 |
|---|---|
| 单元 | 复杂度评分 table-driven（覆盖 C0/C1/C2 边界）、三协议字段映射 golden 用例、成本计算（高峰/空闲/缓存命中）、Lua 配额脚本（用 miniredis） |
| 集成 | 用 `httptest` 起 mock 上游，跑通三协议 × 流式/非流式 × 命中缓存/未命中；`previous_response_id` 多轮会话；工具调用往返 |
| 故障注入 | 上游 429 / 5xx / 首包超时 / 断连 / 客户端中途取消 → 验证 failover、额度回滚、无 goroutine 泄漏 |
| 并发 | `-race` + 并发 100 请求压测配额预扣，验证不超发；SSE 并发写回无串流 |
| 多 Agent 共存 | 三协议混合并发（Claude Code + Codex + OpenAI 兼容同时打）：额度不超发、Responses 会话不串、`previous_response_id` 跨 client 不可解析、L1 缓存按 client 隔离、A 断开不影响 B、决策日志 `agent` 标签正确 |
| 管理面 | admin token 401、非回环来源拒绝、`config set` 校验失败不落盘不生效、overrides 合并优先级、并发写不损坏文件、审计日志字段完整、`--base` 保留注释、重启项返回 `restart_required` |
| 固定模型 | `provider/model` 解析、六级优先级（header > body > alias > agent > client > global）、能力不匹配 400、额度不足 `fail` / `fallback` 两态、熔断 `fail` / `fallback` 两态、`X-GW-Model` 不透传上游、`/v1/models` 同时含 `provider/model` 与裸 ID |
| Agent 字段保真 | `cache_control` / `thinking` / `tool_use` / `tool_result` 往返 golden 用例；断言上游请求的 messages 前缀与客户端一致（无重排、无注入、无 system 合并）；Claude Code 字段吸收规则的 golden 用例（adaptive thinking、`context_management`、`defer_loading`、mid-conversation system、advisor） |
| 流式与错误 | 完整事件序列直到 `message_stop` / `response.completed`；`ping` 透传；错误体形状与 `retry-after` 整数秒；`HEAD /api/hello`；`/v1/models?limit=1000` 在 3 秒内返回且不重定向 |
| 回归 | 影子流量对比脚本：质量保持率与成本削减率报表 |

---

## 14. 实施路线

> 第一阶段目标包含三套协议 + 主流 Agent 并发共存。v0.2 把原 P0 的 9 项拆成五个可独立验收的里程碑：先校准事实，再打通一条完整链路，然后按 Claude Code、Codex 的顺序补齐另外两套编解码与 Agent 兼容层，避免并行铺开导致 IR 反复返工。

**M0 事实校准（先做，半天，不写生产代码）**

1. 已完成：确认额度形态——旧 Token Plan Max，文本模型共用「通用」5 小时窗口（接口给剩余百分比与重置倒计时），周额度无限制，消耗速率按模型不同（§6.1）。
2. 已完成：拿到 `remains` 原始 JSON，字段与窗口边界见 §6.1。
3. 改为上线后在线校准：百分比是整数，单个小请求测不出变化，不做合成请求校准（§6.2）。
4. 各发一次真实请求：DeepSeek（flash / v4-pro）与 MiniMax（M4 / M3.1-Flash），记录 usage 字段、缓存命中字段、`reasoning_content` 行为、历史消息带 `reasoning_content` 是否 400、`max_output` 上限。
5. 抓一次 Claude Code 与 Codex 的真实请求体（`claude --debug`、Codex 日志），确认字段集合与 `store` / `include` 行为。

**M1 主链路（Chat Completions + DeepSeek / MiniMax）**

1. 工程骨架、`config.yaml` 加载与校验、Redis 连接、结构化日志与指标；`atomic.Pointer[Config]` 配置快照。
2. IR 定义 + Chat Completions Decoder/Encoder（含 SSE 与 usage 归一化）→ 打通主链路。
3. Provider 适配器（DeepSeek / MiniMax）+ `/v1/models`（含 `provider/model` 形式）+ 逃生舱。
4. 路由引擎（`complexity` 模式 + 硬过滤 + Decision）+ **固定模型解析与直连（§5.7）** + 成本统计 + 决策日志。
5. WorkBuddy 冒烟用例（走最薄的 chat 链路）+ 固定模型冒烟用例。
6. 管理面最小集：`llmgw serve / status / config get|set / model list|pin / quota status` + loopback 管理 API + admin token + overrides 持久化 + 审计日志（§10）。

**M2 Anthropic Messages + Claude Code 兼容**

1. Messages Decoder/Encoder，含完整流式事件序列与 `ping` 透传。
2. §4.11 的字段吸收规则、`count_tokens`、`HEAD /api/hello`、错误体形状与响应头。
3. Claude Code 冒烟用例与字段保真 golden 用例。

**M3 OpenAI Responses + Codex 兼容**

1. Responses Decoder/Encoder（含 item 级事件）+ 会话状态（§4.6）。
2. custom tool 映射、reasoning item 策略。
3. Codex 冒烟用例。

**M4 额度、failover 与多 Agent 并发**

1. 额度 Reserve/Settle/Release（Redis Lua 原子，按百分比）+ 官方快照同步 + 在线校准 + 额度耗尽冷却。
2. failover（经硬过滤）、首包超时、健康检查、429 分类。
3. 虚拟 Key / ClientIdentity、按 client 隔离的缓存与 Responses 会话、三维限流、`-race` 混合并发验收（§4.14）。
4. 集成测试 + 各 Agent 接入片段文档 + 运行说明。
5. CLI 完整命令集（`doctor` / `config diff` / `model pins` / `decision tail` / `agent snippet`）+ 覆盖文件原子写入与回滚测试。

**P1**：L1 精确缓存、稳定前缀校验、上下文裁剪、熔断完善、配置热加载、影子流量、Prometheus 看板（含 agent/client 维度）、质量回归脚本、分时段调度。

**P2**：L2 语义缓存、分类器路由（用 P1 决策日志按 RouteLLM 思路训练）、级联升级、Virtual Key 多租户、Gemini 原生协议（可选）、`llmgw` 的终端交互界面（TUI，可选；仍不做 Web 后台）。

---

## 15. 风险与缓解

| 风险 | 缓解 |
|---|---|
| 前缀缓存命中率依赖厂商实现 | 上线前用真实负载实测，日志标记 `cache_read_tokens`，达不到预期则调整 prompt 布局 |
| 订阅额度本地计数与厂商口径偏差 | 官方百分比闸门 + 在途估算 + 在线校准（§6.2）；同步过期时提高 `safety_pct`，超 10 分钟停止放行；`/admin/quota` 手动校准 + 审计日志 |
| `remains` 字段解析错误 | M0 拿到原始 JSON 后再写解析器，做成可配置映射；解析失败按「同步过期」处理 |
| `tokens_per_window` 校准偏差导致超发或过早回落 | 在线校准（EWMA，跨重置点丢弃）+ `safety_pct` + 额度耗尽类 429 触发冷却与重新同步 |
| M4 消耗速率高，5 小时窗口被后台小任务打满 | `auto:cheap` 走 light 档（M3.1 Flash 消耗速率约十分之一）；额度低时优先留给高价值请求（§6.5） |
| Responses API 有状态语义与上游无状态冲突 | 网关自持会话（Redis + TTL），找不到 `previous_response_id` 明确报错；测试覆盖多轮与工具调用 |
| 三协议 usage 字段口径不一 | 统一归一化到 IR `Usage`；估算值打 `usage_estimated=true` 标记，成本报表分口径统计 |
| Anthropic thinking / reasoning token 计费 | thinking token 计入 `OutputTokens`，映射到 `reasoning_effort` 时设上限 |
| 语义缓存误命中（如 "drop the database" 语境歧义） | 按场景分阈值、代码类 ≥0.90、`temperature>0` 与工具调用时跳过、可一键关闭 |
| failover 可能造成双计费 | 只重试未产出输出 token 的失败，日志标记重试次数，成本报表按实际 usage 计 |
| 复杂度规则误判 | 保留 `model` 直连与 `auto:strong` 逃生舱；P2 用影子流量数据训练分类器 |
| Redis 不可用 | 默认拒绝订阅模型、回落按量模型，**绝不盲目放行**；记录降级事件 |
| 多 Agent 并发竞争同一订阅额度导致超发 | Redis Lua 原子 `Reserve` + `reserveToken` TTL 回收；`-race` 混合并发压测验证 |
| 跨 Agent / 跨 Key 串会话或缓存泄露 | Responses 会话 key 带 `clientID` 并校验归属；L1 缓存 key 含 `clientID`（§4.14） |
| 前缀不稳定导致缓存不命中（自动前缀缓存下唯一的可控风险） | 稳定前缀规范（§7）+ P0 golden 断言「上游 messages 前缀与客户端一致」；日志标记 `prefix_hash` 与 `cache_read_tokens` |
| Claude Code 预发布字段（adaptive thinking、`context_management`、`defer_loading`、mid-conversation system、advisor）转发到 Chat Completions 导致 400 | §4.11 吸收规则在网关侧剥离并记 `Absorbed`；建议客户端设 `CLAUDE_CODE_DISABLE_EXPERIMENTAL_BETAS=1` |
| Claude Code 流式被判定为连接丢弃 | 完整事件序列直到 `message_stop`；`ping` 透传；禁止缓冲 |
| Codex 的 custom tool 与 reasoning `encrypted_content` 无法由非 OpenAI 上游复现 | §4.6 的映射与丢弃策略；M3 抓包核对 |
| failover 绕过质量下限，把 C2 任务降到 light 档 | fallback 链经过 §5.3 同一套硬过滤 |
| 质量分曾是占位值，硬过滤形同虚设 | **2026-12-09 已校准**：用锚点法（`scripts/quality_calibrate.py`）在 32 条分层回归集上盲评出各模型相对锚点的胜率，映射成有测量依据的 quality 分。C0/C1 档仍有质量下限（`min_quality.c0/c1`）；C2 强制 strong 档兜底；后续用影子流量持续复核 |
| Agent 硬编码模型名返回 404 / 不在 `/v1/models` 目录 | 完整模型名解析链（固定形式 / 别名 / auto / 未知兜底）+ 未知名按 `auto` 路由 + 目录包含别名（§4.9） |
| base_url 形状错误（root vs `/v1`） | 接入矩阵明确标注、启动自检打印两种示例地址、`/admin/agents` 生成接入片段 |
| Agent 自带重试与网关 failover 叠加放大调用量 | 响应头 `X-GW-Attempt`、按 `request_id` 去重、文档建议客户端 `request_max_retries=0` 调试期 |
| 单个 Agent 循环打满额度拖垮其他 Agent | `(clientID, agent, model)` 三维限流 + 可选 `quota_share` 预留 |
| WorkBuddy 的 `base_url` 是否带 `/v1` 未实测 | 协议已确认（界面明示仅 OpenAI 兼容）；网关并列注册 `/chat/completions` 别名兜底裸 origin 拼法，`/v1/models` 返回含 `auto` 的目录；按启动自检打印的地址二选一即可 |
| 固定模型后该模型故障 / 额度耗尽导致请求不可用 | 明确返回 503 / 429，不静默换模型；`pin.on_quota_exhausted` / `pin.on_unhealthy` 可配 `fallback`（仅同档位）；恢复自动路由用 `llmgw model unpin`（持久 pin）或请求级切回 `model=auto`，全局 pin 下用 `X-GW-Pin: off` |
| 全局 pin 让 `auto:cheap` 后台任务也走强模型，成本上升 | 默认 `routing.pin.apply_to_cheap: false`，后台任务保留 light 档；优先用按 Agent / 按 Key 的 pin；`llmgw model pins` 与决策日志可见当前作用域 |
| 管理 API 被本机其他进程滥用或误暴露 | 默认仅回环、独立 admin token、未设 token 不启用；非回环地址需二次确认；写操作全量审计 |
| CLI 写配置与手动编辑 / SIGHUP 竞争 | 单写者：CLI 只写 overrides 并原子 rename；基线修改用临时文件 rename；启动与 reload 全量校验，失败拒绝启动 |
| 固定模型请求头被误转发到上游 | `X-GW-Model` 在网关层解析后剥离，集成测试断言上游请求不含该头 |

---

## 16. 开放问题与已确认事实（定稿前请确认）

1. **已确认**：账号为旧 Token Plan Max 月度会员；文本模型共用「通用」5 小时窗口（剩余百分比 + 重置倒计时），周额度无限制；M3.1 Flash 每 5 小时约 150M token，M4 十几 M token。旧套餐已停售，需保持自动续费。
2. 是否把 `deepseek-v4-pro` 作为订阅耗尽后的**唯一** C2 兜底，还是允许再接第三家厂商？
3. Responses API 会话状态保留期（默认 30 天）与是否允许跨虚拟 Key 共享；当前默认按 client 隔离。
4. **已确认**：影子流量 P0 设为 0，打开复杂度路由后再设 2%。
5. ✅ **已闭环（2026-12-08）**：JSONL 作为主记录保持写前即返回；SQLite 作为**可选副本**（`telemetry.usage_db`）用于长期对账与多维查询，异步写入、不影响请求，`usage_retention` 控制保留期。
6. ✅ **已闭环（2026-12-07）**：WorkBuddy「添加模型」界面明示 **「仅支持 OpenAI 兼容协议 API」** → 协议固定 Chat Completions、认证仅 Bearer、Profile 归入 OpenAI 系，**无需 Anthropic 兼容分支**，三协议中它只占 `chat` 一条（Claude Code / MiniMax Code 仍需 Messages，Codex 仍需 Responses）。**仅剩** `base_url` 是否带 `/v1` 待首次连接验证，已由 §4.2 并列路径别名兜底，不阻塞实现。
7. 是否需要为关键 Agent 预留订阅额度比例（`quota_share`），还是完全先到先得；当前默认不预留。
8. 是否需要 Gemini 原生协议（`generateContent` / `streamGenerateContent`）以覆盖 Gemini CLI 类客户端；点名的四个 Agent 均不需要，暂列 P2。
9. 是否每个 Agent 分配独立虚拟 Key（便于归因与限流），还是共用一个 Key；配置为多 Key，可退化到单 Key。
10. 多 Agent 并发上限与单 Agent 限流阈值（`rpm` / `tpm` / `concurrent`）需按你的机器与订阅档位调整。
11. **新增**：缓存命中 token 是否按全额计入 5 小时窗口（靠在线校准观测）；`current_interval_status` / `current_weekly_status` 的语义（推测 3 表示无限制，未验证，网关不依赖）。
12. **新增**：MiniMax-M4 的 `max_output`、是否支持 vision、`reasoning_effort` 支持哪些档位；M3.1-Flash 的上下文长度与窗口绑定。
13. **新增**：Claude Code 与 Codex 的实际版本号；Codex 的 `store` / `include` 行为。
14. **新增**：打开复杂度路由的门槛（质量保持率与成本削减率的具体数值），待回归集数据后定。
15. ✅ **已确认（2026-12-07）**：固定到订阅模型且额度耗尽时默认 `fail`（明确报 429）；请求级切回 `model=auto` 或执行 `llmgw model unpin` 后，自动路由按额度闸门过滤掉已耗尽模型，改选仍有额度的模型。`fallback` 保留为可选配置。
16. ✅ **已确认（2026-12-07，2026-12-08 修订）**：管理 API 默认 `127.0.0.1:10008`；不做 admin token 轮换命令。token 优先读 `GW_ADMIN_TOKEN`，未设置则读 `~/.llmgw/admin-token`；`llmgw serve` 首次启动发现两者都没有时自动生成随机 token 并落盘（权限 0600），CLI 自动读取同一来源，无需手动 export。
17. **新增（v0.3）**：是否需要更多 pin 作用域（如按模型别名组、按时间段）；当前支持请求级 / Agent / 虚拟 Key / 全局四级（别名归属请求级）。
18. ✅ **已确认（2026-12-07）**：影子流量的质量保持率用 **LLM 盲评**判定，并在独立日志中留存 prompt 与两份输出（§8）；这是「不记录完整 prompt」的例外，靠 `shadow_store_content` 开关与保留期控制。回归脚本见 `scripts/`。
19. ✅ **已确认并实现（2026-12-07 确认，2026-12-08 实现）**：分时段调度采用 **排队 + 202 + 轮询**——高峰期收到 `X-GW-Deferrable` 请求先入持久队列，立即返回 202 与任务 ID，客户端轮询 `GET /v1/tasks/{id}`，空闲时段执行（§7.2）。
20. **新增**：影子日志的保留期与轮转方式（日志文件按大小切分还是外部 logrotate），以及盲评用的评审模型是否固定为 `deepseek-v4-pro`。

---

## 17. 产品化差距与待定项（2026-12-08 盘点）

> 本节只记录实测现状与候选决策，**全部标为待定**，确认后才进入 §14 路线图，不代表已承诺。

### 17.1 实测现状（可作为基线的证据）

| 项 | 现状 | 证据 |
|---|---|---|
| 静态检查 | `go vet ./...` 通过 | 本地实跑，退出码 0 |
| 单元测试 | ~~**有 1 项失败**，属时间依赖型「定时炸弹」~~ **已于 2026-12-08 修复** | 原 `internal/health/registry_test.go:10` 写死 `base = 2026-12-08 10:00 UTC`，`Snapshot()` 用真实 `time.Now()`；冷却期一过 `TestReleaseDoesNotCountAsFailure` 必失败。已改为注入时钟（`Registry.SetClock`）+ `SnapshotAt(now)` 显式指定观察时刻，并修正该用例的断言语义（`HalfOpen` 表示「冷却期已过」，不能用来表达「熔断是否关闭」，后者应断言 `OpenUntil`）。现 `go test ./... -race` 全绿 |
| 持续集成 | **2026-12-08 已修复并首次在托管环境跑通**：主仓库迁到 GitHub（`origin`），Gitee 保留为镜像（`gitee`）；`ci.yml` 补 gofmt 检查、`go test -race`、Redis service 容器，Go 版本钉到 1.27.4。首次运行 run 48093140156 结论 success | `.github/workflows/ci.yml`；此前流水线从未在托管环境通过，且本身只跑 `go test ./...`（无 `-race`）、无 gofmt、`REDIS_TEST_ADDR` 未设置导致 Redis 集成测试必然 `t.Skip` |
| 版本信息 | **2026-12-08 已修复**：新增 `Makefile`，版本号由 git tag 推导（`git describe --tags --dirty --always`），源码构建不再恒为 0.6.0。同时把 `cmd/llmgw/main.go` 的默认值从 `0.6.0` 改为 `dev`，未注入 ldflags 时一眼能看出不是正式构建；CI 增加「构建并核对版本注入」步骤 | `Makefile`；四种场景实测：有 tag=0.9.9、tag 之后=0.9.9-1-gcf4af29、无 tag=0.0.0-dev.be8098e、脏工作区=0.6.1-12-gbe8098e-dirty |
| 文档一致性 | **2026-12-08 已修复**：README 的下载、安装、clone、发布章节改为以 GitHub 为主、Gitee 为镜像；`git remote add github ... <你的账号>` 占位符已删除 | README「下载与安装」「发布版本」 |
| 覆盖率 | **2026-12-08 已修复**：`internal/agent` 从 0% 补到 **100%**，`internal/token` 从 0% 补到 **96.2%**（两个包都在主链路上：`agent.Identify` 在 `internal/server/chat.go` 被调用，`token.EstimateRequest` 在 `router/complexity.go`、`router/engine.go`、`server/messages.go` 等多处被调用，属纯测试缺口而非死代码）。当前（2026-12-09，带 Redis 实测）：`internal/agent` 100%、`internal/health` 97.2%、`internal/limit` 96.6%、`internal/token` 96.2%、`internal/identity` 94.3%、`internal/cost` 88.3%、`internal/router` 85.6%、`internal/rotate` 82.2%、`internal/usage` 80.5%、`internal/cache` 79.4%、`internal/telemetry` 78.4%、`internal/tasks` 76.2%、`internal/protocol/messages` 76.1%、`internal/server` 74.2%、`internal/protocol/chat` 71.2%、`internal/protocol/responses` 70.8%、`internal/protocol/ir` 70.2%、`internal/provider` 69.1%、`internal/quota` 65.9%、`internal/metrics` 63.8%、`internal/admin` 63.5%、`internal/config` 62.2%、`cmd/llmgw` 32.7% | `go test ./... -cover` 实跑。**注意**：带 Redis 的数字才准——`internal/tasks` 无 Redis 时 37.7%、有 Redis 时 76.2%，`internal/quota` 56.4% -> 65.9% |
| 工程配套 | **Makefile 已于 2026-12-08 补齐**（build/test/test-race/cover/fmt/vet/check/ci/dist/install/clean/version）；systemd 单元与密钥模板已交付（`deploy/systemd/`）。仍无 Dockerfile / compose / Helm / golangci-lint / CHANGELOG / CONTRIBUTING / SECURITY | 仓库根目录实查 |
| 可观测性 | 41 处自由文本 `log.Printf`；**JSONL 轮转与保留已于 2026-12-08 实现**（`internal/rotate`，决策 / 影子 / 审计三处日志统一策略，影子日志保留期默认更短）；仍无告警规则、无链路追踪、无 pprof 开关 | `grep` 统计；`internal/rotate/rotate.go` |
| 部署安全 | 无任何 TLS 配置；限流与熔断状态在进程内，多副本不共享 | `internal/config` 无 TLS 字段；README「已知限制」 |

### 17.2 对标（2026-12-08 通过 GitHub API 核实）

| 项目 | 星标 | 定位 | 已核实的工程形态 |
|---|---|---|---|
| LiteLLM | 64,736 | 100+ 厂商统一调用 | 版本化价格/上下文目录 `model_prices_and_context_window.json`、策略模板 `policy_templates.json` |
| New API | 53,176 | 自托管 AI 网关 | 根目录 `Dockerfile`、`docker-compose.yml`、`web`（Web 后台）、`docs`；主题含 rerank、model-routing |
| One API | 37,536 | LLM API 管理与分发 | 渠道 + 令牌 + 额度 + 计费范式 |
| Portkey Gateway | 13,491 | 1600+ LLM，主打 guardrails | 根目录 `Dockerfile`、`docker-compose.yaml`、`deployment.yaml`、`docs` |
| Bifrost | 10,294 | Go 高性能网关，LLM + MCP | 根目录 `helm-charts`、`ui`、`deploy`、`docs`、`SECURITY.md`、`Makefile` |

共性：**容器化 + 声明式部署 + 管理界面 + 多租户密钥 + 价格目录 + 可观测性 + 社区工程文件**。
本项目在「路由与订阅额度」上不弱，差距集中在外围产品工程。

### 17.3 差距清单（每项待定）

**A. 分发与安装**

1. 容器镜像：多架构（amd64/arm64）、非 root、`HEALTHCHECK`、`docker-compose.yml` 串起 Redis + Prometheus + Grafana。——待定：是否以容器为第一安装路径。
2. Kubernetes：Helm chart（liveness/readiness、ServiceMonitor、PDB、HPA）或至少一份 `deployment.yaml`。——待定：目标用户是否需要 K8s。
3. 一键安装：`install.sh` / `install.ps1`（识别平台、下载、校验、装 PATH）。——待定。
4. 包管理器：Homebrew tap / scoop / winget。——待定：Windows 场景优先 scoop 还是 winget。
5. 系统服务：systemd unit 与 Windows 服务安装示例。——待定。
6. 供应链：校验和签名、SBOM、GitHub/Gitee 双发行。——待定。

**B. 工程底座**

7. `Makefile` 统一 build/test/lint/release/version 注入。——待定。
8. `golangci-lint`（含 staticcheck）、`go test -race`、`govulncheck`、覆盖率门槛。——待定。
9. 依赖更新机器人（dependabot / renovate）。——待定：需先确定主仓库在 Gitee 还是双活。
10. `CHANGELOG.md`、`CONTRIBUTING.md`、`SECURITY.md`、issue/PR 模板。——待定。
11. 测试可靠性：统一注入时钟，消除写死时间；补 Redis 集成测试、上游 mock 的协议一致性端到端测试、压测基线（k6 / vegeta）。**部分已完成（2026-12-08）**：Redis 集成测试已进流水线（`ci.yml` 带 Redis service 容器，`REDIS_TEST_ADDR` 有值），并因此暴露出延迟任务队列把过期任务写成永不过期键的缺陷（已修）。同时补齐 `internal/agent`（0% -> 100%）与 `internal/token`（0% -> 96.2%）的用例。**仍待定**：压测基线。
12. 配置管理：JSON Schema 供编辑器补全、`config validate` 子命令、升级时的配置迁移说明。——待定。

**C. 运维与可观测**

13. 结构化日志：`log/slog` JSON，字段带 request_id / client / agent / model / attempt。——待定。
14. 日志轮转与保留期：decision / shadow / admin 三个 JSONL 当前只追加，影子日志含完整 prompt。**✅ 已于 2026-12-08 实现**：新增 `internal/rotate`（按大小轮转 + 按保留期清理），三处日志统一走 `telemetry.log_rotation` 策略；影子日志保留期默认 7 天，短于决策日志的 30 天。
15. 告警规则：成本超阈、熔断、额度余量、错误率。——待定（按 §1.2 定位，只保留「额度余量低」与「熔断」两条）。
16. 链路追踪：OpenTelemetry（GenAI 语义约定）。——**不做**（单机无链路追踪需求）。
17. liveness / readiness 分离；readiness 检查 Redis 与上游可达性。——待定（容器化后才有意义）。
18. pprof 开关（仅回环）。——待定。
19. 对外可引用的压测数据（RPS、P95、TTFT 开销）。——**不做**（没有 SLA 对象）。

**D. 安全与多租户**

20. 虚拟 Key 生命周期：过期、轮换、模型白名单、IP 白名单、单 Key 预算与超限行为。**✅ 2026-12-30 起部分实现**：管理端页面与 CLI 可创建/撤销/设到期的托管 Key（`server.key_file`，明文 0600），与配置里环境变量引用的 Key 合并；撤销即时生效。模型白名单、IP 白名单仍未做，单 Key 预算用 `isolation.limits` 的 (client,agent) 预算。
21. 管理面远程化：TLS、RBAC、OIDC/SSO，或明确「必须反代」。当前单静态 token + 仅回环。——待定。
22. 多副本：限流与熔断 Redis 化。——待定：单机优先还是多副本优先。
23. 请求/响应钩子扩展点（guardrails / 内容审核）。——待定。
24. prompt 脱敏策略与开关。——待定。

**E. 功能**

25. 协议扩展：embeddings、rerank、images、audio、batch。当前只有 chat / messages / responses。——待定。
26. 厂商扩展：Anthropic 原生、Gemini 原生、Azure OpenAI、Bedrock、Vertex、Ollama / vLLM。——待定：教学演示是否需要本地模型。
27. 价格与质量目录：内置版本化价格目录 + `llmgw models sync`。**quality 的校准方法已定**（锚点法，`scripts/quality_calibrate.py`，见 §17.6），占位值已替换成实测分；「版本化价格目录 + 自动同步」本身仍待定。
28. 预算治理：每 Key 每日/每月成本上限与超限动作（拒绝/降级/告警）。当前只有 rpm/tpm/concurrent。——待定。
29. 流量治理：按比例 canary 分流与 A/B（可复用影子链路）。——待定。
30. P2 既有项：L2 语义缓存、分类器路由、级联升级。——维持待定。
31. 用量检索与导出：条件检索、回放、CSV 账单。——待定。

**F. 文档与生态**

32. 英文 README、文档站、配置参考、OpenAPI 规范、FAQ、架构图、升级指南。——待定。
33. 示例仓库：各 Agent 完整配置、compose 演示、看板截图。——待定。
34. 公开 Roadmap、Discussions、good first issue、版本与安全策略。——待定。
35. 对外基准报告：成本节省率、质量保持率（脚本已有，未整理成材料）。——待定。

### 17.4 待定：订阅额度恢复后未被优先使用（2026-12-08 观察）

**现象**：MiniMax 5 小时窗口恢复后（当前窗口 `12-08 20:00 ~ 12-09 00:00`，剩余 99%），仍有大量请求以 DeepSeek 按量计费，MiniMax 订阅额度闲置。

**证据**（`logs/decision.jsonl`）：

- 额度确实曾被闸门挡住：16:31 的决策记录里 MiniMax 两个模型被拒，原因
  `额度闸门未通过：剩余 1%，在途 0.00%，安全余量 3%`。此时改选 DeepSeek 是**正确行为**。
- 21:26:32 一条 `auto:cheap` 请求在额度恢复后正确落到 `MiniMax-M3.1-Flash`（成本 0）。
  说明**自动路由路径的额度优先是生效的**。
- 21:24 ~ 21:30 的其余请求全部是 `requested_model=deepseek-flash`、
  `mode=pinned`、`pin_source=request`，单条成本 0.002~0.019 元。
  统计 20:00 之后共 31 条请求，其中 30 条是客户端点名固定，合计成本 0.2227 元，
  同期 MiniMax 额度几乎未动。
- 实时复测（21:30）：同一时刻发两条探针——`model=auto` 的请求落到
  `MiniMax-M3.1-Flash`（成本 0，utility 0.543），`model=deepseek-flash` 的请求
  走 `pinned` 到 DeepSeek（成本 0.003~0.019 元/条）。决策日志中两种请求交错出现，
  可直接对照。
- 本次排查所用的 Claude Code 会话本身即是反例：每一轮请求体里的 `model` 都是
  `deepseek-flash`（不是 `auto`），因此全程按量计费，MiniMax 额度闲置。
  客户端环境变量虽为 `ANTHROPIC_MODEL=auto`，实际请求体并不一致。

**客户端侧已查清（2026-12-08 21:40，尚未在网关侧做任何改动）**：

- `~/.claude/settings.json` 当前确实是 `ANTHROPIC_MODEL=auto`，但该文件的修改时间是
  16:24:04；承载本会话的 Claude Code 进程启动于 16:14:45，**早于配置切换**。
- `~/.claude/cc-switch-backups/settings-2026-12-08T08-24-04-954Z.json`（切换前备份）
  内容为 `ANTHROPIC_MODEL=deepseek-flash`、`ANTHROPIC_BASE_URL=https://api.deepseek.com/anthropic`，
  `cc-switch-current-profile=deepseek`，与上面的时间线吻合。
- 会话转录 `~/.claude/projects/.../5776068a-....jsonl` 中 189 条 assistant 记录
  的 `model` 全部是 `deepseek-flash`。
- 推断：Claude Code 在进程启动时把 `ANTHROPIC_MODEL` 固化为会话模型，之后即使
  settings.json 被 cc-switch 改写也不再更新；base_url 与 token 会随配置重载更新，
  因此请求仍打到网关，但 `model` 字段一直是启动时的值。

**结论与操作**：

1. cc-switch 切换 profile 不影响已在运行的 Claude Code 进程，必须重启进程
   （或在会话内执行 `/model auto`）才会生效。
2. 这正是 17.4 根因在客户端侧的表现：网关只能如实记录 `requested_model` 与
   `mode=pinned / pin_source=request`，无法判断「这是客户端残留配置还是用户本意」。
3. 排查手法可复用：`llmgw decision tail` 看 `mode` 与 `pin_source`；再看会话转录里的
   `model` 字段；再对齐 `settings.json` 的 mtime 与进程启动时间。

**根因**：`internal/router/resolve.go` 把请求体里的裸模型 ID 当作固定模型
（`resolveName` 第 4 步，注释「裸模型 ID：全局唯一时等价于固定到其 provider」）。
固定模型路径 `decidePinned` 直接返回，跳过复杂度评分、效用打分与订阅加权；
只要客户端发的是 `deepseek-flash` 而不是 `auto`，网关就永远不会考虑 MiniMax 额度。
这不是额度闸门算错，而是 **pin 语义与「订阅优先」策略的冲突**。

**待定选项**：

| 选项 | 做法 | 代价 |
|---|---|---|
| A. 保持现状，改客户端 | 客户端一律发 `auto` / `auto:cheap`，不在 Claude Code 里 `/model` 指定具体模型 | 零代码风险；依赖用户自觉，换客户端或手滑就回到按量计费 |
| B. 裸模型名降级为「偏好」 | 新增策略（如 `routing.pin.body_model_policy: pin \| prefer`）：`prefer` 时按该模型所在档位走自动路由，额度可用即优先订阅模型 | 需要定义偏好与硬 pin 的边界、`X-GW-Decision` 可解释字段、回归用例；可能违背「客户端点名就用它」的直觉 |
| C. 独立「订阅优先」闸门 | 新增 `routing.prefer_subscription`，对非订阅模型施加额外过滤或降权 | 只影响自动路由，对 pin 无效，解决不了本次现象 |
| D. 额度恢复后重新协商已固定模型 | 无会话绑定，做不到 | 不建议 |

**建议**：默认保持 A 的兼容语义，同时提供 B 的可选开关（默认关闭），并在
`llmgw doctor` 或 `status` 中提示「当前有 N 个请求因客户端点名模型而绕过自动路由」，
让「额度闲置」这件事可见。最终取舍待定。

**可见性已实现（2026-12-08）**：「让额度闲置可见」这一半已经落地：

- 新增 Prometheus 指标 `llmgw_auto_route_bypassed_total{client,agent,model}`，
  只统计 `mode=pinned` 且 `pin_source=request` 的请求——即客户端在请求体里点名模型。
  `auto` 请求、别名指向 auto 的模型名、`X-GW-Model` 头固定都不计入。
- `/admin/status` 增加 `bypass` 字段，给出总数与按模型的明细（按数量倒序）。
- `llmgw status` 在有绕过时打印一行提示：
  `绕过自动路由: N 个请求（客户端点名模型）model-x=N`，并说明这类请求不参与订阅额度优先。
- Grafana 看板新增「路由绕过（订阅额度闲置的根因）」一行三个面板。
- 补 6 个用例（`internal/server/bypass_test.go` 4 个、`internal/admin/bypass_test.go` 2 个）。

**B 方案（裸模型名降级为「偏好」）仍未实现**，按上面的建议保持默认关闭的语义待定。

**立即可用的规避**：

1. 客户端 `ANTHROPIC_MODEL=auto`、`ANTHROPIC_DEFAULT_*_MODEL=auto` / `auto:cheap`，
   不要在会话里 `/model deepseek-flash`。当前会话的请求体是 `deepseek-flash`，
   改完需要重启 Claude Code 进程让新环境变量生效。
2. 用决策日志核对：`llmgw decision tail -n 20` 看 `requested_model` 与 `mode`；
   出现 `mode=pinned / pin_source=request` 就说明客户端在点名模型。
3. 若确认客户端无法改（第三方 Agent 硬编码模型名），再考虑启用上表的 B 方案。

### 17.5 建议优先级（2026-12-08 已按 §1.2 定位定稿）

定位已确认（见 §1.2）：个人与小团队自用、单进程 + 单 Redis、本机优先。
§17.3 的 35 项按这个定位重新裁决，**砍掉的是平台化功能，不是工程底座**。

| 阶段 | 内容 | 目的 |
|---|---|---|
| 第 1 周 | ~~修时间依赖测试~~（已完成）、~~主仓库迁到 GitHub + CI 首次托管运行~~（已完成）、~~日志轮转与保留期~~（已完成）、~~Redis 集成测试进流水线~~（已完成）、~~补 `internal/agent` 与 `internal/token` 用例~~（已完成）、~~Makefile 与版本注入~~（已完成） | 流水线常绿、版本可追溯、数据不无限增长 |
| 第 2 周 | ~~§17.4 的绕过自动路由可见性~~（已完成）、quality 校准（用已有影子与 `scripts/gwjudge.py`）、基准报告、CHANGELOG、每 Key 成本上限 | 让选模依据有据、账单不跑飞 |
| 第 3 周 | ~~systemd unit~~（已完成）、install.sh、关键路径日志带 request_id、golangci-lint、CSV 导出、pprof 开关 | 长期自用顺手、排障有据 |
| 之后 | JSON Schema（从 struct 生成）、告警两条（额度余量 / 熔断）、配置参考与升级指南 | 可运维、可交接 |

**已裁决、不做**（详见 §1.2「明确不做」与 §17.3 的逐条结论）：

| 项 | 结论 |
|---|---|
| K8s / Helm / 多副本 / 分布式限流熔断 | 不做。触发条件是「有外部依赖者」 |
| 管理面 TLS / RBAC / OIDC | 不做，走 SSH 隧道或反代，README 写清指引 |
| 虚拟 Key 哈希入库 / 过期 / 轮换 | 不做，价值归因与限流而非认证强度；用「每 Key 预算」替代 |
| 依赖更新机器人 | 不做。仓库在 GitHub，dependabot 直接可用（无需自建 renovate） |
| 签名 / SBOM | 不做，校验和已具备 |
| 链路追踪 / canary / 钩子 / 多租户 / Web 后台 | 不做 |
| 厂商扩展（Anthropic / Gemini / Azure / Bedrock / Vertex） | 不做，与「订阅额度优先」定位冲突 |
| embeddings / rerank / images / audio / batch | 不做，这些端点没有路由语义 |
| 英文 README / 文档站 / OpenAPI / FAQ / 示例仓库 | 不做，读者是中文且单人维护是陷阱 |
| Dockerfile / compose | 定位为**演示路径**，不是第一安装路径 |

**差异化重点**（对照 LiteLLM / New API 的「厂商数量 + Web 后台」）：
订阅额度预扣与在线校准、峰谷调度与影子流量 + 质量回归、Claude Code 一等公民。

---

### 17.6 质量校准方法（2026-12-09 定稿）

**要解决的问题**：路由的效用打分里 quality 占 0.45，是权重最大的一项（§5.4），
但配置里的 quality 全是占位值（`0.92` / `0.78` / `0.95` / `0.80`）。
占位值直接决定选模结果，而硬过滤的下限 `min_quality.c0/c1/c2` 又是拿这些占位值
当门槛的——门槛形同虚设（§15 风险表）。

**方法：锚点法（anchor method）**

1. **回归集**：`regression/cases.jsonl`，32 条用例，按复杂度分 C0（12 条）、
   C1（12 条）、C2（8 条）三档，覆盖真实的编程 Agent 任务形态
   （解释题 → 单文件编码 → 架构设计）。分档是为了看清质量分的区分度——
   C0 上所有模型都该打平，C2 上才该分出高下。
2. **独立作答**：每个模型对每条用例独立作答一次。参数固定：
   `temperature=0`、`reasoning_effort=low`、`max_tokens=8192`、`X-GW-Cache: off`。
3. **锚点参照**：选一个锚点模型（默认 `deepseek-v4-pro`，strong 档质量最高），
   所有模型都与它比，而不是两两互比。
4. **盲评**：每个模型的输出与锚点输出交给评审模型做盲评。A/B 位置按
   `case_id` 的 SHA-256 哈希决定是否交换，消除位置偏置且可复现
   （复用 `scripts/gwjudge.py` 的评审提示词与 JSON 解析）。
5. **胜率**：keep =（胜 + 0.5 × 平）/ 已评审数，附自助法 95% 置信区间。
6. **映射**：锚点固定 1.00（刻度上界），其余按
   `anchor_floor + keep × (1.00 - anchor_floor)`，`anchor_floor` 默认 0.50。

**为什么不用两两比较 + Bradley-Terry**：BT 需要模型数 ≥ 3 且比较图连通才有唯一解。
4 个模型两两比较是 6 组、12 次评审，是锚点法的 3 倍成本。锚点法只做
「每个模型 vs 锚点」共 3 组，用一个参照系换成本。代价是失去模型之间的直接
可比性，只保证「都跟锚点比过」。校准集变大后可以换 BT，脚本届时再扩展。

**踩过的两个坑**（都写进脚本了）：

- **上游的 `max_tokens` 覆盖「输出 + 思维链」**。实测 MiniMax-M4 在
  `max_tokens=8192` 时思维链吃掉 37738 字符、`content` 为空、
  `finish_reason=length`；不统一推理档位的话，比的是推理风格而不是能力。
  四个模型的默认推理强度差别很大（M4 常开且很长，Flash 几乎不推理），
  所以统一压到 `reasoning_effort=low` 并给足 token 预算。
- **评审失败率要设门槛**。脚本在失败率超过 20% 时退出码为 1，那轮数据
  不可用于改配置——否则是把「网络抖动」写成了「模型质量差」。

**这套方法的局限**（写明以免过度解读）：

- 回归集是我构造的 32 条用例，不是真实流量。任务分布会影响结论。
- 锚点法保证的是「都跟锚点比过」，不是模型之间的绝对可比。
- 评审模型本身有偏好，且 `auto:strong` 会路由到当时的强档模型——
  评审基准会随配置漂移。
- 结论是**当前时点**的快照，不是永久属性。模型更新后需要重跑。

**后续**：用影子流量（`logs/shadow.jsonl`）持续复核——影子流量是真实流量，
跑一段时间后与校准集的结果对照，如果方向一致，说明校准集有代表性；
如果不一致，要么扩充校准集，要么重跑。

---

## 附录 A 参考资料

- Bifrost（Go AI Gateway）：https://github.com/maximhq/bifrost
- One API（Go 渠道/额度分发）：https://github.com/songquanpeng/one-api
- New API：https://github.com/QuantumNous/new-api
- RouteLLM（ICLR 2025）：https://arxiv.org/abs/2406.18665 ・ https://github.com/lm-sys/RouteLLM
- Higress AI 网关高可用实践：https://higress.ai/blog/higress-gvr7dx_awbbpb_beyi36999zgzmblk
- Envoy AI Gateway / Agent Router、Kong AI Gateway 对比资料
- GPTCache（语义缓存）：https://github.com/zilliztech/GPTCache
- LiteLLM（多 Provider 字段口径）：https://github.com/BerriAI/litellm
- Magpie（本地 Agent 网关，多协议互译、接管 29+ Agent）：https://usemagpie.co/zh
- Claude Code 自定义 Anthropic 端点参考（root base_url / 双认证 / count_tokens）：https://github.com/ScaleDockHQ/llm-skills
- Claude Code 网关兼容性指南（官方，Agent 兼容层的权威依据）：https://code.claude.com/docs/en/llm-gateway-protocol
- MiniMax M Plan 常见问题（官方，含 `remains` 余量接口与 `mmx quota`）：https://platform.minimax.cn/docs/m-plan/faq
- MiniMax Token Plan 调整公告（官方，停售与老用户续订规则）：https://platform.minimax.cn/docs/m-plan/token-plan-notice
- Codex CLI `config.toml` 自定义 provider 指南（`wire_api=responses`）：https://www.v2code.ai/post/codex-config-toml-guide
- MiniMax 官方 Claude Code / Token Plan 接入：https://platform.minimax.cn/docs/token-plan/claude-code
- AI 编程工具接中转站配置清单（十款工具）：https://1261398983.github.io/ai-api-guide/tools.html
- Router One 编程工具接入：https://router.one/use-cases/ai-coding-tools
- DeepSeek 模型与定价：https://api-docs.deepseek.com
- MiniMax 开放平台定价 / Token Plan：https://platform.minimaxi.com

## 18. 生产化补强（P0/P1，2026-12-30）

按 2026-12-30 生产就绪审查的 P0/P1 清单补齐，均为可独立开关、默认兼容旧配置的增量：

- **优雅关停**：`server.shutdown_timeout`（默认 60s）控制 SIGTERM 后等待在途与长 SSE
  请求的上限；`/readyz` 检查配置已加载且所有 `sync.enabled` 套餐都有未过期快照，
  未就绪返回 503（`/healthz` 保持存活语义不变）。
- **配置变更历史与回滚**：每次 `overrides.yaml` 成功变更后快照到
  `<overrides 目录>/config-history/`（保留最近 100 份，同内容去重）。管理 API
  `GET /admin/config/history`、`GET /admin/config/history/{id}`、
  `POST /admin/config/restore`；CLI `llmgw config history [id]`、`llmgw config restore <id>`。
  恢复走完整校验与热加载，校验失败自动回滚。
- **Webhook 告警**：`alerts`（`webhook_url/min_interval/quota_low_pct/timeout`）。
  触发：套餐额度耗尽（上游拒绝或快照归零）、后台每 30s 检查的套餐低余量、
  Agent 日/周预算拒绝、按模型预算拦截。异步 POST JSON，带 `event/message/text/time`
  与 `plan/model/client/agent/data`，同 key 在 `min_interval` 内去重。
- **虚拟 Key 轮换**：`server.api_keys[].expires_at`（RFC3339 或 `YYYY-MM-DD`）到期后
  该 Key 立即失效（无需重启），加载时对已过期 Key 告警提示。
- **认证失败限流**：`server.auth_fail_limit`（默认 20，-1 关闭）与 `auth_fail_window`
  （默认 1m）按客户端 IP 计数，超过返回 429 + Retry-After；回环反代（Caddy）场景取
  `X-Forwarded-For` 最右项，非回环来源不信任该头。认证成功清零该 IP 计数。
- **可配置重试**：`routing.retry`（`same_model_retries/base_backoff/max_wait/jitter`），
  替代原先固定 500ms 单次重试；有 Retry-After 时按它等待并受 `max_wait` 上限约束。
- **请求 ID 透传**：网关的 `X-Request-Id` 随上游请求转发，便于双方日志对账。
- **清理死配置**：`cache.l2_semantic` 保留解析兼容旧配置，但 `enabled: true` 会被校验
  明确拒绝，避免以为启用了语义缓存实际没有。
- **备份与保留**：`scripts/backup.sh` + `deploy/debian/llmgw-backup.{service,timer}`
  每日 04:30 备份配置、密钥环境文件、覆盖历史与 SQLite 在线备份的 usage.db，保留 14 天；
  云端已设置 `usage_retention: 720h` 与显式日志轮转策略。

仍未纳入（P1/P2 后续）：OpenTelemetry 追踪与结构化日志分级、内容安全/PII 护栏、
完整的虚拟 Key CRUD（当前仍是配置文件 + 环境变量）、金丝雀/加权分流配方、容器镜像与 SBOM。
