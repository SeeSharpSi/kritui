//go:build tear

package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	db "seesharpsi/kritui/db"
	"seesharpsi/kritui/llm"
	"seesharpsi/kritui/tools"
)

type tearProbe struct {
	inboxTestProbeTool
	started chan int
	gates   [4]chan struct{}
}

func (*tearProbe) ParallelSafe() bool { return true }
func (p *tearProbe) Execute(ctx context.Context, raw json.RawMessage) (string, error) {
	var arg struct{ Key string }
	if err := json.Unmarshal(raw, &arg); err != nil {
		return "", err
	}
	i, err := strconv.Atoi(arg.Key)
	if err != nil || i < 0 || i >= len(p.gates) {
		return "", errors.New("invalid probe")
	}
	select {
	case p.started <- i:
	case <-ctx.Done():
		return "", ctx.Err()
	}
	select {
	case <-p.gates[i]:
		return "result-" + arg.Key, nil
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

func tearTools(t *testing.T, database *sql.DB, path string, ctx context.Context) func(string) any {
	probe := &tearProbe{started: make(chan int, 4)}
	var calls []inboxTestToolCall
	for i := range probe.gates {
		probe.gates[i] = make(chan struct{})
		calls = append(calls, inboxTestToolCall{ID: fmt.Sprintf("call-%d", i), Name: "inbox_test_probe", Key: strconv.Itoa(i)})
	}
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests.Add(1) == 1 {
			inboxTestWriteToolCalls(w, calls...)
		} else {
			inboxTestWriteFinal(w, "complete")
		}
	}))
	t.Cleanup(server.Close)
	_, err := db.InsertMessage(ctx, database, 1, 0, llm.Message{Role: "user", Content: "read"})
	tearOK(t, err)
	tearOK(t, db.SetCompletionState(ctx, database, 1, db.CompletionState{Pending: true, Model: "model"}))
	snapshot, err := db.GetMessageSnapshot(ctx, database, 1)
	tearOK(t, err)
	client, err := llm.New("test", "model", server.URL+"/v1/chat/completions")
	tearOK(t, err)
	registry, err := tools.NewRegistry(probe)
	tearOK(t, err)
	c, err := llm.NewConversation(client, registry, llm.PromptContext{CurrentTime: time.Unix(1, 0)}, snapshot.Messages...)
	tearOK(t, err)
	c.SetBatchProgress(func(ctx context.Context, a llm.Message, results []llm.Message, n int) error {
		return db.SaveToolBatch(ctx, database, 1, snapshot, a, results, n)
	})
	run, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- c.Complete(run) }()
	t.Cleanup(cancel)
	counts := [4]int{}
	waitStarts := func(n int) {
		for range n {
			select {
			case i := <-probe.started:
				counts[i]++
			case err := <-done:
				t.Fatalf("early exit: %v", err)
			case <-time.After(3 * time.Second):
				t.Fatal("tool wave blocked")
			}
		}
	}
	waitStarts(3)
	released := 0
	recovered := false
	return func(op string) any {
		switch op {
		case "observe":
		case "crash", "recover":
			if !recovered {
				// Abandon the worker without invoking the user Stop path.
				// Recovery must rely exclusively on the encrypted disk journal.
				cancel()
				if err := <-done; err == nil {
					t.Fatal("worker completed before interruption")
				}
			}
		default:
			i, err := strconv.Atoi(op)
			tearOK(t, err)
			close(probe.gates[i])
			released++
			if released == 3 {
				waitStarts(1)
			}
			if released == 4 {
				tearOK(t, <-done)
			}
		}
		if op == "crash" || op == "recover" || released == 4 {
			if !recovered {
				tearOK(t, database.Close())
				database, err = openDatabase(path)
				tearOK(t, err)
				t.Cleanup(func() { database.Close() })
				recovered = true
			}
			tearOK(t, db.RecoverToolProgress(ctx, database, 1))
		}
		results := []string{}
		for _, m := range inboxTestMessages(t, ctx, database, 1) {
			if m.Role != "tool" {
				continue
			}
			text := m.Content
			if text == llm.UnknownToolOutcome {
				text = "unknown"
			} else if strings.Contains(text, "Not started") {
				text = "unstarted"
			}
			results = append(results, m.ToolCallID+":"+text)
		}
		return map[string]any{"results": results, "counts": counts, "requests": requests.Load()}
	}
}
