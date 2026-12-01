package app

import (
	"context"
	"testing"

	kritui_db "seesharpsi/kritui/db"
	"seesharpsi/kritui/llm"
)

func TestToolResultElisionMapsCompactedConversationToSnapshot(t *testing.T) {
	database := openTestDatabase(t)
	seedCurrentChat(t, database, 1)
	insertCompactionMessage(t, database, 1, 0, "user", "question", "")
	insertCompactionMessage(t, database, 1, 1, "assistant", "old round", "")
	insertCompactionMessage(t, database, 1, 2, "tool", "old result", "call-old")
	insertCompactionMessage(t, database, 1, 3, "user", "latest question", "")
	keptID := insertCompactionMessage(t, database, 1, 4, "assistant", "kept round", "")
	insertCompactionMessage(t, database, 1, 5, "tool", "kept result", "call-kept")
	insertCompactionToolCall(t, database, keptID, "call-kept", "lookup", `{}`)

	ctx := kritui_db.WithUser(context.Background(), 1)
	snapshot, err := kritui_db.GetMessageSnapshot(ctx, database, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(snapshot.Messages) != 6 || snapshot.Messages[4].ID != keptID {
		t.Fatalf("snapshot messages = %#v", snapshot.Messages)
	}

	// Compaction drops the first four messages and prepends one checkpoint.
	// The conversation therefore submits the kept assistant as index 3
	// including its system message, while it is index 4 in stored history.
	changed, err := applyToolResultElisions(ctx, database, 1, &snapshot, 2, []llm.ToolResultElision{{
		MessageIndex: 3, ToolCallIndex: 0, Elided: true,
	}})
	if err != nil {
		t.Fatalf("apply tool result elision: %v", err)
	}
	if !changed {
		t.Fatal("tool result elision did not change the snapshot")
	}
	if !snapshot.Messages[4].ToolCalls[0].ResultElided {
		t.Fatal("kept assistant tool call was not marked elided")
	}
	var stored int
	if err := database.QueryRowContext(ctx, `
		SELECT result_elided FROM message_tool_calls WHERE message_id = ?
	`, keptID).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if stored != 1 {
		t.Fatalf("stored result_elided = %d, want 1", stored)
	}
}
