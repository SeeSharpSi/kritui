package app

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"testing"

	kritui_db "seesharpsi/kritui/db"
)

func TestMigrateDatabaseAddsToolPromptsFromVersion43(t *testing.T) {
	database := openTestDatabase(t)
	if _, err := database.Exec(`DROP TABLE tool_prompts; PRAGMA user_version = 43;`); err != nil {
		t.Fatal(err)
	}
	if err := migrateDatabase(database); err != nil {
		t.Fatalf("migrate database: %v", err)
	}
	var version int
	if err := database.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
		t.Fatal(err)
	}
	if version != len(databaseMigrations) {
		t.Fatalf("schema version = %d, want %d", version, len(databaseMigrations))
	}
	var exists int
	if err := database.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'tool_prompts'`).Scan(&exists); err != nil {
		t.Fatal(err)
	}
	if exists != 1 {
		t.Fatal("tool_prompts table was not created")
	}
	if err := migrateDatabase(database); err != nil {
		t.Fatalf("repeat migration: %v", err)
	}
}

func TestSettingsHandlerStoresToolPrompts(t *testing.T) {
	database := openTestDatabase(t)
	seedCurrentChat(t, database, 8)
	t.Setenv("LLM_MODEL", "env-model")
	t.Setenv("LLM_ENDPOINT", "")
	response := postForm(t, settingsHandler(database, newTestToolRegistry(t)), "/settings?chat=8", url.Values{
		"model":                 {"saved-model"},
		"max_tool_rounds":       {"16"},
		"tool_prompt_websearch": {"Search the web carefully."},
		"tool_prompt_webfetch":  {"Fetch the linked page."},
	})
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body = %q", response.Code, response.Body.String())
	}
	prompts, err := kritui_db.GetToolPrompts(context.Background(), database)
	if err != nil {
		t.Fatal(err)
	}
	if prompts["websearch"] != "Search the web carefully." || prompts["webfetch"] != "Fetch the linked page." {
		t.Fatalf("tool prompts = %#v", prompts)
	}
	requireContains(t, response.Body.String(),
		`name="tool_prompt_websearch"`,
		`name="tool_prompt_webfetch"`,
		"Search the web carefully.",
		"Fetch the linked page.",
	)
}

func TestHomeHandlerRendersToolPrompts(t *testing.T) {
	database := openTestDatabase(t)
	seedCurrentChat(t, database, 1)
	if err := kritui_db.SetToolPrompts(context.Background(), database, map[string]string{"websearch": "Search the web carefully."}); err != nil {
		t.Fatal(err)
	}
	response := httptest.NewRecorder()
	homeHandler(database, newTestToolRegistry(t), newTestCommandRegistry(t, database), newToolCallStore())(
		response, httptest.NewRequest(http.MethodGet, "/?chat=1", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d; %s", response.Code, response.Body.String())
	}
	requireContains(t, response.Body.String(),
		`name="tool_prompt_websearch"`,
		"Search the web carefully.",
	)
}

func TestSettingsHandlerStoresMCPToolPrompt(t *testing.T) {
	database := openTestDatabase(t)
	seedCurrentChat(t, database, 8)
	t.Setenv("LLM_MODEL", "env-model")
	t.Setenv("LLM_ENDPOINT", "")
	const serverID = "mcp-0123456789abcdef"
	response := postForm(t, settingsHandler(database, newTestToolRegistry(t)), "/settings?chat=8", url.Values{
		"model":                  {"saved-model"},
		"max_tool_rounds":        {"16"},
		"mcp_form":               {"1"},
		"mcp_id":                 {serverID},
		"mcp_name_" + serverID:   {"Docs"},
		"mcp_url_" + serverID:    {"https://docs.example/mcp"},
		"mcp_prompt_" + serverID: {"Consult the docs."},
	})
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body = %q", response.Code, response.Body.String())
	}
	prompts, err := kritui_db.GetToolPrompts(context.Background(), database)
	if err != nil {
		t.Fatal(err)
	}
	capability := kritui_db.MCPServerCapability(serverID)
	if prompts[capability] != "Consult the docs." {
		t.Fatalf("MCP tool prompt = %#v, want Consult the docs.", prompts)
	}
	requireContains(t, response.Body.String(),
		`name="mcp_prompt_`+serverID+`"`,
		"Consult the docs.",
	)
}

func TestUserMessagesAppendEnabledToolPrompts(t *testing.T) {
	database := openTestDatabase(t)
	ctx := context.Background()
	chatID := seedChat(t, database, "Tool prompt test", nil, nil)
	if err := kritui_db.SetToolPrompts(ctx, database, map[string]string{
		"websearch": "Search the web carefully.",
		"webfetch":  "Fetch the linked page.",
	}); err != nil {
		t.Fatal(err)
	}
	seedPromptAppends(t, database, []kritui_db.PromptAppend{{
		ID: "custom", Name: "Custom", Text: "Use the custom instruction.",
	}})
	stored, err := persistUserMessage(ctx, database, chatID, "Search for this", nil, []string{"websearch"}, []string{"custom"})
	if err != nil {
		t.Fatal(err)
	}
	messages, err := kritui_db.GetMessages(ctx, database, chatID)
	if err != nil {
		t.Fatal(err)
	}
	if len(messages) != 1 {
		t.Fatalf("message count = %d, want 1", len(messages))
	}
	if got, want := messages[0].PromptAppendTexts, []string{"Use the custom instruction.", "Search the web carefully."}; !slices.Equal(got, want) {
		t.Fatalf("stored prompt appends = %#v, want %#v", got, want)
	}

	if err := editUserMessage(ctx, database, chatID, stored.id, "Fetch this", []string{"webfetch"}, []string{"custom"}, kritui_db.CompletionState{}); err != nil {
		t.Fatal(err)
	}
	messages, err = kritui_db.GetMessages(ctx, database, chatID)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := messages[0].PromptAppendTexts, []string{"Use the custom instruction.", "Fetch the linked page."}; !slices.Equal(got, want) {
		t.Fatalf("edited prompt appends = %#v, want %#v", got, want)
	}
}

func TestAdmitPromptSnapshotsToolPrompt(t *testing.T) {
	database := openTestDatabase(t)
	ctx := context.Background()
	chatID := seedChat(t, database, "Admission test", nil, nil)
	if err := kritui_db.SetToolPrompts(ctx, database, map[string]string{"websearch": "Search before answering."}); err != nil {
		t.Fatal(err)
	}
	store := newToolCallStore()
	admission, err := admitPrompt(ctx, database, newTestToolRegistry(t), messageRequest{
		chat: "1", chatID: chatID, model: "test-model", toolNames: []string{"websearch"},
	}, store, "Find this", nil, nil, "", "submission-tool-prompt", "steer")
	if err != nil {
		t.Fatal(err)
	}
	if admission.requestID != "" {
		store.delete(admission.requestID)
	}
	messages, err := kritui_db.GetMessages(ctx, database, chatID)
	if err != nil {
		t.Fatal(err)
	}
	if len(messages) != 1 || !slices.Equal(messages[0].PromptAppendTexts, []string{"Search before answering."}) {
		t.Fatalf("admitted prompt appends = %#v", messages)
	}
}

func TestToolPromptsAreNotAppliedWithoutEnabledTools(t *testing.T) {
	database := openTestDatabase(t)
	ctx := context.Background()
	chatID := seedChat(t, database, "No tool test", nil, nil)
	if err := kritui_db.SetToolPrompts(ctx, database, map[string]string{"websearch": "Search."}); err != nil {
		t.Fatal(err)
	}
	if _, err := persistUserMessage(ctx, database, chatID, "No tools", nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	messages, err := kritui_db.GetMessages(ctx, database, chatID)
	if err != nil {
		t.Fatal(err)
	}
	if len(messages) != 1 || len(messages[0].PromptAppendTexts) != 0 {
		t.Fatalf("messages = %#v, want no tool prompt", messages)
	}
}
