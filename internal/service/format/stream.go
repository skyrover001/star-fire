package format

import "star-fire/pkg/public"

// StreamAccumulator 处理上游 SSE 流，累积跨事件所需的必要状态（usage、
// finish_reason、工具参数），产出 Canonical 流式事件。
//
// 每个流使用独立实例。同一 Chat 帧可以同时产生思考、正文和工具事件；
// 调用方须按返回顺序全部消费，并在发生解析错误时停止。
type StreamAccumulator interface {
	// Feed 处理一个上游 SSE data 帧（不含 `data: ` 前缀，可为 `[DONE]`），
	// 产出 0 或多个 Canonical 流式事件。
	Feed(data []byte) ([]*public.CanonicalStreamEvent, error)
	// Flush 在上游正常关闭时收尾。已结束的流返回 nil；上游缺少必要
	// 结束信息或工具身份不完整时，可能返回错误。
	Flush() (*public.CanonicalStreamEvent, error)
}

// AccumulatingConverter 通过 NewStreamAccumulator 为每个上游流创建独立累积器。
type AccumulatingConverter interface {
	Converter
	NewStreamAccumulator() StreamAccumulator
}

// streamTool 只属于单条上游流。index 是 Chat 工具序号，与 Responses/Anthropic 的块序号独立。
// 每个 Canonical 分片保留完整身份，便于按调用路由。Chat 写出时只在首片发送 ID 和名称。
type streamTool struct {
	id, name, toolType string
	index              int
	started            bool
}

func (t *streamTool) delta(args string) *public.CanonicalStreamEvent {
	call := &public.CanonicalToolCall{
		ID: t.id, Name: t.name, ToolType: t.toolType, Index: &t.index,
		Continuation: t.started, Arguments: marshalString(args),
	}
	t.started = true
	return &public.CanonicalStreamEvent{Type: public.StreamEventToolCallDelta, ToolCall: call}
}

// UserStreamWriter 负责把 Canonical 流式事件转成用户格式的 SSE 事件序列。
// 某些格式（如 OpenAI Responses）要求输出一整套结构性事件（response.created、
// output_item.added、content_part.added、...、response.completed），这些事件
// 需要跨 delta 累积状态。适配层为每个流创建一个独立 writer。
type UserStreamWriter interface {
	// Write 处理一个 Canonical 流式事件，返回 0 或多个用户格式 SSE 事件 JSON。
	// 每个返回的 JSON 对应一行 `data: <json>`。
	Write(ev *public.CanonicalStreamEvent) ([][]byte, error)
	// Flush 在流结束时调用，产出收尾事件（如 response.completed）。若无需收尾返回 nil。
	Flush() ([][]byte, error)
}

// UserStreamWriterConverter 表示需要状态化用户流式输出的转换器（OpenAI Responses）。
type UserStreamWriterConverter interface {
	Converter
	NewUserStreamWriter() UserStreamWriter
}
