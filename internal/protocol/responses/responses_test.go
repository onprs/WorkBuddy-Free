package responses

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/onprs/workbuddy-free/internal/protocol"
)

func TestParseResponsesInputToolsAndOptions(t *testing.T) {
	body := []byte(`{"model":"m","instructions":"rules","input":[{"type":"message","role":"developer","content":"dev"},{"type":"message","role":"user","content":[{"type":"input_text","text":"hello"}]},{"type":"function_call","call_id":"call-1","name":"lookup","arguments":"{\"q\":\"x\"}"},{"type":"function_call_output","call_id":"call-1","output":"found"}],"tools":[{"type":"function","name":"lookup","description":"find","parameters":{"type":"object"}}],"tool_choice":"required","max_output_tokens":64,"reasoning":{"effort":"medium"},"stream":true}`)
	got, stream, err := Parse(body)
	if err != nil || !stream {
		t.Fatalf("Parse() stream=%v err=%v", stream, err)
	}
	var out struct {
		Model    string `json:"model"`
		Messages []struct {
			Role       string `json:"role"`
			Content    string `json:"content"`
			ToolCallID string `json:"tool_call_id"`
			ToolCalls  []struct {
				ID       string `json:"id"`
				Type     string `json:"type"`
				Function struct {
					Name string `json:"name"`
					Args string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"messages"`
		ToolChoice string `json:"tool_choice"`
		MaxTokens  int    `json:"max_tokens"`
		Effort     string `json:"reasoning_effort"`
	}
	if err := json.Unmarshal(got, &out); err != nil {
		t.Fatal(err)
	}
	if out.Model != "m" || out.ToolChoice != "required" || out.MaxTokens != 64 || out.Effort != "medium" || len(out.Messages) != 5 {
		t.Fatalf("unexpected translation: %s", got)
	}
	if out.Messages[0].Role != "system" || out.Messages[1].Role != "developer" || out.Messages[2].Content != "hello" || out.Messages[3].ToolCalls[0].ID != "call-1" || out.Messages[4].Role != "tool" || out.Messages[4].ToolCallID != "call-1" || out.Messages[4].Content != "found" {
		t.Fatalf("unexpected messages: %s", got)
	}
}

func TestParseMergesParallelFunctionCallsAndAcceptsNullOptionals(t *testing.T) {
	body := []byte(`{
		"model": "m",
		"store": null,
		"tools": null,
		"tool_choice": null,
		"reasoning": {"effort": "max"},
		"input": [
			{"type": "message", "role": "user", "content": "run both"},
			{"type": "function_call", "call_id": "c1", "name": "alpha", "arguments": "{\"x\":1}"},
			{"type": "function_call", "call_id": "c2", "name": "beta", "arguments": "{}"},
			{"type": "function_call_output", "call_id": "c1", "output": "ok1"},
			{"type": "function_call_output", "call_id": "c2", "output": "ok2"}
		]
	}`)
	got, stream, err := Parse(body)
	if err != nil || stream {
		t.Fatalf("Parse() stream=%v err=%v", stream, err)
	}
	var out struct {
		Effort   string `json:"reasoning_effort"`
		Messages []struct {
			Role       string `json:"role"`
			ToolCallID string `json:"tool_call_id"`
			ToolCalls  []struct {
				ID string `json:"id"`
			} `json:"tool_calls"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(got, &out); err != nil {
		t.Fatal(err)
	}
	if out.Effort != "max" || len(out.Messages) != 4 || out.Messages[1].Role != "assistant" || len(out.Messages[1].ToolCalls) != 2 || out.Messages[1].ToolCalls[0].ID != "c1" || out.Messages[1].ToolCalls[1].ID != "c2" {
		t.Fatalf("parallel function calls were not merged into one assistant message: %s", got)
	}
}

func TestParseRejectsUnsupportedAndDoesNotEchoInput(t *testing.T) {
	cases := []string{
		`{"model":"m","input":"secret","store":true}`,
		`{"model":"m","input":"secret","background":false}`,
		`{"model":"m","input":"secret","previous_response_id":"secret"}`,
		`{"model":"m","input":"secret","tool_choice":{"type":"function","name":"f"}}`,
		`{"model":"m","input":"secret","reasoning":{"effort":"xhigh"}}`,
		`{"model":"m","input":[{"type":"message","role":"user","content":[{"type":"input_image","image_url":"secret"}]}]}`,
		`{"model":"m","input":"secret"} {}`,
	}
	for _, body := range cases {
		_, _, err := Parse([]byte(body))
		if err == nil || err.Error() == body || contains(err.Error(), "secret") {
			t.Fatalf("Parse(%s) err=%v", body, err)
		}
	}
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}

func TestCompleteResponseAndUsage(t *testing.T) {
	var completion protocol.Completion
	completion.ID, completion.Model, completion.Created = "upstream", "m", 123
	completion.Choices = append(completion.Choices, struct {
		Message      protocol.Message `json:"message"`
		FinishReason string           `json:"finish_reason"`
	}{Message: protocol.Message{Content: "answer", ToolCalls: []protocol.ToolCall{{ID: "call-1", Type: "function", Function: protocol.Function{Name: "lookup", Arguments: `{"q":1}`}}}}, FinishReason: "length"})
	got, err := Complete(completion, "resp-1")
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.Unmarshal(encoded, &out); err != nil {
		t.Fatal(err)
	}
	items := out["output"].([]any)
	if out["id"] != "resp-1" || out["object"] != "response" || out["status"] != "incomplete" || out["output_text"] != "answer" || out["incomplete_details"].(map[string]any)["reason"] != "max_output_tokens" || len(items) != 2 {
		t.Fatalf("unexpected response: %s", encoded)
	}
	call := items[0].(map[string]any)
	if call["type"] != "function_call" || call["arguments"] != `{"q":1}` {
		t.Fatalf("unexpected function output: %s", encoded)
	}
	if _, exists := out["usage"]; exists {
		t.Fatalf("invented usage: %s", encoded)
	}
	completion.Usage = json.RawMessage(`{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}`)
	got, err = Complete(completion, "resp-1")
	if err != nil {
		t.Fatal(err)
	}
	encoded, _ = json.Marshal(got)
	if err := json.Unmarshal(encoded, &out); err != nil {
		t.Fatal(err)
	}
	if out["usage"].(map[string]any)["input_tokens"] != float64(3) {
		t.Fatalf("missing reported usage: %s", encoded)
	}
}

func TestStreamEventsAndInterleavedCalls(t *testing.T) {
	type event struct {
		name    string
		payload any
	}
	var events []event
	stream := NewStream("resp-1", "m", 123, func(name string, payload any) error {
		events = append(events, event{name, payload})
		return nil
	})
	first := map[string]any{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"content": "hi", "tool_calls": []any{
		map[string]any{"index": 1, "id": "c1", "type": "function", "function": map[string]any{"name": "two", "arguments": `{"a"`}},
		map[string]any{"index": 0, "id": "c0", "type": "function", "function": map[string]any{"name": "one", "arguments": `{"b"`}},
	}}}}}
	firstJSON, err := json.Marshal(first)
	if err != nil {
		t.Fatal(err)
	}
	var chunk protocol.Chunk
	if err := json.Unmarshal(firstJSON, &chunk); err != nil {
		t.Fatal(err)
	}
	if err := stream.Push(chunk); err != nil {
		t.Fatal(err)
	}
	second := map[string]any{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"tool_calls": []any{
		map[string]any{"index": 0, "function": map[string]any{"arguments": `:2}`}},
		map[string]any{"index": 1, "function": map[string]any{"arguments": `:1}`}},
	}}}}}
	secondJSON, err := json.Marshal(second)
	if err != nil {
		t.Fatal(err)
	}
	chunk = protocol.Chunk{}
	if err := json.Unmarshal(secondJSON, &chunk); err != nil {
		t.Fatal(err)
	}
	if err := stream.Push(chunk); err != nil {
		t.Fatal(err)
	}
	if err := stream.Finish(); err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range events {
		names = append(names, e.name)
	}
	want := []string{"response.created", "response.in_progress", "response.output_item.added", "response.content_part.added", "response.output_text.delta", "response.output_item.added", "response.function_call_arguments.delta", "response.output_item.added", "response.function_call_arguments.delta", "response.function_call_arguments.delta", "response.function_call_arguments.delta", "response.output_text.done", "response.content_part.done", "response.output_item.done", "response.function_call_arguments.done", "response.output_item.done", "response.function_call_arguments.done", "response.output_item.done", "response.completed"}
	if !reflect.DeepEqual(names, want) {
		t.Fatalf("events: %v", names)
	}
	if events[len(events)-1].name != "response.completed" {
		t.Fatal("stream did not complete")
	}
}

func TestStreamLengthEndsAsIncomplete(t *testing.T) {
	var names []string
	stream := NewStream("resp-1", "m", 1, func(name string, payload any) error { names = append(names, name); return nil })
	var chunk protocol.Chunk
	if err := json.Unmarshal([]byte(`{"choices":[{"index":0,"delta":{"content":"part"},"finish_reason":"length"}]}`), &chunk); err != nil { t.Fatal(err) }
	if err := stream.Push(chunk); err != nil { t.Fatal(err) }
	if err := stream.Finish(); err != nil { t.Fatal(err) }
	if names[len(names)-1] != "response.incomplete" { t.Fatalf("terminal event=%s", names[len(names)-1]) }
}

func TestStreamFailDoesNotInventUsage(t *testing.T) {
	var names []string
	stream := NewStream("resp-1", "m", 1, func(name string, payload any) error { names = append(names, name); return nil })
	if err := stream.Fail("bad", "failed"); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(names, []string{"response.created", "response.in_progress", "response.failed"}) {
		t.Fatalf("events: %v", names)
	}
	if err := stream.Push(protocol.Chunk{}); err == nil {
		t.Fatal("push after terminal stream should fail")
	}
}

func TestCompatModeReasoningOutputAndForcedToolChoice(t *testing.T) {
	codexBody := []byte(`{
		"model": "gpt-5",
		"temperature": 0.3,
		"top_p": 0.9,
		"metadata": {"app": "codex-cli"},
		"user": "u1",
		"service_tier": "default",
		"prompt_cache_key": "k-1",
		"background": false,
		"include": ["reasoning.encrypted_content"],
		"text": {"verbosity": "medium", "format": {"type": "text"}},
		"reasoning": {"effort": "xhigh", "summary": "auto"},
		"input": [
			{"type": "message", "role": "user", "content": "hi"},
			{"type": "reasoning", "id": "rs_1", "summary": [{"type": "summary_text", "text": "prev"}]},
			{"type": "message", "role": "assistant", "content": [{"type": "output_text", "text": "hello"}]}
		],
		"tools": [{"type": "function", "name": "lookup", "parameters": {"type": "object"}}],
		"tool_choice": {"type": "function", "name": "lookup"}
	}`)
	if _, _, err := Parse(codexBody); err == nil {
		t.Fatal("strict Responses Parse should reject compat fields")
	}
	got, _, err := ParseWithOptions(codexBody, Options{CompatMode: true, DowngradeForcedToolChoice: true})
	if err != nil {
		t.Fatalf("compat Responses ParseWithOptions failed: %v", err)
	}
	var translated map[string]any
	if err := json.Unmarshal(got, &translated); err != nil {
		t.Fatal(err)
	}
	if translated["temperature"] != 0.3 || translated["top_p"] != 0.9 || translated["reasoning_effort"] != "max" || translated["tool_choice"] != "required" {
		t.Fatalf("unexpected compat translation: %s", got)
	}

	// 语义破坏项在兼容模式下仍拒绝
	for _, bad := range []string{
		`{"model":"m","input":"hi","store":true}`,
		`{"model":"m","input":"hi","background":true}`,
		`{"model":"m","input":"hi","previous_response_id":"resp_prev"}`,
		`{"model":"m","input":"hi","text":{"format":{"type":"json_schema"}}}`,
		`{"model":"m","input":[{"type":"message","role":"user","content":[{"type":"input_image","image_url":"x"}]}]}`,
		`{"model":"m","input":[{"type":"message","role":"user","content":[{"type":"input_file","file_id":"f1"}]}]}`,
	} {
		if _, _, err := ParseWithOptions([]byte(bad), Options{CompatMode: true}); err == nil {
			t.Fatalf("compat mode accepted unsupported semantic feature: %s", bad)
		}
	}

	// 合法 input_image（base64 与 HTTPS URL）正确转译为 image_url
	imgReq := []byte(`{"model":"m","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"what color?"},{"type":"input_image","image_url":"data:image/png;base64,iVBORw0KGgo=","detail":"low"},{"type":"input_image","image_url":"https://example.com/a.png"}]}]}`)
	imgChat, _, err := Parse(imgReq)
	if err != nil {
		t.Fatalf("valid Responses input_image rejected: %v", err)
	}
	if !contains(string(imgChat), `"type":"image_url"`) || !contains(string(imgChat), `"data:image/png;base64,iVBORw0KGgo="`) || !contains(string(imgChat), `"detail":"low"`) || !contains(string(imgChat), `"https://example.com/a.png"`) {
		t.Fatalf("unexpected Responses image translation: %s", imgChat)
	}

	// 非流式 reasoning item 透传
	var comp protocol.Completion
	comp.Model = "m"
	comp.Choices = append(comp.Choices, struct {
		Message      protocol.Message `json:"message"`
		FinishReason string           `json:"finish_reason"`
	}{Message: protocol.Message{Reasoning: "thinking text", Content: "final answer"}, FinishReason: "stop"})
	rawResp, err := CompleteWithOptions(comp, "resp_r", Options{IncludeReasoning: true})
	if err != nil {
		t.Fatal(err)
	}
	encoded, _ := json.Marshal(rawResp)
	var out struct {
		Output []map[string]any `json:"output"`
	}
	_ = json.Unmarshal(encoded, &out)
	if len(out.Output) != 2 || out.Output[0]["type"] != "reasoning" || out.Output[1]["type"] != "message" {
		t.Fatalf("expected reasoning item before message: %s", encoded)
	}

	// 流式 reasoning summary 事件序列
	var events []string
	st := NewStreamWithOptions("resp_sr", "m", 1, func(name string, payload any) error {
		events = append(events, name)
		return nil
	}, Options{IncludeReasoning: true})
	var c1, c2 protocol.Chunk
	_ = json.Unmarshal([]byte(`{"choices":[{"index":0,"delta":{"reasoning_content":"thought"}}]}`), &c1)
	_ = json.Unmarshal([]byte(`{"choices":[{"index":0,"delta":{"content":"ans"},"finish_reason":"stop"}]}`), &c2)
	if err := st.Push(c1); err != nil {
		t.Fatal(err)
	}
	if err := st.Push(c2); err != nil {
		t.Fatal(err)
	}
	if err := st.Finish(); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"response.created", "response.in_progress",
		"response.output_item.added", "response.reasoning_summary_part.added", "response.reasoning_summary_text.delta",
		"response.reasoning_summary_text.done", "response.reasoning_summary_part.done", "response.output_item.done",
		"response.output_item.added", "response.content_part.added", "response.output_text.delta",
		"response.output_text.done", "response.content_part.done", "response.output_item.done",
		"response.completed",
	}
	if !reflect.DeepEqual(events, want) {
		t.Fatalf("reasoning stream events = %v, want %v", events, want)
	}
}

func TestCompleteEmitsRefusalWhenContentEmpty(t *testing.T) {
	var comp protocol.Completion
	comp.Model = "m"
	comp.Choices = append(comp.Choices, struct {
		Message      protocol.Message `json:"message"`
		FinishReason string           `json:"finish_reason"`
	}{Message: protocol.Message{Refusal: "cannot comply"}, FinishReason: "stop"})
	raw, err := Complete(comp, "resp_refuse")
	if err != nil {
		t.Fatal(err)
	}
	encoded, _ := json.Marshal(raw)
	if !strings.Contains(string(encoded), `"type":"refusal"`) || !strings.Contains(string(encoded), `"cannot comply"`) {
		t.Fatalf("expected refusal content block, got %s", encoded)
	}
}
