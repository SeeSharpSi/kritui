package kritui_db

import (
	"context"
	"fmt"
	"strings"
	"unicode"
)

const (
	maxToolPromptNameBytes = 128
	maxToolPromptTextBytes = 16 << 10
)

// GetToolPrompts returns per-tool prompt text keyed by the stable tool name.
// Empty values are omitted.
func GetToolPrompts(ctx context.Context, db rowQueryer) (map[string]string, error) {
	userID, err := requireUserID(ctx)
	if err != nil {
		return nil, fmt.Errorf("get tool prompts: %w", err)
	}
	rows, err := db.QueryContext(ctx, `
		SELECT tool, text
		FROM tool_prompts
		WHERE user_id = ?
	`, userID)
	if err != nil {
		return nil, fmt.Errorf("get tool prompts: %w", err)
	}
	defer rows.Close()

	values := make(map[string]string)
	for rows.Next() {
		var tool, storedText string
		if err := rows.Scan(&tool, &storedText); err != nil {
			return nil, fmt.Errorf("scan tool prompt: %w", err)
		}
		text, err := DecryptStorageText(ctx, "tool_prompts.text", tool, storedText)
		if err != nil {
			return nil, fmt.Errorf("get tool prompt %q: %w", tool, err)
		}
		text = strings.TrimSpace(text)
		if text != "" {
			values[tool] = text
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate tool prompts: %w", err)
	}
	return values, nil
}

// SetToolPrompts upserts submitted prompts. A blank value removes that tool's
// prompt. Callers supply only tools whose fields were submitted.
func SetToolPrompts(ctx context.Context, db settingWriter, values map[string]string) error {
	userID, err := requireUserID(ctx)
	if err != nil {
		return fmt.Errorf("set tool prompts: %w", err)
	}
	if err := ValidateToolPrompts(values); err != nil {
		return fmt.Errorf("set tool prompts: %w", err)
	}
	for tool, text := range values {
		tool = strings.TrimSpace(tool)
		text = strings.TrimSpace(text)
		if text == "" {
			if _, err := db.ExecContext(ctx, `DELETE FROM tool_prompts WHERE user_id = ? AND tool = ?`, userID, tool); err != nil {
				return fmt.Errorf("clear tool prompt %q: %w", tool, err)
			}
			continue
		}
		encrypted, err := EncryptStorageText(ctx, "tool_prompts.text", tool, text)
		if err != nil {
			return fmt.Errorf("set tool prompt %q: %w", tool, err)
		}
		if _, err := db.ExecContext(ctx, `
			INSERT INTO tool_prompts (user_id, tool, text)
			VALUES (?, ?, ?)
			ON CONFLICT (user_id, tool) DO UPDATE SET text = excluded.text
		`, userID, tool, encrypted); err != nil {
			return fmt.Errorf("store tool prompt %q: %w", tool, err)
		}
	}
	return nil
}

// ValidateToolPrompts checks every submitted tool name and prompt size.
func ValidateToolPrompts(values map[string]string) error {
	for tool, text := range values {
		tool = strings.TrimSpace(tool)
		if err := ValidateToolPromptName(tool); err != nil {
			return err
		}
		if len([]byte(strings.TrimSpace(text))) > maxToolPromptTextBytes {
			return fmt.Errorf("tool prompt %q exceeds %d bytes", tool, maxToolPromptTextBytes)
		}
	}
	return nil
}

// ValidateToolPromptName checks the stable tool or MCP capability key used by
// the settings form and prompt lookup.
func ValidateToolPromptName(name string) error {
	if name == "" {
		return fmt.Errorf("tool prompt name is required")
	}
	if len(name) > maxToolPromptNameBytes {
		return fmt.Errorf("tool prompt name %q exceeds %d bytes", name, maxToolPromptNameBytes)
	}
	for _, char := range name {
		if unicode.IsSpace(char) || unicode.IsControl(char) {
			return fmt.Errorf("tool prompt name %q contains whitespace or control characters", name)
		}
	}
	return nil
}

// ToolPromptTexts selects prompt text in submitted tool order and removes
// exact duplicates.
func ToolPromptTexts(values map[string]string, tools []string) []string {
	texts := make([]string, 0, len(tools))
	for _, tool := range tools {
		text := strings.TrimSpace(values[tool])
		if text == "" {
			continue
		}
		duplicate := false
		for _, existing := range texts {
			if existing == text {
				duplicate = true
				break
			}
		}
		if !duplicate {
			texts = append(texts, text)
		}
	}
	return texts
}
