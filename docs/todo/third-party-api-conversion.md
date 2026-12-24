# 用第三方 Go 库替换自研 API 协议转换器：设计与实施方案

[返回项目 TODO](../../README.md#todo) · 2026-12-24 · **待评审，计划下个版本验证，尚未接入**

当前版本继续使用自研转换器。下个版本优先用 RelayKit 验证 **OpenAI Responses → Chat Completions**，先跑通 Codex 工具续聊、流式返回和计费，再决定是否扩展到其余五个方向。许可证、工具链或兼容性任一项不满足要求，即保留现有实现。

目标是把持续变化的协议字段、响应和事件映射交给维护活跃的 Go 库。库在网关进程内运行，既不增加中转服务，也不把用户请求发送给新的第三方。Star Fire 继续决定请求可以发给谁、何时可以重试、如何结算。

## 1. 选型结论与前置条件

下表为 2026-12-23 调研快照，Stars 属于主仓库。版本是可复核的调研基线，不代表实施时的最新版。评估维护活跃度要看转换目录的提交、发版和修复是否已进入可引用版本，不能只看仓库热度。

| 候选 | 约 Stars / 协议更新 | 适用条件与取舍 |
| --- | --- | --- |
| [New API / RelayKit v0.3.9](https://github.com/QuantumNous/new-api/tree/relaykit/v0.3.9/relaykit) | 54.1k / 12-19 | 优先验证。独立 Go 模块，六向均注册了请求、非流式响应及流式转换，可返回损耗诊断。AGPL-3.0，要求 Go ≥ 1.25.1。部分方向经中间协议转换，注册齐全不等于无损。 |
| [CLIProxyAPI v8.1.36](https://github.com/router-for-me/CLIProxyAPI/tree/v8.1.36/sdk/translator) | 61.2k / 12-21 | MIT，Codex 工具兼容性值得优先比较。该版本默认公开注册表缺 Chat → 标准 Responses、Messages → 标准 Responses，需保留这两向自研。Codex 格式不能代替标准 Responses。该版本要求 Go 1.26.10。 |
| [Bifrost core/v1.21.0](https://github.com/maximhq/bifrost/tree/core/v1.21.0/core) | 10.6k / 12-19 | 如需宽松许可且希望一个引擎覆盖六向，优先验证此备选。重点比较接入依赖、工具语义降级及流式状态处理成本。 |

**接入前先做两项决定：**

1. 评估开源许可对本项目分发、修改和网络服务场景的义务。未确认能接受 AGPL-3.0 前，不把 RelayKit 合入发布构建。若不适用，按上表选择备选，避免同时引入多套 SDK。
2. 当前 [go.mod](../../go.mod) 为 Go 1.24.2，[CI](../../.github/workflows/ci.yml) 与 [构建镜像](../../dockerfile) 使用 1.24。先在隔离的 Go 模块中验证候选，再单独评审工具链升级，覆盖网关、共用模块的节点、跨平台打包与 lint。不能依赖本机自动下载工具链掩盖构建差异。

RelayKit 调研模块为 `github.com/QuantumNous/new-api/relaykit`，标签 `relaykit/v0.3.9`，提交 `5456425f98d8c64a5caedfd6e1398339c7edbc46`。实施时核对 [模块声明](https://github.com/QuantumNous/new-api/blob/relaykit/v0.3.9/relaykit/go.mod)、[转换注册表](https://github.com/QuantumNous/new-api/blob/relaykit/v0.3.9/relaykit/relayconvert/text_converter_registry.go) 和 [公开接口说明](https://github.com/QuantumNous/new-api/blob/relaykit/v0.3.9/relaykit/README.md)。锁定通过测试的具体版本，不跟随默认分支，不假定分支中的修复已经发版。

## 2. 替换范围与收益

三种入口分别为 Chat `POST /v1/chat/completions`、Responses `POST /v1/responses`、Messages `POST /v1/messages`。行表示调用方，列表示选中后端的目标格式；返回结果按反方向还原成调用方协议。

| 调用方 ↓ / 后端 → | Chat (`openai`) | Responses (`responses`) | Messages (`anthropic`) |
| --- | --- | --- | --- |
| Chat | 原生透传 | Chat → Responses | Chat → Messages |
| Responses | **Responses → Chat（试点）** | 原生透传 | Responses → Messages |
| Messages | Messages → Chat | Messages → Responses | 原生透传 |

只替换六个跨协议方向。三个原生方向保留原始请求及供应商扩展，沿用必要的模型映射、Chat 流式 usage 选项、响应校验和结算，不经过第三方 DTO 重编码。Direct HTTP 和 Personal WebSocket 共用网关侧转换，保持节点 `raw_body`、帧类型及握手协议不变。

调研时 [format 目录](../../internal/service/format/) 有 10 个生产文件、5,209 行，四个核心实现共 4,503 行；另有 6 个测试文件、5,607 行。此后目录已有变动，实施前应按相同口径重算。

| 方案 | 预计净减少生产代码 | 说明 |
| --- | --- | --- |
| 局部替换 | 400～900 行 | 继续维护大部分 Canonical 双向映射，适合作为过渡。 |
| 六向迁移并清理旧实现 | 2,500～3,500 行，约 3～4 个 Go 文件 | 约占当时转换目录生产行数的 48%～67%，已考虑新增适配成本；双引擎共存阶段代码可能增加。 |

这些是估算，不是删减指标。最终以移除重复实现后包含新增适配器的生产代码净差为准。保留回归测试、原生解析以及业务依赖的 [Canonical 类型](../../pkg/public/canonical.go)，不按文件名整包删除。

## 3. 网关设计与开发切入点

```mermaid
flowchart TD
    A[请求原文及业务元数据] --> B[按用户价格、容量、健康和亲和性选择业务后端]
    B --> C[在该后端声明的格式内协商]
    C -->|同协议| D[原生通道]
    C -->|跨协议| E[为本次尝试创建转换会话]
    E --> F[请求转换及语义校验]
    D --> G[Direct HTTP 或 Personal WebSocket]
    F --> G
    G --> H[校验原始响应、终止信号及用量]
    H -->|同协议| I[原生输出]
    H -->|跨协议| J[同一会话反向转换响应或事件]
    I --> K[网关提交输出、结算并释放资源]
    J --> K
```

| 现有位置 | 计划改动 | 必须保留的行为 |
| --- | --- | --- |
| [chat_failover.go](../../internal/service/chat_failover.go) | 在请求开始时固定引擎配置快照，保留不可变原文。试点先沿用现有解析；后续只提取业务所需元数据。 | 价格上下限、候选集合、负载均衡、会话亲和、限流、重试预算和健康判定。 |
| [chat_plan.go](../../internal/service/chat_plan.go) | `selectFormat` 继续协商；`requestBody` 的跨协议分支调用适配器。按引擎统一校验转换前后约束，避免两次删改工具。 | 协议数量不增加业务权重或重试机会；不因转换失败放宽用户价格，也不把本地格式错误计为后端故障。 |
| [converter.go](../../internal/service/format/converter.go) 及拟新增的 `internal/service/format/relaykit/` | 为旧实现和新实现提供相同的请求级契约。仅适配包导入 SDK，封装 DTO、工具映射、损耗诊断和流状态。 | 业务层不引用第三方类型；避免长期维护原文 → Canonical → SDK DTO → Canonical 的全量往返。 |
| [chat_attempt.go](../../internal/service/chat_attempt.go) | 在 `chatExchange` 上持有本次转换会话；`completeBody` 和 `chunk` 共用同一方向与状态。 | Direct 与 Personal 的收发、首个有效输出判定、取消、超时、用量归一化、唯一结算与资源释放。 |

### 每次上游尝试的转换契约（拟议）

1. **建立会话。** 输入调用方协议、目标协议、上游模型名、是否流式、能力约束及原始 JSON。每次尝试独立创建 `convmeta.Values`、工具名称映射、推理状态和流累积器。禁止跨请求复用可变状态；重试从原文重新开始。
2. **转换请求。** 按来源解码为 `dto.GeneralOpenAIRequest`、`dto.OpenAIResponsesRequest` 或 `dto.ClaudeRequest`，调用 `relayconvert.ConvertRequest`。检查诊断和目标 DTO，再编码一次。SDK 无权发 HTTP 请求、选择渠道或读取后端密钥。
3. **非流式返回。** 先确认上游 HTTP 状态及协议成功响应的有效性，独立提取原始 usage；再用 `ConvertResponse` 按目标 → 来源转换，恢复工具名和调用 ID。错误响应走现有错误处理，不作为成功 DTO 解析。
4. **流式返回。** 网关负责 SSE/节点帧拆包，每次尝试调用一次 `NewResponseStreamState`，每个有效事件调用 `ConvertStreamResponseChunk`，允许输出零至多帧。仅在确认合法结束后调用一次 `FinalizeStreamResponse`，按调用方协议输出唯一终止序列。区分 `[DONE]`、`response.completed`、`message_stop`、失败事件和意外 EOF；断流不得补造成功。取消或失败时丢弃本次状态并释放资源。
5. **结算。** 将原始上游 usage 与 SDK 的 `BillingUsage` 对照，沿用现有 `normalizeChatUsage` 和计费规则。区分缺失和显式零、缓存读取与创建、流尾更新及重复上报。展示给调用方的换算值不得反向覆盖实际计费数据。

## 4. 必须通过的兼容性用例

初始验证采用 `ToolLossPolicy=safe` 并检查逐项诊断；对照 `strict` 找出差异。库允许的损耗仍需符合下列业务规则。无法表示的强制语义在发送前返回带 `param` 的明确错误，禁止静默弱化。

| 场景 | 期望行为 |
| --- | --- |
| `tools[7].type`、托管搜索、`tool_search`、`additional_tools` | 可选且允许降级的工具可过滤并计数；强制指定的工具、未知必需能力不得丢弃。不默认向所有 Chat 供应商注入 `web_search_options`。 |
| 工具过滤后列表为空 | 同步清理无效的 `tool_choice`、`parallel_tool_calls`；`required` 或具名选择失去目标时拒绝。检查 `tool_choice_without_tools` 诊断，防止再次触发上游 400。 |
| function、custom、namespace、并行工具 | 请求和返回双向恢复名称、参数、分片和 ID。显式结果先消费对应调用；缺 ID 只在本轮唯一可确定时补齐。覆盖历史复用 ID、乱序、重复、缺失和中途取消。 |
| Codex 旧会话 `input[171].output` 含图片或视频 | 在同一后端优先选能保留媒体的格式；只能发 Chat 时延续原位文字占位，保留文本、顺序及调用关联，不增加 user 消息，不改原文。默认不为转换下载外部媒体。 |
| `tool_output_missing` | 这是待复现的上游错误，不能宣称换库即可修复。分别验证完整历史和 `previous_response_id` 等原生有状态请求；验证缺失结果、混合显式和缺失 ID、内联结果。不得伪造工具执行结果或随意删除历史。 |
| 推理与输出控制 | 比较 reasoning、thinking、预算、显式为零的采样参数、stop、结构化输出和严格 schema；Messages 缺少 `max_tokens` 时按已有模型配置处理，不猜测无限制默认值。 |
| 上游错误与重试 | 400 参数错误不触发换引擎重发。401、402、423、429、503 等由原有分类和提交边界决定能否重试，只能使用合格候选。已对用户提交输出后不得重放请求或拼接另一条流。 |

## 5. 分阶段实施与验收

- [ ] **P0：冻结基线。** 记录当前发布版本、工具链和测试结果；保存脱敏或合成的请求、响应、SSE 事件及期望用量。复核许可、候选版本和构建依赖，输出采用或放弃的依据。
- [ ] **P1：隔离试点。** 在独立模块验证 Responses → Chat 的请求、响应和流，先覆盖上表前三类工具问题及媒体续聊。记录支持、可接受损耗和阻断项；不能靠重新实现整套转换填补缺口。
- [ ] **P2：引入适配边界。** 用旧实现先跑通统一契约，再接入新引擎。默认旧实现；在本地用同一份响应回放做差异比较。按语义比较 JSON、工具参数、事件顺序、结束原因和 usage，忽略无关字段顺序及随机生成值，但保留 ID 关联检查。
- [ ] **P3：逐向扩展。** 先完成 Chat ↔ Responses，再完成 Chat ↔ Messages、Responses ↔ Messages。每个方向分别验证 Direct、Personal、流式与非流式，并对三条原生路径做旁路断言。
- [ ] **P4：灰度和回滚演练。** 先按方向和模型白名单小范围启用，再逐步扩大。核对错误率、首个有效输出延迟、CPU、内存、工具续聊、计费和资源释放，演练恢复旧路径。
- [ ] **P5：删除重复实现。** 经完整观察窗口并确认可回退到上一稳定构建后，再按调用关系移除旧映射、临时双路径和失效配置。保留协议契约测试，记录实际净减行数、残余适配和版本升级流程。

### 测试入口与放行条件

最低矩阵：9 个协议组合 × 2 种后端 × 2 种返回模式 = **36 个基础场景**。工具、多轮、媒体、故障转移和计费是额外用例。复用 [协议矩阵](../../client/internal/client/chat_failover_formats_e2e_test.go) 与 [工具续聊测试](../../client/internal/client/chat_failover_tools_e2e_test.go)，使用本地模拟上游，不消耗真实额度。

以下是实施时的回归命令；在支持 Go Race 的环境执行。先在旧实现建立基准，再按相同命令验证新实现，并检查测试确实命中了指定引擎。

```powershell
go test -race -count=1 ./internal/service/format/... ./internal/service ./pkg/public
go test -race -count=1 -timeout=20m -tags=failover_e2e -run '^TestFailoverE2EFormat' ./client/internal/client
go test -race -count=1 -timeout=20m -tags=failover_e2e -run '^(TestFailoverE2E|TestUnifiedAffinity)' ./client/internal/client
```

放行要求：基础场景全部执行且无跳过；既有故障转移、取消、亲和、计费回归通过；同一输入无未解释的金额差异、工具错配、重复上游调用或重复终止；原生请求保留未知扩展。性能与错误率阈值在 P0 用同机基线确定，不能以 HTTP 200 替代内容验收。

### 灰度、回滚与后续升级

拟议模式为 `legacy`（默认自研）、`shadow`（旧实现输出，新实现只做本地比对）和 `relaykit`（白名单内使用新实现）。这些模式尚未实现。影子比较只处理可复用的本地输入和录制响应，不重复访问供应商、不写第二份账单；若上游请求语义不同，改用配套模拟响应离线回放。

监控按引擎版本、源和目标协议、后端类型、流式标记及诊断类别聚合。禁止记录原始提示、工具内容、媒体、令牌与密钥。出现计费差异、工具关联错误、重复请求或异常终止时，立即关闭受影响方向，新请求回到 `legacy`；在途请求沿用原会话，不中途切换或重发。若涉及依赖或工具链故障，回退到上一稳定镜像。

每次升级单独提交依赖与必要的适配差异，核对版本日志、许可证、Go 要求、DTO 与诊断变更，复跑同一矩阵和灰度流程。RelayKit 仍属 `v0.x`，小版本升级同样需要完整验证。
