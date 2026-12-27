package gate

import (
	"strings"
	"testing"
)

var aggregateBenchmarkSink []byte

func BenchmarkAggregateSSE(b *testing.B) {
	const stream = `data: {"id":"chatcmpl-bench","model":"bench","choices":[{"index":0,"delta":{"content":"gateway response"},"finish_reason":null}]}` + "\n\n" +
		`data: {"choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":32,"completion_tokens":8,"total_tokens":40}}` + "\n\n" +
		"data: [DONE]\n\n"
	b.ReportAllocs()
	b.SetBytes(int64(len(stream)))
	for b.Loop() {
		result, err := aggregateSSE(strings.NewReader(stream), "bench")
		if err != nil {
			b.Fatal(err)
		}
		aggregateBenchmarkSink = result
	}
}
