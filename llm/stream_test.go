package llm

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestStreamingProtocols(t *testing.T) {
	for _, tc := range []struct {
		path   string
		events []string
	}{
		{"/v1/chat/completions", []string{
			`{"choices":[{"delta":{"content":"hello"}}]}`,
			`{"choices":[{"delta":{"content":" world"},"finish_reason":"stop"}]}`,
			`{"choices":[],"usage":{"prompt_tokens":10,"completion_tokens":2,"total_tokens":12}}`,
			`[DONE]`,
		}},
		{"/v1/responses", []string{
			`{"type":"response.output_text.delta","delta":"hello"}`,
			`{"type":"response.completed","response":{"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"hello world"}]}],"usage":{"input_tokens":10,"output_tokens":2,"total_tokens":12}}}`,
		}},
		{"/v1/messages", []string{
			`{"type":"message_start","message":{"usage":{"input_tokens":10}}}`,
			`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
			`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hello"}}`,
			`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":" world"}}`,
			`{"type":"content_block_stop","index":0}`,
			`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":2}}`,
			`{"type":"message_stop"}`,
		}},
	} {
		t.Run(tc.path, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req struct{ Stream bool }
				if json.NewDecoder(r.Body).Decode(&req) != nil || !req.Stream || r.URL.Path != tc.path {
					t.Error("missing stream request")
				}
				w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
				for _, event := range tc.events {
					fmt.Fprintf(w, ": keepalive\r\ndata: %s\r\n\r\n", event)
				}
			}))
			defer server.Close()
			var frames []string
			client, err := New("test", "model", server.URL+tc.path, ClientOptions{StreamText: func(text string) { frames = append(frames, text) }})
			if err != nil {
				t.Fatal(err)
			}
			m, err := client.complete(t.Context(), []Message{{Role: "user", Content: "test"}}, nil)
			if err != nil || m.Content != "hello world" || m.TotalTokens == nil || *m.TotalTokens != 12 || len(frames) < 2 || frames[0] != "hello" || frames[len(frames)-1] != "" {
				t.Fatalf("result %+v frames %q error %v", m, frames, err)
			}
		})
	}
}

func TestStreamToolBoundary(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		n := requests.Add(1)
		fmt.Fprintln(w, `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"abc","type":"function","function":{"name":"lookup","arguments":"{\"x\":"}}]}}]}`)
		fmt.Fprintln(w)
		if n == 1 {
			return
		}
		fmt.Fprint(w, "data: "+`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"1}"}}]},"finish_reason":"tool_calls"}]}`+"\n\ndata: [DONE]\n\n")
	}))
	defer server.Close()
	client, err := New("test", "model", server.URL+"/v1/chat/completions", ClientOptions{StreamText: func(string) {}})
	if err != nil {
		t.Fatal(err)
	}
	messages := []Message{{Role: "user", Content: "test"}}
	if _, err = client.complete(t.Context(), messages, nil); !errors.Is(err, ErrIncompleteResponse) || requests.Load() != 1 {
		t.Fatalf("partial stream retried or accepted: %v", err)
	}
	m, err := client.complete(t.Context(), messages, nil)
	if err != nil || len(m.ToolCalls) != 1 || strings.TrimSpace(m.ToolCalls[0].Function.Arguments) != `{"x":1}` {
		t.Fatalf("tool assembly: %+v %v", m, err)
	}
}
