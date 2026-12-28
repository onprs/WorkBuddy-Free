package anthropic

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/url"
	"strings"

	"github.com/onprs/workbuddy-free/internal/protocol"
)

const parseError = "invalid Anthropic request"

// Options 控制 Anthropic Messages 协议适配器的兼容与思考内容映射行为；零值为严格模式。
type Options struct {
	CompatMode                bool
	IncludeReasoning          bool
	DowngradeForcedToolChoice bool
}

// UnsupportedBetaHeader 判断兼容模式下 anthropic-beta 请求头是否包含会破坏语义的不支持特性。
func UnsupportedBetaHeader(values []string) bool {
	for _, header := range values {
		for _, part := range strings.Split(header, ",") {
			token := strings.ToLower(strings.TrimSpace(part))
			if token == "" {
				continue
			}
			for _, prefix := range []string{"computer-use", "code-execution", "mcp-client", "files-api", "pdfs", "pdf-"} {
				if strings.HasPrefix(token, prefix) {
					return true
				}
			}
		}
	}
	return false
}

// Parse 以严格模式转换 Anthropic Messages 请求为上游 Chat Completions 请求。
func Parse(body []byte) ([]byte, bool, error) {
	return ParseWithOptions(body, Options{})
}

// ParseWithOptions 按指定选项转换 Anthropic Messages 请求为上游 Chat Completions 请求。
func ParseWithOptions(body []byte, opts Options) ([]byte, bool, error) {
	var raw map[string]json.RawMessage
	decoder := json.NewDecoder(bytes.NewReader(body))
	decodeErr := decoder.Decode(&raw)
	var trailing any
	if decodeErr != nil || raw == nil || decoder.Decode(&trailing) != io.EOF {
		return nil, false, errors.New(parseError)
	}
	allowed := map[string]bool{
		"model": true, "messages": true, "system": true, "max_tokens": true,
		"stream": true, "temperature": true, "top_p": true, "stop_sequences": true,
		"tools": true, "tool_choice": true,
	}
	compatIgnored := map[string]bool{
		"metadata": true, "service_tier": true, "top_k": true, "thinking": true,
		"user": true, "prompt_cache_key": true, "output_config": true,
		"context_management": true, "cache_control": true,
	}
	for key := range raw {
		if allowed[key] {
			continue
		}
		if opts.CompatMode && compatIgnored[key] {
			continue
		}
		return nil, false, errors.New(parseError)
	}
	if !opts.CompatMode && rejectMarkers(body) {
		return nil, false, errors.New(parseError)
	}
	if opts.CompatMode {
		if rawThinking, exists := raw["thinking"]; exists && !isJSONNull(rawThinking) {
			var thinking struct {
				Type string `json:"type"`
			}
			if json.Unmarshal(rawThinking, &thinking) != nil || (thinking.Type != "enabled" && thinking.Type != "disabled" && thinking.Type != "adaptive") {
				return nil, false, errors.New(parseError)
			}
		}
	}
	var req struct {
		Model         string            `json:"model"`
		Messages      []json.RawMessage `json:"messages"`
		System        json.RawMessage   `json:"system"`
		MaxTokens     int               `json:"max_tokens"`
		Stream        bool              `json:"stream"`
		Temperature   *float64          `json:"temperature"`
		TopP          *float64          `json:"top_p"`
		StopSequences []string          `json:"stop_sequences"`
		Tools         []json.RawMessage `json:"tools"`
		ToolChoice    json.RawMessage   `json:"tool_choice"`
	}
	if json.Unmarshal(body, &req) != nil || req.Model == "" || req.MaxTokens <= 0 || len(req.Messages) == 0 {
		return nil, false, errors.New(parseError)
	}
	messages := make([]map[string]any, 0, len(req.Messages)+2)
	if len(req.System) > 0 && !isJSONNull(req.System) {
		text, err := plainText(req.System)
		if err != nil {
			return nil, false, errors.New(parseError)
		}
		messages = append(messages, map[string]any{"role": "system", "content": text})
	}
	allowThinkingHistory := opts.CompatMode || opts.IncludeReasoning
	for _, rawMsg := range req.Messages {
		var msg struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		}
		if json.Unmarshal(rawMsg, &msg) != nil || (msg.Role != "user" && msg.Role != "assistant") {
			return nil, false, errors.New(parseError)
		}
		if len(msg.Content) == 0 {
			return nil, false, errors.New(parseError)
		}
		var content string
		if json.Unmarshal(msg.Content, &content) == nil {
			messages = append(messages, map[string]any{"role": msg.Role, "content": content})
			continue
		}
		var blocks []json.RawMessage
		if json.Unmarshal(msg.Content, &blocks) != nil || len(blocks) == 0 {
			return nil, false, errors.New(parseError)
		}
		if msg.Role == "assistant" {
			var text strings.Builder
			calls := make([]map[string]any, 0)
			for _, block := range blocks {
				var b struct {
					Type      string          `json:"type"`
					Text      string          `json:"text"`
					ID        string          `json:"id"`
					Name      string          `json:"name"`
					Input     json.RawMessage `json:"input"`
					Signature json.RawMessage `json:"signature"`
				}
				if json.Unmarshal(block, &b) != nil {
					return nil, false, errors.New(parseError)
				}
				if b.Type == "thinking" || b.Type == "redacted_thinking" {
					if allowThinkingHistory {
						continue
					}
					return nil, false, errors.New(parseError)
				}
				if len(b.Signature) > 0 {
					return nil, false, errors.New(parseError)
				}
				switch b.Type {
				case "text":
					text.WriteString(b.Text)
				case "tool_use":
					if b.ID == "" || b.Name == "" || len(b.Input) == 0 || !json.Valid(b.Input) {
						return nil, false, errors.New(parseError)
					}
					args := bytes.TrimSpace(b.Input)
					if len(args) == 0 {
						args = []byte("{}")
					}
					var obj map[string]json.RawMessage
					if json.Unmarshal(args, &obj) != nil || obj == nil {
						return nil, false, errors.New(parseError)
					}
					calls = append(calls, map[string]any{"id": b.ID, "type": "function", "function": map[string]any{"name": b.Name, "arguments": string(args)}})
				default:
					return nil, false, errors.New(parseError)
				}
			}
			out := map[string]any{"role": "assistant", "content": text.String()}
			if len(calls) > 0 {
				out["tool_calls"] = calls
			}
			messages = append(messages, out)
		} else {
			var text strings.Builder
			var parts []map[string]any
			sawText := false
			sawToolResult := false
			flushUser := func() {
				if len(parts) > 0 {
					if text.Len() > 0 {
						parts = append(parts, map[string]any{"type": "text", "text": text.String()})
						text.Reset()
					}
					messages = append(messages, map[string]any{"role": "user", "content": parts})
					parts = nil
				} else if text.Len() > 0 {
					messages = append(messages, map[string]any{"role": "user", "content": text.String()})
					text.Reset()
				}
			}
			for _, block := range blocks {
				var b struct {
					Type      string          `json:"type"`
					Text      string          `json:"text"`
					ToolUseID string          `json:"tool_use_id"`
					Content   json.RawMessage `json:"content"`
					Source    json.RawMessage `json:"source"`
					Signature json.RawMessage `json:"signature"`
				}
				if json.Unmarshal(block, &b) != nil || len(b.Signature) > 0 {
					return nil, false, errors.New(parseError)
				}
				switch b.Type {
				case "text":
					sawText = true
					text.WriteString(b.Text)
				case "image":
					imgURL, err := parseImageSource(b.Source)
					if err != nil {
						return nil, false, errors.New(parseError)
					}
					if text.Len() > 0 {
						parts = append(parts, map[string]any{"type": "text", "text": text.String()})
						text.Reset()
					}
					parts = append(parts, map[string]any{"type": "image_url", "image_url": map[string]any{"url": imgURL}})
				case "tool_result":
					if b.ToolUseID == "" {
						return nil, false, errors.New(parseError)
					}
					var result string
					if len(b.Content) == 0 || isJSONNull(b.Content) {
						if !opts.CompatMode {
							return nil, false, errors.New(parseError)
						}
					} else {
						var err error
						result, err = plainText(b.Content)
						if err != nil {
							return nil, false, errors.New(parseError)
						}
					}
					sawToolResult = true
					flushUser()
					messages = append(messages, map[string]any{"role": "tool", "tool_call_id": b.ToolUseID, "content": result})
				default:
					return nil, false, errors.New(parseError)
				}
			}
			if len(parts) > 0 || text.Len() > 0 || (sawText && !sawToolResult) {
				if len(parts) > 0 {
					flushUser()
				} else {
					messages = append(messages, map[string]any{"role": "user", "content": text.String()})
				}
			}
		}
	}
	out := map[string]any{"model": req.Model, "messages": messages, "max_tokens": req.MaxTokens, "stream": req.Stream}
	if req.Temperature != nil {
		out["temperature"] = *req.Temperature
	}
	if req.TopP != nil {
		out["top_p"] = *req.TopP
	}
	if len(req.StopSequences) > 0 {
		out["stop"] = req.StopSequences
	}
	if len(req.Tools) > 0 {
		tools := make([]map[string]any, 0, len(req.Tools))
		for _, rawTool := range req.Tools {
			var t struct {
				Type        string          `json:"type"`
				Name        string          `json:"name"`
				Description string          `json:"description"`
				Schema      json.RawMessage `json:"input_schema"`
			}
			if json.Unmarshal(rawTool, &t) != nil {
				return nil, false, errors.New(parseError)
			}
			validType := t.Type == "" || (opts.CompatMode && t.Type == "custom")
			if !validType || t.Name == "" || len(t.Schema) == 0 || !json.Valid(t.Schema) {
				return nil, false, errors.New(parseError)
			}
			tools = append(tools, map[string]any{"type": "function", "function": map[string]any{"name": t.Name, "description": t.Description, "parameters": json.RawMessage(t.Schema)}})
		}
		out["tools"] = tools
	}
	if len(req.ToolChoice) > 0 && !isJSONNull(req.ToolChoice) {
		choice, err := toolChoice(req.ToolChoice, opts.DowngradeForcedToolChoice)
		if err != nil {
			return nil, false, errors.New(parseError)
		}
		out["tool_choice"] = choice
	}
	encoded, err := json.Marshal(out)
	if err != nil {
		return nil, false, errors.New(parseError)
	}
	return encoded, req.Stream, nil
}

func isJSONNull(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null"))
}

func parseImageSource(raw json.RawMessage) (string, error) {
	if len(raw) == 0 || isJSONNull(raw) {
		return "", errors.New(parseError)
	}
	var src struct {
		Type      string `json:"type"`
		MediaType string `json:"media_type"`
		Data      string `json:"data"`
		URL       string `json:"url"`
	}
	if json.Unmarshal(raw, &src) != nil {
		return "", errors.New(parseError)
	}
	switch src.Type {
	case "base64":
		media := strings.ToLower(strings.TrimSpace(src.MediaType))
		data := strings.TrimSpace(src.Data)
		if !strings.HasPrefix(media, "image/") || len(media) <= len("image/") || data == "" {
			return "", errors.New(parseError)
		}
		return "data:" + media + ";base64," + data, nil
	case "url":
		target := strings.TrimSpace(src.URL)
		parsed, err := url.Parse(target)
		if err != nil || (parsed.Scheme != "https" && parsed.Scheme != "http") || parsed.Host == "" {
			return "", errors.New(parseError)
		}
		return target, nil
	default:
		return "", errors.New(parseError)
	}
}

func rejectMarkers(raw []byte) bool {
	var value any
	if json.Unmarshal(raw, &value) != nil {
		return false
	}
	var visit func(any) bool
	visit = func(v any) bool {
		switch x := v.(type) {
		case map[string]any:
			for key, child := range x {
				if key == "cache_control" {
					return true
				}
				if visit(child) {
					return true
				}
			}
		case []any:
			for _, child := range x {
				if visit(child) {
					return true
				}
			}
		}
		return false
	}
	return visit(value)
}

func plainText(raw json.RawMessage) (string, error) {
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return text, nil
	}
	var blocks []json.RawMessage
	if json.Unmarshal(raw, &blocks) != nil {
		return "", errors.New(parseError)
	}
	var out strings.Builder
	for _, rawBlock := range blocks {
		var b struct {
			Type      string          `json:"type"`
			Text      string          `json:"text"`
			Signature json.RawMessage `json:"signature"`
		}
		if json.Unmarshal(rawBlock, &b) != nil || b.Type != "text" || len(b.Signature) > 0 {
			return "", errors.New(parseError)
		}
		out.WriteString(b.Text)
	}
	return out.String(), nil
}
func toolChoice(raw json.RawMessage, downgradeForced bool) (any, error) {
	var c struct {
		Type string `json:"type"`
		Name string `json:"name"`
	}
	if json.Unmarshal(raw, &c) != nil {
		return nil, errors.New(parseError)
	}
	switch c.Type {
	case "auto":
		return "auto", nil
	case "none":
		return "none", nil
	case "any":
		return "required", nil
	case "tool":
		if c.Name != "" {
			if downgradeForced {
				return "required", nil
			}
			return map[string]any{"type": "function", "function": map[string]string{"name": c.Name}}, nil
		}
	}
	return nil, errors.New(parseError)
}

// Complete 以默认严格选项转换上游 completion；只转发上游明确报告的 usage。
func Complete(c protocol.Completion, id string) (any, error) {
	return CompleteWithOptions(c, id, Options{})
}

// CompleteWithOptions 按选项转换上游 completion；开启 IncludeReasoning 时映射无签名 thinking 块。
func CompleteWithOptions(c protocol.Completion, id string, opts Options) (any, error) {
	if len(c.Choices) == 0 {
		return nil, errors.New("missing completion choice")
	}
	m := c.Choices[0].Message
	blocks := make([]map[string]any, 0, 2+len(m.ToolCalls))
	if opts.IncludeReasoning && m.Reasoning != "" {
		blocks = append(blocks, map[string]any{"type": "thinking", "thinking": m.Reasoning})
	}
	if m.Content != "" {
		blocks = append(blocks, map[string]any{"type": "text", "text": m.Content})
	}
	for _, call := range m.ToolCalls {
		if call.ID == "" || call.Function.Name == "" {
			return nil, errors.New("invalid tool call")
		}
		var input any
		if json.Unmarshal([]byte(call.Function.Arguments), &input) != nil {
			return nil, errors.New("invalid tool arguments")
		}
		if input == nil {
			input = map[string]any{}
		}
		blocks = append(blocks, map[string]any{"type": "tool_use", "id": call.ID, "name": call.Function.Name, "input": input})
	}
	if len(blocks) == 0 {
		blocks = append(blocks, map[string]any{"type": "text", "text": ""})
	}
	usage := protocol.ReadUsage(c.Usage)
	u := map[string]any{}
	if usage.Input != nil {
		u["input_tokens"] = *usage.Input
	}
	if usage.Output != nil {
		u["output_tokens"] = *usage.Output
	}
	return map[string]any{"id": id, "type": "message", "role": "assistant", "model": c.Model, "content": blocks, "stop_reason": stopReason(c.Choices[0].FinishReason), "stop_sequence": nil, "usage": u}, nil
}
func stopReason(reason string) string {
	switch reason {
	case "stop", "stop_sequence":
		return "end_turn"
	case "length":
		return "max_tokens"
	case "tool_calls", "function_call":
		return "tool_use"
	default:
		return "end_turn"
	}
}

// streamAdapter 将按上游工具索引到达的增量映射到 Anthropic content block 索引。
type streamAdapter struct {
	id, model         string
	emit              protocol.Emit
	includeReasoning  bool
	started, finished bool
	next              int
	thinkingOpen      bool
	thinkingIndex     int
	textOpen          bool
	toolBlocks        map[int]int
	open              map[int]bool
	reason            string
	textIndex         int
	usage             protocol.Usage
}

func NewStream(id, model string, created int64, emit protocol.Emit) protocol.Stream {
	return NewStreamWithOptions(id, model, created, emit, Options{})
}

func NewStreamWithOptions(id, model string, created int64, emit protocol.Emit, opts Options) protocol.Stream {
	return &streamAdapter{id: id, model: model, emit: emit, includeReasoning: opts.IncludeReasoning, toolBlocks: map[int]int{}, open: map[int]bool{}}
}

func (s *streamAdapter) closeThinking() error {
	if !s.thinkingOpen || !s.open[s.thinkingIndex] {
		return nil
	}
	s.open[s.thinkingIndex] = false
	s.thinkingOpen = false
	return s.emit("content_block_stop", map[string]any{"type": "content_block_stop", "index": s.thinkingIndex})
}

func (s *streamAdapter) closeText() error {
	if !s.textOpen || !s.open[s.textIndex] {
		return nil
	}
	s.open[s.textIndex] = false
	s.textOpen = false
	return s.emit("content_block_stop", map[string]any{"type": "content_block_stop", "index": s.textIndex})
}
func (s *streamAdapter) start() error {
	if s.started {
		return nil
	}
	s.started = true
	usage := map[string]any{"output_tokens": 0}
	if s.usage.Input != nil {
		usage["input_tokens"] = *s.usage.Input
	}
	return s.emit("message_start", map[string]any{"type": "message_start", "message": map[string]any{"id": s.id, "type": "message", "role": "assistant", "model": s.model, "content": []any{}, "stop_reason": nil, "stop_sequence": nil, "usage": usage}})
}
func (s *streamAdapter) Push(c protocol.Chunk) error {
	if s.finished {
		return errors.New("stream already finished")
	}
	s.captureUsage(c.Usage)
	if err := s.start(); err != nil {
		return err
	}
	if len(c.Choices) == 0 {
		return nil
	}
	choice := c.Choices[0]
	if s.includeReasoning && choice.Delta.Reasoning != "" {
		if !s.thinkingOpen {
			idx := s.next
			s.next++
			s.thinkingIndex = idx
			s.thinkingOpen = true
			s.open[idx] = true
			if err := s.emit("content_block_start", map[string]any{"type": "content_block_start", "index": idx, "content_block": map[string]any{"type": "thinking", "thinking": ""}}); err != nil {
				return err
			}
		}
		if err := s.emit("content_block_delta", map[string]any{"type": "content_block_delta", "index": s.thinkingIndex, "delta": map[string]any{"type": "thinking_delta", "thinking": choice.Delta.Reasoning}}); err != nil {
			return err
		}
	}
	if choice.Delta.Content != "" {
		if err := s.closeThinking(); err != nil {
			return err
		}
		if !s.textOpen {
			idx := s.next
			s.next++
			s.textIndex = idx
			s.textOpen = true
			s.open[idx] = true
			if err := s.emit("content_block_start", map[string]any{"type": "content_block_start", "index": idx, "content_block": map[string]any{"type": "text", "text": ""}}); err != nil {
				return err
			}
		}
		if err := s.emit("content_block_delta", map[string]any{"type": "content_block_delta", "index": s.textIndex, "delta": map[string]any{"type": "text_delta", "text": choice.Delta.Content}}); err != nil {
			return err
		}
	}
	for _, call := range choice.Delta.ToolCalls {
		if err := s.closeThinking(); err != nil {
			return err
		}
		if err := s.closeText(); err != nil {
			return err
		}
		upstream := 0
		if call.Index != nil {
			upstream = *call.Index
		}
		idx, ok := s.toolBlocks[upstream]
		if !ok {
			idx = s.next
			s.next++
			s.toolBlocks[upstream] = idx
			s.open[idx] = true
			fn := call.Function
			if err := s.emit("content_block_start", map[string]any{"type": "content_block_start", "index": idx, "content_block": map[string]any{"type": "tool_use", "id": call.ID, "name": fn.Name, "input": map[string]any{}}}); err != nil {
				return err
			}
		}
		if call.Function.Arguments != "" {
			if err := s.emit("content_block_delta", map[string]any{"type": "content_block_delta", "index": idx, "delta": map[string]any{"type": "input_json_delta", "partial_json": call.Function.Arguments}}); err != nil {
				return err
			}
		}
	}
	if choice.FinishReason != "" {
		s.reason = stopReason(choice.FinishReason)
	}
	return nil
}
func (s *streamAdapter) captureUsage(raw json.RawMessage) {
	u := protocol.ReadUsage(raw)
	if u.Input != nil {
		s.usage.Input = u.Input
	}
	if u.Output != nil {
		s.usage.Output = u.Output
	}
}
func (s *streamAdapter) Finish() error {
	if s.finished {
		return nil
	}
	if err := s.start(); err != nil {
		return err
	}
	for idx := range s.next {
		if s.open[idx] {
			if err := s.emit("content_block_stop", map[string]any{"type": "content_block_stop", "index": idx}); err != nil {
				return err
			}
		}
	}
	reason := s.reason
	if reason == "" {
		reason = "end_turn"
	}
	usage := map[string]any{}
	if s.usage.Output != nil {
		usage["output_tokens"] = *s.usage.Output
	}
	if err := s.emit("message_delta", map[string]any{"type": "message_delta", "delta": map[string]any{"stop_reason": reason, "stop_sequence": nil}, "usage": usage}); err != nil {
		return err
	}
	if err := s.emit("message_stop", map[string]any{"type": "message_stop"}); err != nil {
		return err
	}
	s.finished = true
	return nil
}
func (s *streamAdapter) Fail(code, message string) error {
	if s.finished {
		return errors.New("stream already finished")
	}
	if err := s.start(); err != nil {
		return err
	}
	s.finished = true
	return s.emit("error", map[string]any{"type": "error", "error": map[string]any{"type": code, "message": message}})
}
