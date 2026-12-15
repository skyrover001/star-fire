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

#### 排查 Personal 节点流中断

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
| 已确认的上游欠费、密钥失效、账户锁定 | 分别隔离扣费账户、凭证版本、被锁账户，选取对应范围独立的供给。裸 401/423 或未知厂商的裸 402 只对当前路由短退避。DeepSeek 的 402 有明确的欠费含义。 |
| 503、连接中断、上游响应格式损坏 | 短暂避开故障路由或节点。调用方已取消、已收到流事件，或已派发的请求依赖上游状态、可能有外部副作用时，停止重放。 |
| 调用者的 key、余额、网关限流、请求参数或策略拒绝 | 返回相应错误。已知模型的供给均不可用时返回 503。 |

**重试范围。** `enforce` 只从请求开始时符合条件的供给中选择备选，每次派发前复核模型、协议能力、容量和报价。每个请求最多实际派发 3 次（含首次），选路主循环最多扫描 6 轮。抢不到槽位或报价失效不消耗派发次数。开启新尝试的窗口最多 10 秒，已开始的生成沿用推理总时限。`cost` 只在当轮最低合格价层内考虑亲和。

**用户限价。** 三个聊天入口都执行已明确的输入、输出和缓存输入限价，包括 `off`、`shadow` 和未命中灰度的请求。网关在入口读取一次限价，每次预留槽位后再以当时已提交的限价逐项复核；同一请求内只收紧、不放宽。超价时释放槽位并重新选择，限价读取失败时停止派发。上游成功后按该次预留的报价结算，后续调价不追溯已派发的请求。

**流式输出与计费。** 对 OpenAI 格式上游，只有 `usage` 或 `[DONE]`、从未出现 `choice` 的流不算成功，不结算。首个 `choice` 前的 `usage` 暂存，后续有效用量可以覆盖它。有 `choice` 的合法空回答仍可成功。流事件一旦写给调用方就不再重放；此后上游异常中断，不扣款。连接仍可写时，Chat 以 `[DONE]` 结束，Messages 发送 `error`，Responses 发送 `response.failed` 和 `[DONE]`。`enforce` 只对完整成功且有有效用量的尝试结算，同一逻辑请求至多扣款一次。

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

1. 保持 `CHAT_FAILOVER_MODE=off` 升级网关和节点，备份数据库。先核对供给绑定及用户限价。历史缓存价帽为 0 且模式未确认的用户可在「消费限额」里保存选择。`bounded` 加 0 只接受免费缓存输入，`unlimited` 表示缓存输入不限价。未确认的用户模型仅作 shadow 预测。
2. 切到 `shadow`，按 `CHAT_FAILOVER_PERCENT`（0–100，默认 100）对用户 ID 固定分桶。查 `chat failover shadow` 的 `eligible`、`pick`、`ambiguous_cap`、`lookup_failed`。实际请求与扣款继续走原路径，预测不发起额外推理。
3. 从小比例 `enforce` 开始。`CHAT_FAILOVER_WAIT` 和 `CHAT_FAILOVER_MIGRATE` 默认均为 `true`，可分别关闭同后端短等和跨后端切换。按 `logical` 串起各次 `attempt`，看 `backend`、`dispatches`、`failure`、`committed`、`complete` 和 `retry=wait_same`。对照同模型/协议的完整响应率、流式首正文 P95、非流式总耗时 P95、会话切换率与缓存读取比例。核对 `chat_settlements.logical_request_id` 与 `token_usages.request_id`，实验组每个成功且计费的逻辑请求只有一份收据，对照组沿用原用量记录。
4. 遇到超价派发、提交后重放或重复扣款，停止扩量。用 `off` 配置启动网关承接新流量，让原实例的在途 HTTP 和节点响应连接完成后再下线。单实例可在维护窗口排空后重启。保留收据、隔离表和价帽列，便于核对及再次启用。按 `logical` 和 `winner` 排查 `settlement=missing_usage` 或 `settlement=reconcile`，后者需要人工查证收据、用量和余额流水。本期没有自动补账队列，切勿为了补账再次发起推理。

多实例切流时，先将新的推理请求导向已就绪的网关。保留旧实例的节点控制连接，并确保已派发的 Personal 尝试仍能在原实例建立 `/response/:fingerprint` 连接。等待该连接的登记只存在于派发实例的内存中。收到 `SIGTERM` 或 `SIGINT` 后网关拒绝新推理请求，允许在途请求的响应连接继续建立，最多等待 10 秒。超时仍会中断长流，建议在途请求及结算完成后再发信号。

**Personal 选路和调价。** 网关按请求批量读取贡献者会员资格和评分所需的历史数据，不跨请求缓存会员资格。预留时实时复核选中节点的会员资格和剩余容量。故障转移批量读取候选的隔离状态，派发前复核选中供给。跨协议无法保留停止序列等参数时跳过该候选。

- `enforce` 启用会话亲和时，只有完整成功的 Personal 尝试才会确认绑定。原节点短时不可用时，回迁租约从首次故障起算。同会话优先使用仍合格、引擎标识和代次（`generation`）匹配的原引擎；新会话在同节点的合格引擎间按模型轮转。`shadow` 只读亲和与轮转位置，随机选路的预测可能与实际结果不同。Direct 暂不提供跨轮绑定。
- 支持指定引擎的节点变更价格时，网关等待节点回报完整库存，确认保留的引擎都已切换代次后再采用新报价。每个节点的确认窗口约 2 秒，多节点并行推送，可能只更新部分节点。旧节点仍按原方式更新。

### user端

1. 使用邮箱注册并登录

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

   (5) 可以在我的收益页面查看自己所有提供模型的收益情况

   **通过配置文件设置每个模型的价格**

   客户端默认读取当前目录下的 `starfire_config.json`，也可用 `-config` 指定路径。除模型价格外，`host`、`token`、`engine` 以及 OpenAI/代理密钥也可写入配置文件，从而减少命令行必填参数（只需 `-config` 即可启动）：

   ```json
   {
     "host": "https://starfire.example.com",
     "token": "your-registration-token",
     "model_mode": "proxy",
     "proxy_backends": [
       { "name": "upstream", "base_url": "https://proxy.example.com/v1", "api_key": "your-proxy-key", "enabled": true }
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

   Linux 下可运行 `./starfire -config ./config.json -port 0`。`-port 0` 关闭桌面连接。代理模式默认只连接启用的后端，设置 `"openai_only": false` 可同时使用 Ollama。`registered_models` 填写代理 `/v1/models` 返回的模型 ID。

   代理后端只从配置文件读取，桌面端可同步配置变更。每个 `proxy_backends` 条目都需要 `base_url` 和 `api_key`。空列表表示不启用任何代理后端。仅在缺少列表时，旧配置中的 `proxy_base_url` 和 `proxy_api_key` 才能成对使用。节点忽略 `OPENAI_API_KEY` 和 `OPENAI_API_BASE`，不会自动补上 OpenAI 官方地址。请将旧命令中的 `-openai-key` 和 `-openai-url` 迁入配置文件并删除这两个参数。

   价格优先级（从高到低）：命令行参数 > 环境变量 > 配置文件。未在 `model_prices` 中配置的模型使用顶层 `ippm/oppm` 或默认价格。

#### 使用模型
1. 在模型广场页面选择模型
2. 在API密钥页面创建获取API密钥 
3. 使用 /v1/models 获取所有模型列表
4. 使用 /v1/chat/completions 对话
5. 可以在我的使用页面查看自己使用模型的情况

### 体验地址
http://115.190.26.60/
