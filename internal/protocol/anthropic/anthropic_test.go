package anthropic

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/onprs/workbuddy-free/internal/protocol"
)

func TestParseMessagesAndToolResults(t *testing.T) {
	body := []byte(`{"model":"m","max_tokens":321,"stream":true,"system":[{"type":"text","text":"rules"}],"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":[{"type":"text","text":"working"},{"type":"tool_use","id":"a","name":"alpha","input":{"x":1}},{"type":"tool_use","id":"b","name":"beta","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"b","content":"B"},{"type":"tool_result","tool_use_id":"a","content":[{"type":"text","text":"A"}]}]}],"tools":[{"name":"alpha","description":"A","input_schema":{"type":"object"}}],"tool_choice":{"type":"any"},"stop_sequences":["END"]}`)
	got, stream, err := Parse(body)
	if err != nil || !stream {
		t.Fatalf("Parse() stream=%v err=%v", stream, err)
	}
	var out struct {
		Messages []struct {
			Role       string `json:"role"`
			ToolCallID string `json:"tool_call_id"`
			Calls      []struct {
				ID string `json:"id"`
			} `json:"tool_calls"`
		} `json:"messages"`
		ToolChoice string   `json:"tool_choice"`
		Stop       []string `json:"stop"`
	}
	if err := json.Unmarshal(got, &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Messages) != 5 || out.Messages[0].Role != "system" || out.Messages[2].Calls[1].ID != "b" || out.Messages[3].ToolCallID != "b" || out.Messages[4].ToolCallID != "a" || out.ToolChoice != "required" || out.Stop[0] != "END" {
		t.Fatalf("unexpected translation: %s", got)
	}
}

func TestParseAcceptsScalarSamplingAndNullToolChoice(t *testing.T) {
	body := []byte(`{"model":"m","max_tokens":64,"temperature":0.5,"top_p":0.9,"tool_choice":null,"messages":[{"role":"user","content":"hi"}]}`)
	got, stream, err := Parse(body)
	if err != nil || stream {
		t.Fatalf("Parse() stream=%v err=%v", stream, err)
	}
	var out map[string]any
	if err := json.Unmarshal(got, &out); err != nil {
		t.Fatal(err)
	}
	if out["temperature"] != 0.5 || out["top_p"] != 0.9 {
		t.Fatalf("sampling params lost: %s", got)
	}
	if _, exists := out["tool_choice"]; exists {
		t.Fatalf("null tool_choice should be omitted: %s", got)
	}
}

func TestParseRejectsUnsupportedAndHidesDetails(t *testing.T) {
	cases := [][]byte{
		[]byte(`{}`),
		[]byte(`{"model":"m","max_tokens":5,"messages":[{"role":"user","content":[{"type":"image","source":{}}]}]}`),
		[]byte(`{"model":"m","max_tokens":5,"messages":[{"role":"user","content":"x"}],"tool_choice":{"type":"tool"}}`),
		[]byte(`{"model":"m","max_tokens":5,"messages":[{"role":"assistant","content":[{"type":"thinking","thinking":"secret","signature":"s"}]}]}`),
		[]byte(`{"model":"m","max_tokens":5,"messages":[{"role":"user","content":"x"}],"tools":[{"type":"computer_20250124","name":"computer","input_schema":{"type":"object"}}]}`),
	}
	for _, body := range cases {
		if _, _, err := Parse(body); err == nil || err.Error() != parseError {
			t.Fatalf("Parse(%s) error=%v", body, err)
		}
	}
}

func TestCompleteUsesReportedUsage(t *testing.T) {
	var c protocol.Completion
	c.Model = "m"
	c.Choices = append(c.Choices, struct {
		Message      protocol.Message `json:"message"`
		FinishReason string           `json:"finish_reason"`
	}{Message: protocol.Message{Content: "done"}, FinishReason: "stop"})
	c.Usage = json.RawMessage(`{"prompt_tokens":4,"completion_tokens":2}`)
	got, err := Complete(c, "msg_1")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(got)
	var out map[string]any
	_ = json.Unmarshal(b, &out)
	usage := out["usage"].(map[string]any)
	if usage["input_tokens"] != float64(4) || usage["output_tokens"] != float64(2) || out["stop_reason"] != "end_turn" {
		t.Fatalf("unexpected completion: %s", b)
	}
	c.Usage = nil
	got, err = Complete(c, "msg_2")
	if err != nil {
		t.Fatal(err)
	}
	b, _ = json.Marshal(got)
	_ = json.Unmarshal(b, &out)
	if len(out["usage"].(map[string]any)) != 0 {
		t.Fatalf("invented usage: %s", b)
	}
}

func chunk(delta protocol.Message, reason string) protocol.Chunk {
	c := protocol.Chunk{}
	c.Choices = append(c.Choices, struct {
		Index        int              `json:"index"`
		Delta        protocol.Message `json:"delta"`
		FinishReason string           `json:"finish_reason"`
	}{Delta: delta, FinishReason: reason})
	return c
}

func TestStreamInterleavesToolBlocksAndFails(t *testing.T) {
	type event struct {
		name    string
		payload map[string]any
	}
	events := []event{}
	s := NewStream("msg", "m", 1, func(name string, payload any) error {
		b, _ := json.Marshal(payload)
		var p map[string]any
		_ = json.Unmarshal(b, &p)
		events = append(events, event{name, p})
		return nil
	})
	idx0, idx1 := 0, 1
	callAStart := protocol.ToolCall{Index: &idx0, ID: "a", Function: protocol.Function{Name: "alpha", Arguments: `{"x":`}}
	callBStart := protocol.ToolCall{Index: &idx1, ID: "b", Function: protocol.Function{Name: "beta", Arguments: `{}`}}
	callAEnd := protocol.ToolCall{Index: &idx0, Function: protocol.Function{Arguments: `1}`}}
	chunks := []protocol.Chunk{
		chunk(protocol.Message{Content: "text"}, ""),
		chunk(protocol.Message{ToolCalls: []protocol.ToolCall{callAStart}}, ""),
		chunk(protocol.Message{ToolCalls: []protocol.ToolCall{callBStart, callAEnd}}, ""),
		chunk(protocol.Message{}, "tool_calls"),
	}
	chunks[3].Usage = json.RawMessage(`{"completion_tokens":7}`)
	for _, c := range chunks {
		if err := s.Push(c); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Finish(); err != nil {
		t.Fatal(err)
	}
	indices := map[string]float64{}
	starts := 0
	for _, e := range events {
		if e.name == "content_block_start" {
			starts++
			block := e.payload["content_block"].(map[string]any)
			if block["type"] == "tool_use" {
				indices[block["id"].(string)] = e.payload["index"].(float64)
			}
		}
	}
	if starts != 3 || indices["a"] == indices["b"] {
		t.Fatalf("unexpected events: %+v", events)
	}
	jsonDeltas := map[float64]string{}
	for _, e := range events {
		if e.name == "content_block_delta" {
			d := e.payload["delta"].(map[string]any)
			if d["type"] == "input_json_delta" {
				i := e.payload["index"].(float64)
				jsonDeltas[i] += d["partial_json"].(string)
			}
		}
	}
	if jsonDeltas[indices["a"]] != `{"x":1}` || jsonDeltas[indices["b"]] != `{}` {
		t.Fatalf("tool delta mapping lost: %+v", jsonDeltas)
	}
	if events[len(events)-1].name != "message_stop" {
		t.Fatalf("last event=%+v", events[len(events)-1])
	}
	f := NewStream("x", "m", 0, func(name string, _ any) error {
		if name != "message_start" && name != "error" {
			t.Errorf("unexpected event %s", name)
		}
		return nil
	})
	if err := f.Fail("overloaded", "upstream down"); err != nil {
		t.Fatal(err)
	}
	if err := f.Finish(); err != nil {
		t.Fatalf("Finish after terminal Fail should be idempotent: %v", err)
	}
	bad := NewStream("x", "m", 0, func(string, any) error { return errors.New("emit failure") })
	if err := bad.Finish(); err == nil {
		t.Fatal("expected emit error")
	}
}

func TestCompatModeReasoningAndForcedToolChoice(t *testing.T) {
	claudeCodeBody := []byte(`{
		"model": "claude-sonnet",
		"max_tokens": 1024,
		"metadata": {"user_id": "u1"},
		"service_tier": "auto",
		"thinking": {"type": "enabled", "budget_tokens": 2048},
		"system": [{"type": "text", "text": "sys", "cache_control": {"type": "ephemeral"}}],
		"messages": [
			{"role": "user", "content": [{"type": "text", "text": "hi", "cache_control": {"type": "ephemeral"}}]},
			{"role": "assistant", "content": [{"type": "thinking", "thinking": "prior", "signature": "sig-1"}, {"type": "redacted_thinking", "data": "xyz"}, {"type": "text", "text": "ok"}]},
			{"role": "user", "content": [{"type": "tool_result", "tool_use_id": "t1"}]}
		],
		"tools": [{"type": "custom", "name": "lookup", "input_schema": {"type": "object"}, "cache_control": {"type": "ephemeral"}}],
		"tool_choice": {"type": "tool", "name": "lookup"}
	}`)
	// 严格模式下拒绝
	if _, _, err := Parse(claudeCodeBody); err == nil {
		t.Fatal("strict mode should reject metadata/cache_control/thinking")
	}
	// 兼容模式 + 降级强制 tool_choice 通过
	got, _, err := ParseWithOptions(claudeCodeBody, Options{CompatMode: true, DowngradeForcedToolChoice: true})
	if err != nil {
		t.Fatalf("compat ParseWithOptions failed: %v", err)
	}
	var translated map[string]any
	if err := json.Unmarshal(got, &translated); err != nil {
		t.Fatal(err)
	}
	if translated["tool_choice"] != "required" {
		t.Fatalf("expected forced tool_choice downgraded to required, got %#v", translated["tool_choice"])
	}
	// 语义破坏项在兼容模式下仍拒绝
	for _, bad := range [][]byte{
		[]byte(`{"model":"m","max_tokens":16,"messages":[{"role":"user","content":[{"type":"image","source":{}}]}]}`),
		[]byte(`{"model":"m","max_tokens":16,"messages":[{"role":"user","content":[{"type":"document","source":{"type":"base64","media_type":"application/pdf","data":"AAAA"}}]}]}`),
		[]byte(`{"model":"m","max_tokens":16,"messages":[{"role":"user","content":"hi"}],"tools":[{"type":"computer_20250124","name":"computer","input_schema":{"type":"object"}}]}`),
	} {
		if _, _, err := ParseWithOptions(bad, Options{CompatMode: true}); err == nil {
			t.Fatalf("compat mode unexpectedly accepted semantic-breaking payload: %s", bad)
		}
	}

	// 合法图片块（base64 与 url）在严格与兼容模式下均正确转译为 OpenAI image_url
	imgReq := []byte(`{"model":"m","max_tokens":64,"messages":[{"role":"user","content":[{"type":"text","text":"describe"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"iVBORw0KGgo="}},{"type":"image","source":{"type":"url","url":"https://example.com/pic.jpg"}}]}]}`)
	imgChat, _, err := Parse(imgReq)
	if err != nil {
		t.Fatalf("valid Anthropic image request rejected: %v", err)
	}
	if !strings.Contains(string(imgChat), `"type":"image_url"`) || !strings.Contains(string(imgChat), `"data:image/png;base64,iVBORw0KGgo="`) || !strings.Contains(string(imgChat), `"https://example.com/pic.jpg"`) {
		t.Fatalf("unexpected Anthropic image translation: %s", imgChat)
	}
	if UnsupportedBetaHeader([]string{"prompt-caching-2024-07-31, claude-code-20250219, interleaved-thinking-2025-05-14"}) {
		t.Fatal("safe hint betas should be ignored in compat mode")
	}
	if !UnsupportedBetaHeader([]string{"prompt-caching-2024-07-31, computer-use-2025-01-24"}) {
		t.Fatal("computer-use beta should still be rejected")
	}

	// 非流式思考内容映射
	var comp protocol.Completion
	comp.Model = "m"
	comp.Choices = append(comp.Choices, struct {
		Message      protocol.Message `json:"message"`
		FinishReason string           `json:"finish_reason"`
	}{Message: protocol.Message{Reasoning: "step by step", Content: "final"}, FinishReason: "stop"})
	strictVal, err := Complete(comp, "msg_s")
	if err != nil {
		t.Fatal(err)
	}
	strictResp, _ := json.Marshal(strictVal)
	if strings.Contains(string(strictResp), `"thinking"`) {
		t.Fatalf("strict Complete should omit reasoning: %s", strictResp)
	}
	reasonVal, err := CompleteWithOptions(comp, "msg_r", Options{IncludeReasoning: true})
	if err != nil {
		t.Fatal(err)
	}
	reasonResp, _ := json.Marshal(reasonVal)
	if !strings.Contains(string(reasonResp), `"type":"thinking"`) || !strings.Contains(string(reasonResp), `"step by step"`) || strings.Contains(string(reasonResp), `"signature"`) {
		t.Fatalf("reasoning Complete unexpected: %s", reasonResp)
	}

	// 流式思考内容映射：thinking 块先开先闭，随后再开 text 块
	var names []string
	var deltaTypes []string
	st := NewStreamWithOptions("msg_st", "m", 1, func(name string, payload any) error {
		names = append(names, name)
		b, _ := json.Marshal(payload)
		var obj map[string]any
		_ = json.Unmarshal(b, &obj)
		if name == "content_block_delta" {
			deltaTypes = append(deltaTypes, obj["delta"].(map[string]any)["type"].(string))
		}
		return nil
	}, Options{IncludeReasoning: true})
	_ = st.Push(chunk(protocol.Message{Reasoning: "hmm"}, ""))
	_ = st.Push(chunk(protocol.Message{Content: "ans"}, "stop"))
	if err := st.Finish(); err != nil {
		t.Fatal(err)
	}
	if len(deltaTypes) != 2 || deltaTypes[0] != "thinking_delta" || deltaTypes[1] != "text_delta" {
		t.Fatalf("unexpected stream delta types: %v (events=%v)", deltaTypes, names)
	}
}

func TestSingleToolResultDoesNotEmitTrailingEmptyUserAndStreamClosesTextBeforeTool(t *testing.T) {
	body := []byte(`{"model":"m","max_tokens":64,"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"ping","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"pong"}]}]}`)
	got, _, err := Parse(body)
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}
	var parsed struct {
		Messages []struct {
			Role       string `json:"role"`
			ToolCallID string `json:"tool_call_id"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(got, &parsed); err != nil {
		t.Fatal(err)
	}
	if len(parsed.Messages) != 3 || parsed.Messages[2].Role != "tool" || parsed.Messages[2].ToolCallID != "t1" {
		t.Fatalf("expected 3 messages without trailing empty user message, got %s", got)
	}

	// 流式输出 text 后紧接 tool_use，应先发 index=0 的 content_block_stop 再发 index=1 的 content_block_start
	var trace []string
	idx0 := 0
	st := NewStream("msg_seq", "m", 1, func(name string, payload any) error {
		b, _ := json.Marshal(payload)
		var obj map[string]any
		_ = json.Unmarshal(b, &obj)
		if name == "content_block_start" || name == "content_block_stop" {
			trace = append(trace, name+":"+string(rune('0'+int(obj["index"].(float64)))))
		}
		return nil
	})
	_ = st.Push(chunk(protocol.Message{Content: "checking"}, ""))
	_ = st.Push(chunk(protocol.Message{ToolCalls: []protocol.ToolCall{{Index: &idx0, ID: "c1", Function: protocol.Function{Name: "lookup", Arguments: `{}`}}}}, "tool_calls"))
	if err := st.Finish(); err != nil {
		t.Fatal(err)
	}
	want := []string{"content_block_start:0", "content_block_stop:0", "content_block_start:1", "content_block_stop:1"}
	if strings.Join(trace, ",") != strings.Join(want, ",") {
		t.Fatalf("block lifecycle order = %v, want %v", trace, want)
	}
}
