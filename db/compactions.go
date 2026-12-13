package kritui_db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

const (
	chatCompactionSummaryScope = "chat_compactions.summary"
	maxCompactionSummaryBytes  = 256 << 10
)

// ChatCompaction is one durable conversation summary. Messages before
// KeepMessageID are represented by Summary in outbound requests; stored
// history is never rewritten.
type ChatCompaction struct {
	ID            int64
	ChatID        int64
	ProviderID    int64
	Model         string
	KeepMessageID int64
	LastMessageID int64
	Summary       string
	InputTokens   int
	OutputTokens  int
	Cost          *float64
	CostEstimated bool
}

// ChatCompactionUsage describes the summary request's billed usage.
type ChatCompactionUsage struct {
	InputTokens   int
	OutputTokens  int
	Cost          *float64
	CostEstimated bool
}

// CreateChatCompaction stores a summary checkpoint after verifying that the
// chat, kept message, and provider all belong to the current account.
func CreateChatCompaction(ctx context.Context, database *sql.DB, chatID, providerID int64, model, summary string, keepMessageID int64, usage ChatCompactionUsage) (ChatCompaction, error) {
	summary = strings.TrimSpace(summary)
	if summary == "" {
		return ChatCompaction{}, fmt.Errorf("create chat compaction: summary is required")
	}
	if len([]byte(summary)) > maxCompactionSummaryBytes {
		return ChatCompaction{}, fmt.Errorf("create chat compaction: summary must not exceed %d bytes", maxCompactionSummaryBytes)
	}
	model = strings.TrimSpace(model)
	if len([]byte(model)) > 512 {
		return ChatCompaction{}, fmt.Errorf("create chat compaction: model must not exceed 512 bytes")
	}
	userID, err := requireUserID(ctx)
	if err != nil {
		return ChatCompaction{}, fmt.Errorf("create chat compaction: %w", err)
	}
	tx, err := database.BeginTx(ctx, nil)
	if err != nil {
		return ChatCompaction{}, fmt.Errorf("begin chat compaction: %w", err)
	}
	defer tx.Rollback()

	var owner int64
	if err := tx.QueryRowContext(ctx, `SELECT user_id FROM chats WHERE id = ?`, chatID).Scan(&owner); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ChatCompaction{}, ErrChatNotFound
		}
		return ChatCompaction{}, fmt.Errorf("check compaction chat: %w", err)
	}
	if owner != userID {
		return ChatCompaction{}, ErrChatNotFound
	}
	var keepExists int
	if err := tx.QueryRowContext(ctx, `
		SELECT 1 FROM messages WHERE id = ? AND chat_id = ? AND undo_sequence IS NULL
	`, keepMessageID, chatID).Scan(&keepExists); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ChatCompaction{}, fmt.Errorf("create chat compaction: kept message not found")
		}
		return ChatCompaction{}, fmt.Errorf("check compaction kept message: %w", err)
	}
	var lastMessageID int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(id), 0) FROM messages WHERE chat_id = ? AND undo_sequence IS NULL`, chatID).Scan(&lastMessageID); err != nil {
		return ChatCompaction{}, fmt.Errorf("find compaction last message: %w", err)
	}
	providerValue, err := chatProviderValue(ctx, tx, userID, providerID)
	if err != nil {
		return ChatCompaction{}, fmt.Errorf("create chat compaction: %w", err)
	}
	var modelValue any
	if model != "" {
		modelValue = model
	}

	var costValue any
	if usage.Cost != nil {
		costValue = *usage.Cost
	}
	result, err := tx.ExecContext(ctx, `
		INSERT INTO chat_compactions (chat_id, provider_id, model, keep_message_id, last_message_id, summary,
			input_tokens, output_tokens, cost, cost_estimated)
		VALUES (?, ?, ?, ?, ?, 'pending', ?, ?, ?, ?)
	`, chatID, providerValue, modelValue, keepMessageID, lastMessageID,
		usage.InputTokens, usage.OutputTokens, costValue, usage.CostEstimated)
	if err != nil {
		return ChatCompaction{}, fmt.Errorf("insert chat compaction: %w", err)
	}
	id, err := result.LastInsertId()
	if err != nil {
		return ChatCompaction{}, fmt.Errorf("get chat compaction ID: %w", err)
	}
	sealed, err := EncryptStorageText(ctx, chatCompactionSummaryScope, strconv.FormatInt(id, 10), summary)
	if err != nil {
		return ChatCompaction{}, fmt.Errorf("encrypt chat compaction summary: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE chat_compactions SET summary = ? WHERE id = ?`, sealed, id); err != nil {
		return ChatCompaction{}, fmt.Errorf("store chat compaction summary: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return ChatCompaction{}, fmt.Errorf("commit chat compaction: %w", err)
	}
	compaction := ChatCompaction{
		ID:            id,
		ChatID:        chatID,
		Model:         model,
		KeepMessageID: keepMessageID,
		LastMessageID: lastMessageID,
		Summary:       summary,
		InputTokens:   usage.InputTokens,
		OutputTokens:  usage.OutputTokens,
		Cost:          usage.Cost,
		CostEstimated: usage.CostEstimated,
	}
	if providerValue != nil {
		compaction.ProviderID = providerID
	}
	return compaction, nil
}

// GetLatestChatCompaction returns the newest summary whose kept message still
// exists. A deleted kept message invalidates that checkpoint; an older valid
// checkpoint may still describe the conversation.
func GetLatestChatCompaction(ctx context.Context, database *sql.DB, chatID int64) (ChatCompaction, bool, error) {
	userID, err := requireUserID(ctx)
	if err != nil {
		return ChatCompaction{}, false, fmt.Errorf("get chat compaction: %w", err)
	}
	var compaction ChatCompaction
	var providerID, inputTokens, outputTokens sql.NullInt64
	var model, sealed sql.NullString
	var cost sql.NullFloat64
	err = database.QueryRowContext(ctx, `
		SELECT compactions.id, compactions.chat_id, compactions.provider_id,
			compactions.model, compactions.keep_message_id,
			COALESCE(compactions.last_message_id, (SELECT MAX(id) FROM messages
				WHERE chat_id = compactions.chat_id AND undo_sequence IS NULL)), compactions.summary,
			compactions.input_tokens, compactions.output_tokens, compactions.cost, compactions.cost_estimated
		FROM chat_compactions AS compactions
		JOIN chats ON chats.id = compactions.chat_id
		JOIN messages kept ON kept.id = compactions.keep_message_id
			AND kept.chat_id = compactions.chat_id AND kept.undo_sequence IS NULL
		WHERE compactions.chat_id = ?
			AND chats.user_id = ?
		ORDER BY compactions.id DESC
		LIMIT 1
	`, chatID, userID).Scan(
		&compaction.ID, &compaction.ChatID, &providerID,
		&model, &compaction.KeepMessageID, &compaction.LastMessageID, &sealed,
		&inputTokens, &outputTokens, &cost, &compaction.CostEstimated,
	)
	if errors.Is(err, sql.ErrNoRows) {
		var exists int
		if err := database.QueryRowContext(ctx, `SELECT 1 FROM chats WHERE id = ? AND user_id = ?`, chatID, userID).Scan(&exists); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ChatCompaction{}, false, ErrChatNotFound
			}
			return ChatCompaction{}, false, fmt.Errorf("check chat compaction chat: %w", err)
		}
		return ChatCompaction{}, false, nil
	}
	if err != nil {
		return ChatCompaction{}, false, fmt.Errorf("get chat compaction: %w", err)
	}
	compaction.ProviderID = nullSettingInt64(providerID)
	compaction.InputTokens = int(nullSettingInt64(inputTokens))
	compaction.OutputTokens = int(nullSettingInt64(outputTokens))
	if cost.Valid {
		value := cost.Float64
		compaction.Cost = &value
	}
	compaction.Model = nullSettingString(model)
	compaction.Summary, err = DecryptStorageText(ctx, chatCompactionSummaryScope,
		strconv.FormatInt(compaction.ID, 10), sealed.String)
	if err != nil {
		return ChatCompaction{}, false, fmt.Errorf("decrypt chat compaction summary: %w", err)
	}
	return compaction, true, nil
}

// DeleteChatCompactions invalidates summaries for one owned chat. Edits and
// undo make the previous summary stale, so the next compaction starts fresh.
func DeleteChatCompactions(ctx context.Context, database databaseExecutor, chatID int64) error {
	if err := requireChatOwned(ctx, database, chatID); err != nil {
		return err
	}
	if _, err := database.ExecContext(ctx, `DELETE FROM chat_compactions WHERE chat_id = ?`, chatID); err != nil {
		return fmt.Errorf("delete chat compactions: %w", err)
	}
	return nil
}
