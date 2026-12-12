package app

import (
	"context"
	"database/sql"
	"strings"
	"testing"

	kritui_db "seesharpsi/kritui/db"
)

func TestCompletionRecoveryMigration(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	previous := strings.Replace(schema, "    failure TEXT,\n    tool_progress TEXT,\n", "", 1)
	if strings.Contains(previous, "tool_progress") {
		t.Fatal("fixture still has recovery columns")
	}
	if _, err := db.Exec(previous + `
		PRAGMA user_version = 44;
		INSERT INTO chats(id) VALUES(1);
		INSERT INTO completion_state(chat_id,pending,model) VALUES(1,1,'existing')`); err != nil {
		t.Fatal(err)
	}
	if err := migrateDatabase(db); err != nil {
		t.Fatal(err)
	}
	ctx := kritui_db.WithUser(context.Background(), kritui_db.LegacyOwnerID)
	if err := kritui_db.RecoverToolProgress(ctx, db, 1); err != nil {
		t.Fatal(err)
	}
	state, err := kritui_db.GetCompletionState(ctx, db, 1)
	if err != nil || !state.Pending || state.Model != "existing" || state.Failure.Message != "" {
		t.Fatalf("migrated state = %+v, %v", state, err)
	}
}
