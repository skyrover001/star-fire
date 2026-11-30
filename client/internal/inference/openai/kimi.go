package openai

import "encoding/json"

// 旧 Chat 服务按顶层 usage 结算。把混合帧的用量单独留到成功收尾时补发，
// 保留原始 choices（含工具分片）及供应商的用量明细。独立 usage 帧可取代此候选值。
func splitKimiUsage(data json.RawMessage) (json.RawMessage, json.RawMessage, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return nil, nil, err
	}
	usage := fields["usage"]
	delta := data
	if len(usage) != 0 && string(usage) != "null" {
		delete(fields, "usage")
		b, err := json.Marshal(fields)
		if err != nil {
			return nil, nil, err
		}
		delta = b
	}
	var choices []struct {
		Usage *json.RawMessage `json:"usage"`
	}
	if err := json.Unmarshal(fields["choices"], &choices); err != nil {
		return nil, nil, err
	}
	for _, choice := range choices {
		if choice.Usage != nil {
			usage = *choice.Usage
			break
		}
	}
	fields["usage"] = usage
	fields["choices"] = json.RawMessage("[]")
	trailer, err := json.Marshal(fields)
	return delta, trailer, err
}
