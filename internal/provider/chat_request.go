package provider

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"strings"
)

// defaultSystemPrompt 在客户端未提供任何 system/developer 消息时注入，
// 用于满足上游「首条消息必须为 system」的会话结构要求。
const defaultSystemPrompt = "You are a helpful assistant."

// ChatOptions 携带单次 Chat 调用的上下文参数，不修改原始账号凭据。
type ChatOptions struct {
	SessionID                 string
	DefaultMaxTokens          int64
	DowngradeForcedToolChoice bool
}

// nullableTopLevelKeys 列出客户端 SDK 常见序列化为 null 的顶层可选字段。
// 删除值为 null 的键可避免上游反序列化参数时报 400（业务码 11101）。
var nullableTopLevelKeys = []string{
	"temperature",
	"top_p",
	"stop",
	"presence_penalty",
	"frequency_penalty",
	"seed",
	"user",
	"response_format",
	"parallel_tool_calls",
	"logit_bias",
	"logprobs",
	"top_logprobs",
	"metadata",
	"reasoning_summary",
}

// prepareChatRequestBody 将下游 Chat JSON 规范化为符合上游要求的请求体。
// 三个协议入口（Chat Completions、Responses、Anthropic Messages）在转译后
// 均经由此函数做统一出站整理。
func prepareChatRequestBody(raw []byte, defaultMaxTokens int64) ([]byte, error) {
	return prepareChatRequestBodyWithOptions(raw, defaultMaxTokens, false)
}

func prepareChatRequestBodyWithOptions(raw []byte, defaultMaxTokens int64, downgradeForcedToolChoice bool) ([]byte, error) {
	var request map[string]json.RawMessage
	if err := json.Unmarshal(raw, &request); err != nil {
		return nil, err
	}

	// 上游要求固定走流式 SSE；非流式由网关本地聚合。
	request["stream"] = json.RawMessage("true")
	normalizeStreamOptions(request)

	for _, key := range nullableTopLevelKeys {
		if value, exists := request[key]; exists && isJSONNull(value) {
			delete(request, key)
		}
	}

	normalizeOutputBudget(request, defaultMaxTokens)
	normalizeReasoningEffort(request)
	if err := normalizeToolsAndChoice(request, downgradeForcedToolChoice); err != nil {
		return nil, err
	}
	if err := normalizeMessages(request); err != nil {
		return nil, err
	}

	return json.Marshal(request)
}

func isJSONNull(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null"))
}

func normalizeStreamOptions(request map[string]json.RawMessage) {
	raw, exists := request["stream_options"]
	if !exists || isJSONNull(raw) {
		request["stream_options"] = json.RawMessage(`{"include_usage":true}`)
		return
	}
	var options map[string]json.RawMessage
	if json.Unmarshal(raw, &options) != nil || options == nil {
		return
	}
	if include, ok := options["include_usage"]; !ok || isJSONNull(include) {
		options["include_usage"] = json.RawMessage("true")
		if encoded, err := json.Marshal(options); err == nil {
			request["stream_options"] = encoded
		}
	}
}

func normalizeOutputBudget(request map[string]json.RawMessage, defaultMaxTokens int64) {
	if raw, exists := request["max_tokens"]; exists && isJSONNull(raw) {
		delete(request, "max_tokens")
	}
	if raw, exists := request["max_completion_tokens"]; exists && isJSONNull(raw) {
		delete(request, "max_completion_tokens")
	}
	// OpenAI 新版客户端使用 max_completion_tokens；仅在未声明 max_tokens 时转换。
	if completionMax, exists := request["max_completion_tokens"]; exists {
		if _, hasMax := request["max_tokens"]; !hasMax {
			request["max_tokens"] = completionMax
			delete(request, "max_completion_tokens")
		}
	}
	// 客户端未声明输出预算且目录明确给出模型上限时补入，避免上游默认预留过大预算触发 11133。
	if _, hasMax := request["max_tokens"]; !hasMax {
		if _, hasCompletionMax := request["max_completion_tokens"]; !hasCompletionMax && defaultMaxTokens > 0 {
			if encoded, err := json.Marshal(defaultMaxTokens); err == nil {
				request["max_tokens"] = encoded
			}
		}
	}
}

func normalizeReasoningEffort(request map[string]json.RawMessage) {
	raw, exists := request["reasoning_effort"]
	if !exists {
		return
	}
	if isJSONNull(raw) {
		delete(request, "reasoning_effort")
		delete(request, "reasoning_summary")
		return
	}
	var effort string
	if json.Unmarshal(raw, &effort) != nil {
		return
	}
	switch strings.ToLower(strings.TrimSpace(effort)) {
	case "", "off", "none":
		delete(request, "reasoning_effort")
		delete(request, "reasoning_summary")
	}
}

func normalizeToolsAndChoice(request map[string]json.RawMessage, downgradeForcedToolChoice bool) error {
	hasTools := false
	if rawTools, exists := request["tools"]; exists {
		if isJSONNull(rawTools) {
			delete(request, "tools")
		} else {
			var list []json.RawMessage
			if json.Unmarshal(rawTools, &list) == nil {
				if len(list) == 0 {
					delete(request, "tools")
				} else {
					hasTools = true
				}
			} else {
				hasTools = true
			}
		}
	}
	if !hasTools {
		delete(request, "tool_choice")
		delete(request, "parallel_tool_calls")
		return nil
	}
	rawChoice, exists := request["tool_choice"]
	if !exists {
		return nil
	}
	if isJSONNull(rawChoice) {
		delete(request, "tool_choice")
		return nil
	}
	normalized, err := normalizeToolChoiceWithOptions(rawChoice, downgradeForcedToolChoice)
	if err != nil {
		return err
	}
	request["tool_choice"] = normalized
	return nil
}

func normalizeMessages(request map[string]json.RawMessage) error {
	rawMessages, exists := request["messages"]
	if !exists || isJSONNull(rawMessages) {
		return nil
	}
	var rawList []json.RawMessage
	if err := json.Unmarshal(rawMessages, &rawList); err != nil {
		return err
	}
	messages := make([]map[string]json.RawMessage, 0, len(rawList)+1)
	for _, item := range rawList {
		var msg map[string]json.RawMessage
		if err := json.Unmarshal(item, &msg); err != nil || msg == nil {
			return err
		}
		normalizeSingleMessage(msg)
		messages = append(messages, msg)
	}

	messages = mergeAdjacentAssistantToolCalls(messages)
	messages = ensureLeadingSystemMessage(messages)
	messages = mergeLeadingPlainSystemMessages(messages)

	encoded, err := json.Marshal(messages)
	if err != nil {
		return err
	}
	request["messages"] = encoded
	return nil
}

func normalizeSingleMessage(msg map[string]json.RawMessage) {
	role := messageRole(msg)
	if role == "developer" {
		msg["role"] = json.RawMessage(`"system"`)
		role = "system"
	}

	// 将纯 text 内容块数组合并为纯字符串，兼容严格要求字符串 content 的上游模型路由；
	// 含 image_url 时保留数组，并将字符串简写 image_url 规范化为对象 {"url": ...}（上游严格校验对象结构）。
	if contentRaw, exists := msg["content"]; exists {
		if text, ok := flattenTextContentArray(contentRaw); ok {
			if encoded, err := json.Marshal(text); err == nil {
				msg["content"] = encoded
			}
		} else if normalized, changed := normalizeImageContentArray(contentRaw); changed {
			msg["content"] = normalized
		}
	}

	switch role {
	case "assistant":
		if contentRaw, exists := msg["content"]; !exists || isJSONNull(contentRaw) {
			msg["content"] = json.RawMessage(`""`)
		}
		if callsRaw, exists := msg["tool_calls"]; exists {
			if isJSONNull(callsRaw) {
				delete(msg, "tool_calls")
			} else {
				var calls []json.RawMessage
				if json.Unmarshal(callsRaw, &calls) == nil && len(calls) == 0 {
					delete(msg, "tool_calls")
				}
			}
		}
		if reasoningRaw, exists := msg["reasoning_content"]; exists && isJSONNull(reasoningRaw) {
			delete(msg, "reasoning_content")
		}
	case "tool":
		if contentRaw, exists := msg["content"]; !exists || isJSONNull(contentRaw) {
			msg["content"] = json.RawMessage(`""`)
		}
	}
}

func messageRole(msg map[string]json.RawMessage) string {
	var role string
	if json.Unmarshal(msg["role"], &role) != nil {
		return ""
	}
	return strings.TrimSpace(role)
}

func messageStringContent(msg map[string]json.RawMessage) (string, bool) {
	raw, exists := msg["content"]
	if !exists || isJSONNull(raw) {
		return "", false
	}
	var text string
	if json.Unmarshal(raw, &text) != nil {
		return "", false
	}
	return text, true
}

func flattenTextContentArray(raw json.RawMessage) (string, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '[' {
		return "", false
	}
	var items []map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &items); err != nil {
		return "", false
	}
	var out strings.Builder
	for _, item := range items {
		if len(item) != 2 {
			return "", false
		}
		var typ, text string
		if json.Unmarshal(item["type"], &typ) != nil || typ != "text" {
			return "", false
		}
		if json.Unmarshal(item["text"], &text) != nil {
			return "", false
		}
		out.WriteString(text)
	}
	return out.String(), true
}

func normalizeImageContentArray(raw json.RawMessage) (json.RawMessage, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '[' {
		return nil, false
	}
	var items []map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &items); err != nil {
		return nil, false
	}
	changed := false
	for _, item := range items {
		var typ string
		if json.Unmarshal(item["type"], &typ) != nil || typ != "image_url" {
			continue
		}
		imgRaw, ok := item["image_url"]
		if !ok {
			continue
		}
		var urlStr string
		if json.Unmarshal(imgRaw, &urlStr) == nil {
			if encoded, err := json.Marshal(map[string]string{"url": urlStr}); err == nil {
				item["image_url"] = encoded
				changed = true
			}
		}
	}
	if !changed {
		return nil, false
	}
	encoded, err := json.Marshal(items)
	if err != nil {
		return nil, false
	}
	return encoded, true
}

// mergeAdjacentAssistantToolCalls 合并相邻的同轮并行 tool_calls assistant 消息，
// 防止 Responses 或第三方客户端拆分成多条 assistant 导致上游校验 tool_call_id 序列报 400。
func mergeAdjacentAssistantToolCalls(messages []map[string]json.RawMessage) []map[string]json.RawMessage {
	if len(messages) < 2 {
		return messages
	}
	out := make([]map[string]json.RawMessage, 0, len(messages))
	for _, msg := range messages {
		if len(out) > 0 && canMergeAssistantToolCall(out[len(out)-1], msg) {
			prev := out[len(out)-1]
			var prevCalls, nextCalls []json.RawMessage
			if json.Unmarshal(prev["tool_calls"], &prevCalls) == nil && json.Unmarshal(msg["tool_calls"], &nextCalls) == nil {
				prevCalls = append(prevCalls, nextCalls...)
				if encoded, err := json.Marshal(prevCalls); err == nil {
					prev["tool_calls"] = encoded
					continue
				}
			}
		}
		out = append(out, msg)
	}
	return out
}

func canMergeAssistantToolCall(prev, next map[string]json.RawMessage) bool {
	if messageRole(prev) != "assistant" || messageRole(next) != "assistant" {
		return false
	}
	if _, hasPrevCalls := prev["tool_calls"]; !hasPrevCalls {
		return false
	}
	if _, hasNextCalls := next["tool_calls"]; !hasNextCalls {
		return false
	}
	// 后一条若带正文或额外字段（如 reasoning_content/name），不强行合并。
	if len(next) != 3 {
		return false
	}
	text, ok := messageStringContent(next)
	return ok && text == ""
}

// ensureLeadingSystemMessage 保证首条消息角色为 system：
// 1. 首条已是 system：直接返回；
// 2. 后续存在 system：将第一条 system 提升到首位，其余保持原序；
// 3. 整段无 system：在最前插入中立保底 system。
func ensureLeadingSystemMessage(messages []map[string]json.RawMessage) []map[string]json.RawMessage {
	if len(messages) == 0 {
		return []map[string]json.RawMessage{defaultSystemMessage()}
	}
	if messageRole(messages[0]) == "system" {
		return messages
	}
	for i := 1; i < len(messages); i++ {
		if messageRole(messages[i]) == "system" {
			reordered := make([]map[string]json.RawMessage, 0, len(messages))
			reordered = append(reordered, messages[i])
			reordered = append(reordered, messages[:i]...)
			reordered = append(reordered, messages[i+1:]...)
			return reordered
		}
	}
	out := make([]map[string]json.RawMessage, 0, len(messages)+1)
	out = append(out, defaultSystemMessage())
	out = append(out, messages...)
	return out
}

func defaultSystemMessage() map[string]json.RawMessage {
	encoded, _ := json.Marshal(defaultSystemPrompt)
	return map[string]json.RawMessage{
		"role":    json.RawMessage(`"system"`),
		"content": encoded,
	}
}

// mergeLeadingPlainSystemMessages 合并连续前导的纯文本 system 消息（不含额外元数据字段）。
func mergeLeadingPlainSystemMessages(messages []map[string]json.RawMessage) []map[string]json.RawMessage {
	if len(messages) < 2 {
		return messages
	}
	texts := make([]string, 0, 2)
	count := 0
	for _, msg := range messages {
		if messageRole(msg) != "system" || len(msg) != 2 {
			break
		}
		text, ok := messageStringContent(msg)
		if !ok {
			break
		}
		texts = append(texts, text)
		count++
	}
	if count < 2 {
		return messages
	}
	encoded, err := json.Marshal(strings.Join(texts, "\n\n"))
	if err != nil {
		return messages
	}
	merged := map[string]json.RawMessage{
		"role":    json.RawMessage(`"system"`),
		"content": encoded,
	}
	out := make([]map[string]json.RawMessage, 0, len(messages)-count+1)
	out = append(out, merged)
	out = append(out, messages[count:]...)
	return out
}

func gzipCompress(data []byte) ([]byte, error) {
	var buf bytes.Buffer
	writer := gzip.NewWriter(&buf)
	if _, err := writer.Write(data); err != nil {
		return nil, err
	}
	if err := writer.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
