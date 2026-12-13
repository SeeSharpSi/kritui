//go:build tear

package app

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	db "seesharpsi/kritui/db"
)

// One process per trial. The provider waits at a protocol boundary until Tear
// chooses an action. No application clock, credentials or external service needed.
func TestTearHost(t *testing.T) {
	mode := os.Getenv("KRITUI_TEAR_MODEL")
	if mode == "" {
		t.Skip("started by the Tear driver")
	}
	t.Setenv("LLM_KEY", "fixture")
	t.Setenv("LLM_MODEL", "inbox-model")
	t.Setenv("KRITUI_STREAMING", fmt.Sprint(mode == "stream"))
	database, path := openStorageTestDatabase(t)
	if _, err := database.Exec(`INSERT INTO users(id,username) VALUES(2,'other');
		INSERT INTO chats(id,user_id) VALUES(1,1),(2,2)`); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	if mode == "accounts" || mode == "tools" {
		ctx = db.WithStorageCipher(ctx, newStorageTestCipher(t, 42))
	}
	var step func(string) any
	switch mode {
	case "completion", "stream":
		step = tearWorker(t, database, mode == "stream")
	case "history":
		step = tearHistory(t, database, ctx)
	case "catalog":
		step = tearCatalog(t)
	case "accounts":
		step = tearAccounts(t, database, ctx)
	case "tools":
		step = tearTools(t, database, path, ctx)
	default:
		t.Fatal("unknown Tear model")
	}
	input := bufio.NewScanner(os.Stdin)
	output := json.NewEncoder(os.Stdout)
	for input.Scan() {
		if err := output.Encode(step(input.Text())); err != nil {
			t.Fatal(err)
		}
	}
	tearOK(t, input.Err())
}

func tearOK(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func tearWorker(t *testing.T, database *sql.DB, stream bool) func(string) any {
	// A fresh channel for each request prevents a late action from releasing
	// a different turn. Reading the body lets net/http detect cancellation.
	arrivals := make(chan chan string, 1)
	shutdown := make(chan struct{})
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" {
			io.WriteString(w, `{"data":[]}`)
			return
		}
		var req struct{ Stream bool }
		if json.NewDecoder(r.Body).Decode(&req) != nil || req.Stream != stream {
			http.Error(w, "bad stream mode", 400)
			return
		}
		calls.Add(1)
		release := make(chan string, 1)
		select {
		case arrivals <- release:
		case <-shutdown:
			return
		}
		var text string
		for {
			select {
			case <-shutdown:
				return
			case <-r.Context().Done():
				return
			case op := <-release:
				switch op {
				case "fail":
					// Non-retryable failure: Tear controls the next explicit retry.
					http.Error(w, "interrupted", http.StatusBadRequest)
					return
				case "cut":
					return
				case "chunk", "finish":
					if !stream {
						inboxTestWriteFinal(w, "answer")
						return
					}
					w.Header().Set("Content-Type", "text/event-stream")
					if text == "" {
						fmt.Fprint(w, "data: "+`{"choices":[{"delta":{"content":"partial"}}]}`+"\n\n")
						w.(http.Flusher).Flush()
						text = "partial"
					}
					if op == "finish" {
						fmt.Fprint(w, "data: "+`{"choices":[{"delta":{"content":" answer"},"finish_reason":"stop"}]}`+"\n\ndata: [DONE]\n\n")
						return
					}
				}
			}
		}
	}))
	t.Cleanup(server.Close)
	t.Cleanup(func() { close(shutdown) })
	t.Setenv("LLM_ENDPOINT", server.URL+"/v1/chat/completions")
	registry := inboxTestRegistry(t)
	store := newToolCallStore()
	send := messageHandler(database, registry, newTestCommandRegistry(t, database), store)
	retry := messageRetryHandler(database, registry, store)
	stop := http.NewServeMux()
	stop.HandleFunc("POST /chats/{chat}/completion/stop", completionStopHandler(database, store))
	var request string
	var gate chan string
	await := func() {
		select {
		case gate = <-arrivals:
		case <-time.After(3 * time.Second):
			t.Fatal("worker did not reach provider")
		}
	}
	settle := func() {
		waitForCompletionResult(t, store, request)
		gate = nil
	}
	stopRequest := func(id string) {
		w := postForm(t, stop, "/chats/1/completion/stop", url.Values{"request": {id}})
		if w.Code != 204 {
			t.Fatal(w.Code)
		}
	}
	t.Cleanup(func() {
		if gate != nil {
			stopRequest(request)
			settle()
		}
	})
	ctx := context.Background()
	sequence := 0
	return func(op string) any {
		form := url.Values{"model": {"inbox-model"}}
		switch op {
		case "observe":
		case "start":
			sequence++
			form.Set("message", fmt.Sprintf("question-%d", sequence))
			request = inboxTestSubmitInitial(t, send, 1, form)
			await()
		case "queue", "duplicate":
			form.Set("submission", fmt.Sprintf("submission-%d", sequence))
			form.Set("message", fmt.Sprintf("queued-%d", sequence))
			form.Set("delivery", "queue")
			inboxTestEnqueueActive(t, send, 1, form)
		case "retry", "busy":
			w := postForm(t, retry, inboxTestRetryTarget(1), form)
			if op == "busy" {
				if w.Code != 409 {
					t.Fatalf("duplicate claim: %d", w.Code)
				}
			} else {
				request = inboxTestRequestID(t, w.Body.String())
				await()
			}
		case "stale":
			stopRequest("stale")
		case "stop":
			stopRequest(request)
			settle()
		case "chunk":
			gate <- op
			tracker, _ := store.get(request)
			for {
				s := tracker.snapshot()
				if s.previewText != "" {
					break
				}
				select {
				case <-s.updates:
				case <-time.After(3 * time.Second):
					t.Fatal("missing stream preview")
				}
			}
		case "finish", "fail", "cut":
			next := op == "finish" && len(inboxTestInbox(t, ctx, database, 1)) > 0
			gate <- op
			if next {
				await()
			} else {
				settle()
			}
		default:
			t.Fatal(op)
		}
		state, err := db.GetCompletionState(ctx, database, 1)
		tearOK(t, err)
		_, active := store.active(1)
		preview := ""
		if tracker, ok := store.get(request); ok {
			preview = tracker.snapshot().previewText
		}
		messages := []string{}
		for _, m := range inboxTestMessages(t, ctx, database, 1) {
			messages = append(messages, m.Content)
		}
		return map[string]any{"messages": messages, "active": active, "pending": state.Pending, "stopped": state.Stopped, "preview": preview, "calls": calls.Load(), "queued": len(inboxTestInbox(t, ctx, database, 1))}
	}
}

func tearHistory(t *testing.T, database *sql.DB, ctx context.Context) func(string) any {
	server := compactionProviderServer(t, "## Objective\nKeep working.")
	t.Setenv("LLM_ENDPOINT", server.URL+"/v1/responses")
	keep := 1
	tearOK(t, db.SaveSettings(ctx, database, db.SettingsUpdate{Model: "inbox-model", MaxToolRounds: 16, CompactionKeepTokens: &keep}))
	seq := 0
	appendTurn := func() {
		seq++
		_, err := persistUserMessage(ctx, database, 1, fmt.Sprintf("question-%d", seq), nil, nil, nil)
		tearOK(t, err)
	}
	for range 4 {
		appendTurn()
	}
	return func(op string) any {
		switch op {
		case "observe":
		case "append":
			appendTurn()
		case "undo":
			_, err := db.UndoLatestTurn(ctx, database, 1)
			tearOK(t, err)
		case "redo":
			_, err := db.RedoLatestTurn(ctx, database, 1)
			tearOK(t, err)
		case "compact":
			_, err := manualCompaction(ctx, database, 1)
			if !errors.Is(err, ErrNothingToCompact) {
				tearOK(t, err)
			}
		default:
			t.Fatal(op)
		}
		c, found, err := db.GetLatestChatCompaction(ctx, database, 1)
		tearOK(t, err)
		m := inboxTestMessages(t, ctx, database, 1)
		_, valid := compactedHistory(m, c)
		texts := []string{}
		for _, v := range m {
			texts = append(texts, v.Content)
		}
		var hidden int
		tearOK(t, database.QueryRow(`SELECT count(*) FROM messages WHERE chat_id=1 AND undo_sequence IS NOT NULL`).Scan(&hidden))
		var keepText string
		for _, msg := range m {
			if msg.ID == c.KeepMessageID {
				keepText = msg.Content
			}
		}
		return map[string]any{"messages": texts, "hidden": hidden, "checkpoint": found, "valid": valid, "keep": keepText}
	}
}

func tearAccounts(t *testing.T, database *sql.DB, ctx context.Context) func(string) any {
	seq := 0
	return func(op string) any {
		if op != "observe" {
			id := int64(op[len(op)-1] - '0')
			owner := db.WithUser(ctx, id)
			if strings.HasPrefix(op, "write") {
				seq++
				_, err := persistUserMessage(owner, database, id, fmt.Sprintf("private-%d-%d", id, seq), nil, nil, nil)
				tearOK(t, err)
			} else {
				if _, err := db.GetMessageSnapshot(owner, database, 3-id); !errors.Is(err, db.ErrChatNotFound) {
					t.Fatalf("foreign snapshot: %v", err)
				}
				if _, err := db.DisplayMessages(owner, database, 3-id); !errors.Is(err, db.ErrChatNotFound) {
					t.Fatalf("foreign page: %v", err)
				}
				if err := db.RenameChat(owner, database, 3-id, "foreign"); !errors.Is(err, db.ErrChatNotFound) {
					t.Fatalf("foreign write: %v", err)
				}
			}
		}
		out := [][]string{{}, {}}
		for i := range out {
			id := int64(i + 1)
			for _, m := range inboxTestMessages(t, db.WithUser(ctx, id), database, id) {
				out[i] = append(out[i], m.Content)
			}
		}
		var plaintext int
		tearOK(t, database.QueryRow(`SELECT COUNT(*) FROM messages WHERE content LIKE 'private-%'`).Scan(&plaintext))
		return map[string]any{"accounts": out, "plaintext": plaintext}
	}
}

func tearCatalog(t *testing.T) func(string) any {
	var requests atomic.Int32
	var offline atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if offline.Load() {
			http.Error(w, "offline", 503)
			return
		}
		fmt.Fprintf(w, `{"data":[{"id":%q,"context_window":4096}]}`, strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
	}))
	t.Cleanup(server.Close)
	p := providerEntry{ID: 1, Name: "fixture", APIKey: "alpha", Endpoint: server.URL + "/v1/chat/completions"}
	owner := int64(1)
	return func(op string) any {
		switch op {
		case "observe", "read", "burst", "stale", "outage":
		case "switch":
			owner = 3 - owner
		case "rotate":
			if p.APIKey == "alpha" {
				p.APIKey = "beta"
			} else {
				p.APIKey = "alpha"
			}
		default:
			t.Fatal(op)
		}
		ctx := db.WithUser(t.Context(), owner)
		key := catalogKey(ctx, p)
		if op == "stale" || op == "outage" {
			offline.Store(op == "outage")
			catalogs.Lock()
			catalogs.items[key].refresh = time.Now().Add(-time.Second)
			catalogs.Unlock()
		}
		var wg sync.WaitGroup
		n := 1
		if op == "burst" || op == "rotate" || op == "switch" {
			n = 12
		}
		results := make([]string, n)
		for i := range n {
			wg.Go(func() {
				models, infos := providerModels(ctx, p, "")
				if len(models) == 1 && infos[models[0]].ContextWindow == 4096 {
					results[i] = models[0]
				}
			})
		}
		wg.Wait()
		catalogs.Lock()
		done := catalogs.items[key].loading
		catalogs.Unlock()
		if done != nil {
			<-done
		}
		offline.Store(false)
		return map[string]any{"results": results, "requests": requests.Load()}
	}
}
