// Command kritui-tear is a minimal standalone harness for exercising Kritui's
// public database operations from a JSON action on stdin.
package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"

	_ "modernc.org/sqlite"

	db "seesharpsi/kritui/db"
	"seesharpsi/kritui/llm"
)

const (
	trialUserID = db.LegacyOwnerID
	trialChatID = 1
	trialModel  = "model"
)

type action struct {
	Op       string   `json:"op"`
	Key      string   `json:"key"`
	Text     string   `json:"text"`
	Delivery string   `json:"delivery"`
	Tool     string   `json:"tool"`
	Tools    []string `json:"tools"`
}

type receiptView struct {
	ID     int64  `json:"id"`
	Key    string `json:"key"`
	Status string `json:"status"`
}

type messageView struct {
	Text    string   `json:"text"`
	Appends []string `json:"appends"`
}

type snapshotView struct {
	Pending          []receiptView     `json:"pending"`
	Messages         []messageView     `json:"messages"`
	SelectedAppends  []string          `json:"selectedAppends"`
	AvailableAppends []string          `json:"availableAppends"`
	ToolPrompts      map[string]string `json:"toolPrompts"`
}

func main() {
	if len(os.Args) != 2 {
		fail(errors.New("usage: kritui-tear /absolute/trial.db"))
	}
	path := os.Args[1]
	if !filepath.IsAbs(path) {
		fail(errors.New("database path must be absolute"))
	}

	cipher, err := db.NewStorageCipher(bytes.Repeat([]byte{0x42}, db.StorageKeySize))
	if err != nil {
		fail(fmt.Errorf("create synthetic storage cipher: %w", err))
	}
	database, err := openDatabase(path)
	if err != nil {
		fail(err)
	}
	defer database.Close()

	ctx := db.WithUser(db.WithStorageCipher(context.Background(), cipher), trialUserID)

	var act action
	if err := json.NewDecoder(os.Stdin).Decode(&act); err != nil {
		fail(fmt.Errorf("decode action: %w", err))
	}

	response, err := run(ctx, database, act)
	if err != nil {
		fail(err)
	}
	if err := json.NewEncoder(os.Stdout).Encode(response); err != nil {
		fail(fmt.Errorf("encode response: %w", err))
	}
}

func openDatabase(path string) (*sql.DB, error) {
	parameters := url.Values{}
	parameters.Add("_pragma", "foreign_keys(1)")
	parameters.Add("_pragma", "busy_timeout(5000)")
	parameters.Add("_txlock", "immediate")
	dataSourceName := (&url.URL{Scheme: "file", Opaque: path, RawQuery: parameters.Encode()}).String()

	database, err := sql.Open("sqlite", dataSourceName)
	if err != nil {
		return nil, fmt.Errorf("open database: %w", err)
	}
	database.SetMaxOpenConns(1)
	database.SetMaxIdleConns(1)
	return database, nil
}

func run(ctx context.Context, database *sql.DB, act action) (any, error) {
	switch act.Op {
	case "init":
		if err := initialize(ctx, database); err != nil {
			return nil, err
		}
		return map[string]any{}, nil
	case "enqueue":
		return enqueue(ctx, database, act)
	case "remove-preset":
		if err := saveBriefPreset(ctx, database, false); err != nil {
			return nil, err
		}
		return map[string]any{}, nil
	case "promote":
		return promote(ctx, database)
	case "set-tool-prompt":
		if err := db.SetToolPrompts(ctx, database, map[string]string{act.Tool: act.Text}); err != nil {
			return nil, fmt.Errorf("set tool prompt: %w", err)
		}
		return map[string]any{}, nil
	case "select-tool-prompts":
		prompts, err := db.GetToolPrompts(ctx, database)
		if err != nil {
			return nil, fmt.Errorf("get tool prompts: %w", err)
		}
		texts := db.ToolPromptTexts(prompts, act.Tools)
		return map[string]any{"texts": texts}, nil
	case "snapshot":
		return snapshot(ctx, database)
	default:
		return nil, fmt.Errorf("unknown operation %q", act.Op)
	}
}

func initialize(ctx context.Context, database *sql.DB) error {
	schema, err := os.ReadFile("db/schema.sql")
	if err != nil {
		return fmt.Errorf("read schema: %w", err)
	}
	if _, err := database.ExecContext(ctx, string(schema)); err != nil {
		return fmt.Errorf("apply schema: %w", err)
	}
	if err := db.UpsertChat(ctx, database, trialChatID, "", nil, nil); err != nil {
		return fmt.Errorf("create trial chat: %w", err)
	}
	if err := saveBriefPreset(ctx, database, true); err != nil {
		return err
	}
	return nil
}

func saveBriefPreset(ctx context.Context, database *sql.DB, include bool) error {
	appends := []db.PromptAppend{}
	if include {
		appends = append(appends, db.PromptAppend{
			ID:   "brief",
			Name: "Brief",
			Text: "Keep it brief.",
		})
	}
	if err := db.SaveSettings(ctx, database, db.SettingsUpdate{
		Model:         trialModel,
		MaxToolRounds: 16,
		PromptAppends: appends,
	}); err != nil {
		return fmt.Errorf("save trial settings: %w", err)
	}
	return nil
}

func enqueue(ctx context.Context, database *sql.DB, act action) (any, error) {
	tx, err := database.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin enqueue prompt: %w", err)
	}
	defer tx.Rollback()

	selected, err := selectedBrief(ctx, tx)
	if err != nil {
		return nil, err
	}

	item := db.InboxItem{
		SubmissionID: act.Key,
		Delivery:     act.Delivery,
		Model:        trialModel,
		AppendIDs:    db.PromptAppendIDs(selected),
		Message: llm.Message{
			Role:              "user",
			Content:           act.Text,
			PromptAppendTexts: promptAppendTexts(selected),
		},
	}
	receipt, err := db.EnqueuePrompt(ctx, tx, trialChatID, item)
	if err != nil {
		return nil, fmt.Errorf("enqueue prompt: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit enqueue prompt: %w", err)
	}
	return map[string]any{
		"receipt": receiptView{
			ID:     receipt.ID,
			Key:    receipt.SubmissionID,
			Status: receipt.Status,
		},
	}, nil
}

func selectedBrief(ctx context.Context, tx *sql.Tx) ([]db.PromptAppend, error) {
	available, err := db.GetPromptAppends(ctx, tx)
	if err != nil {
		return nil, fmt.Errorf("get prompt appends: %w", err)
	}
	found := false
	for _, appendValue := range available {
		if appendValue.ID == "brief" {
			found = true
			break
		}
	}
	if !found {
		return []db.PromptAppend{}, nil
	}
	selected, err := db.SelectPromptAppends(available, []string{"brief"})
	if err != nil {
		return nil, fmt.Errorf("select brief preset: %w", err)
	}
	return selected, nil
}

func promptAppendTexts(values []db.PromptAppend) []string {
	texts := make([]string, 0, len(values))
	for _, value := range values {
		texts = append(texts, value.Text)
	}
	return texts
}

func promote(ctx context.Context, database *sql.DB) (any, error) {
	current, err := db.GetMessageSnapshot(ctx, database, trialChatID)
	if err != nil {
		return nil, fmt.Errorf("get message snapshot: %w", err)
	}
	if _, err := db.CheckpointCompletion(ctx, database, trialChatID, current, nil, "input"); err != nil {
		if errors.Is(err, db.ErrConversationConflict) {
			return map[string]any{"error": "conflict"}, nil
		}
		return nil, fmt.Errorf("checkpoint completion: %w", err)
	}
	return map[string]any{}, nil
}

func snapshot(ctx context.Context, database *sql.DB) (snapshotView, error) {
	inbox, err := db.GetInbox(ctx, database, trialChatID)
	if err != nil {
		return snapshotView{}, fmt.Errorf("get inbox: %w", err)
	}
	view := snapshotView{
		Pending: make([]receiptView, 0, len(inbox)),
	}
	for _, item := range inbox {
		view.Pending = append(view.Pending, receiptView{
			ID:     item.ID,
			Key:    item.SubmissionID,
			Status: item.Status,
		})
	}

	messages, err := db.GetMessages(ctx, database, trialChatID)
	if err != nil {
		return snapshotView{}, fmt.Errorf("get messages: %w", err)
	}
	view.Messages = make([]messageView, 0, len(messages))
	for _, message := range messages {
		appends := message.PromptAppendTexts
		if appends == nil {
			appends = []string{}
		}
		view.Messages = append(view.Messages, messageView{
			Text:    message.Content,
			Appends: appends,
		})
	}

	selected, err := db.GetChatPromptAppendIDs(ctx, database, trialChatID)
	if err != nil {
		return snapshotView{}, fmt.Errorf("get selected prompt appends: %w", err)
	}
	view.SelectedAppends = selected

	available, err := db.GetPromptAppends(ctx, database)
	if err != nil {
		return snapshotView{}, fmt.Errorf("get available prompt appends: %w", err)
	}
	view.AvailableAppends = db.PromptAppendIDs(available)

	toolPrompts, err := db.GetToolPrompts(ctx, database)
	if err != nil {
		return snapshotView{}, fmt.Errorf("get tool prompts: %w", err)
	}
	view.ToolPrompts = toolPrompts

	return view, nil
}

func fail(err error) {
	fmt.Fprintf(os.Stderr, "kritui-tear: %v\n", err)
	os.Exit(1)
}
