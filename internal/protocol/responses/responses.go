package responses

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strings"
	"sync"

	"github.com/onprs/workbuddy-free/internal/protocol"
)

// Options 控制 Responses 协议适配器的兼容与思考输出行为；零值为严格模式。
type Options struct {
	CompatMode                bool
	IncludeReasoning          bool
	DowngradeForcedToolChoice bool
}

// Parse 以严格模式将 Responses 请求转换为等价的 Chat Completions 请求。
func Parse(body []byte) (chat []byte, stream bool, err error) {
	return ParseWithOptions(body, Options{})
}

// ParseWithOptions 按指定选项将 Responses 请求转换为等价的 Chat Completions 请求。
func ParseWithOptions(body []byte, opts Options) (chat []byte, stream bool, err error) {
	var raw map[string]json.RawMessage
	dec := json.NewDecoder(bytes.NewReader(body))
	if err := dec.Decode(&raw); err != nil || raw == nil {
		return nil, false, parseErr("malformed_json")
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, false, parseErr("malformed_json")
	}

	allowed := map[string]bool{
		"model": true, "input": true, "instructions": true, "tools": true,
		"tool_choice": true, "parallel_tool_calls": true, "max_output_tokens": true,
		"reasoning": true, "stream": true, "store": true,
		"background": true, "previous_response_id": true,
	}
	compatAllowed := map[string]bool{
		"temperature": true, "top_p": true, "metadata": true, "user": true,
		"service_tier": true, "prompt_cache_key": true, "prompt_cache_retention": true,
		"safety_identifier": true, "include": true, "truncation": true,
		"max_tool_calls": true, "top_logprobs": true, "stream_options": true, "text": true,
	}
	for key := range raw {
		if allowed[key] {
			continue
		}
		if opts.CompatMode && compatAllowed[key] {
			continue
		}
		return nil, false, parseErr("unsupported_feature")
	}

	model, ok := stringField(raw["model"])
	if !ok || strings.TrimSpace(model) == "" {
		return nil, false, parseErr("invalid_request")
	}
	stream = false
	if value, present := raw["stream"]; present && !isNull(value) {
		if err := json.Unmarshal(value, &stream); err != nil {
			return nil, false, parseErr("invalid_request")
		}
	}
	if value, present := raw["previous_response_id"]; present && !isNull(value) {
		return nil, false, parseErr("unsupported_feature")
	}
	if value, present := raw["background"]; present && !isNull(value) {
		if !opts.CompatMode {
			return nil, false, parseErr("unsupported_feature")
		}
		var background bool
		if err := json.Unmarshal(value, &background); err != nil || background {
			return nil, false, parseErr("unsupported_feature")
		}
	}
	if value, present := raw["store"]; present && !isNull(value) {
		var store bool
		if err := json.Unmarshal(value, &store); err != nil || store {
			return nil, false, parseErr("unsupported_feature")
		}
	}
	if opts.CompatMode {
		if value, present := raw["text"]; present && !isNull(value) {
			if err := validateCompatTextConfig(value); err != nil {
				return nil, false, err
			}
		}
	}

	messages, err := parseInput(raw["input"], raw["instructions"], opts)
	if err != nil {
		return nil, false, err
	}
	if len(messages) == 0 {
		return nil, false, parseErr("invalid_request")
	}

	request := map[string]any{
		"model":    model,
		"messages": messages,
		"stream":   stream,
	}
	if opts.CompatMode {
		if value, present := raw["temperature"]; present && !isNull(value) {
			var temperature float64
			if err := json.Unmarshal(value, &temperature); err != nil {
				return nil, false, parseErr("invalid_request")
			}
			request["temperature"] = temperature
		}
		if value, present := raw["top_p"]; present && !isNull(value) {
			var topP float64
			if err := json.Unmarshal(value, &topP); err != nil {
				return nil, false, parseErr("invalid_request")
			}
			request["top_p"] = topP
		}
	}
	if value, present := raw["tools"]; present && !isNull(value) {
		tools, err := parseTools(value)
		if err != nil {
			return nil, false, err
		}
		if len(tools) > 0 {
			request["tools"] = tools
		}
	}
	if value, present := raw["tool_choice"]; present && !isNull(value) {
		choice, err := parseToolChoice(value, opts.DowngradeForcedToolChoice)
		if err != nil {
			return nil, false, err
		}
		request["tool_choice"] = choice
	}
	if value, present := raw["parallel_tool_calls"]; present && !isNull(value) {
		var parallel bool
		if err := json.Unmarshal(value, &parallel); err != nil {
			return nil, false, parseErr("invalid_request")
		}
		request["parallel_tool_calls"] = parallel
	}
	if value, present := raw["max_output_tokens"]; present && !isNull(value) {
		var max int64
		if err := json.Unmarshal(value, &max); err != nil || max < 1 {
			return nil, false, parseErr("invalid_request")
		}
		request["max_tokens"] = max
	}
	if value, present := raw["reasoning"]; present && !isNull(value) {
		effort, err := parseReasoning(value, opts.CompatMode)
		if err != nil {
			return nil, false, err
		}
		if effort != "" {
			request["reasoning_effort"] = effort
		}
	}
	chat, err = json.Marshal(request)
	if err != nil {
		return nil, false, parseErr("invalid_request")
	}
	return chat, stream, nil
}

func validateCompatTextConfig(raw json.RawMessage) error {
	var cfg map[string]json.RawMessage
	if json.Unmarshal(raw, &cfg) != nil || cfg == nil {
		return parseErr("invalid_request")
	}
	if formatRaw, present := cfg["format"]; present && !isNull(formatRaw) {
		var format struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(formatRaw, &format) != nil {
			return parseErr("invalid_request")
		}
		if format.Type != "" && format.Type != "text" {
			return parseErr("unsupported_feature")
		}
	}
	return nil
}

type parseError struct{ category string }

func (e parseError) Error() string { return "responses: " + e.category }

func parseErr(category string) error { return parseError{category: category} }

func isNull(raw json.RawMessage) bool { return bytes.Equal(bytes.TrimSpace(raw), []byte("null")) }

func stringField(raw json.RawMessage) (string, bool) {
	if len(raw) == 0 || isNull(raw) {
		return "", false
	}
	var value string
	if json.Unmarshal(raw, &value) != nil {
		return "", false
	}
	return value, true
}

type chatMessage struct {
	Role       string              `json:"role"`
	Content    any                 `json:"content"`
	ToolCalls  []protocol.ToolCall `json:"tool_calls,omitempty"`
	ToolCallID string              `json:"tool_call_id,omitempty"`
}

func parseInput(raw json.RawMessage, instructions json.RawMessage, opts Options) ([]chatMessage, error) {
	messages := make([]chatMessage, 0, 4)
	if len(instructions) != 0 && !isNull(instructions) {
		value, ok := stringField(instructions)
		if !ok {
			return nil, parseErr("invalid_request")
		}
		messages = append(messages, chatMessage{Role: "system", Content: value})
	}
	if len(raw) == 0 || isNull(raw) {
		return messages, nil
	}
	if value, ok := stringField(raw); ok {
		return append(messages, chatMessage{Role: "user", Content: value}), nil
	}
	var items []json.RawMessage
	if json.Unmarshal(raw, &items) != nil {
		return nil, parseErr("invalid_request")
	}
	calls := make(map[string]bool)
	for _, itemRaw := range items {
		var item map[string]json.RawMessage
		if json.Unmarshal(itemRaw, &item) != nil || item == nil {
			return nil, parseErr("invalid_request")
		}
		typ, _ := stringField(item["type"])
		switch typ {
		case "", "message":
			message, err := parseInputMessage(item)
			if err != nil {
				return nil, err
			}
			messages = append(messages, message)
		case "function_call":
			call, err := parseFunctionCall(item)
			if err != nil {
				return nil, err
			}
			if calls[call.ID] {
				return nil, parseErr("invalid_request")
			}
			calls[call.ID] = true
			// 同轮连续 function_call 必须合并到同一条 assistant 消息，避免上游校验 tool_call_id 序列报 400。
			if n := len(messages); n > 0 && messages[n-1].Role == "assistant" {
				messages[n-1].ToolCalls = append(messages[n-1].ToolCalls, call)
			} else {
				messages = append(messages, chatMessage{Role: "assistant", ToolCalls: []protocol.ToolCall{call}})
			}
		case "function_call_output":
			callID, ok := stringField(item["call_id"])
			if !ok || callID == "" || !calls[callID] {
				return nil, parseErr("invalid_request")
			}
			output, ok := stringField(item["output"])
			if !ok {
				var outputErr error
				output, outputErr = parseTextContent(item["output"])
				if outputErr != nil {
					return nil, parseErr("unsupported_feature")
				}
			}
			messages = append(messages, chatMessage{Role: "tool", ToolCallID: callID, Content: output})
		case "reasoning":
			if opts.CompatMode || opts.IncludeReasoning {
				continue
			}
			return nil, parseErr("unsupported_feature")
		default:
			return nil, parseErr("unsupported_feature")
		}
	}
	return messages, nil
}

func parseInputMessage(item map[string]json.RawMessage) (chatMessage, error) {
	role, ok := stringField(item["role"])
	if !ok || (role != "system" && role != "developer" && role != "user" && role != "assistant") {
		return chatMessage{}, parseErr("invalid_request")
	}
	if role == "user" {
		content, err := parseUserContent(item["content"])
		if err != nil {
			return chatMessage{}, err
		}
		return chatMessage{Role: role, Content: content}, nil
	}
	content, err := parseTextContent(item["content"])
	if err != nil {
		return chatMessage{}, err
	}
	return chatMessage{Role: role, Content: content}, nil
}

func parseUserContent(raw json.RawMessage) (any, error) {
	if value, ok := stringField(raw); ok {
		return value, nil
	}
	var blocks []json.RawMessage
	if len(raw) == 0 || json.Unmarshal(raw, &blocks) != nil {
		return nil, parseErr("invalid_request")
	}
	var text strings.Builder
	var parts []map[string]any
	hasImage := false
	for _, blockRaw := range blocks {
		var block map[string]json.RawMessage
		if json.Unmarshal(blockRaw, &block) != nil || block == nil {
			return nil, parseErr("invalid_request")
		}
		typ, _ := stringField(block["type"])
		switch typ {
		case "input_text", "output_text", "text":
			t, ok := stringField(block["text"])
			if !ok {
				return nil, parseErr("invalid_request")
			}
			text.WriteString(t)
		case "input_image":
			imgURL, ok := stringField(block["image_url"])
			if !ok || !isValidImageURL(imgURL) {
				return nil, parseErr("unsupported_feature")
			}
			imgObj := map[string]any{"url": strings.TrimSpace(imgURL)}
			if detail, ok := stringField(block["detail"]); ok && detail != "" {
				if detail != "auto" && detail != "low" && detail != "high" {
					return nil, parseErr("invalid_request")
				}
				imgObj["detail"] = detail
			}
			if text.Len() > 0 {
				parts = append(parts, map[string]any{"type": "text", "text": text.String()})
				text.Reset()
			}
			parts = append(parts, map[string]any{"type": "image_url", "image_url": imgObj})
			hasImage = true
		default:
			return nil, parseErr("unsupported_feature")
		}
	}
	if !hasImage {
		return text.String(), nil
	}
	if text.Len() > 0 {
		parts = append(parts, map[string]any{"type": "text", "text": text.String()})
	}
	return parts, nil
}

func isValidImageURL(raw string) bool {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return false
	}
	if strings.HasPrefix(strings.ToLower(raw), "data:") {
		comma := strings.IndexByte(raw, ',')
		if comma <= 5 || comma == len(raw)-1 {
			return false
		}
		meta := strings.ToLower(raw[5:comma])
		semi := strings.IndexByte(meta, ';')
		return strings.HasPrefix(meta, "image/") && semi > len("image/") && strings.Contains(meta[semi:], ";base64")
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return false
	}
	return (parsed.Scheme == "https" || parsed.Scheme == "http") && parsed.Host != ""
}

func parseTextContent(raw json.RawMessage) (string, error) {
	if value, ok := stringField(raw); ok {
		return value, nil
	}
	var blocks []json.RawMessage
	if len(raw) == 0 || json.Unmarshal(raw, &blocks) != nil {
		return "", parseErr("invalid_request")
	}
	var out strings.Builder
	for _, blockRaw := range blocks {
		var block map[string]json.RawMessage
		if json.Unmarshal(blockRaw, &block) != nil || block == nil {
			return "", parseErr("invalid_request")
		}
		typ, _ := stringField(block["type"])
		if typ != "input_text" && typ != "output_text" && typ != "text" {
			return "", parseErr("unsupported_feature")
		}
		text, ok := stringField(block["text"])
		if !ok {
			return "", parseErr("invalid_request")
		}
		out.WriteString(text)
	}
	return out.String(), nil
}

func parseFunctionCall(item map[string]json.RawMessage) (protocol.ToolCall, error) {
	callID, ok := stringField(item["call_id"])
	if !ok || callID == "" {
		return protocol.ToolCall{}, parseErr("invalid_request")
	}
	name, ok := stringField(item["name"])
	if !ok || name == "" {
		return protocol.ToolCall{}, parseErr("invalid_request")
	}
	arguments, ok := stringField(item["arguments"])
	if !ok {
		return protocol.ToolCall{}, parseErr("invalid_request")
	}
	return protocol.ToolCall{ID: callID, Type: "function", Function: protocol.Function{Name: name, Arguments: arguments}}, nil
}

func parseTools(raw json.RawMessage) ([]any, error) {
	var values []json.RawMessage
	if json.Unmarshal(raw, &values) != nil {
		return nil, parseErr("invalid_request")
	}
	tools := make([]any, 0, len(values))
	for _, value := range values {
		var tool map[string]json.RawMessage
		if json.Unmarshal(value, &tool) != nil || tool == nil {
			return nil, parseErr("invalid_request")
		}
		typ, ok := stringField(tool["type"])
		if !ok || typ != "function" {
			return nil, parseErr("unsupported_feature")
		}
		name, ok := stringField(tool["name"])
		if !ok || name == "" {
			return nil, parseErr("invalid_request")
		}
		parameters := tool["parameters"]
		if len(parameters) == 0 || isNull(parameters) {
			return nil, parseErr("invalid_request")
		}
		var schema map[string]any
		if json.Unmarshal(parameters, &schema) != nil || schema == nil {
			return nil, parseErr("invalid_request")
		}
		function := map[string]any{"name": name, "parameters": schema}
		if description, ok := stringField(tool["description"]); ok {
			function["description"] = description
		}
		if strictRaw, present := tool["strict"]; present {
			var strict bool
			if json.Unmarshal(strictRaw, &strict) != nil {
				return nil, parseErr("invalid_request")
			}
			function["strict"] = strict
		}
		tools = append(tools, map[string]any{"type": "function", "function": function})
	}
	return tools, nil
}

func parseToolChoice(raw json.RawMessage, downgradeForced bool) (any, error) {
	if value, ok := stringField(raw); ok {
		if value != "auto" && value != "none" && value != "required" {
			return nil, parseErr("invalid_request")
		}
		return value, nil
	}
	if !downgradeForced {
		return nil, parseErr("invalid_request")
	}
	var obj struct {
		Type string `json:"type"`
		Name string `json:"name"`
	}
	if json.Unmarshal(raw, &obj) != nil {
		return nil, parseErr("invalid_request")
	}
	switch obj.Type {
	case "auto", "none", "required":
		return obj.Type, nil
	case "function":
		if strings.TrimSpace(obj.Name) == "" {
			return nil, parseErr("invalid_request")
		}
		return "required", nil
	default:
		return nil, parseErr("unsupported_feature")
	}
}

func parseReasoning(raw json.RawMessage, compatMode bool) (string, error) {
	var value map[string]json.RawMessage
	if json.Unmarshal(raw, &value) != nil || value == nil {
		return "", parseErr("invalid_request")
	}
	if summary, present := value["summary"]; present && !isNull(summary) && !compatMode {
		return "", parseErr("unsupported_feature")
	}
	effort, ok := stringField(value["effort"])
	if !ok {
		if compatMode {
			return "", nil
		}
		return "", parseErr("invalid_request")
	}
	switch effort {
	case "low", "medium", "high", "max":
		return effort, nil
	case "none":
		if compatMode {
			return "", nil
		}
		return "", parseErr("invalid_request")
	case "minimal":
		if compatMode {
			return "low", nil
		}
		return "", parseErr("invalid_request")
	case "xhigh":
		if compatMode {
			return "max", nil
		}
		return "", parseErr("invalid_request")
	default:
		return "", parseErr("invalid_request")
	}
}

// Complete 以默认选项将 Chat Completion 结果转换成 Responses 的非流式响应。
func Complete(completion protocol.Completion, id string) (any, error) {
	return CompleteWithOptions(completion, id, Options{})
}

// CompleteWithOptions 按选项将 Chat Completion 结果转换成 Responses 的非流式响应。
func CompleteWithOptions(completion protocol.Completion, id string, opts Options) (any, error) {
	responseID := id
	if responseID == "" {
		responseID = completion.ID
	}
	if responseID == "" {
		responseID = "resp_unknown"
	}
	status := "completed"
	incompleteReason := ""
	for _, choice := range completion.Choices {
		if choice.FinishReason == "length" {
			status, incompleteReason = "incomplete", "max_output_tokens"
		} else if choice.FinishReason == "content_filter" && status == "completed" {
			status, incompleteReason = "incomplete", "content_filter"
		}
	}
	output := make([]any, 0, len(completion.Choices))
	for index, choice := range completion.Choices {
		if opts.IncludeReasoning && choice.Message.Reasoning != "" {
			output = append(output, reasoningOutput(responseID, index, status, choice.Message.Reasoning))
		}
		messageID := messageID(responseID, index)
		if len(choice.Message.ToolCalls) != 0 {
			for callIndex, call := range choice.Message.ToolCalls {
				output = append(output, functionOutput(responseID, call, callIndex))
			}
		}
		if choice.Message.Content != "" || choice.Message.Refusal != "" || len(choice.Message.ToolCalls) == 0 {
			item := map[string]any{
				"id": messageID, "type": "message", "status": status,
				"role": "assistant", "content": []any{outputText(choice.Message.Content)},
			}
			if choice.Message.Refusal != "" {
				item["content"] = []any{map[string]any{"type": "refusal", "refusal": choice.Message.Refusal}}
			}
			output = append(output, item)
		}
	}
	response := responseObject(responseID, completion.Model, completion.Created, status, output, nil)
	if incompleteReason != "" { response["incomplete_details"] = map[string]any{"reason": incompleteReason} }
	var text strings.Builder
	for _, choice := range completion.Choices {
		text.WriteString(choice.Message.Content)
	}
	response["output_text"] = text.String()
	if usage := usageObject(completion.Usage); usage != nil {
		response["usage"] = usage
	}
	return response, nil
}

func reasoningID(responseID string, index int) string {
	return fmt.Sprintf("rs_%s_%d", responseID, index)
}

func reasoningSummaryText(text string) map[string]any {
	return map[string]any{"type": "summary_text", "text": text}
}

func reasoningOutput(responseID string, index int, status, text string) map[string]any {
	return map[string]any{
		"id":      reasoningID(responseID, index),
		"type":    "reasoning",
		"status":  status,
		"summary": []any{reasoningSummaryText(text)},
	}
}

func messageID(responseID string, index int) string {
	return fmt.Sprintf("msg_%s_%d", responseID, index)
}

func functionOutput(responseID string, call protocol.ToolCall, index int) map[string]any {
	callID := call.ID
	if callID == "" {
		callID = fmt.Sprintf("call_%s_%d", responseID, index)
	}
	return map[string]any{
		"id": fmt.Sprintf("fc_%s_%d", responseID, index), "type": "function_call",
		"status": "completed", "call_id": callID, "name": call.Function.Name,
		"arguments": call.Function.Arguments,
	}
}

func outputText(text string) map[string]any {
	return map[string]any{"type": "output_text", "text": text, "annotations": []any{}}
}

func responseObject(id, model string, created int64, status string, output []any, usage any) map[string]any {
	response := map[string]any{
		"id": id, "object": "response", "created_at": created,
		"status": status, "model": model, "output": output,
	}
	if usage != nil {
		response["usage"] = usage
	}
	return response
}

func usageObject(raw json.RawMessage) map[string]any {
	usage := protocol.ReadUsage(raw)
	if usage.Input == nil && usage.Output == nil && usage.Total == nil && usage.Cached == nil {
		return nil
	}
	out := make(map[string]any)
	if usage.Input != nil {
		out["input_tokens"] = *usage.Input
	}
	if usage.Output != nil {
		out["output_tokens"] = *usage.Output
	}
	if usage.Total != nil {
		out["total_tokens"] = *usage.Total
	}
	if usage.Cached != nil {
		out["input_tokens_details"] = map[string]any{"cached_tokens": *usage.Cached}
	}
	return out
}

type responseStream struct {
	mu               sync.Mutex
	emit             protocol.Emit
	includeReasoning bool
	id               string
	model            string
	created          int64
	seq              int64
	started          bool
	terminal         bool
	failed           bool
	finish           string
	usage            json.RawMessage
	output           []any
	reasoning        *streamReasoning
	text             *streamText
	calls            map[int]*streamCall
	callOrder        []*streamCall
	order            int
}

type streamReasoning struct {
	itemIndex int
	id        string
	text      string
	closed    bool
}

type streamText struct {
	itemIndex int
	id        string
	text      string
	closed    bool
}

type streamCall struct {
	itemIndex int
	id        string
	callID    string
	name      string
	arguments string
	closed    bool
}

// NewStream 创建默认选项的 Responses SSE 适配器。
func NewStream(id, model string, created int64, emit protocol.Emit) protocol.Stream {
	return NewStreamWithOptions(id, model, created, emit, Options{})
}

// NewStreamWithOptions 按选项创建 Responses SSE 适配器。created/in_progress 事件在第一次 Push
// 或 Finish 时发出，以便构造器保持 protocol.Stream 的无错误接口。
func NewStreamWithOptions(id, model string, created int64, emit protocol.Emit, opts Options) protocol.Stream {
	if id == "" {
		id = "resp_unknown"
	}
	return &responseStream{id: id, model: model, created: created, emit: emit, includeReasoning: opts.IncludeReasoning, calls: make(map[int]*streamCall)}
}

func (s *responseStream) Push(chunk protocol.Chunk) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.terminal {
		return errors.New("responses: stream already finished")
	}
	if err := s.start(); err != nil {
		return err
	}
	if len(chunk.Usage) != 0 {
		s.usage = append(s.usage[:0], chunk.Usage...)
	}
	if len(chunk.Choices) == 0 {
		return nil
	}
	choice := chunk.Choices[0]
	if choice.FinishReason != "" {
		s.finish = choice.FinishReason
	}
	if s.includeReasoning && choice.Delta.Reasoning != "" {
		if err := s.pushReasoning(choice.Delta.Reasoning); err != nil {
			return err
		}
	}
	if text := choice.Delta.Content; text != "" {
		if err := s.closeReasoning("completed"); err != nil {
			return err
		}
		if err := s.pushText(text); err != nil {
			return err
		}
	}
	for callIndex, call := range choice.Delta.ToolCalls {
		if err := s.closeReasoning("completed"); err != nil {
			return err
		}
		index := callIndex
		if call.Index != nil {
			index = *call.Index
		}
		if err := s.pushCall(index, call); err != nil {
			return err
		}
	}
	return nil
}

func (s *responseStream) Finish() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.terminal {
		return nil
	}
	if err := s.start(); err != nil {
		return err
	}
	status, reason := "completed", ""
	if s.finish == "length" {
		status, reason = "incomplete", "max_output_tokens"
	} else if s.finish == "content_filter" {
		status, reason = "incomplete", "content_filter"
	}
	if err := s.closeReasoning(status); err != nil {
		return err
	}
	if s.text != nil && !s.text.closed {
		if err := s.emitEvent("response.output_text.done", map[string]any{"item_id": s.text.id, "output_index": s.text.itemIndex, "content_index": 0, "text": s.text.text, "logprobs": []any{}}); err != nil {
			return err
		}
		s.text.closed = true
		part := outputText(s.text.text)
		if err := s.emitEvent("response.content_part.done", map[string]any{"item_id": s.text.id, "output_index": s.text.itemIndex, "content_index": 0, "part": part}); err != nil {
			return err
		}
		item := s.output[s.text.itemIndex].(map[string]any)
		item["status"] = status
		if err := s.emitEvent("response.output_item.done", map[string]any{"item": item, "output_index": s.text.itemIndex}); err != nil {
			return err
		}
	}
	for _, call := range s.orderedCalls() {
		if call.closed {
			continue
		}
		if err := s.emitEvent("response.function_call_arguments.done", map[string]any{"item_id": call.id, "output_index": call.itemIndex, "arguments": call.arguments}); err != nil {
			return err
		}
		call.closed = true
		item := s.output[call.itemIndex].(map[string]any)
		item["status"] = status
		if err := s.emitEvent("response.output_item.done", map[string]any{"item": item, "output_index": call.itemIndex}); err != nil {
			return err
		}
	}
	response := responseObject(s.id, s.model, s.created, status, s.output, usageObject(s.usage))
	if reason != "" {
		response["incomplete_details"] = map[string]any{"reason": reason}
	}
	event := "response.completed"
	if status == "incomplete" {
		event = "response.incomplete"
	} else if status == "failed" {
		event = "response.failed"
		response["error"] = map[string]any{"code": "stream_error", "message": "stream failed"}
	}
	if err := s.emitEvent(event, map[string]any{"response": response}); err != nil {
		return err
	}
	s.terminal = true
	return nil
}

func (s *responseStream) Fail(code, message string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.terminal {
		return nil
	}
	if err := s.start(); err != nil {
		return err
	}
	if code == "" {
		code = "stream_error"
	}
	if message == "" {
		message = "stream failed"
	}
	for _, item := range s.output {
		if value, ok := item.(map[string]any); ok {
			value["status"] = "failed"
		}
	}
	response := responseObject(s.id, s.model, s.created, "failed", s.output, usageObject(s.usage))
	response["error"] = map[string]any{"code": code, "message": message}
	if err := s.emitEvent("response.failed", map[string]any{"response": response}); err != nil {
		return err
	}
	s.failed = true
	s.terminal = true
	return nil
}

func (s *responseStream) start() error {
	if s.started {
		return nil
	}
	s.started = true
	response := responseObject(s.id, s.model, s.created, "in_progress", []any{}, nil)
	if err := s.emitEvent("response.created", map[string]any{"response": response}); err != nil {
		return err
	}
	return s.emitEvent("response.in_progress", map[string]any{"response": response})
}

func (s *responseStream) emitEvent(event string, payload map[string]any) error {
	payload["sequence_number"] = s.seq
	s.seq++
	if s.emit == nil {
		return errors.New("responses: nil emitter")
	}
	return s.emit(event, payload)
}

func (s *responseStream) pushReasoning(text string) error {
	if s.reasoning == nil {
		id := reasoningID(s.id, s.order)
		s.order++
		item := map[string]any{"id": id, "type": "reasoning", "status": "in_progress", "summary": []any{}}
		s.reasoning = &streamReasoning{itemIndex: len(s.output), id: id}
		s.output = append(s.output, item)
		if err := s.emitEvent("response.output_item.added", map[string]any{"item": item, "output_index": s.reasoning.itemIndex}); err != nil {
			return err
		}
		part := reasoningSummaryText("")
		if err := s.emitEvent("response.reasoning_summary_part.added", map[string]any{"item_id": id, "output_index": s.reasoning.itemIndex, "summary_index": 0, "part": part}); err != nil {
			return err
		}
	}
	s.reasoning.text += text
	item := s.output[s.reasoning.itemIndex].(map[string]any)
	item["summary"] = []any{reasoningSummaryText(s.reasoning.text)}
	return s.emitEvent("response.reasoning_summary_text.delta", map[string]any{"item_id": s.reasoning.id, "output_index": s.reasoning.itemIndex, "summary_index": 0, "delta": text})
}

func (s *responseStream) closeReasoning(status string) error {
	if s.reasoning == nil || s.reasoning.closed {
		return nil
	}
	if err := s.emitEvent("response.reasoning_summary_text.done", map[string]any{"item_id": s.reasoning.id, "output_index": s.reasoning.itemIndex, "summary_index": 0, "text": s.reasoning.text}); err != nil {
		return err
	}
	s.reasoning.closed = true
	part := reasoningSummaryText(s.reasoning.text)
	if err := s.emitEvent("response.reasoning_summary_part.done", map[string]any{"item_id": s.reasoning.id, "output_index": s.reasoning.itemIndex, "summary_index": 0, "part": part}); err != nil {
		return err
	}
	item := s.output[s.reasoning.itemIndex].(map[string]any)
	item["status"] = status
	return s.emitEvent("response.output_item.done", map[string]any{"item": item, "output_index": s.reasoning.itemIndex})
}

func (s *responseStream) pushText(text string) error {
	if s.text == nil {
		id := messageID(s.id, s.order)
		s.order++
		item := map[string]any{"id": id, "type": "message", "status": "in_progress", "role": "assistant", "content": []any{}}
		s.text = &streamText{itemIndex: len(s.output), id: id}
		s.output = append(s.output, item)
		if err := s.emitEvent("response.output_item.added", map[string]any{"item": item, "output_index": s.text.itemIndex}); err != nil {
			return err
		}
		part := outputText("")
		if err := s.emitEvent("response.content_part.added", map[string]any{"item_id": id, "output_index": s.text.itemIndex, "content_index": 0, "part": part}); err != nil {
			return err
		}
	}
	s.text.text += text
	item := s.output[s.text.itemIndex].(map[string]any)
	item["content"] = []any{outputText(s.text.text)}
	return s.emitEvent("response.output_text.delta", map[string]any{"item_id": s.text.id, "output_index": s.text.itemIndex, "content_index": 0, "delta": text, "logprobs": []any{}})
}

func (s *responseStream) pushCall(index int, call protocol.ToolCall) error {
	current, exists := s.calls[index]
	if !exists {
		callID := call.ID
		if callID == "" {
			callID = fmt.Sprintf("call_%s_%d", s.id, index)
		}
		id := fmt.Sprintf("fc_%s_%d", s.id, s.order)
		s.order++
		current = &streamCall{itemIndex: len(s.output), id: id, callID: callID}
		s.calls[index] = current
		s.callOrder = append(s.callOrder, current)
		item := map[string]any{"id": id, "type": "function_call", "status": "in_progress", "call_id": callID, "name": "", "arguments": ""}
		s.output = append(s.output, item)
		if err := s.emitEvent("response.output_item.added", map[string]any{"item": item, "output_index": current.itemIndex}); err != nil {
			return err
		}
	}
	if call.ID != "" && current.callID == "" {
		current.callID = call.ID
	}
	if call.Function.Name != "" {
		current.name += call.Function.Name
	}
	if call.Function.Arguments != "" {
		current.arguments += call.Function.Arguments
		if err := s.emitEvent("response.function_call_arguments.delta", map[string]any{"item_id": current.id, "output_index": current.itemIndex, "delta": call.Function.Arguments}); err != nil {
			return err
		}
	}
	item := s.output[current.itemIndex].(map[string]any)
	item["call_id"] = current.callID
	item["name"] = current.name
	item["arguments"] = current.arguments
	return nil
}

func (s *responseStream) orderedCalls() []*streamCall {
	return s.callOrder
}
