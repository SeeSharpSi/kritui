package kritui_db

import (
	"bytes"
	"context"
	"strings"
	"testing"
)

func TestSetAndGetToolPrompts(t *testing.T) {
	database := openMessagesTestDatabase(t, "")
	ctx := context.Background()
	want := map[string]string{
		"websearch":       "Cite search results.",
		"mcp_server_abc":  "Search the private documentation first.",
		"websearch_extra": "duplicate text",
	}
	if err := SetToolPrompts(ctx, database, want); err != nil {
		t.Fatalf("SetToolPrompts() error: %v", err)
	}
	got, err := GetToolPrompts(ctx, database)
	if err != nil {
		t.Fatalf("GetToolPrompts() error: %v", err)
	}
	for tool, text := range want {
		if got[tool] != text {
			t.Errorf("tool prompt %q = %q, want %q", tool, got[tool], text)
		}
	}
	if err := SetToolPrompts(ctx, database, map[string]string{"websearch": ""}); err != nil {
		t.Fatalf("clear tool prompt: %v", err)
	}
	got, err = GetToolPrompts(ctx, database)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := got["websearch"]; ok {
		t.Errorf("cleared tool prompt remains: %#v", got)
	}
	if got["mcp_server_abc"] == "" {
		t.Errorf("clearing one prompt removed another: %#v", got)
	}
}

func TestToolPromptsEncryptAtRest(t *testing.T) {
	database := openMessagesTestDatabase(t, "")
	cipher, err := NewStorageCipher(bytes.Repeat([]byte{0x6b}, StorageKeySize))
	if err != nil {
		t.Fatal(err)
	}
	ctx := WithStorageCipher(WithUser(context.Background(), 1), cipher)
	if err := SetToolPrompts(ctx, database, map[string]string{"websearch": "Search carefully."}); err != nil {
		t.Fatal(err)
	}
	var stored string
	if err := database.QueryRow(`SELECT text FROM tool_prompts WHERE tool = 'websearch'`).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(stored, "enc:v1:") || strings.Contains(stored, "Search carefully") {
		t.Fatalf("stored tool prompt is not encrypted: %q", stored)
	}
	values, err := GetToolPrompts(ctx, database)
	if err != nil {
		t.Fatal(err)
	}
	if values["websearch"] != "Search carefully." {
		t.Fatalf("decrypted tool prompt = %#v", values)
	}
}

func TestToolPromptTextsOrderAndDeduplication(t *testing.T) {
	values := map[string]string{
		"one":   "Same instruction.",
		"two":   "Same instruction.",
		"three": "Different instruction.",
	}
	got := ToolPromptTexts(values, []string{"two", "one", "missing", "three"})
	if len(got) != 2 || got[0] != "Same instruction." || got[1] != "Different instruction." {
		t.Fatalf("ToolPromptTexts() = %#v", got)
	}
}

func TestRemovingMCPServerPrunesToolPrompt(t *testing.T) {
	database := openMessagesTestDatabase(t, "")
	ctx := context.Background()
	const serverID = "mcp-0123456789abcdef"
	id, name, url := serverID, "Docs", "https://docs.example/mcp"
	insertMCPServerRow(t, database, &id, &name, &url, nil)
	capability := MCPServerCapability(serverID)
	if err := SetToolPrompts(ctx, database, map[string]string{capability: "Consult the docs."}); err != nil {
		t.Fatal(err)
	}
	if err := setMCPServers(ctx, database, nil); err != nil {
		t.Fatal(err)
	}
	prompts, err := GetToolPrompts(ctx, database)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := prompts[capability]; ok {
		t.Fatalf("removed MCP tool prompt remains: %#v", prompts)
	}
}

func TestValidateToolPrompts(t *testing.T) {
	if err := ValidateToolPrompts(map[string]string{"websearch": "Search."}); err != nil {
		t.Fatalf("valid prompts error: %v", err)
	}
	for _, values := range []map[string]string{
		{"": "Search."},
		{"bad tool": "Search."},
		{"websearch": strings.Repeat("x", maxToolPromptTextBytes+1)},
	} {
		if err := ValidateToolPrompts(values); err == nil {
			t.Errorf("ValidateToolPrompts(%#v) returned no error", values)
		}
	}
}
