package kritui_db

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"seesharpsi/kritui/llm"
)

const failureScope = "completion_state.failure"
const progressScope = "completion_state.tool_progress"

// llm.Message's wire JSON intentionally omits local usage and provider state.
type toolProgress struct {
	Digest                                              [sha256.Size]byte
	Assistant                                           llm.Message
	Model                                               string
	Metadata                                            *llm.ProviderMetadata `json:",omitempty"`
	Input, Output, Cached, CacheWrite, Reasoning, Total *int
	Cost                                                *float64
	Estimated                                           bool
	Results                                             []llm.Message
	Started                                             int `json:",omitempty"`
}

// SaveToolProgress journals a batch separately from the transcript. The first
// call without a result may be in flight; later calls have not started.
func SaveToolProgress(ctx context.Context, db *sql.DB, chatID int64, snapshot MessageSnapshot, assistant llm.Message, results []llm.Message) error {
	return SaveToolBatch(ctx, db, chatID, snapshot, assistant, results, min(len(assistant.ToolCalls), len(results)+1))
}

// SaveToolBatch reserves a contiguous wave before any tool in it can run.
// Missing results inside that wave are uncertain, never automatically replayed.
func SaveToolBatch(ctx context.Context, db *sql.DB, chatID int64, snapshot MessageSnapshot, assistant llm.Message, results []llm.Message, started int) error {
	if snapshot.chatID != chatID || len(assistant.ToolCalls) == 0 || len(results) > started || started > len(assistant.ToolCalls) {
		return ErrConversationConflict
	}
	progress := toolProgress{
		Started: started,
		Digest:  snapshot.version.digest, Assistant: assistant, Results: results, Model: assistant.Model,
		Input: assistant.InputTokens, Output: assistant.OutputTokens, Cached: assistant.CachedInputTokens,
		CacheWrite: assistant.CacheWriteTokens, Reasoning: assistant.ReasoningTokens, Total: assistant.TotalTokens,
		Cost: assistant.Cost, Estimated: assistant.CostEstimated,
	}
	if !assistant.ProviderMetadata.IsZero() {
		progress.Metadata = &assistant.ProviderMetadata
	}
	sealed, err := encodeRecovery(ctx, chatID, progressScope, progress)
	if err != nil {
		return err
	}
	result, err := db.ExecContext(ctx, `UPDATE completion_state SET tool_progress = ?
		WHERE chat_id = ? AND pending = 1 AND stopped = 0
		AND chat_id IN (SELECT id FROM chats WHERE user_id = ?)`, sealed, chatID, UserID(ctx))
	if err != nil {
		return fmt.Errorf("save tool progress: %w", err)
	}
	return checkPendingUpdate(result)
}

// RecoverToolProgress runs under the worker admission lock. Finish an interrupted
// batch without invoking any tools. CheckpointCompletion validates history and
// clears the journal atomically with insertion of the complete batch.
func RecoverToolProgress(ctx context.Context, db *sql.DB, chatID int64) error {
	var sealed string
	err := db.QueryRowContext(ctx, `SELECT tool_progress FROM completion_state
		WHERE chat_id = ? AND pending = 1 AND stopped = 0 AND tool_progress IS NOT NULL
		AND chat_id IN (SELECT id FROM chats WHERE user_id = ?)`, chatID, UserID(ctx)).Scan(&sealed)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	var p toolProgress
	if err := decodeRecovery(ctx, chatID, progressScope, sealed, &p); err != nil {
		return err
	}
	snapshot, err := GetMessageSnapshot(ctx, db, chatID)
	if err != nil {
		return err
	}
	if p.Digest != snapshot.version.digest {
		return ErrConversationConflict
	}
	a := p.Assistant
	a.Model, a.InputTokens, a.OutputTokens = p.Model, p.Input, p.Output
	a.CachedInputTokens, a.CacheWriteTokens, a.ReasoningTokens = p.Cached, p.CacheWrite, p.Reasoning
	a.TotalTokens, a.Cost, a.CostEstimated = p.Total, p.Cost, p.Estimated
	if p.Metadata != nil {
		a.ProviderMetadata = *p.Metadata
	}
	batch := append([]llm.Message{a}, p.Results...)
	if p.Started == 0 {
		p.Started = len(p.Results) + 1
	} // legacy sequential journal
	for i := len(p.Results); i < len(a.ToolCalls); i++ {
		text := "Tool error: Not started because the batch was interrupted."
		if i < p.Started {
			text = llm.UnknownToolOutcome
		}
		batch = append(batch, llm.Message{Role: "tool", ToolCallID: a.ToolCalls[i].ID, Content: text})
	}
	_, err = CheckpointCompletion(ctx, db, chatID, snapshot, batch, "")
	return err
}

// CompletionFailure contains only the user-facing diagnostic, never the raw error.
type CompletionFailure struct {
	Message   string
	RequestID string
}

func encodeRecovery(ctx context.Context, chatID int64, scope string, recovery any) (string, error) {
	data, err := json.Marshal(recovery)
	if err != nil {
		return "", err
	}
	return EncryptStorageText(ctx, scope, chatStorageRowID(chatID), string(data))
}

func decodeRecovery(ctx context.Context, chatID int64, scope, ciphertext string, dest any) error {
	data, err := DecryptStorageText(ctx, scope, chatStorageRowID(chatID), ciphertext)
	if err != nil {
		return err
	}
	return json.Unmarshal([]byte(data), dest)
}

func SaveCompletionFailure(ctx context.Context, db *sql.DB, chatID int64, failure CompletionFailure) error {
	sealed, err := encodeRecovery(ctx, chatID, failureScope, failure)
	if err != nil {
		return err
	}
	result, err := db.ExecContext(ctx, `UPDATE completion_state SET failure = ?
		WHERE chat_id = ? AND pending = 1 AND stopped = 0
		AND chat_id IN (SELECT id FROM chats WHERE user_id = ?)`, sealed, chatID, UserID(ctx))
	if err != nil {
		return fmt.Errorf("save completion failure: %w", err)
	}
	return checkPendingUpdate(result)
}

func checkPendingUpdate(result sql.Result) error {
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count != 1 {
		return ErrConversationConflict
	}
	return nil
}
