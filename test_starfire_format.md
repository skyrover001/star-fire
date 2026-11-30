# StarFire `format` 协议转换测试报告

**日期** 2026-11-24<br>
**项目** `/root/work/projects/star-fire`<br>
**范围** OpenAI Chat Completions、OpenAI Responses 和 Anthropic Messages 的请求与流式转换，以及流式适配层的收尾逻辑。

## 结论

已有 `format` 包测试通过。五个补充用例分别复现了工具调用元数据丢失、并行工具调用丢失、工具参数重复、截断被标记为成功、用户指令丢失。优先修复前三项，它们直接影响工具调用的完整性。

## 本次故障：切换到 `gpt-6.2-sol` 后返回 `call_id` 缺失

2026-11-23 22:39:02、22:40:22、22:42:11（本地时间），微信会话 `ses_df79…` 在切到 `starfire-jd/gpt-6.2-sol` 后三次收到 `400 Invalid Request`，原始错误为 `Missing required parameter: 'input[7].call_id'`。OpenCode 的 `prompt_async` 先返回 `204` 表示接收任务，随后模型请求通过 `session.error` 报错。[第一次](/root/openbot.log:32819) · [第二次](/root/openbot.log:33016) · [第三次](/root/openbot.log:33231)

- **故障前的路由**。同一会话在 20:36:17、22:17:13、22:32:24 各保存了一条 `tool=invalid`、`callID=""` 的记录。三次工具错误都提到不可用的工具名 `function`。Squilla 同时段的路由日志显示实际服务模型为 `DeepSeek-V4.1-Flash`，采用 `openai_responses`。[Squilla 日志](/root/work/projects/squilla_router.log) · [OpenCode 工具记录](/root/openbot.log:11661) · [第二条](/root/openbot.log:19793) · [第三条](/root/openbot.log:31914)
- **实际出站请求**。复现会话发往 `/v1/chat/completions` 的 30 组工具调用和结果中，有 3 组的 `tool_calls[].id` 和 `tool_call_id` 都为空。请求离开 OpenCode 时，这 3 组就已缺少有效 ID。
- **会话对照**。用首个失败前的历史建两个副本，在相同模型下发送同一句「只回复 OK，不调用工具」。保留 3 条异常记录的副本 `ses_df4bcfaecffelDbPiOxx1G1PJK` 返回 `400 Missing required parameter: 'input[6].call_id'`。仅移除这 3 条记录的副本 `ses_df4bd9a6affeILCv7d9e4LdNXL` 正常返回 `OK`。新会话里该模型的纯文本和工具调用也正常。
- **与 StarFire 缺陷的关系**。下文 SF-FMT-01 在本地复现了形成空 ID 的一条路径。StarFire 的 Chat 流解析在正文与工具开始事件同帧时会丢掉有效工具名和 ID，下一帧的参数会触发写出 `name="function"`、`call_id=""`。生产故障的原始 SSE 未留存，实际触发分支仍待确认。已通过会话对照确认，切换模型后回放含空 ID 的历史会触发这次 400。

## 测试方法

在项目根目录执行以下命令。补充用例通过 Go overlay 加载，测试文件位于 `/tmp/opencode/starfire_format_audit_test.go`。

```bash
go test ./internal/service/format
go test -overlay=/tmp/opencode/starfire_format_audit_overlay.json ./internal/service/format -run '^TestAuditFormatBehavior$' -v -count=1
```

补充用例断言的是当前缺陷表现，因此用例显示 `PASS` 表示成功复现。修复后应将这些用例改为断言预期的协议行为并纳入回归测试。

## 已复现问题

| 编号 | 优先级 | 场景 | 实际结果 | 修复验收标准 |
| --- | --- | --- | --- | --- |
| SF-FMT-01 | P1 | Chat SSE 首帧同时有正文与带真实 ID 和名称的工具调用，后续帧只有工具参数 | 首帧只产出正文事件，后续参数触发 Responses 写出 `name="function"` 和 `call_id=""` | 保留正文和工具事件。工具开始事件使用真实名称和有效 ID，后续参数归到同一个调用。 |
| SF-FMT-02 | P1 | 同一 Chat SSE 帧有两个不同索引的工具调用 | `delta.ToolCalls[0]` 只保留第一个调用 | 两个调用均输出，索引、ID、工具名和参数各自匹配。增加跨帧交错的回归用例。 |
| SF-FMT-03 | P1 | Responses 参数增量已送达，`output_item.done` 再携带完整参数 | `{"x":1}` 被累加为 `{"x":1}{"x":1}`，无法作为单个 JSON 值解析 | 结束帧核对已发送参数，只补尚未发出的部分。最终参数等于上游完整值。 |
| SF-FMT-04 | P2 | 流式完成原因是 `length` | 输出 `response.completed`，状态为 `completed` | 输出 `response.incomplete`，状态为 `incomplete`，并用 `incomplete_details` 说明令牌上限截断。 |
| SF-FMT-05 | P2 | Anthropic 的同一用户消息包含工具结果与后续文字指令 | 只保留工具结果，文字指令丢失 | 转换后保留工具结果、关联 ID 和用户指令，维持它们的相对顺序。 |

### 代码定位

- **SF-FMT-01 / SF-FMT-02**。Chat 流解析的分支提前返回，并且只读取第一个工具条目。Responses 写出器在工具名为空时使用 `function`，同时仍可发出空 `call_id`。[Chat 流解析](/root/work/projects/star-fire/internal/service/format/openai.go:649) · [Responses 工具事件写出](/root/work/projects/star-fire/internal/service/format/responses.go:850)
- **SF-FMT-03**。Responses 累积器将 `output_item.added` 和 `output_item.done` 交给同一处理函数。结束帧携带的参数快照随后被写出器作为增量拼接。[结束帧处理](/root/work/projects/star-fire/internal/service/format/responses.go:1146) · [参数拼接](/root/work/projects/star-fire/internal/service/format/responses.go:720)
- **SF-FMT-04**。Responses 完成事件的类型和状态被固定为成功。[完成事件写出](/root/work/projects/star-fire/internal/service/format/responses.go:1082)
- **SF-FMT-05**。发现工具结果后，解析器只处理该类型的块并提前跳到下一条消息。[Anthropic 请求解析](/root/work/projects/star-fire/internal/service/format/anthropic.go:147)

## 待集成验证

WebSocket 读取错误和超时分支调用 `finishUserStream(..., false)`，Responses 写出器的 `Flush()` 又会合成成功完成事件。建议模拟收到部分正文后断开连接和请求超时，验证客户端收到明确的失败终止事件，且不会把半截结果当作成功。[流式读取循环](/root/work/projects/star-fire/internal/service/format_adapter.go:758) · [Responses Flush](/root/work/projects/star-fire/internal/service/format/responses.go:781)

## 建议修复顺序

1. 让一个 Chat SSE 帧能产出多个事件，按工具索引追踪并行调用。工具名和调用 ID 就绪后再发开始事件，流结束时仍缺必要字段则明确报错。
2. 在 Responses 转换中区分参数增量和结束快照，回归覆盖分片、重复快照和并行调用交错。
3. 修正 Responses 截断与异常断流的结束语义，并保留 Anthropic 工具结果旁的用户指令。
