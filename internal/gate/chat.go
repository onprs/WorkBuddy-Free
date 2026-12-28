package gate

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const maxSSEFrame = 4 << 20
const maxCompletionBytes = 32 << 20

var (
	errUpstreamSSEError     = errors.New("upstream SSE error event")
	errSSEFrameTooLarge     = errors.New("SSE event exceeded size limit")
	errUpstreamStreamEOF    = errors.New("upstream SSE ended without terminal event")
	errUpstreamSSEMalformed = errors.New("malformed upstream SSE event")
)

func aggregateSSE(reader io.Reader, requestedModel string, metrics ...*StreamMetrics) ([]byte, error) {
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 64*1024), maxSSEFrame)
	var content, reasoning strings.Builder
	var responseID, model, finish string
	var created int64
	var usage json.RawMessage
	type toolState struct{ id, name, arguments string }
	tools := make(map[int]*toolState)
	order := make([]int, 0)
	seenDone := false
	processChunk := func(chunk map[string]json.RawMessage) error {
		if isUpstreamError(chunk) {
			return errUpstreamSSEError
		}
		_ = json.Unmarshal(chunk["id"], &responseID)
		_ = json.Unmarshal(chunk["model"], &model)
		_ = json.Unmarshal(chunk["created"], &created)
		if raw := chunk["usage"]; len(raw) > 0 && string(raw) != "null" {
			usage = append(usage[:0], raw...)
			if len(metrics) > 0 && metrics[0] != nil {
				metrics[0].Usage = append(metrics[0].Usage[:0], raw...)
			}
		}
		var choices []struct {
			Index int `json:"index"`
			Delta struct {
				Content   string `json:"content"`
				Reasoning string `json:"reasoning_content"`
				ToolCalls []struct {
					Index    *int   `json:"index"`
					ID       string `json:"id"`
					Function struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"delta"`
			FinishReason *string `json:"finish_reason"`
		}
		if raw := chunk["choices"]; len(raw) > 0 {
			if err := json.Unmarshal(raw, &choices); err != nil {
				return err
			}
		}
		for _, choice := range choices {
			if len(metrics) > 0 && metrics[0] != nil && metrics[0].TTFT == 0 &&
				(choice.Delta.Content != "" || choice.Delta.Reasoning != "" || len(choice.Delta.ToolCalls) > 0) {
				metrics[0].TTFT = time.Since(metrics[0].StartedAt)
			}
			content.WriteString(choice.Delta.Content)
			reasoning.WriteString(choice.Delta.Reasoning)
			if choice.FinishReason != nil && *choice.FinishReason != "" {
				finish = *choice.FinishReason
			}
			for position, fragment := range choice.Delta.ToolCalls {
				index := position
				if fragment.Index != nil {
					index = *fragment.Index
				}
				state := tools[index]
				if state == nil {
					state = &toolState{}
					tools[index] = state
					order = append(order, index)
				}
				if fragment.ID != "" {
					state.id = fragment.ID
				}
				state.name += fragment.Function.Name
				state.arguments += fragment.Function.Arguments
			}
		}
		return nil
	}
	dataLines := make([]string, 0, 1)
	totalBytes := 0
	processEvent := func() error {
		data := strings.Join(dataLines, "\n")
		dataLines = dataLines[:0]
		if data == "" {
			return nil
		}
		if data == "[DONE]" {
			seenDone = true
			return nil
		}
		chunks, err := decodeJSONObjects(data)
		if err != nil {
			return fmt.Errorf("%w: %v", errUpstreamSSEMalformed, err)
		}
		for _, chunk := range chunks {
			if err := processChunk(chunk); err != nil {
				return err
			}
		}
		return nil
	}
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			if err := processEvent(); err != nil {
				return nil, err
			}
			if seenDone {
				break
			}
			continue
		}
		if strings.HasPrefix(line, "data:") {
			totalBytes += len(line) + 1
			if totalBytes > maxCompletionBytes {
				return nil, errors.New("non-streaming response exceeded 32 MiB")
			}
			dataLines = append(dataLines, strings.TrimSpace(strings.TrimPrefix(line, "data:")))
		}
	}
	if err := scanner.Err(); err != nil {
		if errors.Is(err, bufio.ErrTooLong) {
			return nil, errSSEFrameTooLarge
		}
		return nil, err
	}
	if !seenDone && len(dataLines) > 0 {
		if err := processEvent(); err != nil {
			return nil, err
		}
	}
	if !seenDone || finish == "" {
		return nil, errUpstreamStreamEOF
	}
	sortInts(order)
	message := map[string]any{"role": "assistant", "content": content.String()}
	if reasoning.Len() > 0 {
		message["reasoning_content"] = reasoning.String()
	}
	if len(order) > 0 {
		calls := make([]map[string]any, 0, len(order))
		for _, index := range order {
			state := tools[index]
			if state.id == "" || state.name == "" {
				return nil, fmt.Errorf("tool call %d is incomplete", index)
			}
			calls = append(calls, map[string]any{"id": state.id, "type": "function", "function": map[string]string{"name": state.name, "arguments": state.arguments}})
		}
		message["tool_calls"] = calls
	}
	if model == "" {
		model = requestedModel
	}
	if responseID == "" && len(metrics) > 0 && metrics[0] != nil {
		responseID = "chatcmpl-" + metrics[0].RequestID
	}
	if responseID == "" {
		responseID = "chatcmpl-unknown"
	}
	if created == 0 {
		created = time.Now().Unix()
	}
	result := map[string]any{"id": responseID, "object": "chat.completion", "created": created, "model": model, "choices": []any{map[string]any{"index": 0, "message": message, "finish_reason": finish}}}
	if len(usage) > 0 {
		result["usage"] = usage
	}
	return json.Marshal(result)
}

func forwardSSE(w http.ResponseWriter, rctx context.Context, reader io.Reader, metrics ...*StreamMetrics) error {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	flusher, ok := w.(http.Flusher)
	if !ok {
		return errors.New("response writer does not support streaming")
	}
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 64*1024), maxSSEFrame)
	frame := make([]byte, 0, 4096)
	dataLines := make([]string, 0, 1)
	terminal, finished := false, false
	emit := func() error {
		if len(frame) == 0 {
			_, err := io.WriteString(w, "\n")
			flusher.Flush()
			return err
		}
		if len(frame) > maxSSEFrame {
			writeSSEError(w, flusher)
			return errSSEFrameTooLarge
		}
		data := strings.Join(dataLines, "\n")
		if data != "" && data != "[DONE]" {
			objects, err := decodeJSONObjects(data)
			if err != nil {
				writeSSEError(w, flusher)
				return fmt.Errorf("%w: %v", errUpstreamSSEMalformed, err)
			}
			out := make([][]byte, 0, len(objects))
			changed := len(objects) > 1
			for _, object := range objects {
				if len(metrics) > 0 && metrics[0] != nil && metrics[0].TTFT == 0 && streamHasOutput(object) {
					metrics[0].TTFT = time.Since(metrics[0].StartedAt)
				}
				if raw := object["usage"]; len(raw) > 0 && string(raw) != "null" && len(metrics) > 0 && metrics[0] != nil {
					metrics[0].Usage = append(metrics[0].Usage[:0], raw...)
				}
				if isUpstreamError(object) {
					writeSSEError(w, flusher)
					return errUpstreamSSEError
				}
				var choices []struct {
					Finish *string `json:"finish_reason"`
				}
				if raw := object["choices"]; len(raw) > 0 && json.Unmarshal(raw, &choices) == nil {
					for _, choice := range choices {
						finished = finished || choice.Finish != nil && *choice.Finish != ""
					}
				}
				encoded, normalized, err := normalizeUpstreamChunk(object, len(objects) > 1)
				if err != nil {
					writeSSEError(w, flusher)
					return err
				}
				changed = changed || normalized
				out = append(out, encoded)
			}
			if changed {
				for _, encoded := range out {
					if _, err := io.WriteString(w, "data: "+string(encoded)+"\n\n"); err != nil {
						return err
					}
					flusher.Flush()
				}
				frame = frame[:0]
				dataLines = dataLines[:0]
				return nil
			}
		}
		if data == "[DONE]" {
			if terminal {
				return nil
			}
			terminal = true
		}
		frame = append(frame, '\n')
		if _, err := w.Write(frame); err != nil {
			return err
		}
		flusher.Flush()
		frame = frame[:0]
		dataLines = dataLines[:0]
		return nil
	}
	for {
		if err := rctx.Err(); err != nil {
			return err
		}
		if !scanner.Scan() {
			break
		}
		line := scanner.Text()
		if len(frame)+len(line)+1 > maxSSEFrame {
			writeSSEError(w, flusher)
			return errSSEFrameTooLarge
		}
		if line == "" {
			if err := emit(); err != nil {
				return err
			}
			if terminal {
				return nil
			}
			continue
		}
		frame = append(frame, line...)
		frame = append(frame, '\n')
		if strings.HasPrefix(line, "data:") {
			dataLines = append(dataLines, strings.TrimSpace(strings.TrimPrefix(line, "data:")))
		}
	}
	if err := scanner.Err(); err != nil {
		if rctx.Err() == nil {
			writeSSEError(w, flusher)
		}
		if errors.Is(err, bufio.ErrTooLong) {
			return errSSEFrameTooLarge
		}
		return err
	}
	if len(frame) > 0 {
		if err := emit(); err != nil {
			return err
		}
	}
	if !terminal && !finished && rctx.Err() == nil {
		writeSSEError(w, flusher)
		return errUpstreamStreamEOF
	}
	if finished && !terminal && rctx.Err() == nil {
		_, err := io.WriteString(w, "data: [DONE]\n\n")
		flusher.Flush()
		return err
	}
	return nil
}

func decodeJSONObjects(data string) ([]map[string]json.RawMessage, error) {
	decoder := json.NewDecoder(strings.NewReader(data))
	out := make([]map[string]json.RawMessage, 0, 1)
	for {
		var object map[string]json.RawMessage
		err := decoder.Decode(&object)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		if object == nil {
			return nil, errors.New("SSE data must contain object")
		}
		out = append(out, object)
	}
	if len(out) == 0 {
		return nil, errors.New("SSE data contains no object")
	}
	return out, nil
}
func sortInts(values []int) {
	for i := 1; i < len(values); i++ {
		for j := i; j > 0 && values[j] < values[j-1]; j-- {
			values[j], values[j-1] = values[j-1], values[j]
		}
	}
}
func isUpstreamError(object map[string]json.RawMessage) bool {
	if raw, ok := object["error"]; ok && string(raw) != "null" && len(raw) > 0 {
		return true
	}
	if _, ok := object["choices"]; ok {
		return false
	}
	var code int
	if json.Unmarshal(object["code"], &code) == nil && code != 0 {
		return true
	}
	return false
}
func streamHasOutput(object map[string]json.RawMessage) bool {
	var choices []struct {
		Delta struct {
			Content   string            `json:"content"`
			Reasoning string            `json:"reasoning_content"`
			ToolCalls []json.RawMessage `json:"tool_calls"`
		} `json:"delta"`
	}
	if json.Unmarshal(object["choices"], &choices) != nil {
		return false
	}
	for _, choice := range choices {
		if choice.Delta.Content != "" || choice.Delta.Reasoning != "" || len(choice.Delta.ToolCalls) > 0 {
			return true
		}
	}
	return false
}
func normalizeUpstreamChunk(object map[string]json.RawMessage, force bool) ([]byte, bool, error) {
	raw, ok := object["choices"]
	if !ok {
		if !force {
			return nil, false, nil
		}
		out, e := json.Marshal(object)
		return out, false, e
	}
	var choices []map[string]json.RawMessage
	if e := json.Unmarshal(raw, &choices); e != nil {
		return nil, false, e
	}
	changed := false
	for _, choice := range choices {
		if raw := choice["finish_reason"]; len(raw) > 0 {
			var finish string
			if json.Unmarshal(raw, &finish) == nil && finish == "" {
				choice["finish_reason"] = json.RawMessage("null")
				changed = true
			}
		}
		if raw := choice["delta"]; len(raw) > 0 {
			var delta map[string]json.RawMessage
			if e := json.Unmarshal(raw, &delta); e != nil {
				return nil, false, e
			}
			for key, value := range delta {
				var anyValue any
				if json.Unmarshal(value, &anyValue) != nil {
					continue
				}
				empty := anyValue == nil
				switch value := anyValue.(type) {
				case string:
					empty = value == ""
				case []any:
					empty = len(value) == 0
				case map[string]any:
					empty = len(value) == 0
				}
				if empty {
					delete(delta, key)
					changed = true
				}
			}
			encoded, e := json.Marshal(delta)
			if e != nil {
				return nil, false, e
			}
			choice["delta"] = encoded
		}
	}
	if !changed && !force {
		return nil, false, nil
	}
	out, e := json.Marshal(object)
	if changed {
		encoded, e2 := json.Marshal(choices)
		if e2 != nil {
			return nil, false, e2
		}
		object["choices"] = encoded
		out, e = json.Marshal(object)
	}
	return out, changed, e
}
func writeSSEError(w http.ResponseWriter, flusher http.Flusher) {
	_, _ = io.WriteString(w, "data: {\"error\":{\"message\":\"upstream stream failed\",\"type\":\"server_error\",\"code\":\"upstream_error\"}}\n\n")
	flusher.Flush()
}
func IsUnsupportedMedia(body []byte) bool {
	var request struct {
		Messages []struct {
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if json.Unmarshal(body, &request) != nil {
		return true
	}
	for _, message := range request.Messages {
		trimmed := bytes.TrimSpace(message.Content)
		if len(trimmed) == 0 || trimmed[0] == '"' || bytes.Equal(trimmed, []byte("null")) {
			continue
		}
		var parts []struct {
			Type     string          `json:"type"`
			ImageURL json.RawMessage `json:"image_url"`
		}
		if json.Unmarshal(trimmed, &parts) != nil {
			return true
		}
		for _, part := range parts {
			switch part.Type {
			case "text":
			case "image_url":
				if !validImageURLPart(part.ImageURL) {
					return true
				}
			default:
				return true
			}
		}
	}
	return false
}

// HasImageInput 检测请求消息中是否包含 image_url 内容块。
func HasImageInput(body []byte) bool {
	var request struct {
		Messages []struct {
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if json.Unmarshal(body, &request) != nil {
		return false
	}
	for _, message := range request.Messages {
		trimmed := bytes.TrimSpace(message.Content)
		if len(trimmed) == 0 || trimmed[0] != '[' {
			continue
		}
		var parts []struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(trimmed, &parts) != nil {
			continue
		}
		for _, part := range parts {
			if part.Type == "image_url" {
				return true
			}
		}
	}
	return false
}

func validImageURLPart(raw json.RawMessage) bool {
	if len(raw) == 0 {
		return false
	}
	var direct string
	if json.Unmarshal(raw, &direct) == nil {
		return validImageURLString(direct)
	}
	var obj struct {
		URL    string `json:"url"`
		Detail string `json:"detail"`
	}
	if json.Unmarshal(raw, &obj) != nil {
		return false
	}
	if obj.Detail != "" && obj.Detail != "auto" && obj.Detail != "low" && obj.Detail != "high" {
		return false
	}
	return validImageURLString(obj.URL)
}

func validImageURLString(raw string) bool {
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
