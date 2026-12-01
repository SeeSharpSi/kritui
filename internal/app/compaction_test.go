package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"seesharpsi/kritui/commands"
	kritui_db "seesharpsi/kritui/db"
	"seesharpsi/kritui/llm"
	"seesharpsi/kritui/tools"
)

func compactionProviderServer(t *testing.T, summary string) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":    "resp-compaction",
			"model": "main-model",
			"output": []map[string]any{{
				"type": "message", "role": "assistant",
				"content": []map[string]string{{"type": "output_text", "text": summary}},
			}},
		})
	}))
	t.Cleanup(server.Close)
	return server
}

func TestManualCompactionStoresCheckpointAndCommandReportsIt(t *testing.T) {
	database := openTestDatabase(t)
	server := compactionProviderServer(t, "## Objective\nContinue the work.")
	t.Setenv("LLM_KEY", "test-key")
	t.Setenv("LLM_ENDPOINT", server.URL+"/v1/responses")
	t.Setenv("LLM_MODEL", "main-model")
	if _, err := database.Exec(`
		INSERT INTO chats (id) VALUES (1);
		INSERT INTO messages (chat_id, position, role, content) VALUES
			(1, 0, 'user', 'First question'),
			(1, 1, 'assistant', 'First answer'),
			(1, 2, 'user', 'Second question'),
			(1, 3, 'assistant', 'Second answer')
	`); err != nil {
		t.Fatal(err)
	}
	if err := kritui_db.SaveSettings(context.Background(), database, kritui_db.SettingsUpdate{
		Model: "main-model", MaxToolRounds: 16,
	}); err != nil {
		t.Fatal(err)
	}

	registry, err := newCommandRegistry(database)
	if err != nil {
		t.Fatal(err)
	}
	result, err := registry.Execute(context.Background(), commands.Parsed{Name: "compact"}, 1)
	if err != nil {
		t.Fatalf("execute /compact: %v", err)
	}
	if result.Body == nil || result.Status != http.StatusOK {
		t.Fatalf("compact result = %#v", result)
	}
	var body strings.Builder
	if err := result.Body.Render(context.Background(), &body); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(body.String(), "Context compacted") || !strings.Contains(body.String(), "Continue the work.") {
		t.Errorf("compact body missing checkpoint: %s", body.String())
	}
	compaction, found, err := kritui_db.GetLatestChatCompaction(context.Background(), database, 1)
	if err != nil || !found {
		t.Fatalf("latest compaction = %#v, %v, %v", compaction, found, err)
	}
	if !strings.Contains(compaction.Summary, "## Objective") || compaction.KeepMessageID == 0 {
		t.Errorf("stored compaction = %#v", compaction)
	}
	snapshot, err := kritui_db.GetMessageSnapshot(context.Background(), database, 1)
	if err != nil {
		t.Fatal(err)
	}
	outbound, ok := compactedHistory(snapshot.Messages, compaction)
	if !ok || len(outbound) >= len(snapshot.Messages) {
		t.Fatalf("compacted outbound history = %d messages, stored = %d, ok = %t", len(outbound), len(snapshot.Messages), ok)
	}
	if !strings.Contains(outbound[0].Content, "<conversation-checkpoint>") {
		t.Errorf("outbound checkpoint = %q", outbound[0].Content)
	}
}

func TestAutomaticCompactionThresholdAndDisable(t *testing.T) {
	database := openTestDatabase(t)
	server := compactionProviderServer(t, "## Objective\nAutomatic summary.")
	catalog := newCatalogService(t, catalogFixture(server.URL+"/v1", "main-model",
		`{"name":"Test","limit":{"context":2000}}`))
	useModelsDevService(t, catalog)
	provider := providerEntry{ID: kritui_db.EnvProviderID, Endpoint: server.URL + "/v1/responses", APIKey: "test-key"}
	long := strings.Repeat("word ", 2000)
	messages := []llmMessageFixture{
		{role: "user", content: long},
		{role: "assistant", content: long},
		{role: "user", content: "Latest question"},
		{role: "assistant", content: "Latest answer"},
	}
	if _, err := database.Exec(`INSERT INTO chats (id) VALUES (1)`); err != nil {
		t.Fatal(err)
	}
	for index, message := range messages {
		if _, err := database.Exec(`INSERT INTO messages (chat_id, position, role, content) VALUES (1, ?, ?, ?)`, index, message.role, message.content); err != nil {
			t.Fatal(err)
		}
	}
	snapshot, err := kritui_db.GetMessageSnapshot(context.Background(), database, 1)
	if err != nil {
		t.Fatal(err)
	}
	outcome, err := maybeCompactChat(context.Background(), database, 1, provider, "main-model", snapshot.Messages, false, 0)
	if err != nil {
		t.Fatalf("automatic compaction: %v", err)
	}
	if !outcome.created {
		t.Fatal("automatic compaction did not trigger at the threshold")
	}
	disabled := false
	if err := kritui_db.SaveSettings(context.Background(), database, kritui_db.SettingsUpdate{
		Model: "main-model", MaxToolRounds: 16, CompactionAuto: &disabled,
	}); err != nil {
		t.Fatal(err)
	}
	second, err := maybeCompactChat(context.Background(), database, 1, provider, "main-model", snapshot.Messages, false, 0)
	if err != nil {
		t.Fatalf("disabled compaction: %v", err)
	}
	if second.created {
		t.Fatal("automatic compaction ran while disabled")
	}
}

type llmMessageFixture struct {
	role    string
	content string
}

func TestCompactionThreshold(t *testing.T) {
	cases := []struct {
		window int
		want   int
	}{
		{0, 0},
		{100_000, 84_000},
		{128_000, 108_800},
		{1_000_000, 850_000},
		{20_000, 17_000},
	}
	for _, test := range cases {
		if got := compactionThreshold(test.window, 15); got != test.want {
			t.Errorf("compactionThreshold(%d, 15) = %d, want %d", test.window, got, test.want)
		}
	}
	if got := compactionThreshold(1_000_000, 20); got != 800_000 {
		t.Errorf("compactionThreshold(1000000, 20) = %d, want 800000", got)
	}
}

func TestSettingsCompactionAutoDefaultsOnAndCanBeDisabled(t *testing.T) {
	database := openTestDatabase(t)
	seedCurrentChat(t, database, 8)
	t.Setenv("LLM_KEY", "")
	t.Setenv("LLM_ENDPOINT", "")
	handler := settingsHandler(database, newTestToolRegistry(t))

	get := httptest.NewRecorder()
	handler(get, httptest.NewRequest(http.MethodGet, "/settings?chat=8", nil))
	if get.Code != http.StatusOK {
		t.Fatalf("get settings status = %d", get.Code)
	}
	requireContains(t, get.Body.String(), `id="compaction-auto"`, `name="compaction_auto" value="1" checked`,
		`name="compaction_keep_tokens" value="15000"`, `name="compaction_buffer_percent" value="15"`)

	disable := postForm(t, handler, "/settings?chat=8", url.Values{
		"model":                     {"saved-model"},
		"max_tool_rounds":           {"16"},
		"compaction_form":           {"1"},
		"compaction_keep_tokens":    {"24000"},
		"compaction_buffer_percent": {"20"},
		"compaction_model":          {"summary-model"},
	})
	if disable.Code != http.StatusOK {
		t.Fatalf("disable status = %d; body = %q", disable.Code, disable.Body.String())
	}
	config, configErr := kritui_db.GetCompactionConfig(context.Background(), database)
	if configErr != nil || config.Auto || config.KeepTokens != 24000 || config.BufferPercent != 20 || config.Model != "summary-model" {
		t.Fatalf("compaction config after disable = %#v, %v", config, configErr)
	}

	enable := postForm(t, handler, "/settings?chat=8", url.Values{
		"model":           {"saved-model"},
		"max_tool_rounds": {"16"},
		"compaction_form": {"1"},
		"compaction_auto": {"1"},
	})
	if enable.Code != http.StatusOK {
		t.Fatalf("enable status = %d; body = %q", enable.Code, enable.Body.String())
	}
	if enabled, err := kritui_db.GetCompactionAuto(context.Background(), database); err != nil || !enabled {
		t.Fatalf("automatic compaction after enable = %v, %v", enabled, err)
	}
}

func TestCompletionUsesCompactedCheckpointAfterAutoCompaction(t *testing.T) {
	database := openTestDatabase(t)
	var requests [][]byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		requests = append(requests, body)
		answer := "Answer"
		if strings.Contains(string(body), "Summarize an ongoing conversation") {
			answer = "## Objective\nAuto compact."
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":    "resp-compaction",
			"model": "main-model",
			"output": []map[string]any{{
				"type": "message", "role": "assistant",
				"content": []map[string]string{{"type": "output_text", "text": answer}},
			}},
			"usage": map[string]int{"input_tokens": 12, "output_tokens": 4},
		})
	}))
	defer server.Close()
	useModelsDevService(t, newCatalogService(t, catalogFixture(server.URL+"/v1", "main-model",
		`{"name":"Test","limit":{"context":2000}}`)))
	t.Setenv("LLM_KEY", "test-key")
	t.Setenv("LLM_ENDPOINT", server.URL+"/v1/responses")
	t.Setenv("LLM_MODEL", "main-model")

	long := strings.Repeat("old context ", 2000)
	if _, err := database.Exec(`
		INSERT INTO chats (id) VALUES (1);
		INSERT INTO messages (chat_id, position, role, content) VALUES
			(1, 0, 'user', ?),
			(1, 1, 'assistant', ?)
	`, long, long); err != nil {
		t.Fatal(err)
	}
	insertAcceptedUser(t, database, 1, "New question")
	toolCalls := newToolCallStore()
	handler := messageCompletionHandler(database, newTestToolRegistry(t), toolCalls, nil)
	response := completeForm(t, handler, toolCalls, "/messages/complete?chat=1", url.Values{
		"model":   {"main-model"},
		"request": {newToolCallRequest(t, toolCalls, 1)},
	})
	if response.Code != http.StatusOK {
		t.Fatalf("completion status = %d; body = %q", response.Code, response.Body.String())
	}
	if !strings.Contains(response.Body.String(), "Answer") {
		t.Fatalf("completion body = %s", response.Body.String())
	}
	if len(requests) < 2 {
		t.Fatalf("provider requests = %d, want summary and completion", len(requests))
	}
	mainBody := string(requests[len(requests)-1])
	if !strings.Contains(mainBody, "conversation-checkpoint") {
		t.Errorf("completion request did not use the compacted checkpoint: %s", mainBody[:min(len(mainBody), 500)])
	}
	if strings.Contains(mainBody, long[:100]) {
		t.Error("completion request still contained the summarized oldest message")
	}
}

func TestProviderModelListCachesContextWindow(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"local-model","context_length":65536}]}`))
	}))
	defer server.Close()
	provider := providerEntry{ID: 991, Endpoint: server.URL + "/v1/chat/completions", APIKey: "local"}
	models, _ := listProviderModels(context.Background(), provider, "")
	if len(models) != 1 || models[0] != "local-model" {
		t.Fatalf("models = %#v", models)
	}
	if window := modelContextWindow(context.Background(), provider, "local-model"); window != 65536 {
		t.Errorf("context window = %d, want 65536", window)
	}
}

func TestCompletionRecoversFromContextOverflowOnce(t *testing.T) {
	database := openTestDatabase(t)
	useModelsDevService(t, nil)
	var mainRequests int
	var summaryRequests int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		text := string(body)
		if strings.Contains(text, "You summarize an ongoing conversation") {
			summaryRequests++
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "summary", "model": "main-model",
				"output": []map[string]any{{"type": "message", "role": "assistant",
					"content": []map[string]string{{"type": "output_text", "text": "## Objective\nRecover."}}}},
				"usage": map[string]int{"input_tokens": 120, "output_tokens": 20},
			})
			return
		}
		mainRequests++
		if mainRequests == 1 {
			w.WriteHeader(http.StatusBadRequest)
			// Exact llama-server wording used by the local Inkling models.
			_, _ = w.Write([]byte(`{"error":{"message":"request (66573 tokens) exceeds the available context size (65536 tokens), try increasing it.","type":"invalid_request_error"}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "answer", "model": "main-model",
			"output": []map[string]any{{"type": "message", "role": "assistant",
				"content": []map[string]string{{"type": "output_text", "text": "Recovered answer"}}}},
			"usage": map[string]int{"input_tokens": 12, "output_tokens": 4},
		})
	}))
	defer server.Close()
	t.Setenv("LLM_KEY", "key")
	t.Setenv("LLM_ENDPOINT", server.URL+"/v1/responses")
	t.Setenv("LLM_MODEL", "main-model")
	if _, err := database.Exec(`
		INSERT INTO chats (id) VALUES (1);
		INSERT INTO messages (chat_id, position, role, content) VALUES
			(1, 0, 'user', 'older question'),
			(1, 1, 'assistant', 'older answer')
	`); err != nil {
		t.Fatal(err)
	}
	insertAcceptedUser(t, database, 1, "new question")
	toolCalls := newToolCallStore()
	response := completeForm(t, messageCompletionHandler(database, newTestToolRegistry(t), toolCalls, nil), toolCalls,
		"/messages/complete?chat=1", url.Values{
			"model":   {"main-model"},
			"request": {newToolCallRequest(t, toolCalls, 1)},
		})
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), "Recovered answer") {
		t.Fatalf("completion body = %q", response.Body.String())
	}
	if mainRequests != 2 || summaryRequests != 1 {
		t.Fatalf("requests: main=%d summary=%d, want 2 and 1", mainRequests, summaryRequests)
	}
	if compaction, found, err := kritui_db.GetLatestChatCompaction(context.Background(), database, 1); err != nil || !found || compaction.Summary == "" {
		t.Fatalf("overflow compaction = %#v, %v, %v", compaction, found, err)
	} else if compaction.InputTokens != 120 || compaction.OutputTokens != 20 {
		t.Errorf("compaction usage = %d in, %d out", compaction.InputTokens, compaction.OutputTokens)
	}
}

func TestProviderContextWindowEnablesAutomaticCompaction(t *testing.T) {
	useModelsDevService(t, nil)
	database := openTestDatabase(t)
	var summaryRequests int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"id":"local-model","context_length":2000}]}`))
			return
		}
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), "You summarize an ongoing conversation") {
			summaryRequests++
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "resp", "model": "local-model",
			"output": []map[string]any{{"type": "message", "role": "assistant",
				"content": []map[string]string{{"type": "output_text", "text": "## Objective\nLocal summary."}}}},
			"usage": map[string]int{"input_tokens": 9, "output_tokens": 3},
		})
	}))
	defer server.Close()
	provider := providerEntry{ID: kritui_db.EnvProviderID, Endpoint: server.URL + "/v1/responses", APIKey: "local"}
	if models, _ := listProviderModels(context.Background(), provider, ""); len(models) != 1 {
		t.Fatalf("models = %#v", models)
	}
	long := strings.Repeat("word ", 2000)
	if _, err := database.Exec(`
		INSERT INTO chats (id) VALUES (1);
		INSERT INTO messages (chat_id, position, role, content) VALUES
			(1, 0, 'user', ?),
			(1, 1, 'assistant', ?),
			(1, 2, 'user', 'latest')
	`, long, long); err != nil {
		t.Fatal(err)
	}
	snapshot, err := kritui_db.GetMessageSnapshot(context.Background(), database, 1)
	if err != nil {
		t.Fatal(err)
	}
	outcome, err := maybeCompactChat(context.Background(), database, 1, provider, "local-model", snapshot.Messages, false, 0)
	if err != nil {
		t.Fatalf("automatic compaction: %v", err)
	}
	if !outcome.created || summaryRequests != 1 {
		t.Fatalf("outcome = %#v, summary requests = %d", outcome, summaryRequests)
	}
}

func TestPrecomputedCompactionIsUsedInsteadOfSecondSummary(t *testing.T) {
	useModelsDevService(t, nil)
	database := openTestDatabase(t)
	provider := providerEntry{ID: kritui_db.EnvProviderID, Endpoint: "", APIKey: "key"}
	var summaryRequests int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), "You summarize an ongoing conversation") {
			summaryRequests++
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "summary", "model": "main-model",
			"output": []map[string]any{{"type": "message", "role": "assistant",
				"content": []map[string]string{{"type": "output_text", "text": "## Objective\nPrecomputed."}}}},
			"usage": map[string]int{"input_tokens": 50, "output_tokens": 8},
		})
	}))
	defer server.Close()
	provider.Endpoint = server.URL + "/v1/responses"
	rememberContextWindow(provider, "main-model", 2000)
	long := strings.Repeat("word ", 500)
	if _, err := database.Exec(`
		INSERT INTO chats (id) VALUES (1);
		INSERT INTO messages (chat_id, position, role, content) VALUES
			(1, 0, 'user', ?),
			(1, 1, 'assistant', ?),
			(1, 2, 'user', 'latest')
	`, long, long); err != nil {
		t.Fatal(err)
	}
	snapshot, err := kritui_db.GetMessageSnapshot(context.Background(), database, 1)
	if err != nil {
		t.Fatal(err)
	}
	precomputeCompaction(context.Background(), database, 1, provider, "main-model", snapshot.Messages, 0)
	precomputedMu.Lock()
	_, held := precomputedByChat[compactionCacheKey{database: database, chatID: 1}]
	precomputedMu.Unlock()
	if !held {
		t.Fatal("precompute did not hold a summary")
	}
	if _, err := database.Exec(`INSERT INTO messages (chat_id, position, role, content) VALUES (1, 3, 'user', ?)`, strings.Repeat("more ", 700)); err != nil {
		t.Fatal(err)
	}
	snapshot, err = kritui_db.GetMessageSnapshot(context.Background(), database, 1)
	if err != nil {
		t.Fatal(err)
	}
	outcome, err := maybeCompactChat(context.Background(), database, 1, provider, "main-model", snapshot.Messages, false, 0)
	if err != nil {
		t.Fatalf("use precomputed compaction: %v", err)
	}
	if !outcome.created {
		t.Fatal("precomputed compaction was not applied")
	}
	if summaryRequests != 1 {
		t.Errorf("summary requests = %d, want only the precompute call", summaryRequests)
	}
}

func TestChooseKeepStartHandlesOneLongToolTurn(t *testing.T) {
	database := openTestDatabase(t)
	if _, err := database.Exec(`
		INSERT INTO chats (id) VALUES (1);
		INSERT INTO messages (chat_id, position, role, content) VALUES (1, 0, 'user', 'question');
	`); err != nil {
		t.Fatal(err)
	}
	for index := 0; index < 4; index++ {
		if _, err := database.Exec(`
			INSERT INTO messages (chat_id, position, role, content, tool_call_id)
			VALUES (1, ?, 'assistant', 'working', NULL), (1, ?, 'tool', ?, ?)
		`, index*2+1, index*2+2, strings.Repeat("tool ", 5000), "call-"+strconv.Itoa(index)); err != nil {
			t.Fatal(err)
		}
	}
	snapshot, err := kritui_db.GetMessageSnapshot(context.Background(), database, 1)
	if err != nil {
		t.Fatal(err)
	}
	start := chooseKeepStart(snapshot.Messages, 15000, 0)
	if start <= 0 || start >= len(snapshot.Messages) {
		t.Fatalf("keep start = %d for %d messages, want a later boundary", start, len(snapshot.Messages))
	}
	if snapshot.Messages[start].Role == "tool" {
		t.Fatalf("keep start %d begins with a tool result", start)
	}
}

func TestChooseKeepStartAdvancesPastPreviousCheckpoint(t *testing.T) {
	database := openTestDatabase(t)
	if _, err := database.Exec(`
		INSERT INTO chats (id) VALUES (1);
		INSERT INTO messages (chat_id, position, role, content) VALUES
			(1, 0, 'user', 'first question'),
			(1, 1, 'assistant', 'first answer'),
			(1, 2, 'user', 'second question');
	`); err != nil {
		t.Fatal(err)
	}
	for index := 0; index < 4; index++ {
		if _, err := database.Exec(`
			INSERT INTO messages (chat_id, position, role, content, tool_call_id)
			VALUES (1, ?, 'assistant', 'working', NULL), (1, ?, 'tool', ?, ?)
		`, index*2+3, index*2+4, strings.Repeat("tool ", 5000), "call-"+strconv.Itoa(index)); err != nil {
			t.Fatal(err)
		}
	}
	snapshot, err := kritui_db.GetMessageSnapshot(context.Background(), database, 1)
	if err != nil {
		t.Fatal(err)
	}
	previousStart := 2
	start := chooseKeepStart(snapshot.Messages, 15000, previousStart)
	if start <= previousStart {
		t.Fatalf("keep start = %d, previous = %d; compaction would not advance", start, previousStart)
	}
}

func TestForcedCompactionHandlesOneLongToolTurn(t *testing.T) {
	database := openTestDatabase(t)
	server := compactionProviderServer(t, "## Objective\nContinue after the tool work.")
	provider := providerEntry{ID: kritui_db.EnvProviderID, Endpoint: server.URL + "/v1/responses", APIKey: "test-key"}
	if _, err := database.Exec(`
		INSERT INTO chats (id) VALUES (1);
		INSERT INTO messages (chat_id, position, role, content) VALUES (1, 0, 'user', 'question');
	`); err != nil {
		t.Fatal(err)
	}
	for index := 0; index < 4; index++ {
		if _, err := database.Exec(`
			INSERT INTO messages (chat_id, position, role, content, tool_call_id)
			VALUES (1, ?, 'assistant', 'working', NULL), (1, ?, 'tool', ?, ?)
		`, index*2+1, index*2+2, strings.Repeat("tool ", 5000), "call-"+strconv.Itoa(index)); err != nil {
			t.Fatal(err)
		}
	}
	snapshot, err := kritui_db.GetMessageSnapshot(context.Background(), database, 1)
	if err != nil {
		t.Fatal(err)
	}
	outcome, err := maybeCompactChat(context.Background(), database, 1, provider, "main-model", snapshot.Messages, true, 0)
	if err != nil {
		t.Fatalf("force compaction: %v", err)
	}
	if !outcome.created {
		t.Fatal("forced compaction did not create a checkpoint")
	}
	var keepRole string
	if err := database.QueryRow(`SELECT role FROM messages WHERE id = ?`, outcome.compaction.KeepMessageID).Scan(&keepRole); err != nil {
		t.Fatal(err)
	}
	if keepRole == "tool" {
		t.Fatalf("checkpoint keeps tool message %d without its assistant call", outcome.compaction.KeepMessageID)
	}
	if len(outcome.messages) >= len(snapshot.Messages) {
		t.Fatalf("outbound messages = %d, stored = %d; compaction did not shorten context", len(outcome.messages), len(snapshot.Messages))
	}
}

func TestCompactionFallsBackToChatModelWhenSummaryModelUnavailable(t *testing.T) {
	database := openTestDatabase(t)
	var requestedModels []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var request struct {
			Model string `json:"model"`
		}
		_ = json.Unmarshal(body, &request)
		requestedModels = append(requestedModels, request.Model)
		w.Header().Set("Content-Type", "application/json")
		if request.Model != "main-model" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"model not found"}}`))
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "summary", "model": "main-model",
			"output": []map[string]any{{"type": "message", "role": "assistant",
				"content": []map[string]string{{"type": "output_text", "text": "## Objective\nFallback summary."}}}},
		})
	}))
	defer server.Close()
	provider := providerEntry{ID: kritui_db.EnvProviderID, Endpoint: server.URL + "/v1/responses", APIKey: "test-key"}
	if _, err := database.Exec(`
		INSERT INTO chats (id) VALUES (1);
		INSERT INTO messages (chat_id, position, role, content) VALUES (1, 0, 'user', 'question');
		UPDATE settings SET compaction_model = 'missing-model' WHERE id = 1;
	`); err != nil {
		t.Fatal(err)
	}
	for index := 0; index < 6; index++ {
		if _, err := database.Exec(`
			INSERT INTO messages (chat_id, position, role, content, tool_call_id)
			VALUES (1, ?, 'assistant', 'working', NULL), (1, ?, 'tool', ?, ?)
		`, index*2+1, index*2+2, strings.Repeat("tool ", 2500), "call-"+strconv.Itoa(index)); err != nil {
			t.Fatal(err)
		}
	}
	snapshot, err := kritui_db.GetMessageSnapshot(context.Background(), database, 1)
	if err != nil {
		t.Fatal(err)
	}
	outcome, err := maybeCompactChat(context.Background(), database, 1, provider, "main-model", snapshot.Messages, true, 0)
	if err != nil {
		t.Fatalf("compaction fallback: %v", err)
	}
	if !outcome.created {
		t.Fatal("compaction did not create a checkpoint")
	}
	if !slices.Contains(requestedModels, "missing-model") || !slices.Contains(requestedModels, "main-model") {
		t.Fatalf("requested models = %v, want summary model then chat model", requestedModels)
	}
}

func TestModelContextWindowFetchesProviderModelsOnDemand(t *testing.T) {
	useModelsDevService(t, nil)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"main-model","context_length":32768}]}`))
	}))
	defer server.Close()
	provider := providerEntry{ID: 4242, Name: "Test", Endpoint: server.URL + "/v1/chat/completions", APIKey: "test-key"}
	if got := modelContextWindow(context.Background(), provider, "main-model"); got != 32768 {
		t.Fatalf("context window = %d, want 32768", got)
	}
}

const (
	compactionFirstTurnWindow       = 24_000
	compactionFirstTurnProviderMax  = 22_000
	compactionFirstTurnToolBodySize = 20_000
)

type compactionFirstTurnTool struct {
	mu     sync.Mutex
	counts map[string]int
}

func (tool *compactionFirstTurnTool) Definition() tools.Definition {
	return tools.Definition{
		Name:        "lookup",
		Description: "Returns a deterministic large fixture result.",
		Parameters:  json.RawMessage(`{"type":"object","properties":{"key":{"type":"string"}},"required":["key"]}`),
	}
}

func (tool *compactionFirstTurnTool) Execute(_ context.Context, arguments json.RawMessage) (string, error) {
	var input struct {
		Key string `json:"key"`
	}
	if err := json.Unmarshal(arguments, &input); err != nil {
		return "", err
	}
	if strings.TrimSpace(input.Key) == "" {
		return "", fmt.Errorf("lookup key is required")
	}
	tool.mu.Lock()
	tool.counts[input.Key]++
	tool.mu.Unlock()
	return compactionFirstTurnToolResult(input.Key), nil
}

func (tool *compactionFirstTurnTool) snapshotCounts() map[string]int {
	tool.mu.Lock()
	defer tool.mu.Unlock()
	counts := make(map[string]int, len(tool.counts))
	for key, count := range tool.counts {
		counts[key] = count
	}
	return counts
}

func compactionFirstTurnCallID(prefix string, index int) string {
	return "call-" + strings.ToLower(prefix) + "-" + strconv.Itoa(index)
}

func compactionFirstTurnKey(prefix string, index int) string {
	return prefix + strconv.Itoa(index)
}

func compactionFirstTurnToolResult(key string) string {
	marker := "TOOL-RESULT-" + key + "|"
	if strings.HasPrefix(key, "C") {
		return marker + "small final tool output"
	}
	fill := byte('x')
	if key != "" {
		fill = key[0] | 0x20
	}
	if len(marker) >= compactionFirstTurnToolBodySize {
		return marker
	}
	return marker + strings.Repeat(string(fill), compactionFirstTurnToolBodySize-len(marker))
}

type compactionFirstTurnProviderRequest struct {
	kind     string
	tokens   int
	messages []llm.Message
}

type compactionFirstTurnProvider struct {
	mu               sync.Mutex
	mainRequests     int
	summaryRequests  int
	overflowRequests int
	requests         []compactionFirstTurnProviderRequest
	summaryText      string
}

func (provider *compactionFirstTurnProvider) snapshotRequests() []compactionFirstTurnProviderRequest {
	provider.mu.Lock()
	defer provider.mu.Unlock()
	return slices.Clone(provider.requests)
}

func (provider *compactionFirstTurnProvider) requestCounts() (main, summary, overflow int) {
	provider.mu.Lock()
	defer provider.mu.Unlock()
	return provider.mainRequests, provider.summaryRequests, provider.overflowRequests
}

func (provider *compactionFirstTurnProvider) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet || strings.HasSuffix(r.URL.Path, "/models") {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, fmt.Sprintf(`{"data":[{"id":"main-model","context_length":%d}]}`, compactionFirstTurnWindow))
		return
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "read request", http.StatusBadRequest)
		return
	}
	var request struct {
		Messages []llm.Message     `json:"messages"`
		Tools    []json.RawMessage `json:"tools"`
	}
	if err := json.Unmarshal(body, &request); err != nil {
		http.Error(w, "decode request", http.StatusBadRequest)
		return
	}
	tokens := 0
	summaryRequest := false
	for _, message := range request.Messages {
		tokens += estimateTextTokens(message.Content)
		for _, call := range message.ToolCalls {
			tokens += estimateTextTokens(call.Function.Name)
			tokens += estimateTextTokens(call.Function.Arguments)
		}
		if message.Role == "system" && strings.Contains(message.Content, "You summarize an ongoing conversation") {
			summaryRequest = true
		}
	}
	for _, definition := range request.Tools {
		tokens += estimateTextTokens(string(definition))
	}

	provider.mu.Lock()
	if summaryRequest {
		provider.summaryRequests++
		provider.requests = append(provider.requests, compactionFirstTurnProviderRequest{
			kind: "summary", tokens: tokens, messages: slices.Clone(request.Messages),
		})
		provider.mu.Unlock()
		writeCompactionFirstTurnResponse(w, map[string]any{
			"id": "compaction-summary", "model": "main-model",
			"choices": []map[string]any{{
				"message":       map[string]any{"role": "assistant", "content": provider.summaryText},
				"finish_reason": "stop",
			}},
			"usage": map[string]int{"prompt_tokens": 321, "completion_tokens": 45, "total_tokens": 366},
		})
		return
	}
	if tokens > compactionFirstTurnProviderMax {
		provider.overflowRequests++
		provider.requests = append(provider.requests, compactionFirstTurnProviderRequest{
			kind: "overflow", tokens: tokens, messages: slices.Clone(request.Messages),
		})
		provider.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":{"message":"request (66573 tokens) exceeds the available context size (65536 tokens), try increasing it.","type":"invalid_request_error"}}`)
		return
	}
	provider.mainRequests++
	mainRequest := provider.mainRequests
	provider.requests = append(provider.requests, compactionFirstTurnProviderRequest{
		kind: "main", tokens: tokens, messages: slices.Clone(request.Messages),
	})
	provider.mu.Unlock()

	var calls []map[string]any
	switch mainRequest {
	case 1:
		calls = compactionFirstTurnToolCalls("A", 3)
	case 2:
		calls = compactionFirstTurnToolCalls("B", 3)
	case 3:
		calls = compactionFirstTurnToolCalls("C", 1)
	default:
		writeCompactionFirstTurnResponse(w, map[string]any{
			"id": "final-answer", "model": "main-model",
			"choices": []map[string]any{{
				"message":       map[string]any{"role": "assistant", "content": "Final answer after compacted tool work."},
				"finish_reason": "stop",
			}},
			"usage": map[string]int{"prompt_tokens": tokens, "completion_tokens": 8, "total_tokens": tokens + 8},
		})
		return
	}
	writeCompactionFirstTurnResponse(w, map[string]any{
		"id": "tool-round-" + strconv.Itoa(mainRequest), "model": "main-model",
		"choices": []map[string]any{{
			"message":       map[string]any{"role": "assistant", "content": "", "tool_calls": calls},
			"finish_reason": "tool_calls",
		}},
		"usage": map[string]int{"prompt_tokens": tokens, "completion_tokens": 20, "total_tokens": tokens + 20},
	})
}

func compactionFirstTurnToolCalls(prefix string, count int) []map[string]any {
	calls := make([]map[string]any, 0, count)
	for index := 1; index <= count; index++ {
		calls = append(calls, map[string]any{
			"id":   compactionFirstTurnCallID(prefix, index),
			"type": "function",
			"function": map[string]any{
				"name":      "lookup",
				"arguments": fmt.Sprintf(`{"key":%q}`, compactionFirstTurnKey(prefix, index)),
			},
		})
	}
	return calls
}

func writeCompactionFirstTurnResponse(w http.ResponseWriter, response map[string]any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(response)
}

func compactionFirstTurnMessageText(messages []llm.Message) string {
	var text strings.Builder
	for _, message := range messages {
		text.WriteString(message.Content)
		text.WriteByte('\n')
	}
	return text.String()
}

func compactionFirstTurnHasToolCalls(message llm.Message, callIDs ...string) bool {
	seen := make(map[string]bool, len(message.ToolCalls))
	for _, call := range message.ToolCalls {
		seen[call.ID] = true
	}
	for _, callID := range callIDs {
		if !seen[callID] {
			return false
		}
	}
	return true
}

func compactionFirstTurnToolContent(messages []llm.Message, callID string) (string, bool) {
	for _, message := range messages {
		if message.Role == "tool" && message.ToolCallID == callID {
			return message.Content, true
		}
	}
	return "", false
}

func TestCompletionCompactsOversizedToolHeavyFirstTurnBeforeProviderLimit(t *testing.T) {
	database := openTestDatabase(t)
	const chatID int64 = 1
	seedCurrentChat(t, database, chatID)
	const prompt = "Keep this exact original prompt while the first turn runs a long tool loop."
	insertAcceptedUser(t, database, chatID, prompt)
	const summaryText = "## Objective\nFinish the tool-heavy first turn without losing the prompt or the latest tool batch."

	provider := &compactionFirstTurnProvider{summaryText: summaryText}
	server := httptest.NewServer(provider)
	defer server.Close()
	useModelsDevService(t, newCatalogService(t, catalogFixture(server.URL+"/v1", "main-model",
		fmt.Sprintf(`{"name":"Test","limit":{"context":%d}}`, compactionFirstTurnWindow))))
	t.Setenv("LLM_KEY", "test-key")
	t.Setenv("LLM_ENDPOINT", server.URL+"/v1/chat/completions")
	t.Setenv("LLM_MODEL", "main-model")

	tool := &compactionFirstTurnTool{counts: make(map[string]int)}
	registry, err := tools.NewRegistry(tool)
	if err != nil {
		t.Fatalf("create tool registry: %v", err)
	}
	toolCalls := newToolCallStore()
	response := completeForm(t, messageCompletionHandler(database, registry, toolCalls, nil), toolCalls,
		"/messages/complete?chat=1", url.Values{
			"model":   {"main-model"},
			"request": {newToolCallRequest(t, toolCalls, chatID)},
			"tool":    {"lookup"},
		})
	if response.Code != http.StatusOK {
		t.Fatalf("completion status = %d; body = %q", response.Code, response.Body.String())
	}
	requireContains(t, response.Body.String(), "Final answer after compacted tool work.")

	requests := provider.snapshotRequests()
	var mainIndices []int
	summaryIndex, overflowIndex := -1, -1
	for index, request := range requests {
		switch request.kind {
		case "main":
			mainIndices = append(mainIndices, index)
		case "summary":
			if summaryIndex < 0 {
				summaryIndex = index
			}
		case "overflow":
			if overflowIndex < 0 {
				overflowIndex = index
			}
		}
	}
	if overflowIndex >= 0 {
		t.Fatalf("provider overflowed at request %d; proactive compaction did not run before the fake limit", overflowIndex)
	}
	if summaryIndex < 0 {
		t.Fatal("completion never requested a compaction summary")
	}
	if len(mainIndices) != 4 {
		t.Fatalf("main provider requests = %d, want 4 (two tool rounds, one summary, one reapply round)", len(mainIndices))
	}
	if !(mainIndices[1] < summaryIndex && summaryIndex < mainIndices[2]) {
		t.Fatalf("summary request index = %d, main request indices = %v; want summary after the second tool round and before the reapply round", summaryIndex, mainIndices)
	}
	if main, summary, overflow := provider.requestCounts(); main != 4 || summary != 1 || overflow != 0 {
		t.Fatalf("provider request counts = %d main, %d summary, %d overflow; want 4, 1, 0", main, summary, overflow)
	}

	compacted := requests[mainIndices[2]]
	if compacted.tokens >= compactionFirstTurnProviderMax {
		t.Fatalf("compacted main request tokens = %d, fake limit = %d", compacted.tokens, compactionFirstTurnProviderMax)
	}
	checkpointIndex, promptIndex, batchIndex := -1, -1, -1
	for index, message := range compacted.messages {
		switch {
		case message.Role == "user" && strings.Contains(message.Content, "<conversation-checkpoint>"):
			checkpointIndex = index
		case message.Role == "user" && message.Content == prompt:
			promptIndex = index
		case message.Role == "assistant" && compactionFirstTurnHasToolCalls(message,
			compactionFirstTurnCallID("B", 1), compactionFirstTurnCallID("B", 2), compactionFirstTurnCallID("B", 3)):
			batchIndex = index
		}
	}
	if checkpointIndex < 0 {
		t.Fatal("compacted main request has no synthetic checkpoint")
	}
	if promptIndex < 0 {
		t.Fatal("compacted main request lost the exact original user prompt")
	}
	if batchIndex < 0 {
		t.Fatal("compacted main request lost the latest whole assistant tool batch")
	}
	if !(checkpointIndex < promptIndex && promptIndex < batchIndex) {
		t.Fatalf("compacted request order = checkpoint %d, prompt %d, latest batch %d; want checkpoint, pinned prompt, then batch", checkpointIndex, promptIndex, batchIndex)
	}
	if !strings.Contains(compacted.messages[checkpointIndex].Content, summaryText) {
		t.Errorf("checkpoint does not contain the summary: %q", compacted.messages[checkpointIndex].Content)
	}
	for index := 1; index <= 3; index++ {
		callID := compactionFirstTurnCallID("B", index)
		content, found := compactionFirstTurnToolContent(compacted.messages, callID)
		if !found {
			t.Fatalf("compacted request is missing tool result %q", callID)
		}
		if want := compactionFirstTurnToolResult(compactionFirstTurnKey("B", index)); content != want {
			t.Errorf("compacted tool result %q length = %d, want full %d-byte result", callID, len(content), len(want))
		}
	}
	compactedText := compactionFirstTurnMessageText(compacted.messages)
	for index := 1; index <= 3; index++ {
		requireNotContains(t, compactedText, "TOOL-RESULT-"+compactionFirstTurnKey("A", index)+"|")
	}
	for _, message := range compacted.messages {
		for _, call := range message.ToolCalls {
			if strings.HasPrefix(call.ID, "call-a-") {
				t.Errorf("compacted request retained older assistant tool call %q", call.ID)
			}
		}
	}

	reapplied := requests[mainIndices[3]]
	reappliedText := compactionFirstTurnMessageText(reapplied.messages)
	requireContains(t, reappliedText, "<conversation-checkpoint>", prompt)
	if !strings.Contains(reappliedText, compactionFirstTurnToolResult("C1")) {
		t.Error("reapplied request is missing the final small tool round result")
	}
	for index := 1; index <= 3; index++ {
		callID := compactionFirstTurnCallID("B", index)
		content, found := compactionFirstTurnToolContent(reapplied.messages, callID)
		if !found {
			t.Fatalf("reapplied request is missing kept tool result %q", callID)
		}
		if want := compactionFirstTurnToolResult(compactionFirstTurnKey("B", index)); content != want {
			t.Errorf("reapplied tool result %q length = %d, want full %d-byte result", callID, len(content), len(want))
		}
		requireNotContains(t, reappliedText, "TOOL-RESULT-"+compactionFirstTurnKey("A", index)+"|")
	}
	if main, summary, overflow := provider.requestCounts(); main != 4 || summary != 1 || overflow != 0 {
		t.Fatalf("checkpoint was not reapplied cleanly: counts = %d main, %d summary, %d overflow", main, summary, overflow)
	}

	counts := tool.snapshotCounts()
	wantKeys := []string{"A1", "A2", "A3", "B1", "B2", "B3", "C1"}
	if len(counts) != len(wantKeys) {
		t.Fatalf("tool keys = %v, want exactly %v", counts, wantKeys)
	}
	for _, key := range wantKeys {
		if counts[key] != 1 {
			t.Errorf("tool %q executed %d times, want once", key, counts[key])
		}
	}

	stored, err := kritui_db.GetMessages(context.Background(), database, chatID)
	if err != nil {
		t.Fatalf("load stored messages: %v", err)
	}
	storedToolResults := make(map[string]string)
	for _, message := range stored {
		if message.Role == "tool" {
			storedToolResults[message.ToolCallID] = message.Content
		}
	}
	for _, key := range wantKeys {
		prefix := string(key[0])
		index, err := strconv.Atoi(string(key[1]))
		if err != nil {
			t.Fatalf("parse tool key %q: %v", key, err)
		}
		callID := compactionFirstTurnCallID(prefix, index)
		content, found := storedToolResults[callID]
		if !found {
			t.Fatalf("stored conversation lost tool result %q", callID)
		}
		if want := compactionFirstTurnToolResult(key); content != want {
			t.Errorf("stored tool result %q was rewritten: length %d, want %d", callID, len(content), len(want))
		}
	}

	compaction, found, err := kritui_db.GetLatestChatCompaction(context.Background(), database, chatID)
	if err != nil {
		t.Fatalf("load latest compaction: %v", err)
	}
	if !found {
		t.Fatal("no compaction checkpoint was stored")
	}
	if compaction.Summary != summaryText {
		t.Errorf("stored summary = %q, want %q", compaction.Summary, summaryText)
	}
	if compaction.InputTokens != 321 || compaction.OutputTokens != 45 {
		t.Errorf("stored compaction usage = %d in, %d out; want summary usage 321/45", compaction.InputTokens, compaction.OutputTokens)
	}
	var keepRole string
	if err := database.QueryRow(`SELECT role FROM messages WHERE id = ?`, compaction.KeepMessageID).Scan(&keepRole); err != nil {
		t.Fatalf("load kept message: %v", err)
	}
	if keepRole != "assistant" {
		t.Errorf("kept message role = %q, want assistant at the start of the latest whole batch", keepRole)
	}
	rows, err := database.Query(`SELECT call_id FROM message_tool_calls WHERE message_id = ? ORDER BY position`, compaction.KeepMessageID)
	if err != nil {
		t.Fatalf("load kept tool calls: %v", err)
	}
	defer rows.Close()
	var keptCalls []string
	for rows.Next() {
		var callID string
		if err := rows.Scan(&callID); err != nil {
			t.Fatalf("scan kept tool call: %v", err)
		}
		keptCalls = append(keptCalls, callID)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate kept tool calls: %v", err)
	}
	wantCalls := []string{
		compactionFirstTurnCallID("B", 1),
		compactionFirstTurnCallID("B", 2),
		compactionFirstTurnCallID("B", 3),
	}
	if !slices.Equal(keptCalls, wantCalls) {
		t.Errorf("kept message tool calls = %v, want the latest whole batch %v", keptCalls, wantCalls)
	}
	var lastRole, lastContent string
	if err := database.QueryRow(`SELECT role, content FROM messages WHERE id = ?`, compaction.LastMessageID).Scan(&lastRole, &lastContent); err != nil {
		t.Fatalf("load compaction last message: %v", err)
	}
	if lastRole != "tool" || lastContent != compactionFirstTurnToolResult("B3") {
		t.Errorf("compaction last message = %q/%d bytes, want the last tool result of the latest batch", lastRole, len(lastContent))
	}
	var compactionCount int
	if err := database.QueryRow(`SELECT COUNT(*) FROM chat_compactions WHERE chat_id = ?`, chatID).Scan(&compactionCount); err != nil {
		t.Fatalf("count compactions: %v", err)
	}
	if compactionCount != 1 {
		t.Errorf("stored compactions = %d, want exactly one proactive checkpoint", compactionCount)
	}
}

func TestAutomaticCompactionDiscoversProviderWindowOnDemand(t *testing.T) {
	database := openTestDatabase(t)
	useModelsDevService(t, nil)
	var modelsRequests int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			modelsRequests++
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"id":"main-model","context_length":2000}]}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "summary", "model": "main-model",
			"output": []map[string]any{{"type": "message", "role": "assistant",
				"content": []map[string]string{{"type": "output_text", "text": "## Objective\nDiscovered window."}}}},
		})
	}))
	defer server.Close()
	provider := providerEntry{ID: 777, Name: "Test", Endpoint: server.URL + "/v1/responses", APIKey: "test-key"}
	long := strings.Repeat("word ", 2000)
	if _, err := database.Exec(`
		INSERT INTO providers (id, user_id, position, name, endpoint) VALUES (777, 1, 0, 'Test', 'https://example.invalid/v1/responses');
		INSERT INTO chats (id) VALUES (1);
		INSERT INTO messages (chat_id, position, role, content) VALUES
			(1, 0, 'user', ?),
			(1, 1, 'assistant', ?),
			(1, 2, 'user', 'latest'),
			(1, 3, 'assistant', 'answer')
	`, long, long); err != nil {
		t.Fatal(err)
	}
	snapshot, err := kritui_db.GetMessageSnapshot(context.Background(), database, 1)
	if err != nil {
		t.Fatal(err)
	}
	outcome, err := maybeCompactChat(context.Background(), database, 1, provider, "main-model", snapshot.Messages, false, 0)
	if err != nil {
		t.Fatalf("automatic compaction: %v", err)
	}
	if !outcome.created {
		t.Fatal("automatic compaction did not use the discovered window")
	}
	if modelsRequests == 0 {
		t.Fatal("provider /models was not queried")
	}
}
