package gate

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/onprs/workbuddy-free/internal/credential"
	"github.com/onprs/workbuddy-free/internal/provider"
	"github.com/onprs/workbuddy-free/internal/store"
)

func TestAggregateToolCallFragmentsUsageAndReasoning(t *testing.T) {
	stream := strings.Join([]string{
		`data: {"id":"chatcmpl-1","model":"m","created":3,"choices":[{"index":0,"delta":{"reasoning_content":"think","tool_calls":[{"index":1,"id":"call-1","type":"function","function":{"name":"search","arguments":"{\"q\":"}},{"index":0,"id":"call-0","type":"function","function":{"name":"read","arguments":"{\"path\":"}}]},"finish_reason":null}]}`,
		"",
		`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"function":{"arguments":"\"x\"}"}},{"index":0,"function":{"arguments":"\"a\"}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":4,"completion_tokens":2,"total_tokens":6}}`,
		"",
		`data: [DONE]`,
		"",
	}, "\n")
	body, err := aggregateSSE(strings.NewReader(stream), "m")
	if err != nil {
		t.Fatal(err)
	}
	var result struct {
		Choices []struct {
			Finish  string `json:"finish_reason"`
			Message struct {
				Reasoning string `json:"reasoning_content"`
				ToolCalls []struct {
					ID       string `json:"id"`
					Function struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"message"`
		} `json:"choices"`
		Usage struct {
			Total int `json:"total_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(body, &result); err != nil {
		t.Fatal(err)
	}
	if result.Choices[0].Finish != "tool_calls" || result.Choices[0].Message.Reasoning != "think" || result.Usage.Total != 6 {
		t.Fatalf("unexpected aggregate: %s", body)
	}
	calls := result.Choices[0].Message.ToolCalls
	if len(calls) != 2 || calls[0].ID != "call-0" || calls[0].Function.Name != "read" || calls[0].Function.Arguments != `{"path":"a"}` || calls[1].ID != "call-1" || calls[1].Function.Name != "search" || calls[1].Function.Arguments != `{"q":"x"}` {
		t.Fatalf("parallel tool call fragments lost: %#v", calls)
	}
}

func TestAggregateSplitsConcatenatedAndMultilineEvents(t *testing.T) {
	stream := `data: {"id":"chatcmpl-1","choices":[{"index":0,"delta":{"content":"hello"},"finish_reason":null}]}{"choices":[{"index":0,"delta":{"content":""},"finish_reason":null}]}` + "\n\n" +
		`data: {"choices":[` + "\n" + `data: {"index":0,"delta":{},"finish_reason":"stop"}]}` + "\n\n" + "data: [DONE]\n\n"
	body, err := aggregateSSE(strings.NewReader(stream), "m")
	if err != nil {
		t.Fatal(err)
	}
	var result map[string]any
	if err := json.Unmarshal(body, &result); err != nil {
		t.Fatal(err)
	}
	message := result["choices"].([]any)[0].(map[string]any)["message"].(map[string]any)
	if message["content"] != "hello" {
		t.Fatalf("content = %#v", message["content"])
	}
}

func TestForwardSSESeparatesConcatenatedObjectsAndClosesFrame(t *testing.T) {
	writer := &testFlushWriter{header: make(http.Header)}
	stream := `data: {"choices":[{"delta":{"content":"a"}}]}{"choices":[{"delta":{"content":"b"},"finish_reason":"stop"}]}` + "\n\n" + "data: [DONE]\n\n"
	if err := forwardSSE(writer, context.Background(), strings.NewReader(stream)); err != nil {
		t.Fatal(err)
	}
	if strings.Count(writer.body.String(), "data: {") != 2 || !strings.Contains(writer.body.String(), "data: [DONE]\n\n") {
		t.Fatalf("SSE frames were not separated/terminated: %s", writer.body.String())
	}
}

func TestForwardSSECancellationStopsReading(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	writer := &testFlushWriter{header: make(http.Header)}
	reader := &countingReader{}
	err := forwardSSE(writer, ctx, reader)
	if err == nil || reader.reads != 0 {
		t.Fatalf("err=%v reads=%d", err, reader.reads)
	}
}

type countingReader struct{ reads int }

func (r *countingReader) Read([]byte) (int, error) { r.reads++; return 0, io.EOF }

func TestAggregateRejectsMissingDoneAndUpstreamError(t *testing.T) {
	cases := []string{
		`data: {"choices":[{"delta":{"content":"partial"},"finish_reason":"stop"}]}`,
		`data: {"error":{"message":"failure"}}` + "\n\ndata: [DONE]",
	}
	for _, stream := range cases {
		if _, err := aggregateSSE(strings.NewReader(stream), "m"); err == nil {
			t.Fatalf("stream accepted: %s", stream)
		}
	}
}

func TestRefreshCoalescesConcurrentRequests(t *testing.T) {
	var calls atomic.Int32
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		<-time.After(25 * time.Millisecond)
		_, _ = io.WriteString(w, `{"code":0,"data":{"accessToken":"new-token","refreshToken":"next-refresh","expiresIn":600}}`)
	}))
	defer upstream.Close()
	db, err := store.Open(t.TempDir()+"/gateway.db", []byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	account := credential.Credential{ID: "cn:concurrent", Region: "cn", UID: "concurrent", AccessToken: "old-token", RefreshToken: "old-refresh", Enabled: true}
	if err := db.SaveAccount(account); err != nil {
		t.Fatal(err)
	}
	client := provider.New(time.Second)
	client.HTTP = upstream.Client()
	client.Bases["cn"] = upstream.URL
	gateway := New(db, client, nil)
	const requests = 8
	var wait sync.WaitGroup
	refreshErrors := make(chan error, requests)
	for range requests {
		wait.Add(1)
		go func() {
			defer wait.Done()
			refreshed, err := gateway.refresh(context.Background(), account)
			if err == nil && refreshed.AccessToken != "new-token" {
				err = errors.New("stale access token returned")
			}
			refreshErrors <- err
		}()
	}
	wait.Wait()
	close(refreshErrors)
	for err := range refreshErrors {
		if err != nil {
			t.Fatal(err)
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("refresh calls = %d, want 1", calls.Load())
	}
	refreshed, err := gateway.refresh(context.Background(), account)
	if err != nil || refreshed.AccessToken != "new-token" || calls.Load() != 1 {
		t.Fatalf("late caller did not reuse completed refresh: %#v, calls=%d, err=%v", refreshed, calls.Load(), err)
	}
}

func TestExpiredModelCatalogCredentialIsRefreshed(t *testing.T) {
	var modelRequests, refreshRequests atomic.Int32
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v2/plugin/auth/token/refresh":
			refreshRequests.Add(1)
			_, _ = io.WriteString(w, `{"code":0,"data":{"accessToken":"fresh-access","refreshToken":"fresh-refresh","expiresIn":600}}`)
		case "/v3/config":
			modelRequests.Add(1)
			if r.Header.Get("Authorization") != "Bearer fresh-access" {
				t.Errorf("model catalog used stale credential")
			}
			_, _ = io.WriteString(w, `{"code":0,"data":{"models":[{"id":"fresh-model"}]}}`)
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
		}
	}))
	defer upstream.Close()
	db, err := store.Open(t.TempDir()+"/gateway.db", []byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	account := credential.Credential{ID: "cn:models", Region: "cn", UID: "models", AccessToken: "stale-access", RefreshToken: "old-refresh", ExpiresAt: time.Now().Add(-time.Minute).Unix(), Enabled: true}
	if err := db.SaveAccount(account); err != nil {
		t.Fatal(err)
	}
	client := provider.New(time.Second)
	client.HTTP = upstream.Client()
	client.Bases["cn"] = upstream.URL
	models, stale, err := New(db, client, nil).Models(context.Background())
	if err != nil || stale || len(models) != 1 || models[0].ID != "fresh-model" || refreshRequests.Load() != 1 || modelRequests.Load() != 1 {
		t.Fatalf("models=%#v stale=%t refresh=%d catalog=%d err=%v", models, stale, refreshRequests.Load(), modelRequests.Load(), err)
	}
}

func TestCanceledRequestDoesNotCancelSharedRefresh(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		close(started)
		<-release
		_, _ = io.WriteString(w, `{"code":0,"data":{"accessToken":"shared-token","refreshToken":"next-refresh","expiresIn":600}}`)
	}))
	defer upstream.Close()
	db, err := store.Open(t.TempDir()+"/gateway.db", []byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	account := credential.Credential{ID: "cn:cancel", Region: "cn", UID: "cancel", AccessToken: "old", RefreshToken: "refresh", Enabled: true}
	if err := db.SaveAccount(account); err != nil {
		t.Fatal(err)
	}
	client := provider.New(time.Second)
	client.HTTP = upstream.Client()
	client.Bases["cn"] = upstream.URL
	gateway := New(db, client, nil)
	callerCtx, cancelCaller := context.WithCancel(context.Background())
	first := make(chan error, 1)
	go func() { _, refreshErr := gateway.refresh(callerCtx, account); first <- refreshErr }()
	<-started
	second := make(chan error, 1)
	go func() { _, refreshErr := gateway.refresh(context.Background(), account); second <- refreshErr }()
	cancelCaller()
	close(release)
	if err := <-first; err != nil {
		t.Fatal(err)
	}
	if err := <-second; err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 1 {
		t.Fatalf("refresh calls = %d", calls.Load())
	}
}

func TestForwardSSENormalizesEmptyDeltaFields(t *testing.T) {
	writer := &testFlushWriter{header: make(http.Header)}
	stream := `data: {"choices":[{"delta":{"content":"","tool_calls":[],"function_call":null,"role":""},"finish_reason":""}]}` + "\n\n" + `data: [DONE]` + "\n\n"
	if err := forwardSSE(writer, context.Background(), strings.NewReader(stream)); err != nil {
		t.Fatal(err)
	}
	body := writer.body.String()
	if !strings.Contains(body, `"finish_reason":null`) || strings.Contains(body, `"tool_calls":[]`) || strings.Contains(body, `"function_call":null`) || strings.Contains(body, `"content":""`) {
		t.Fatalf("empty fields not normalized: %s", body)
	}
}

func TestForwardSSEAppendsSingleDoneWhenUpstreamOmitsIt(t *testing.T) {
	writer := &testFlushWriter{header: make(http.Header)}
	stream := `data: {"choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}]}` + "\n\n"
	if err := forwardSSE(writer, context.Background(), strings.NewReader(stream)); err != nil {
		t.Fatal(err)
	}
	if strings.Count(writer.body.String(), "data: [DONE]") != 1 || !strings.HasSuffix(writer.body.String(), "data: [DONE]\n\n") {
		t.Fatalf("final SSE terminator missing or duplicated: %q", writer.body.String())
	}
}

func TestForwardSSEStopsOnMalformedJSON(t *testing.T) {
	writer := &testFlushWriter{header: make(http.Header)}
	stream := "data: {not valid JSON}\n\n" + `data: {"choices":[{"delta":{},"finish_reason":"stop"}]}` + "\n\n" + `data: [DONE]` + "\n\n"
	if err := forwardSSE(writer, context.Background(), strings.NewReader(stream)); err == nil {
		t.Fatal("malformed upstream event was accepted")
	}
	if strings.Contains(writer.body.String(), "data: [DONE]") || !strings.Contains(writer.body.String(), "upstream_error") {
		t.Fatalf("malformed stream ended as success: %s", writer.body.String())
	}
}

func TestForwardSSEReportsOversizeFrame(t *testing.T) {
	writer := &testFlushWriter{header: make(http.Header)}
	stream := "data: " + strings.Repeat("x", maxSSEFrame) + "\n\n"
	if err := forwardSSE(writer, context.Background(), strings.NewReader(stream)); err == nil {
		t.Fatal("oversize SSE event was accepted")
	}
	if !strings.Contains(writer.body.String(), "upstream_error") {
		t.Fatalf("missing SSE error event: %q", writer.body.String())
	}
}

func TestForwardSSEReportsErrorWithoutDone(t *testing.T) {
	writer := &testFlushWriter{header: make(http.Header)}
	err := forwardSSE(writer, context.Background(), strings.NewReader("data: {\"error\":{\"message\":\"bad\"}}\n\n"))
	if err == nil || strings.Contains(writer.body.String(), "[DONE]") || !strings.Contains(writer.body.String(), "upstream_error") {
		t.Fatalf("forward result err=%v body=%s", err, writer.body.String())
	}
}

type testFlushWriter struct {
	header  http.Header
	status  int
	body    strings.Builder
	flushes int
}

func (w *testFlushWriter) Header() http.Header            { return w.header }
func (w *testFlushWriter) WriteHeader(status int)         { w.status = status }
func (w *testFlushWriter) Write(data []byte) (int, error) { return w.body.Write(data) }
func (w *testFlushWriter) Flush()                         { w.flushes++ }

func TestIsUnsupportedMediaAllowsImagesAndRejectsAudioOrInvalidURL(t *testing.T) {
	allowed := []string{
		`{"model":"m","messages":[{"role":"user","content":"plain"}]}`,
		`{"model":"m","messages":[{"role":"user","content":[{"type":"text","text":"look"},{"type":"image_url","image_url":{"url":"data:image/png;base64,iVBORw0KGgo=","detail":"low"}}]}]}`,
		`{"model":"m","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://example.com/pic.png","detail":"high"}}]}]}`,
		`{"model":"m","messages":[{"role":"user","content":[{"type":"image_url","image_url":"data:image/jpeg;base64,/9j/"}]}]}`,
	}
	for _, body := range allowed {
		if IsUnsupportedMedia([]byte(body)) {
			t.Fatalf("expected allowed media payload to pass: %s", body)
		}
	}
	if HasImageInput([]byte(allowed[0])) || !HasImageInput([]byte(allowed[1])) {
		t.Fatal("HasImageInput detection mismatch")
	}

	rejected := []string{
		`{"model":"m","messages":[{"role":"user","content":[{"type":"input_audio","input_audio":{"data":"AAAA","format":"wav"}}]}]}`,
		`{"model":"m","messages":[{"role":"user","content":[{"type":"file","file":{"file_id":"f1"}}]}]}`,
		`{"model":"m","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:text/plain;base64,aGk="}}]}]}`,
		`{"model":"m","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"javascript:alert(1)"}}]}]}`,
		`{"model":"m","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://example.com/a.png","detail":"ultra"}}]}]}`,
		`{"model":"m","messages":[{"role":"user","content":[{"type":"image_url","image_url":{}}]}]}`,
		`{"model":"m","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:image/;base64,AAAA"}}]}]}`,
		`{"model":"m","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,   "}}]}]}`,
	}
	for _, body := range rejected {
		if !IsUnsupportedMedia([]byte(body)) {
			t.Fatalf("expected invalid/unsupported media payload to be rejected: %s", body)
		}
	}
}

func TestClassifyStreamErrorsGranularCodes(t *testing.T) {
	ctx := context.Background()
	w1 := &testFlushWriter{header: make(http.Header)}
	err1 := forwardSSE(w1, ctx, strings.NewReader("data: {\"error\":{\"message\":\"bad\"}}\n\n"))
	if got := classifyStreamError(ctx, ctx, err1); got != "upstream_sse_error" {
		t.Fatalf("upstream error classified as %q", got)
	}
	w2 := &testFlushWriter{header: make(http.Header)}
	err2 := forwardSSE(w2, ctx, strings.NewReader("data: "+strings.Repeat("x", maxSSEFrame)+"\n\n"))
	if got := classifyStreamError(ctx, ctx, err2); got != "sse_frame_too_large" {
		t.Fatalf("oversize frame classified as %q", got)
	}
	w3 := &testFlushWriter{header: make(http.Header)}
	err3 := forwardSSE(w3, ctx, strings.NewReader("data: {\"choices\":[{\"delta\":{\"content\":\"part\"}}]}\n\n"))
	if got := classifyStreamError(ctx, ctx, err3); got != "upstream_stream_eof" {
		t.Fatalf("truncated stream classified as %q", got)
	}
	w4 := &testFlushWriter{header: make(http.Header)}
	err4 := forwardSSE(w4, ctx, strings.NewReader("data: {broken}\n\n"))
	if got := classifyStreamError(ctx, ctx, err4); got != "upstream_sse_malformed" {
		t.Fatalf("malformed stream classified as %q", got)
	}
	// 非流式 aggregateSSE 也返回细分哨兵错误
	if _, err := aggregateSSE(strings.NewReader("data: {\"error\":{\"message\":\"bad\"}}\n\n"), "m"); classifyStreamError(ctx, ctx, err) != "upstream_sse_error" {
		t.Fatalf("aggregateSSE upstream error = %v", err)
	}
	if _, err := aggregateSSE(strings.NewReader("data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n"), "m"); classifyStreamError(ctx, ctx, err) != "upstream_stream_eof" {
		t.Fatalf("aggregateSSE EOF error = %v", err)
	}
}
