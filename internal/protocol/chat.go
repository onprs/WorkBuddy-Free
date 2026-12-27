package protocol

import "encoding/json"

// Emit 由监听器实现，写出一个完整的 SSE 事件。
type Emit func(event string, payload any) error

type Stream interface {
	Push(Chunk) error
	Finish() error
	Fail(code, message string) error
}

type Function struct {
	Name      string `json:"name,omitempty"`
	Arguments string `json:"arguments"`
}

type ToolCall struct {
	Index    *int     `json:"index,omitempty"`
	ID       string   `json:"id,omitempty"`
	Type     string   `json:"type,omitempty"`
	Function Function `json:"function"`
}

type Message struct {
	Role      string     `json:"role,omitempty"`
	Content   string     `json:"content"`
	Reasoning string     `json:"reasoning_content,omitempty"`
	Refusal   string     `json:"refusal,omitempty"`
	ToolCalls []ToolCall `json:"tool_calls,omitempty"`
}

type Chunk struct {
	ID      string `json:"id"`
	Model   string `json:"model"`
	Created int64  `json:"created"`
	Choices []struct {
		Index        int     `json:"index"`
		Delta        Message `json:"delta"`
		FinishReason string  `json:"finish_reason"`
	} `json:"choices"`
	Usage json.RawMessage `json:"usage"`
}

type Completion struct {
	ID      string `json:"id"`
	Model   string `json:"model"`
	Created int64  `json:"created"`
	Choices []struct {
		Message      Message `json:"message"`
		FinishReason string  `json:"finish_reason"`
	} `json:"choices"`
	Usage json.RawMessage `json:"usage"`
}

// Usage 保持缺失字段的语义：未报告的计数为 nil，零为有效计数。
type Usage struct {
	Input  *int64
	Output *int64
	Total  *int64
	Cached *int64
}

func ReadUsage(raw json.RawMessage) Usage {
	var input struct {
		Prompt       *int64 `json:"prompt_tokens"`
		Completion   *int64 `json:"completion_tokens"`
		Total        *int64 `json:"total_tokens"`
		CacheHit     *int64 `json:"prompt_cache_hit_tokens"`
		CacheRead    *int64 `json:"cache_read_input_tokens"`
		PromptDetail struct {
			Cached *int64 `json:"cached_tokens"`
		} `json:"prompt_tokens_details"`
	}
	if json.Unmarshal(raw, &input) != nil {
		return Usage{}
	}
	cached := input.PromptDetail.Cached
	if cached == nil {
		cached = input.CacheHit
	}
	if cached == nil {
		cached = input.CacheRead
	}
	return Usage{Input: nonnegative(input.Prompt), Output: nonnegative(input.Completion), Total: nonnegative(input.Total), Cached: nonnegative(cached)}
}

func nonnegative(value *int64) *int64 {
	if value == nil || *value < 0 {
		return nil
	}
	return value
}
