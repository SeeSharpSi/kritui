package llm

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"seesharpsi/kritui/tools"
)

func TestTransientRetryDoesNotRepeatTool(t *testing.T) {
	requests, executions := 0, 0
	var payload string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		body, _ := io.ReadAll(r.Body)
		switch requests {
		case 1:
			io.WriteString(w, boundaryToolCallResponse("id", 4))
		case 2:
			payload = string(body)
			w.WriteHeader(429)
		case 3:
			if payload != string(body) {
				t.Error("retry changed provider request")
			}
			io.WriteString(w, boundaryFinalResponse("done", 8))
		default:
			t.Errorf("unexpected provider request %d", requests)
		}
	}))
	defer server.Close()
	c := newBoundaryTestConversation(t, server.URL, &executions, PromptContext{CurrentTime: time.Now()})
	if err := c.Send(t.Context(), "question"); err != nil {
		t.Fatal(err)
	}
	if executions != 1 || requests != 3 {
		t.Fatalf("tools=%d requests=%d", executions, requests)
	}
}

func TestRecoveredUnknownCallCannotRepeatWithNewID(t *testing.T) {
	requests, executed := 0, 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		if requests == 1 {
			io.WriteString(w, boundaryToolCallResponse("new-id", 1))
			return
		}
		io.WriteString(w, boundaryFinalResponse("verify externally", 2))
	}))
	defer server.Close()
	c := newBoundaryTestConversation(t, server.URL, &executed, PromptContext{CurrentTime: time.Now()})
	c.messages = append(c.messages,
		Message{Role: "user", Content: "start"},
		Message{Role: "assistant", ToolCalls: []ToolCall{{ID: "old-id", Type: "function", Function: FunctionCall{Name: "boundary_lookup", Arguments: "{ }"}}}},
		Message{Role: "tool", ToolCallID: "old-id", Content: UnknownToolOutcome},
	)
	if err := c.Complete(t.Context()); err != nil || executed != 0 || requests != 2 {
		t.Fatalf("err=%v tools=%d requests=%d", err, executed, requests)
	}
}

func TestJournalFailurePreventsNextInvocation(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, boundaryToolCallResponse("id", 1))
	}))
	defer server.Close()
	executed := 0
	c := newBoundaryTestConversation(t, server.URL, &executed, PromptContext{CurrentTime: time.Now()})
	failure := errors.New("journal unavailable")
	c.SetToolProgress(func(context.Context, Message, []Message) error { return failure })
	if err := c.Send(t.Context(), "start"); !errors.Is(err, failure) || executed != 0 {
		t.Fatalf("err=%v tools=%d", err, executed)
	}
}

func TestEmptyAssistantResponseRetriesWithoutRepeatingTools(t *testing.T) {
	requests, executions := 0, 0
	var retriedPayload string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		switch requests {
		case 1:
			io.WriteString(w, boundaryToolCallResponse("id", 4))
		case 2:
			body, _ := io.ReadAll(r.Body)
			retriedPayload = string(body)
			io.WriteString(w, `{"model":"model","choices":[{"message":{"role":"assistant","content":""},"finish_reason":"stop"}]}`)
		case 3:
			body, _ := io.ReadAll(r.Body)
			if string(body) != retriedPayload {
				t.Error("empty response retry changed the provider request")
			}
			io.WriteString(w, boundaryFinalResponse("recovered", 8))
		default:
			t.Errorf("unexpected provider request %d", requests)
		}
	}))
	defer server.Close()
	c := newBoundaryTestConversation(t, server.URL, &executions, PromptContext{CurrentTime: time.Now()})
	if err := c.Complete(t.Context()); err != nil {
		t.Fatal(err)
	}
	if executions != 1 || requests != 3 {
		t.Fatalf("tools=%d requests=%d, want 1 and 3", executions, requests)
	}
	messages := c.Messages()
	if got := messages[len(messages)-1].Content; got != "recovered" {
		t.Fatalf("final message = %q, want recovered", got)
	}
}

func TestEmptyAssistantResponseRetriesThenErrors(t *testing.T) {
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests++
		io.WriteString(w, `{"model":"model","choices":[{"message":{"role":"assistant","content":""},"finish_reason":"stop"}]}`)
	}))
	defer server.Close()
	c := newBoundaryTestConversation(t, server.URL, nil, PromptContext{CurrentTime: time.Now()})
	if err := c.Complete(t.Context()); !errors.Is(err, ErrEmptyResponse) || requests != 3 {
		t.Fatalf("err=%v requests=%d, want ErrEmptyResponse after 3 attempts", err, requests)
	}
}

func TestRetryBudgetAndCancellation(t *testing.T) {
	if delay, ok := retryDelay(&APIError{StatusCode: 503, RetryAfter: "3"}, 0); !ok || delay != 3*time.Second {
		t.Fatalf("retry delay %v, %v", delay, ok)
	}
	if delay, ok := retryDelay(ErrEmptyResponse, 1); !ok || delay != 500*time.Millisecond {
		t.Fatalf("empty response retry delay %v, %v", delay, ok)
	}
	if _, ok := retryDelay(ErrEmptyResponse, 2); ok {
		t.Fatal("empty response retried past budget")
	}
	if _, ok := retryDelay(&APIError{StatusCode: 429, RetryAfter: "120"}, 0); ok {
		t.Fatal("must not retry earlier than Retry-After")
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "10")
		w.WriteHeader(503)
		time.AfterFunc(30*time.Millisecond, cancel)
	}))
	defer server.Close()
	c := newBoundaryTestConversation(t, server.URL, nil, PromptContext{CurrentTime: time.Now()})
	start := time.Now()
	if err := c.Send(ctx, "question"); !errors.Is(err, context.Canceled) || time.Since(start) > 2*time.Second {
		t.Fatalf("cancellation during retry: %v", err)
	}
}

func TestOverflowBudgetResetsOnlyAfterProgress(t *testing.T) {
	for _, shrink := range []bool{false, true} {
		t.Run(fmt.Sprint(shrink), func(t *testing.T) {
			requests, recoveries, executions := 0, 0, 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				requests++
				switch requests {
				case 1, 3:
					w.WriteHeader(400)
					io.WriteString(w, `{"error":{"message":"context length exceeded"}}`)
				case 2:
					io.WriteString(w, boundaryToolCallResponse("id", 4))
				default:
					io.WriteString(w, boundaryFinalResponse("done", 8))
				}
			}))
			defer server.Close()
			c := newBoundaryTestConversation(t, server.URL, &executions, PromptContext{CurrentTime: time.Now()})
			c.SetOverflowHandler(func(context.Context) error { recoveries++; return nil })
			c.SetRequestShaper(func(_ context.Context, m []Message, _ []tools.Definition) ([]Message, error) {
				out := append([]Message(nil), m...)
				if shrink {
					out[1].Content = strings.Repeat("x", 100-10*recoveries)
				}
				return out, nil
			})
			err := c.Send(t.Context(), "question")
			if !shrink {
				if !errors.Is(err, ErrOverflowUnchanged) || requests != 1 {
					t.Fatalf("unchanged history: %v, requests=%d", err, requests)
				}
			} else if err != nil || requests != 4 || recoveries != 2 || executions != 1 {
				t.Fatalf("err=%v requests=%d recoveries=%d executions=%d", err, requests, recoveries, executions)
			}
		})
	}
}

func TestPartialResponsesNeverExecuteOrFinish(t *testing.T) {
	for _, tc := range []struct{ path, body string }{
		{"/v1/responses", `{"status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"output":[{"type":"function_call","call_id":"a","name":"boundary_lookup","arguments":"{}"}]}`},
		{"/v1/messages", `{"stop_reason":"max_tokens","content":[{"type":"text","text":"partial"}]}`},
		{"/v1/chat/completions", `{"choices":[{"finish_reason":"length","message":{"role":"assistant","content":"partial"}}]}`},
	} {
		t.Run(tc.path, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, tc.body) }))
			defer server.Close()
			executions := 0
			c := newBoundaryTestConversation(t, server.URL+tc.path, &executions, PromptContext{CurrentTime: time.Now()})
			if err := c.Send(t.Context(), "question"); !errors.Is(err, ErrIncompleteResponse) || executions != 0 || len(c.Messages()) != 2 {
				t.Fatalf("err=%v tools=%d messages=%d", err, executions, len(c.Messages()))
			}
		})
	}
}

func TestRepeatedFailureCheckpointsLastError(t *testing.T) {
	requests, rounds := 0, 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests++
		io.WriteString(w, strings.ReplaceAll(boundaryToolCallResponse(fmt.Sprint(requests), 1), "boundary_lookup", "missing_tool"))
	}))
	defer server.Close()
	c := newBoundaryTestConversation(t, server.URL, nil, PromptContext{CurrentTime: time.Now()})
	c.SetRoundBoundary(func(_ context.Context, b ConversationBoundary) (ConversationInput, error) {
		if len(b.Generated) == 2 && ToolErrorMessage(b.Generated[1].Content) != "" {
			rounds++
		}
		return ConversationInput{}, nil
	})
	if err := c.Send(t.Context(), "question"); !errors.Is(err, ErrRepeatedToolFailure) || requests != 3 || rounds != 3 {
		t.Fatalf("err=%v requests=%d saved=%d", err, requests, rounds)
	}
}
