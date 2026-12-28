# 踩坑记录（LESSONS）

记录本网关在真实流量里踩过、修过的问题，按「一类问题」归纳而不是只写单次现象（参考 magpie 的
`LESSONS.md`）。新问题先判断属于哪一类，修这一类，不只修眼前这一个样本。每条注明发生时间、
现象、根因与现在的约束；设计细节以 `DESIGN.md` 为准。

## 一、配置与发布

- **新字段必须先上二进制，再改配置**：2026-12-19 同步 `upstream.yaml` 里新增的 `included` 字段时，
  两台旧二进制因为严格 YAML 解析直接启动失败。顺序固定为：构建并安装新二进制 → 再更新配置 →
  重启/热加载；回滚时反过来。
- **改配置脚本中途失败会悄悄丢字段**：多次出现批量编辑脚本在写文件前中断，导致 `included`、
  `context` 参数或参考匹配改动被误以为已写入，直到另一台机器启动时才暴露。改配置后要用
  `llmgw doctor` / 启动日志确认生效，而不是只看脚本退出码。
- **重定向先截断文件**：2026-12-28 在 247 上用 `cmd > /etc/llmgw/llmgw.env` 写环境文件时，前面的
  `cat` 读失败，重定向已经把原文件清空成只剩一行，7 个 Key 全部丢失（后从运行中进程的
  `/proc/PID/environ` 找回）。系统文件用「写临时文件再 `sudo install`」原子替换，不要直接重定向。
- **文件属主与权限要匹配运行用户**：`llmgw.service` 以 `llmgw:llmgw` 运行；`/etc/llmgw/upstream.yaml`
  必须是 `root:llmgw`、`0640`。2026-12-28 写成 `root:root 0600` 后服务报 `permission denied`
  反复重启，systemd 还会因重启过快进入 failed 状态（需要 `systemctl reset-failed` 再 start）。
- **systemd 重启会杀掉在途长连接**：211 本机通过网关自身上网/对话时，`systemctl restart llmgw`
  会切断当前请求。本机升级用延迟后台重启（先 `sleep` 再重启），并从健康检查确认返回 200。
- **给表加列时索引不能建在 schema 里**：2026-12-28 用量库新增 `session` 列，把
  `CREATE INDEX ... ON usage_records(session, ts)` 放进建表 SQL 后，老库升级时先建索引、列还没补上，
  启动直接失败（`no such column: session`）。依赖新增列的索引一律放到 `migrateSchema` 补列之后创建，
  并保留一个「老库升级」测试。
- **新版本热重启后的空窗**：额度快照要等第一次同步（最长约 30 秒）才有读数，期间带额度闸门的
  请求可能会按「无快照」处理；重启后先确认 `llmgw quota status` 有快照再判断问题。
- **改完要两端都部署**：211 与 247 的 `/etc/llmgw/upstream.yaml` 保持同一份；只改一端时先在
  一端验证新二进制能解析新字段，再同步配置。

## 二、协议与上下文

- **裁剪上下文不能留下孤立的 tool_result**：2026-12-22 在 247 上出现 70 条上游 400（DeepSeek
  「Messages with role 'tool' must be a response to a preceding message with 'tool_calls'」、
  MiniMax「tool result's tool id(...) not found」）。根因是裁剪按整条消息丢弃时，Anthropic
  协议里 `tool_result` 装在 user 消息的 parts 中，裁掉了配对的 assistant `tool_calls` 却留下
  工具结果。裁剪后必须清掉开头的不完整残段（孤立的工具结果、领先的 assistant），后续改动裁剪
  逻辑要保留这一步并补测试。
- **HTTP 头值不能带控制字符**：OpenCode 要求 `X-Opencode-Session`，最初直接把含 `\x00` 分隔符的
  会话键当请求头，Go 报 `invalid header field value` 变成 502。所有上行请求头都要先过
  「可打印 ASCII（0x21~0x7e）、长度 ≤128」，否则改发会话键哈希。
- **网关自己发起的旁路请求也要带会话标识头**：2026-12-28 意图分类器改走 OpenCode 后静默失效——`X-Opencode-Session` 只在请求带会话 ID 时才发，分类器的内部请求没设 `SessionID`，被上游 400 拒掉而分类器把失败吞成「回退关键词」。任何绕过正常入口直接调上游的旁路请求（分类器、探测、冷启动检查）都要设会话标识并确认上游接受。
- **上游对 thinking 的兼容性不同**：MiniMax-M4 / M3.1-Flash 强制自适应思考，发
  `thinking: disabled` 会被 400 拒绝；只有支持开关的模型（DeepSeek-Flash、OpenCode 的
  deepseek-v4.1-flash）才配 `thinking`。新接入模型先实测 thinking/tools/vision/stream，再写进配置。
- **工具调用流的分片索引**：桌面端 Agent 曾因流式工具调用漏 `index` 接不上；协议转换里
  `tool_use` / `tool_calls` 的 index、id、配对关系是硬约束。
- **客户端可能绕过 `auto`**：客户端自选模型名不会经过自动路由；排查「怎么没用便宜模型」先看
  决策日志里的 `requested_model` 与实际模型。

## 三、额度与成本

- **订阅窗口会被强模型在几分钟内烧光**：2026-12-28 247 上一条「出练习题」指令被沿用了二十多轮，
  每轮都判 C2 走 MiniMax-M4，17 分钟把 5 小时窗口烧完（M4 每轮约 24 万 token 扣 1.9% 窗口，
  是 light 档的 7.8 倍）。对应措施：指令过期判定（执行中的回合不再按旧指令关键词定档）、
  复杂度优先 light、`quota_pressure` 降档、按模型/按 Agent 预算；改路由前用
  `llmgw decision replay` 看历史请求会落到哪一档。
- **上下文重发是常态**：Agent 每轮重发全部历史，工具结果可占内容 90%，缓存命中 token 仍计入
  订阅窗口。上下文压缩（旧工具结果截成头+尾）、稳定前缀与会话粘性都在为「少发、少重算」服务；
  改前缀相关逻辑要保证缓存命中率不降。
- **按量兜底会悄悄花钱**：2026-12-15 之前额度耗尽后自动切 DeepSeek 按量 Key，十来天花了七十多元
  而用户不知情。按量兜底默认关闭（`allow_payg_fallback: false`、`on_subscription_exhausted: route`），
  需要临时放行用 `llmgw payg on`，恢复后自动关闭。
- **token 估算器对中文曾高估约 1.7 倍**：1 字按 1 token 估，实际约 0.6；高估会提前触发 TPM/预算/
  额度预扣。估算口径统一走 `internal/token`，不要在多处各写一套。
- **预算只在内存里会被重启清零**：2026-12-28 之前日/周预算重启即归零，且按估算输入一次性记账。
  现在改为预留 + 真实 usage 结算，并从用量库回填；若 `telemetry.usage_db` 未配置，重启恢复能力
  不存在，排查预算不准先看这项配置。
- **第三方套餐按挂牌价计量**：OpenCode Go 的滚动/周/月额度按美元挂牌价计（实测 allowance ≈
  0.6 × list_cost），所以费用预算与用量库都用 `list_cost`（含订阅模型）而不是实付 `cost`。
- **窗口重置与快照过期**：额度快照超过 10 分钟未同步视作不可用，不据此降档/加分；窗口到点重置后
  第一次同步前不要把「剩余 0%」当作真实耗尽。

## 四、排障入口与日志

- 决策日志是主记录（含分档特征、候选打分明细、拒绝原因、兜底链、`attempt_errors`），用量库是
  可选副本且写入异步；命令行一律走管理 API（`/admin/*` + `~/.llmgw/admin-token`），不要直接读
  服务进程的标准输出。
- 本机访问管理端口用 `curl --noproxy '*'`；只看「失败」时先按错误类型分组（TPM 闸门、额度闸门、
  上游 400 配对、其它），再对具体请求看决策与 `attempt_errors`。
- 会话维度只存 16 位哈希（不含消息正文与会话标识原文）；日志里不要新增原文类字段。
- 判断路由改动影响：`llmgw decision replay -n 500` 回放历史特征；真实请求看 `llmgw decision tail`。

## 五、验证习惯

- 改配置/模型清单：`go test ./internal/config/` 会加载 `configs/config.example.yaml`；`llmgw doctor`
  校验真实 `/etc/llmgw`。
- 改路由/额度/预算：跑 `make check`，新增行为补单测（见 `internal/router/*_test.go`、
  `internal/limit/limiter_test.go`、`internal/server/budget_test.go`）。
- 发版前确认两台实例（211、247）都升到同一版本，再发 tag；Gitee 发行版令牌在
  `~/.config/llmgw/gitee.env`。
