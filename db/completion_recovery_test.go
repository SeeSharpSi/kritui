package kritui_db

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"seesharpsi/kritui/llm"
)

func TestRecoverInterruptedBatch(t *testing.T) {
	path := filepath.Join(t.TempDir(), "chat.db")
	db := openMessagesTestDatabase(t, path)
	ctx := encryptedInboxTestContext(t)
	if _, err := db.Exec("INSERT INTO chats(id) VALUES(1)"); err != nil {
		t.Fatal(err)
	}
	if _, err := InsertMessage(ctx, db, 1, 0, llm.Message{Role: "user", Content: "start"}); err != nil {
		t.Fatal(err)
	}
	if err := SetCompletionState(ctx, db, 1, CompletionState{Model: "model", Pending: true}); err != nil {
		t.Fatal(err)
	}
	snapshot, err := GetMessageSnapshot(ctx, db, 1)
	if err != nil {
		t.Fatal(err)
	}
	a := llm.Message{Role: "assistant", Model: "model"}
	for _, id := range []string{"done", "unknown", "later"} {
		a.ToolCalls = append(a.ToolCalls, llm.ToolCall{ID: id, Type: "function", Function: llm.FunctionCall{Name: "lookup", Arguments: "{}"}})
	}
	results := []llm.Message{{Role: "tool", ToolCallID: "done", Content: "private result"}}
	failure := CompletionFailure{Message: "private diagnostic", RequestID: "abc"}
	foreign := WithUser(ctx, 2)
	if err := SaveToolProgress(foreign, db, 1, snapshot, a, results); !errors.Is(err, ErrConversationConflict) {
		t.Fatalf("foreign progress: %v", err)
	}
	if err := SaveCompletionFailure(foreign, db, 1, failure); !errors.Is(err, ErrConversationConflict) {
		t.Fatalf("foreign failure: %v", err)
	}
	if err := SaveToolProgress(ctx, db, 1, snapshot, a, results); err != nil {
		t.Fatal(err)
	}
	if err := SaveCompletionFailure(ctx, db, 1, failure); err != nil {
		t.Fatal(err)
	}
	var progress, diagnostic string
	if err := db.QueryRow("SELECT tool_progress, failure FROM completion_state WHERE chat_id=1").Scan(&progress, &diagnostic); err != nil {
		t.Fatal(err)
	}
	inboxEncryptedCiphertext(t, progress, "private result")
	inboxEncryptedCiphertext(t, diagnostic, "private diagnostic")
	reopened := openMessagesTestConnection(t, path)
	state, err := GetCompletionState(ctx, reopened, 1)
	if err != nil || state.Failure != failure {
		t.Fatalf("failure after restart: %+v %v", state, err)
	}
	for range 2 {
		if err := RecoverToolProgress(ctx, reopened, 1); err != nil {
			t.Fatal(err)
		}
	}
	m, err := GetMessages(ctx, reopened, 1)
	if err != nil || len(m) != 5 || m[1].Model != "model" || m[2].Content != "private result" || m[3].ToolCallID != "unknown" || !strings.Contains(m[3].Content, "unknown outcome") || !strings.Contains(m[4].Content, "Not started") {
		t.Fatalf("recovered messages: %+v %v", m, err)
	}
	state, err = GetCompletionState(ctx, reopened, 1)
	if err != nil || !state.Pending || state.Failure.Message != "" {
		t.Fatalf("after recovery: %+v %v", state, err)
	}
}

func TestRecoverInterruptedWave(t *testing.T) {
	db := openMessagesTestDatabase(t, "")
	ctx := encryptedInboxTestContext(t)
	if _, err := db.Exec("INSERT INTO chats(id) VALUES(1)"); err != nil {
		t.Fatal(err)
	}
	if _, err := InsertMessage(ctx, db, 1, 0, llm.Message{Role: "user", Content: "start"}); err != nil {
		t.Fatal(err)
	}
	if err := SetCompletionState(ctx, db, 1, CompletionState{Model: "model", Pending: true}); err != nil {
		t.Fatal(err)
	}
	s, err := GetMessageSnapshot(ctx, db, 1)
	if err != nil {
		t.Fatal(err)
	}
	a := llm.Message{Role: "assistant"}
	for _, id := range []string{"one", "two", "later"} {
		a.ToolCalls = append(a.ToolCalls, llm.ToolCall{ID: id, Type: "function", Function: llm.FunctionCall{Name: "lookup", Arguments: "{}"}})
	}
	if err := SaveToolBatch(ctx, db, 1, s, a, nil, 2); err != nil {
		t.Fatal(err)
	}
	if err := RecoverToolProgress(ctx, db, 1); err != nil {
		t.Fatal(err)
	}
	m, err := GetMessages(ctx, db, 1)
	if err != nil || len(m) != 5 || m[2].Content != llm.UnknownToolOutcome || m[3].Content != llm.UnknownToolOutcome || !strings.Contains(m[4].Content, "Not started") {
		t.Fatalf("recovery: %+v %v", m, err)
	}
}
