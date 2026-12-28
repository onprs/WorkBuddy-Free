package gate

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/onprs/workbuddy-free/internal/protocol"
)

type emitter struct {
	w       http.ResponseWriter
	started bool
}

func newEmitter(w http.ResponseWriter) *emitter { return &emitter{w: w} }

func (e *emitter) Write(event string, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	if !e.started {
		e.started = true
		e.w.Header().Set("Content-Type", "text/event-stream")
		e.w.Header().Set("Cache-Control", "no-cache")
		e.w.Header().Set("X-Accel-Buffering", "no")
	}
	if _, err := io.WriteString(e.w, "event: "+event+"\ndata: "+string(data)+"\n\n"); err != nil {
		return err
	}
	return http.NewResponseController(e.w).Flush()
}

func mapStream(ctx context.Context, r io.Reader, stream protocol.Stream, metrics *StreamMetrics) error {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 8192), maxSSEFrame)
	var event strings.Builder
	var done, finished bool
	consume := func() error {
		data := strings.TrimSpace(event.String())
		event.Reset()
		if data == "" {
			return nil
		}
		if data == "[DONE]" {
			done = true
			return nil
		}
		objects, err := decodeJSONObjects(data)
		if err != nil {
			return fmt.Errorf("%w: %v", errUpstreamSSEMalformed, err)
		}
		for _, object := range objects {
			if isUpstreamError(object) {
				return errUpstreamSSEError
			}
			payload, err := json.Marshal(object)
			if err != nil {
				return err
			}
			var chunk protocol.Chunk
			if err := json.Unmarshal(payload, &chunk); err != nil {
				return err
			}
			if len(chunk.Usage) > 0 && string(chunk.Usage) != "null" {
				metrics.Usage = chunk.Usage
			}
			for _, choice := range chunk.Choices {
				if choice.Index != 0 {
					return errors.New("multiple choices are unsupported")
				}
				delta := choice.Delta
				if metrics.TTFT == 0 && (delta.Content != "" || delta.Reasoning != "" || len(delta.ToolCalls) > 0) {
					metrics.TTFT = time.Since(metrics.StartedAt)
				}
				finished = finished || choice.FinishReason != ""
			}
			if err := stream.Push(chunk); err != nil {
				return err
			}
		}
		return nil
	}
	for !done && ctx.Err() == nil && scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			if err := consume(); err != nil {
				return err
			}
			continue
		}
		if data, ok := strings.CutPrefix(line, "data:"); ok {
			if event.Len()+len(data)+1 > maxSSEFrame {
				return errSSEFrameTooLarge
			}
			if event.Len() > 0 {
				event.WriteByte('\n')
			}
			event.WriteString(strings.TrimPrefix(data, " "))
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := scanner.Err(); err != nil {
		if errors.Is(err, bufio.ErrTooLong) {
			return errSSEFrameTooLarge
		}
		return err
	}
	if event.Len() > 0 {
		if err := consume(); err != nil {
			return err
		}
	}
	if !finished {
		return errUpstreamStreamEOF
	}
	return stream.Finish()
}
