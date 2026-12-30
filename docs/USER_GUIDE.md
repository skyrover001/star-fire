<p align="right">
   <strong>中文</strong> | <a href="./README.en.md">English</a>
</p>
<div>

![start-fire](/unit/img/logo.png)

# Star Fire

MaaS层个人算力服务平台

下载release的版本。

### server端（linux系统）

1. 安装nginx，将starfire.conf放到nginx conf.d目录下，测试并生效配置
2. 运行starfire

#### 排查 Personal 节点响应连接与流中断

节点通过 `/register/<id>` 注册并保持在线，每次推理还要单独连接 `/response/<fingerprint>`。**在线不代表响应连接已建立。** 如果 Windows 桌面端显示「无法建立到网关的响应 WebSocket 连接」，先检查反向代理是否允许这两条路径升级到 WebSocket（HTTP 101），再检查网络是否重置连接。新版节点的两次握手都使用 `StarFireClient/1.0`，只有注册连接携带注册令牌。

若显示「上游服务返回 HTTP …」，请按状态码排查上游账号、额度或限流。桌面端还会区分请求超时、取消和响应流提前结束，不展示原始上游错误正文。

在网关和节点的原始日志中搜索同一个 `fp=<fingerprint>`。先看每一端的事件顺序。`ts_ms` 是 Unix 毫秒时间戳，跨机器对照时需要考虑时钟偏差。

- 网关的 `response_ws_read_error` 记录读错误、HTTP 请求和控制连接的 context 状态。`progress_frames` 只计刷新流空闲窗口的有效帧。`idle_ms` 是距最后一个有效帧的毫秒数，尚未收到有效帧时为 `-1`。
- 网关的 `response_ws_close` 记录首次主动关连接的原因。`request_ctx_done` 表示 HTTP 请求已取消，`control_ctx_done` 表示节点控制连接已断。如果网关先读到 `1006`，随后记录 `reason=attempt_cleanup` 和 `abort_write`，说明它在读失败后才清理请求。`abort_dispatch` 记录提交给控制通道的结果，`abort_write` 记录实际写入结果，节点的 `abort_received` 确认收到。
- 节点的 `inference_cancel reason=abort_received` 表示由 `ABORT` 触发取消。`reason=response_ws_read_return` 表示响应连接的监听协程先触发取消，具体读错误在对应的 `response_ws_read_return` 事件中。若两端都先观察到读失败，可按 `/response/<fingerprint>` 查反向代理的超时或连接重置记录。

#### Direct 和 Personal 聊天故障转移

网关可在同一次聊天请求中切换供给，适用于 `/v1/chat/completions`、`/v1/messages` 和 `/v1/responses`。下表是启用 `enforce` 后、尚未向调用方写出响应时的行为。

| 观测到的错误 | 网关怎样处理 |
| --- | --- |
| 普通 429、RPM/TPM 或并发上限 | 按有效 `Retry-After` 冷却已知限流桶。若等待至多 1 秒、预算充裕，且原供给有亲和、没有备选或已关闭迁移，可释放槽位后原地等一次。其他情况尝试合格备选。 |
| 已确认的周期额度耗尽 | 跳过同一额度池，只有已知独立额度的候选可以接手。采用可信重置时间。缺少时间时低频探测，含糊的 `quota` 文案按短期限流处理。 |
| 已确认的上游欠费、密钥失效、账户锁定 | 分别隔离扣费账户、凭证版本、被锁账户，选取对应范围独立的供给。裸 401/423 或未知厂商的裸 402 仅在当前请求中排除故障路由及已知共享范围。DeepSeek 的 402 有明确的欠费含义。 |
| 已注册模型的上游推理接口返回裸 404，或明确报告模型、部署、端点不存在 | 记为 `deployment_unavailable`。允许迁移且可安全重放时，同一请求立即改选合格的 Direct 或 Personal，不等下次健康检查。该模型的故障路由在本机从 5 秒开始指数退避，最长 5 分钟。旧节点的纯文本错误只约束当前请求。 |
| 网关未注册该模型，或上游明确报告文件、历史响应等请求资源不存在 | 返回 404，不切换、不惩罚后端。 |
| 503、连接中断、上游响应格式损坏 | 短暂避开故障路由或节点。调用方已取消、已收到流事件，或已派发的请求依赖上游状态、可能有外部副作用时，停止重放。 |
| 调用者的 key、余额、网关限流、请求参数或策略拒绝 | 返回相应错误。已知模型的供给均不可用时返回 503。 |

**重试范围。** `enforce` 只从请求开始时符合条件的供给中选择备选，每次重试都复核模型、健康、容量和报价。普通请求选定后端后再决定透传或转换。含加密推理历史的 Responses 请求只能在派发前、在原路由策略选定的同一价格层内改选：优先原生 Responses，其次是能接收完整可见历史的 Chat，派发后不自动重放。可重试请求最多实际派发 3 次（含首次），选路主循环最多扫描 6 轮。抢不到槽位或报价失效不消耗派发次数。开启新尝试的窗口最多 10 秒，已开始的生成沿用推理总时限。`cost` 只在当轮最低合格价层内考虑亲和。

**Codex 与 Responses。** `skipped_optional_tools` 表示转换时过滤了可选工具，不是上游错误。如果实际发出的是已过滤的 Chat Completions 请求，且没有状态依赖、加密历史等其他重放限制，故障后只改选能接收同一份转换结果的 Chat 后端，不会切回原生 Responses 重新启用这些工具。原生托管工具、`previous_response_id` 等有状态请求派发后不自动重放。10 秒是启动新尝试的窗口，不是首字节超时；后端长时间无响应、窗口已过或流已写出时，无法在当前请求内接续生成。

**Direct 健康与首页。** 网关启动后立即检查 Direct，之后每 30 秒请求一次 `GET {BaseURL}/models`，单次超时 5 秒。若 `BaseURL` 以 `/v1` 结尾，应确保同一凭证能访问 `/v1/models`，且声明的推理接口确实可用。非 2xx（包括 404）或连接失败会令整个 Direct 不健康。探测恢复不会清除推理冷却；只调价或刷新注册表也不会丢失健康状态。更换端点或凭证后，旧请求的迟到结果不影响新端点的本机路由冷却。

首页每分钟刷新，直连显示「健康数 / 已启用总数」。例如 `1 / 2` 表示两个已启用后端中只有一个通过健康检查且未处于后端或该模型的本机路由冷却。只要还有健康的 Direct 或在线 Personal 节点，模型就显示在线；这不保证某个用户的限价、协议、账户和并发条件都满足。

**用户限价。** 三个聊天入口都执行已明确的输入、输出和缓存输入限价，包括 `off`、`shadow` 和未命中灰度的请求。网关在入口读取一次限价，每次预留槽位后再以当时已提交的限价逐项复核；同一请求内只收紧、不放宽。超价时释放槽位并重新选择，限价读取失败时停止派发。上游成功后按该次预留的报价结算，后续调价不追溯已派发的请求。

**流式输出与计费。** 对 OpenAI 格式上游，只有 `usage` 或 `[DONE]`、从未出现 `choice` 的流不算成功，不结算。首个 `choice` 前的 `usage` 暂存，后续有效用量可以覆盖它。有 `choice` 的合法空回答仍可成功。流事件一旦写给调用方就不再重放；此后上游异常中断，不扣款。连接仍可写时，Chat 以 `[DONE]` 结束，Messages 发送 `error`，Responses 发送 `response.failed` 和 `[DONE]`。`enforce` 只对完整成功且有有效用量的尝试结算，同一逻辑请求至多扣款一次。

**生产配置：同模型优先快速切换。** 下列是完成灰度后的网关进程环境变量，适用于至少两个后端提供完全相同模型 ID 的场景。将它们注入网关服务并滚动重启，仅编辑 `.env.example` 不会生效。先确认各后端的协议、价格和并发上限；使用 Codex 转 Chat 时，备选也要支持 Chat Completions。

```dotenv
DIRECT_BACKENDS_ENABLED=true
ROUTING_DEFAULT=stability
CHAT_FAILOVER_MODE=enforce
CHAT_FAILOVER_PERCENT=100
CHAT_FAILOVER_MIGRATE=true
CHAT_FAILOVER_WAIT=false
CHAT_FAILOVER_BINDINGS={}
AFFINITY_ENABLED=true
DIRECT_AFFINITY_ENABLED=true
AFFINITY_TTL_MIN=20
AFFINITY_LEASE_SEC=60
AFFINITY_MAX_ENTRIES=100000
AFFINITY_SOFT_LIMIT_RATE=0.9
AFFINITY_MIN_HIT_RATE=0.2
AFFINITY_MISS_K=3
LB_COOLDOWN_ENABLED=true
LB_COOLDOWN_BASE_MS=5000
LB_COOLDOWN_MAX_MS=300000
```

- `stability` 优先选合格的 Direct。主备部署可将主、备 `Priority` 分别设为 1、2；要让两个 Direct 分担新会话则设为同一优先级。统一亲和允许仍然合格的原绑定或临时接手方继续处理会话。
- `CHAT_FAILOVER_WAIT=false` 关闭短 429 的原地等待，不会缩短上游超时。`LB_COOLDOWN_*` 控制后端或节点冷却，不改变 `enforce` 的模型路由退避。`off` 和 `shadow` 的实际派发走旧路径，仍可按原重试机制处理部署类 404，但没有统一的供给隔离与会话接管。
- `{}` 足以处理部署类 404、连接故障和普通 5xx，但不能证明密钥、钱包或额度相互独立。已有真实绑定时保留它们，不要用 `{}` 覆盖。若日志出现 `ambiguous_cap=true`，先在「消费限额」确认该模型的缓存输入限价模式，否则该请求仍走 `shadow`。
- 验收时在测试环境让已绑定的 A 返回部署类 404。在 `chat failover` 日志中，同一 `logical` 应先出现 A 的 `failure="deployment_unavailable" committed=false`，再出现 B 的 `complete=true`。调用方只收到 B 的响应，按 B 的报价结算一次。若无合格备选，网关不会绕过限价或并发限制。

**配置供给身份。** 将下面的 JSON 作为一个 `CHAT_FAILOVER_BINDINGS` 环境变量值传给网关。示例中两个后端共用钱包和周额度，各自使用独立的密钥与限流桶。周额度耗尽时，两者会一起被跳过。按实际共享关系填写别名，密钥本身留在原有凭证配置中。

```json
{
  "direct:primary": {
    "provider": "coding_plan", "domain": "team-plan",
    "billing_ref": "wallet-a", "quota_ref": "weekly-a", "rate_ref": "rpm-primary",
    "credential_ref": "key-primary", "credential_version": "v2"
  },
  "personal:node-7/proxy-a": {
    "owner_id": "owner-7", "provider": "coding_plan", "domain": "team-plan",
    "billing_ref": "wallet-a", "quota_ref": "weekly-a", "rate_ref": "rpm-node",
    "credential_ref": "key-node", "credential_version": "v1"
  }
}
```

`direct:<id>` 使用后台记录的后端 ID。`personal:<节点ID>/<route_id>` 指向节点实际通告的引擎，并要求 `owner_id` 匹配已注册用户。ID 各段使用 URL 路径转义。旧节点只能绑定 `personal:<节点ID>`，且只有已核实所有可能被选中的引擎都属于该绑定时才设 `all_engines: true`。旧文本错误只约束当次迁移。独立性无法核实时，网关跳过这次账务或周期额度迁移。已核验的账号即便分布在不同节点或网关，仍应使用一致的 `domain`、`provider` 和共享引用。只有上游确实按模型分桶时才启用 `rate_per_model` 或 `quota_per_model`。

真实换钥后，同步更新所有使用这把密钥的 `credential_version`。相同钱包和额度池保留原引用。普通冷却在网关本机。已确认的硬隔离和恢复探测租约保存在 SQL 中。到期后由一个合格的真实推理请求探测，成功才解除该范围的隔离。模型列表刷新成功、节点重连及对照组请求成功都不会解除隔离。

**灰度与回滚。** 所有开关在进程启动时读取，默认值见[环境变量示例](../.env.example)。

使用 Oracle MySQL 8 新建库时，价帽唯一键中的 `user_id` 和 `model` 各为 `VARCHAR(191)`。升级已有价帽表会沿用这些列的原有宽度。

**统一会话亲和**需要同时开启 `AFFINITY_ENABLED` 和 `DIRECT_AFFINITY_ENABLED`，两者默认关闭。统一选路沿用聊天故障转移的用户分桶。`off` 不介入，`shadow` 只预测，`enforce` 只在完整成功后确认 Direct 或 Personal 绑定。关闭 `DIRECT_AFFINITY_ENABLED` 可单独回滚统一选路。保留 `AFFINITY_ENABLED=true` 时，原路径的 Personal 亲和仍会生效。

- 网关按用户和模型隔离会话。优先采用 `prompt_cache_key`、`client_metadata.thread_id`、`client_metadata.session_id` 或 `metadata.prompt_cache_key`。未提供时使用系统提示及首条用户消息为止的历史生成指纹。首轮完全相同的独立会话可传不同的显式键。无法识别会话时继续按原策略分配。
- 网关在转换前提取会话键。带 `prompt_cache_key` 的 `/v1/responses` 请求也可以由只支持 Chat Completions 的后端接手。会话键用于亲和调度，不等于 `previous_response_id` 等需要上游保存历史的状态引用。
- 所有尝试都受用户输入、输出和缓存输入价帽、健康与容量限制。`cost` 只在最低价层内考虑亲和。`stability`、`balanced` 无可用绑定时，在最高优先级（`Priority` 数值最小）的合格 Direct 后端中按会话做一致性哈希。达到 `AFFINITY_SOFT_LIMIT_RATE`（默认 90%）的同层后端可被分流，整层达到软限时选该层负载率最低的合格后端。仅调价时延续绑定并复核新报价，更换端点或凭证后原绑定不再命中。
- 统一亲和按实际占用率判断主供给和临时接管方是否达到软限。例如 Personal 节点占用 4/5 时仍优先复用，9/10 时不再享有亲和优先权。软限不是硬容量上限，正常选路仍可能选中该节点。
- 绑定默认在最后一次确认后 20 分钟过期。原绑定 A 短时不可用时，从首次故障或分流起保留 A 的回迁租约 `AFFINITY_LEASE_SEC`（默认 60 秒），连续分流不延长租约。备选 B 完整成功后，A 冷却期间优先复用仍合格的 B。A 恢复并完整成功后清除临时接管与限流记录。租约到期且 A 仍不可用时，下一次完整成功的备选成为新绑定。
- 租约内，已核实的持久故障或限流期限超过剩余租约时，备选完整成功后可提前换绑。短期限流的提前换绑需要同时满足两个条件。自首次可信限流起 10 分钟内，至少 2 个不同的逻辑请求遇到 A 的普通限流，且同一代次的 B 连续完整成功至少 2 次。要求 A 的 `provider`、`domain` 和 `rate_ref` 已配置并匹配。单个请求内原地重试只计一次。旧节点文本错误、503 和连接故障不计入限流次数。B 发生供给故障、换代或换成其他接手方后，连续成功次数重新计算。
- 已绑定会话的实测缓存读取比例连续 `AFFINITY_MISS_K` 次低于 `AFFINITY_MIN_HIT_RATE`（默认 3 次、20%）后解除绑定，下次重新选择，仍可能选中原后端。缺失、`null` 或不一致的缓存数据不增加也不清零计数，明确上报的零命中会计入。Anthropic 的缓存创建量不算读取命中。
- 所有模式都按实际的上游协议统计用量，不依赖统一亲和开关。原生 Anthropic Messages 的 `input_tokens` 只含普通输入。例如普通输入 10、创建 30、读取 60、输出 1 时，原生回包保留各项。转换为 Chat 或 Responses 时总输入为 100，`cached_tokens` 为 60，总量为 101。调度使用 60% 的读取比例。账单和 Personal 收入通知仍合并记录 90 个缓存输入，按原缓存单价计费。`off`、`shadow` 和未进入实验组的请求沿用原结算路径。
- 绑定仅保存在网关本机内存中。多网关或同一端点后有多个推理副本时，需在相应负载均衡层保持会话粘性，并由上游启用前缀缓存，才能稳定复用缓存。网关不会额外向上游发送内部会话指纹。
- 联合灰度时，按模型、上游协议和后端分别比较同会话的后端切换率、实际推理副本切换率、缓存读取比例、首个正文 token 延迟（P50/P95）和每请求预填充 token 数。副本身份和预填充量需要上游提供。只使用明确上报读取量的有效样本，并单列样本覆盖率。OpenAI 和 Responses 用读取量之和除以输入量之和。Anthropic 的分母还要加上缓存创建量和读取量，分子只取读取量。现有账单合并记录 Anthropic 缓存创建与读取，不能直接用账单计算该协议的读取比例。
- 每分钟的 `[affinity]` 日志中，`entries` 为当前条目数，其他字段为本周期增量。`hits` 统计查到有效绑定的次数，包含原有 Personal 亲和。统一亲和下，`successful_hits` 统计原绑定完整成功，`recoveries` 是其中带回迁租约的成功。`temporary_fallbacks` 统计租约内确认的临时接管成功，`promotions` 是其中因反复限流提前换绑的次数，也计入 `rebinds`（所有换绑）。这些计数存在交集，不能直接相加或用作缓存读取比例。

1. 保持 `CHAT_FAILOVER_MODE=off` 升级网关和节点，备份数据库。先核对供给绑定及用户限价。历史缓存价帽为 0 且模式未确认的用户可在「消费限额」里保存选择。`bounded` 加 0 只接受免费缓存输入，`unlimited` 表示缓存输入不限价。未确认的用户模型仅作 shadow 预测。
2. 切到 `shadow`，按 `CHAT_FAILOVER_PERCENT`（0–100，默认 100）对用户 ID 固定分桶。查 `chat failover shadow` 的 `eligible`、`pick`、`ambiguous_cap`、`lookup_failed`。实际请求与扣款继续走原路径，预测不发起额外推理。
3. 从小比例 `enforce` 开始。`CHAT_FAILOVER_WAIT` 和 `CHAT_FAILOVER_MIGRATE` 默认均为 `true`，可分别关闭同后端短等和跨后端切换。按 `logical` 串起各次 `attempt`，看 `backend`、`dispatches`、`failure`、`committed`、`complete` 和 `retry=wait_same`。对照同模型/协议的完整响应率、流式首正文 P95、非流式总耗时 P95、会话切换率与缓存读取比例。核对 `chat_settlements.logical_request_id` 与 `token_usages.request_id`，实验组每个成功且计费的逻辑请求只有一份收据，对照组沿用原用量记录。
4. 遇到超价派发、提交后重放或重复扣款，停止扩量。用 `off` 配置启动网关承接新流量，让原实例的在途 HTTP 和节点响应连接完成后再下线。单实例可在维护窗口排空后重启。保留收据、隔离表和价帽列，便于核对及再次启用。按 `logical` 和 `winner` 排查 `settlement=missing_usage` 或 `settlement=reconcile`，后者需要人工查证收据、用量和余额流水。本期没有自动补账队列，切勿为了补账再次发起推理。

多实例切流时，先将新的推理请求导向已就绪的网关。保留旧实例的节点控制连接，并确保已派发的 Personal 尝试仍能在原实例建立 `/response/:fingerprint` 连接。等待该连接的登记只存在于派发实例的内存中。收到 `SIGTERM` 或 `SIGINT` 后网关拒绝新推理请求，允许在途请求的响应连接继续建立，最多等待 10 秒。超时仍会中断长流，建议在途请求及结算完成后再发信号。

**请求级路由控制。** Chat、Messages 和 Responses 均支持以下字段。网关逐项读取，合法的 JSON 请求体字段优先于对应的请求头。字段类型错误、越界或缺失时，仅该项回退到请求头，再回退到默认值。网关不会将这些控制字段发送给 Direct 或 Personal 上游。

| JSON 字段 | 请求头 | 合法值 | 默认值 |
| --- | --- | --- | --- |
| `routing` | `X-SF-Routing` | `cost`、`stability`、`balanced` | `ROUTING_DEFAULT` |
| `max_latency_ms` | `X-SF-Max-Latency-Ms` | 正整数，单位毫秒 | 不限 |
| `min_stability` | `X-SF-Min-Stability` | 大于 0 且不超过 1 的数字 | 不限 |

**Direct 聊天 503 排查。** 每次实际发起 Direct HTTP 请求，网关在处理结束时输出一条 `[direct-http]`，成功也记录，不逐帧记录。新日志不含请求或响应正文、密钥、上游 URL 或查询参数。旧路径按 `[chat-503]` 的 `last_direct_attempt` 查最后一次 Direct 请求的 `attempt`（空值表示没有发起 Direct HTTP 请求）；`enforce` 按 `attempt` 关联 `chat failover`。看 `route` 和 `stream=true/false` 区分入口和流式模式，不要从路径或耗时推断。

- `request_bytes` 是提交给 HTTP 客户端的请求体大小，并非已送达字节数。`got_conn_ms` 是取得连接的时间点，`conn_reused` 和 `conn_idle_ms` 表示是否复用及复用前的空闲时长。`write_request=ok` 只表示写请求回调未报错，不代表上游已执行推理。
- `got_conn_ms`、`write_request_ms`、`first_response_byte_ms`、`elapsed_ms` 均从本次 HTTP 调用开始计时（毫秒）。首字节指响应头，不是首个 token。`-1` 或 `unknown` 表示采样时没有可靠数据。`conn_gets` 是获取连接的次数，不是推理次数；超过一次时，无法区分重定向或内部重试的回调，连接、写入和首字节字段按未知记录。
- `status` 是上游 HTTP 状态，`0` 表示未取得状态码。结合 `transport_error` 和 `net_op` 判断传输错误，例如 `closed` 和 `write` 表示写连接时报关闭，不能据此确定谁关闭了连接。`budget_ms` 是发起请求时已有的剩余时限。`context_error=deadline_exceeded` 且 `caller_context_error=none` 表示上游请求上下文到期，而调用方上下文尚未到期或取消。
- 数据在 HTTP 客户端返回响应头或报错时采集。`elapsed_ms` 不含后续读取正文的时间，`status=200` 也不能证明生成完整；正文读取失败或流中断需结合后续处理日志排查。

**Personal 选路和调价。** 网关按请求批量读取贡献者会员资格和评分所需的历史数据，不跨请求缓存会员资格。预留时实时复核选中节点的会员资格和剩余容量。故障转移批量读取候选的隔离状态，派发前复核选中供给。先选节点和引擎，再根据该引擎支持的协议构造请求。

- `enforce` 启用会话亲和时，只有完整成功的 Personal 尝试才会确认绑定。同会话优先使用仍合格、引擎标识和代次（`generation`）匹配的原引擎。新会话在同节点的合格引擎间按模型轮转。`shadow` 只读亲和与轮转位置，随机选路的预测可能与实际结果不同。Direct 跨轮绑定需开启上文的统一会话亲和。
- 支持指定引擎的节点变更价格时，网关等待节点回报完整库存，确认保留的引擎都已切换代次后再采用新报价。每个节点的确认窗口约 2 秒，多节点并行推送，可能只更新部分节点。旧节点仍按原方式更新。

### user端

1. 使用邮箱注册并登录。
2. **忘记密码**：在登录页选择「忘记密码」，填写注册邮箱，输入邮件中的 6 位重置验证码并确认新密码。验证码 10 分钟内有效，只能使用一次，不能与注册验证码混用。连续输错 5 次后需重新获取；同一分钟内重复申请不会重发邮件。
3. **修改密码**：登录后点击右上角头像 →「修改密码」，输入当前密码和两次新密码。

新密码至少 8 个字符，最多 72 个 UTF-8 字节。重置或修改成功后，所有设备的旧登录令牌立即失效，需重新登录；独立 API Key 仍然有效。

#### 分享模型
1. PC客户端模式（目前支持mac和windows，图形客户端，见release）
![img.png](unit/img/pc.png)
2. 命令行模式

   (1) 下载客户端，或本地编译 make client （build/client目录下）

   (2) 在模型广场页面点击注册到Star Fire 获取注册token

   (3) 注册客户端：

       （windows）starfire.exe -host (host) -token {register token} -ippm {input prices per million tokens, default 4.0} -oppm {output prices per million tokens, default 8.0}

       （macos）： starfire -host {host} -token {register token} -ippm {input prices per million tokens, default 4.0} -oppm {output prices per million tokens, default 8.0}

   (4) 本地使用ollama 运行模型，客户端会自动将模型信息推送到server端，准备提供服务

   Direct 后端可通过 `starfire add-backend ... [format1,format2,...]` 声明多个上游协议。所有协议共享该后端的 `max_conns` 并发上限。例如上限为 2 时，可同时处理一个 Chat 和一个 Responses 请求，而不是每种协议各处理两个。Direct 的 Base URL 使用完整路径，分别追加 `/chat/completions`、`/messages` 或 `/responses`。

   (5) 可以在我的收益页面查看自己所有提供模型的收益情况

   **通过配置文件设置每个模型的价格**

   客户端默认读取当前目录下的 `starfire_config.json`，也可用 `-config` 指定路径。除模型价格外，`host`、`token`、`engine` 以及 OpenAI/代理密钥也可写入配置文件，从而减少命令行必填参数（只需 `-config` 即可启动）：

   ```json
   {
     "host": "https://starfire.example.com",
     "token": "your-registration-token",
     "model_mode": "proxy",
     "proxy_backends": [
       { "name": "upstream", "base_url": "https://proxy.example.com/v1", "api_key": "your-proxy-key", "format": "openai", "formats": ["openai", "responses"], "enabled": true }
     ],
     "registered_models": ["DeepSeek-V4", "GLM-5.2"],
     "ippm": "3.8",
     "oppm": "8.3",
     "model_prices": {
       "DeepSeek-V4": { "engine": "openai", "ippm": "2.99", "oppm": "14.99", "cippm": "0.3" },
       "GLM-5.2": { "engine": "openai", "ippm": "3.99", "oppm": "19.99", "cippm": "0.4" }
     }
   }
   ```

   Linux 下可运行 `./starfire -config ./config.json -port 0`。`-port 0` 关闭桌面连接。代理模式默认只连接启用的后端，设置 `"openai_only": false` 可同时使用 Ollama。`registered_models` 填写代理 `/v1/models` 返回的模型 ID。Direct 基础地址应填写完整 API Base URL（例如以 `/v1` 结尾），服务端不会替你补 `/v1`。

   **推理超时。** Personal 的流式首帧等待、相邻模型帧之间的空闲窗口、非流式推理窗口均固定为 600 秒。`CHAT_MAX_TIME`（默认 600 秒）另行限制 Direct 请求和 Personal 流式请求的总时长。流式请求以先到的时限为准，收到新帧不会延长总时限。该配置不改变 Personal 非流式推理窗口。

   代理后端只从配置文件读取，桌面端可同步配置变更。每个 `proxy_backends` 条目都需要 `base_url` 和 `api_key`，Personal 自动补齐地址末尾的 `/v1`。`proxy_backends: []` 表示不启用任何代理后端。仅在缺少该列表时，旧配置中的 `proxy_base_url` 和 `proxy_api_key` 才能成对使用。节点忽略 `OPENAI_API_KEY` 和 `OPENAI_API_BASE`，不会自动补上 OpenAI 官方地址。请将旧命令中的 `-openai-key` 和 `-openai-url` 迁入配置文件并删除这两个参数。

   **Direct 与 Personal 按模型配置协议。** `openai-chat`（旧名 `openai`）和 `openai-responses`（旧名 `responses`）分别对应 OpenAI Chat Completions 和 OpenAI Responses；`anthropic` 对应 Anthropic Messages。新旧写法均可使用，保存和上报时使用 `openai`、`responses`、`anthropic`。协议名不区分大小写，按首次出现的顺序去重。

   按模型 ID 精确匹配，区分大小写。模型协议列表**完整替换**后端默认列表，可以包含默认列表之外的协议。未指定时，依次使用后端非空 `formats`、旧字段 `format`、`openai`。后端默认列表的第一项仍用于模型发现或健康检查。同一后端不会按模型或协议重复分配并发容量。

   **Direct（服务端）**：模型可写为 `name`、`name:ippm:oppm:cippm` 或 `name:ippm:oppm:cippm:格式1|格式2`。模型之间用逗号分隔；请给整个模型列表加引号，以免 Shell 将 `|` 解释为管道。最后一个参数是逗号分隔的后端默认协议。

   ```bash
   starfire add-backend api-01 "示例上游" "https://api.example.com/v1" "YOUR_API_KEY" 1 32 "GPT-5:2:8:0.2:openai-chat|openai-responses,Claude-Opus:3:15:0.3:anthropic,GLM-5.2:2:4:0.2" "openai-chat"
   ```

   `GPT-5` 支持两种 OpenAI 协议，`Claude-Opus` 只支持 Messages，`GLM-5.2` 继承 Chat Completions。三个模型合计最多并发 32 个请求。用 `starfire list-backends` 查看每个模型的有效协议。重新添加相同 ID 会覆盖后端配置，请传入完整的模型和默认协议列表。

   **Personal Proxy（客户端）**：在客户端配置中为每个代理单独填写 `model_formats`。以下是与上述 Direct 示例对应的配置片段：

   ```json
   {
     "model_mode": "proxy",
     "proxy_backends": [
       {
         "name": "api-01",
         "base_url": "https://api.example.com/v1",
         "api_key": "YOUR_API_KEY",
         "enabled": true,
         "formats": ["openai-chat"],
         "model_formats": {
           "GPT-5": ["openai-chat", "openai-responses"],
           "Claude-Opus": ["anthropic"]
         }
       }
     ],
     "registered_models": ["GPT-5", "Claude-Opus", "GLM-5.2"]
   }
   ```

   `model_formats` 只指定推理协议，不会自动注册模型。`model_prices` 中的 `engine` 仍指模型发现来源，本例为 `openai`。每个覆盖项至少填写一个有效协议；要恢复继承，删除该模型的覆盖项即可。

   **Python 桌面端**：新代理默认使用 OpenAI Chat。选中代理或填写地址和密钥，点击「按模型设置 API 格式…」，弹窗只获取该代理的模型，也可手动添加模型 ID。每行可多选 OpenAI Chat、OpenAI Responses 和 Anthropic Messages。勾选「继承默认」可取消该模型的覆盖。已有代理修改默认格式、主格式或模型覆盖后，点击「新增/更新」「保存配置」或「启动算力注册」均会提交当前代理的编辑内容。点击「清空」再保存，可让所有模型恢复继承。新增代理或修改名称仍需先点「新增/更新」。在同一代理上切换主格式时，如果能唯一确定模型归属，客户端会同步更新注册引擎并保留报价；单独修改模型的协议不会改变注册引擎。已注册的节点会尝试热更新；如果提示仅保存到本地，请检查节点连接或重新注册。

   后端列表的绿色圆点表示已启用，红色圆点表示已停用，不代表上游的实时健康状态。默认显示 6 行，窗口较矮时会自动减少行数。拖动右侧滚动条可查看更多后端，拖动底部滚动条可查看完整地址和格式。

   **先选后端，再选协议。** 普通 Direct 和 Personal 请求都按模型、限价、容量、健康、亲和性和路由策略选择后端，不优先选择支持原生协议的后端。选定后，若支持调用方协议就透传，否则按下表从左到右选择该后端支持的转换方式。发生可重试故障时，对新选中的后端重新协商。含加密推理历史的 Responses 请求例外，按下文的同价规则选路。多声明协议不会增加容量、权重或重试次数。

   例如 `DeepSeek-V4.1-Flash:1:2.0:0.2:openai` 只声明 Chat Completions。选中这个后端时，普通 `/v1/responses` 或 `/v1/messages` 请求由网关转换为 `/chat/completions`，再将结果按原入口格式返回，流式请求也一样。无需为此声明后端实际不支持的协议。

   **工具历史与推理状态。** 普通函数工具、图文输入和常用推理参数可转换；推理强度与预算为近似映射。转为 Messages 时，同轮工具结果放进紧随调用的一条 `user` 消息。

   **Responses 工具结果匹配。** 转换时，网关先检查同一轮的全部结果，优先按 `call_id`（内嵌 Chat 消息用 `tool_call_id`）匹配。若并行调用 A、B 后先收到一条无 ID 的结果，再收到 A 的结果，就能确定第一条属于 B。若两条结果都无法确定归属，或同轮 ID 重复、只收到部分并行结果，则仍需原生 Responses。网关不会跨轮猜测、补造结果或把孤立的工具输出当作用户指令。

   如果普通工具的调用与结果之间插入了用户消息，只有结果齐全且一一对应时，网关才会把这些用户消息移到结果之后。结果之间、用户消息之间的相对顺序不变，不会越过新的助手回复或 `system` / `developer` 指令。含真实搜索结果的 `web_search_call` 轮次不做这种重排；结果必须能通过 ID 明确关联。原生 Responses 的 `input` 不做上述调整。

   **服务端托管网页搜索。** Codex 的 `web_search_call` 与需要客户端执行并回传结果的函数或 `tool_search_call` 不同。若网页搜索状态为 `completed`、动作可见且没有可见结果，转到 Chat 时网关会将白名单内的搜索动作作为助手历史说明保留；说明明确表示没有搜索结果，不会伪造网页内容，也不会把搜索动作当成待执行的函数。若存在真实结果，仍按调用 ID 保留并匹配。该有损历史只允许原生 Responses 或 Chat，不降级到 Messages，也不会在派发后自动重放。搜索动作不完整、真实结果关联不清，或其他工具的调用/结果缺失、重复、歧义时，仍要求原生协议。

   **Codex 加密历史续聊。** 如果 `input` 中的推理项带有 `encrypted_content`，网关先按原路由策略确定价格层，再在同价合格后端和 Personal 引擎中优先选择原生 Responses，完整保留加密历史。若同价没有原生 Responses，且请求可转换，则改用 Chat：发送可见对话、按上述规则匹配的工具调用及结果，保留能归属到助手回复或工具调用的真实摘要。摘要缺失或为空时，跳过该条不可读推理，不发送密文，也不补写推理文本。**Chat 无法延续加密推理状态**。这条规则同时适用于流式和非流式请求，不改用 Anthropic，不跨价格层，派发后不自动重放。

   只有密文而没有可见对话、普通工具结果缺失或关联不明、依赖非空 `previous_response_id`、`conversation`、`item_reference` 或 `store: true` 等上游状态时，仍需原生 Responses。若已完成托管搜索因缺少可见结果而改写为助手动作说明，诊断日志会只记录 `hosted_search_notes=N` 的条数，不记录查询、内容、调用 ID 或密文；其他不兼容历史会给出脱敏的 `input[i]` 字段位置和静态原因。

   如果 Personal 上游实际同时支持 Chat 和 Responses，请在对应模型的协议列表中同时勾选两者，或让模型继承已声明两者的代理默认配置。`model_formats` 会替换而不是追加默认协议；若其中只列出 `openai`，网关就只会看到 Chat。

   **Responses 工具声明。** 原生 Responses 保留完整工具列表。转到 Chat 或 Messages 时，网关保留 `function`，将 `custom` 适配为函数，跳过无法等价执行的可选声明（如 `web_search`、`tool_search`、`namespace`、`file_search`、`mcp`），并在 `[chat-conversion]` 日志记录 `skipped_optional_tools` 数量。跳过表示本轮无法使用这些能力，不代表已执行搜索或其他操作。`tool_choice: "required"` 至少要有一个可转换工具；指定了无法转换的工具、工具类型未知或依赖上游状态时仍需原生协议。跳过声明不会放宽派发后的重试限制。

   **工具选择。** 三个入口的原生透传和跨协议转换都适用：`tools` 缺失、为 `null` 或为空数组时，网关省略可选的 `tool_choice`（`auto`、`none`）和 `parallel_tool_calls`。转换时过滤后没有可用工具也这样处理。若没有声明工具却要求 `required`（Messages 为 `any`），或指定工具的名称、类型与声明不符，网关在派发前返回 400 并指明 `tool_choice`，不会改成普通文本请求。原生请求如通过提示模板、会话或 MCP 服务器提供工具，则交由上游判断。

   **转换到 Messages 时的推理限制。** 若转换后启用 `thinking`，不能强制调用工具，`temperature` 须省略或为 `1`，`top_p` 须省略或在 `0.95` 至 `1` 之间。冲突时网关尝试同一后端的其他兼容协议；没有可用协议则返回 400，不会自动关闭推理、取消强制调用或改写采样值。原生 Messages 的推理参数由上游校验。

   **Messages 续聊。** 转换时，`system: null`、空的 `stop_sequences` 或 `mcp_servers` 数组、`output_config.format: null` 都可以省略。同一条消息中有有效内容或工具调用时，可忽略空文本和没有签名的空 `thinking` 块。整条消息为空、只有签名没有推理文本、包含 `redacted_thinking` 或依赖托管工具时，需要原生 Messages。

   **结构化输出与 Ollama。** 网关在 Chat 的 `response_format` 与 Responses 的 `text.format` 之间转换 `json_object` 和 `json_schema`，不会为了改用 Messages 而丢弃这些约束。Messages 的 `output_config.format` 若采用 `json_schema` 且根类型为 `object`，可转到 Chat 或 Responses，转换后使用名称 `response` 和 `strict: true`，同时保留推理强度映射。上游仍须支持该 schema。Personal 节点调用本地 Ollama 时，`json_object` 对应 `format: "json"`，`json_schema` 将 schema 对象直接传入 `format`。本地 Ollama 只接受有名称的函数工具。遇到不支持的输出格式、工具类型或无法解析的参数定义，节点在调用 Ollama 前报错。

   **Responses 续聊。** 仅支持 Chat 的后端需要客户端在 `input` 中重发完整历史。提交工具结果时，用调用项的 `call_id` 关联结果，不要用输出项的 `id`。历史中途新增的纯文本 `developer` / `system` 指令会按原顺序转成 Chat 的 `system` 消息，要求上游接受非首位的 `system`；不会将这些指令提前或转换为 Messages。空字符串 `previous_response_id` 和 `max_output_tokens: null` 不阻止转换。网关不能仅凭非空 `previous_response_id` 恢复历史。

   **Responses 流式工具调用。** `response.function_call_arguments.done` 和 `response.custom_tool_call_input.done` 携带参数或输入的快照，不要再次拼到增量之后。正常完成的无参函数转换后使用 `{}`。若因输出上限或内容过滤而截断，仍在生成的调用会标记为 `incomplete`，即使收到了参数 `done` 事件也不要执行该调用。

   **Chat 续聊。** 转到 Responses 时，历史中途的纯文本 `developer` / `system` 指令保留原角色和顺序。Messages 只支持顶层系统指令，因此不能接收这类中途指令。`stream_options: null`、空 `stop` 数组和为 `null` 的可选 token 上限不阻止转换。

   **排查转换错误。** 普通请求若选中后端的所有协议都无法表达请求（如仅支持 Chat，却需要 Responses 的 `previous_response_id` 或 `item_reference`），网关在派发前返回 **400 `invalid_request_error`**，不计费、不改选其他后端，也不将其记为后端故障。加密推理历史在初选价格层内既不能原生透传、也不能转为 Chat 时，同样返回 400。若没有可用供给，或已选供给在派发前失去资格且同价没有兼容备选，则返回 **503**。三个入口的 `error.message` 都会说明转换失败的字段和原因，Chat 和 Responses 还会返回 `error.param`。服务端可查 `[chat-conversion]` 日志，定位如 `input[1].encrypted_content` 或 `messages[0].content[0].type` 的字段，无需提供对话内容。

   | 调用方协议 | 首选转换 | 其他可选转换 |
   | --- | --- | --- |
   | Chat Completions (`openai`) | `responses` | `anthropic` |
   | Messages (`anthropic`) | `openai` | `responses` |
   | Responses (`responses`) | `openai` | `anthropic` |

   **工具结果含图片或视频时例外。** 在已选后端内，优先原生透传，其次在 Responses 和 Messages 之间转换以保留媒体，不因此更换后端。实际能否识别媒体取决于上游和模型。若只有 Chat 兼容，网关保留工具调用 ID、文字和结果之间的相对顺序，在图片或视频原位置插入 `[image omitted: Chat tool results are text-only]` 或 `[video omitted: Chat tool results are text-only]`。这样可以继续旧会话，但 **Chat 模型看不到这些工具返回的图片或视频**。普通用户消息中的图片不受此规则影响。媒体结果无法唯一关联到本轮未完成的调用时，网关拒绝跨协议转换并标明出错字段。

   **Chat 停止序列。** `stop` 可传字符串或字符串数组。原生 Chat 保留原写法；转换为 Messages 时使用 `stop_sequences` 数组。Responses 无法表达停止序列，网关会跳过该协议。

   **跨协议用量。** 上游未报告缓存读取量时，转换后的响应不会将其写成零命中；明确上报的 `0` 则会保留。转换为 Responses 时，缓存读取量未知会省略整个 `input_tokens_details` 对象，避免出现缺少必需 `cached_tokens` 的空对象；明确上报零时则保留 `cached_tokens: 0`。若整份用量缺失、总量为零或计数不一致，网关仍返回已成功生成的回答，但不结算，也不更新缓存命中率。转换为 Responses 流时，`response.completed` 或 `response.incomplete` 中的 `response.usage` 此时为 `null`。原生透传保留上游的用量信息。

   **Chat 流式用量。** 将 Messages 或 Responses 转回 Chat 时，`stream_options.include_usage=true` 会让普通分片携带 `usage:null`，在结束分片与 `[DONE]` 之间另发一条 `choices:[]` 的用量分片。省略 `stream_options`、传 `null` 或 `{}` 时保持此默认行为。上游未提供有效用量时不补造用量分片。显式设为 `false` 时，转换后的流不返回 `usage`，不影响网关计量和结算。其他扩展选项仅支持原生 Chat 透传。对于原生 Chat 流，网关始终向上游请求用量。

   价格优先级（从高到低）：命令行参数 > 环境变量 > 配置文件。未在 `model_prices` 中配置的模型使用顶层 `ippm/oppm` 或默认价格。

#### 使用模型
1. 在模型广场页面选择模型
2. 在API密钥页面创建获取API密钥
3. 使用 /v1/models 获取所有模型列表
4. 使用 /v1/chat/completions 对话
5. 可以在我的使用页面查看自己使用模型的情况

### 体验地址
http://115.190.26.60/
