package public

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

// 上游/用户 API 格式常量。server 与 client 共享：
//   - client 上报模型的有效协议，首项兼容旧版节点；
//   - server 解析用户请求、读取 client.UpstreamFormat 时使用。
const (
	FormatOpenAI    = "openai"    // OpenAI Chat Completions
	FormatAnthropic = "anthropic" // Anthropic Messages
	FormatResponses = "responses" // OpenAI Responses
)

// validFormats 是所有受支持的格式列表。
var validFormats = []string{FormatOpenAI, FormatAnthropic, FormatResponses}

// ValidFormats 返回所有受支持的格式。
func ValidFormats() []string {
	return validFormats
}

// IsValidFormat 判断格式是否受支持。
func IsValidFormat(format string) bool {
	return slices.Contains(validFormats, format)
}

// Keep the original protocol identifiers on the wire and in stored snapshots.
func canonicalChatFormat(name string) string {
	name = strings.ToLower(strings.TrimSpace(name))
	switch name {
	case "openai-chat":
		return FormatOpenAI
	case "openai-responses":
		return FormatResponses
	default:
		return name
	}
}

// The first format is the primary used for discovery and older peers.
func NormalizeChatFormats(legacy string, formats []string) ([]string, error) {
	if len(formats) == 0 {
		if legacy == "" {
			legacy = FormatOpenAI
		}
		formats = []string{legacy}
	}
	out := make([]string, 0, len(validFormats))
	for _, name := range formats {
		name = canonicalChatFormat(name)
		if !IsValidFormat(name) {
			return nil, fmt.Errorf("unsupported chat format %q", name)
		}
		if !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	return out, nil
}

// ChatFormats keeps route snapshots comparable and copyable without shared slices.
type ChatFormats [3]string

func NewChatFormats(normalized []string) (f ChatFormats) {
	copy(f[:], normalized)
	return f
}

// WithDefault expands a pre-multi-format advertisement without retaining
// unsupported or duplicate formats in the in-memory snapshot.
func (f ChatFormats) WithDefault(legacy string) ChatFormats {
	var out ChatFormats
	n := 0
	for _, name := range f {
		name = canonicalChatFormat(name)
		if !IsValidFormat(name) || slices.Contains(out[:n], name) {
			continue
		}
		out[n] = name
		n++
	}
	if out[0] == "" {
		legacy = canonicalChatFormat(legacy)
		if legacy == "" {
			legacy = FormatOpenAI
		}
		if IsValidFormat(legacy) {
			out[0] = legacy
		}
	}
	return out
}

func (f ChatFormats) Supports(name string) bool {
	return name != "" && slices.Contains(f[:], name)
}

func (f ChatFormats) List() []string {
	if n := slices.Index(f[:], ""); n >= 0 {
		return f[:n]
	}
	return f[:]
}

func (f ChatFormats) MarshalJSON() ([]byte, error) { return json.Marshal(f.List()) }

func (f *ChatFormats) UnmarshalJSON(data []byte) error {
	var names []string
	if err := json.Unmarshal(data, &names); err != nil {
		return err
	}
	if len(names) == 0 {
		*f = ChatFormats{}
		return nil
	}
	names, err := NormalizeChatFormats("", names)
	if err != nil {
		return err
	}
	*f = NewChatFormats(names)
	return nil
}
