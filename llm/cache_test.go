package llm

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

type capturePayload func(*http.Request) (*http.Response, error)

func (f capturePayload) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestProviderCachePolicy(t *testing.T) {
	for _, endpoint := range []string{"api.openai.com/v1/responses", "api.openai.com/v1/chat/completions", "api.anthropic.com/v1/messages", "other.example/v1/chat/completions"} {
		t.Run(endpoint, func(t *testing.T) {
			var payload map[string]any
			transport := capturePayload(func(r *http.Request) (*http.Response, error) {
				if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
					return nil, err
				}
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"role":"assistant","content":[{"type":"text","text":"ok"}],"choices":[{"message":{"role":"assistant","content":"ok"}}],"output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}]}`))}, nil
			})
			client, err := New("test", "test", "https://"+endpoint, ClientOptions{CacheScope: "conversation", HTTPClient: &http.Client{Transport: transport}})
			if err != nil {
				t.Fatal(err)
			}
			c, err := NewConversation(client, nil, PromptContext{CurrentTime: time.Now()}, Message{Role: "user", Content: "question"})
			if err != nil {
				t.Fatal(err)
			}
			if err = c.Complete(t.Context()); err != nil {
				t.Fatal(err)
			}
			if c.messages[1].Content != "question" {
				t.Fatal("canonical history mutated")
			}
			if (payload["prompt_cache_key"] == "conversation") != strings.HasPrefix(endpoint, "api.openai.com/") {
				t.Fatal("wrong cache key policy")
			}
			b, _ := json.Marshal(payload)
			if strings.Contains(string(b), "cache_control") != strings.HasPrefix(endpoint, "api.anthropic.com/") {
				t.Fatal("wrong marker policy")
			}
			if !strings.HasPrefix(endpoint, "other") && !strings.Contains(string(b), `question\n\n## Current date`) {
				t.Fatal("missing turn context")
			}
		})
	}
}
