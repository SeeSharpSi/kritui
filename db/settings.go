package kritui_db

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"strconv"
	"strings"

	"seesharpsi/kritui/llm"
	"seesharpsi/kritui/themes"
)

const MaxConfigurableToolRounds = 100

// MaxSystemPromptBytes bounds the raw UTF-8 bytes accepted for an account's
// custom system prompt base.
const MaxSystemPromptBytes = 64 << 10

// MaxCompactionPromptBytes bounds the raw UTF-8 bytes accepted for an account's
// custom tool-result compaction prompt.
const MaxCompactionPromptBytes = 64 << 10

// storageRowID returns the stable AAD row identifier for one account-scoped
// settings row. The owner ID itself is authenticated separately by the storage
// helpers from the context.
func storageRowID(userID int64) string {
	return strconv.FormatInt(userID, 10)
}

// encryptSettingText encrypts one settings field after the caller has validated
// its plaintext form.
func encryptSettingText(ctx context.Context, scope string, userID int64, value string) (string, error) {
	encrypted, err := EncryptStorageText(ctx, scope, storageRowID(userID), value)
	if err != nil {
		return "", fmt.Errorf("encrypt %s: %w", scope, err)
	}
	return encrypted, nil
}

// decryptSettingText decrypts one settings field. It never trims ciphertext;
// callers may trim the returned plaintext to preserve legacy presentation.
func decryptSettingText(ctx context.Context, scope string, userID int64, value string) (string, error) {
	decrypted, err := DecryptStorageText(ctx, scope, storageRowID(userID), value)
	if err != nil {
		return "", fmt.Errorf("decrypt %s: %w", scope, err)
	}
	return decrypted, nil
}

// decryptNullableSettingText decrypts a nullable settings column, treating NULL
// as absent and trimming only the recovered plaintext.
func decryptNullableSettingText(ctx context.Context, scope string, userID int64, value sql.NullString) (string, error) {
	if !value.Valid {
		return "", nil
	}
	decrypted, err := decryptSettingText(ctx, scope, userID, value.String)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(decrypted), nil
}

// settingWriter is satisfied by both *sql.DB and *sql.Tx so setting writes can
// run inside a shared transaction.
type settingWriter interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

// SettingsUpdate describes the desired settings for one atomic save.
// Nil PromptAppends, ToolPrompts, MCPServers, GitHosts, Ntfy, LLM,
// ToolResultElision, TitleGeneration, ReasoningEffort, TitleReasoningEffort,
// SystemPrompt, or CompactionPrompt values, and an empty Theme, leave those
// settings untouched.
type SettingsUpdate struct {
	Model                   string
	ReasoningEffort         *string
	TitleReasoningEffort    *string
	MaxToolRounds           int
	DefaultTools            []string
	PromptAppends           []PromptAppend
	ToolPrompts             map[string]string
	MCPServers              []MCPServerUpdate
	GitHosts                []GitHostUpdate
	Ntfy                    *NtfySettingsUpdate
	LLM                     *LLMSettingsUpdate
	ToolResultElision       *llm.ToolResultElisionConfig
	TitleGeneration         *TitleGenerationSettingsUpdate
	ImageGeneration         *ImageGenerationSettingsUpdate
	CompactionAuto          *bool
	CompactionKeepTokens    *int
	CompactionBufferPercent *int
	CompactionModel         *string
	ShowCompletionTime      *bool
	SystemPrompt            *string
	CompactionPrompt        *string
	Theme                   string
	DefaultProviderID       *int64
	TitleProviderID         *int64
	SummaryProviderID       *int64
}

// TitleGenerationSettings contains the persisted chat-title generation choice.
type TitleGenerationSettings struct {
	Enabled         bool
	Model           string
	ProviderID      int64
	ReasoningEffort string
}

// TitleGenerationSettingsUpdate changes chat-title generation. A disabled
// update may still carry a model so the selection is preserved.
type TitleGenerationSettingsUpdate struct {
	Enabled bool
	Model   string
}

// ImageGenerationSettings contains the optional model used by the imagegen
// tool. An empty Model disables the tool.
type ImageGenerationSettings struct {
	Model      string
	ProviderID int64
}

// ImageGenerationSettingsUpdate changes the optional image generation model.
type ImageGenerationSettingsUpdate struct {
	Model      string
	ProviderID int64
}

// NtfySettings contains values safe to render in the settings page.
// APIKeyConfigured reports secret presence without exposing the secret.
type NtfySettings struct {
	Endpoint         string
	Topic            string
	APIKeyConfigured bool
}

// NtfyPublishConfig contains credentials needed for one notification.
// Keep this type out of template and HTTP response data.
type NtfyPublishConfig struct {
	Endpoint string
	Topic    string
	APIKey   string
}

// NtfyAPIKeyChange selects how SaveNtfySettings treats the stored API key.
// The zero value preserves the existing secret.
type NtfyAPIKeyChange uint8

const (
	// NtfyKeepAPIKey leaves the stored key untouched.
	NtfyKeepAPIKey NtfyAPIKeyChange = iota
	// NtfyReplaceAPIKey stores Update.APIKeyValue, or NULL when it trims empty.
	NtfyReplaceAPIKey
	// NtfyClearAPIKey removes the stored key.
	NtfyClearAPIKey
)

// NtfySettingsUpdate changes notification settings. APIKeyChange and
// APIKeyValue form an exhaustive tri-state decision about the stored secret,
// so contradictory instructions are unrepresentable.
type NtfySettingsUpdate struct {
	Endpoint     string
	Topic        string
	APIKeyChange NtfyAPIKeyChange
	APIKeyValue  string
}

// LLMSettings contains values safe to render in the settings page.
// APIKeyConfigured reports secret presence without exposing the secret.
type LLMSettings struct {
	Endpoint         string
	APIKeyConfigured bool
}

// LLMConfig contains credentials needed for model completion.
// Keep this type out of template and HTTP response data.
type LLMConfig struct {
	Endpoint string
	APIKey   string
}

// LLMAPIKeyChange selects how SaveLLMSettings treats the stored API key.
// The zero value preserves the existing secret.
type LLMAPIKeyChange uint8

const (
	// LLMKeepAPIKey leaves the stored key untouched.
	LLMKeepAPIKey LLMAPIKeyChange = iota
	// LLMReplaceAPIKey stores Update.APIKeyValue, or NULL when it trims empty.
	LLMReplaceAPIKey
	// LLMClearAPIKey removes the stored key.
	LLMClearAPIKey
)

// LLMSettingsUpdate changes LLM settings. APIKeyChange and APIKeyValue form
// an exhaustive tri-state decision about the stored secret, so contradictory
// instructions are unrepresentable.
type LLMSettingsUpdate struct {
	Endpoint     string
	APIKeyChange LLMAPIKeyChange
	APIKeyValue  string
}

// SaveSettings stores all submitted settings in one transaction.
func SaveSettings(ctx context.Context, db *sql.DB, update SettingsUpdate) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin set settings: %w", err)
	}
	defer tx.Rollback()

	if err := setDefaultModel(ctx, tx, update.Model); err != nil {
		return err
	}
	for column, value := range map[string]*string{
		"default_reasoning_effort": update.ReasoningEffort,
		"title_reasoning_effort":   update.TitleReasoningEffort,
	} {
		if value == nil {
			continue
		}
		if err := llm.ValidateReasoningEffort(*value); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE settings SET `+column+` = ? WHERE id = ?`, *value, UserID(ctx)); err != nil {
			return fmt.Errorf("save thinking level: %w", err)
		}
	}
	if err := setMaxToolRounds(ctx, tx, update.MaxToolRounds); err != nil {
		return err
	}
	if err := setDefaultEnabledTools(ctx, tx, update.DefaultTools); err != nil {
		return err
	}
	if update.PromptAppends != nil {
		if err := setPromptAppends(ctx, tx, update.PromptAppends); err != nil {
			return err
		}
	}
	if update.ToolPrompts != nil {
		if err := SetToolPrompts(ctx, tx, update.ToolPrompts); err != nil {
			return err
		}
	}
	if update.MCPServers != nil {
		if err := setMCPServers(ctx, tx, update.MCPServers); err != nil {
			return err
		}
	}
	if update.GitHosts != nil {
		if err := setGitHosts(ctx, tx, update.GitHosts); err != nil {
			return err
		}
	}
	if update.Ntfy != nil {
		if err := setNtfySettings(ctx, tx, *update.Ntfy); err != nil {
			return err
		}
	}
	if update.LLM != nil {
		if err := setLLMSettings(ctx, tx, *update.LLM); err != nil {
			return err
		}
	}
	if update.ToolResultElision != nil {
		if err := setToolResultElision(ctx, tx, *update.ToolResultElision); err != nil {
			return err
		}
	}
	if update.TitleGeneration != nil {
		if err := setTitleGeneration(ctx, tx, *update.TitleGeneration); err != nil {
			return err
		}
	}
	if update.ImageGeneration != nil {
		if err := setImageGenerationSettings(ctx, tx, *update.ImageGeneration); err != nil {
			return err
		}
	}
	if update.CompactionAuto != nil {
		if _, err := tx.ExecContext(ctx, `UPDATE settings SET compaction_auto = ? WHERE id = ?`, *update.CompactionAuto, UserID(ctx)); err != nil {
			return fmt.Errorf("save automatic compaction: %w", err)
		}
	}
	if update.CompactionKeepTokens != nil {
		if err := ValidateCompactionSettings(*update.CompactionKeepTokens, 15); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE settings SET compaction_keep_tokens = ? WHERE id = ?`, *update.CompactionKeepTokens, UserID(ctx)); err != nil {
			return fmt.Errorf("save compaction keep tokens: %w", err)
		}
	}
	if update.CompactionBufferPercent != nil {
		if err := ValidateCompactionSettings(15000, *update.CompactionBufferPercent); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE settings SET compaction_buffer_percent = ? WHERE id = ?`, *update.CompactionBufferPercent, UserID(ctx)); err != nil {
			return fmt.Errorf("save compaction buffer: %w", err)
		}
	}
	if update.ShowCompletionTime != nil {
		if _, err := tx.ExecContext(ctx, `UPDATE settings SET show_completion_time = ? WHERE id = ?`, *update.ShowCompletionTime, UserID(ctx)); err != nil {
			return fmt.Errorf("save completion time display: %w", err)
		}
	}
	if update.CompactionModel != nil {
		model := strings.TrimSpace(*update.CompactionModel)
		if len([]byte(model)) > 512 {
			return fmt.Errorf("compaction model must not exceed 512 bytes")
		}
		var value any
		if model != "" {
			value = model
		}
		if _, err := tx.ExecContext(ctx, `UPDATE settings SET compaction_model = ? WHERE id = ?`, value, UserID(ctx)); err != nil {
			return fmt.Errorf("save compaction model: %w", err)
		}
	}
	for _, reference := range []struct {
		column     string
		providerID *int64
	}{
		{"default_provider_id", update.DefaultProviderID},
		{"title_provider_id", update.TitleProviderID},
		{"tool_result_elision_summary_provider_id", update.SummaryProviderID},
	} {
		if reference.providerID == nil {
			continue
		}
		if err := setProviderReference(ctx, tx, reference.column, *reference.providerID); err != nil {
			return err
		}
	}
	if update.SystemPrompt != nil {
		if err := setSystemPrompt(ctx, tx, *update.SystemPrompt); err != nil {
			return err
		}
	}
	if update.CompactionPrompt != nil {
		if err := setCompactionPrompt(ctx, tx, *update.CompactionPrompt); err != nil {
			return err
		}
	}
	if strings.TrimSpace(update.Theme) != "" {
		if err := setTheme(ctx, tx, update.Theme); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit set settings: %w", err)
	}
	return nil
}

// GetToolResultElision returns the stored tool-result elision configuration.
func GetToolResultElision(ctx context.Context, db *sql.DB) (llm.ToolResultElisionConfig, error) {
	userID, err := requireUserID(ctx)
	if err != nil {
		return llm.ToolResultElisionConfig{}, fmt.Errorf("get tool result elision: %w", err)
	}
	var mode string
	var userTurns, tokenBudget sql.NullInt64
	var summaryModel sql.NullString
	if err := db.QueryRowContext(ctx, `
		SELECT tool_result_elision_mode, tool_result_elision_user_turns,
			tool_result_elision_token_budget, tool_result_elision_summary_model
		FROM settings
		WHERE id = ?
	`, userID).Scan(&mode, &userTurns, &tokenBudget, &summaryModel); err != nil {
		return llm.ToolResultElisionConfig{}, fmt.Errorf("get tool result elision: %w", err)
	}

	config := llm.ToolResultElisionConfig{Mode: llm.ToolResultElisionMode(mode)}
	switch config.Mode {
	case llm.ToolResultElisionLastUserTurns:
		if userTurns.Valid {
			config.UserTurns = int(userTurns.Int64)
		}
	case llm.ToolResultElisionBudget:
		if tokenBudget.Valid {
			config.TokenBudget = int(tokenBudget.Int64)
		}
	case llm.ToolResultElisionSummarize:
		if summaryModel.Valid {
			config.SummaryModel = strings.TrimSpace(summaryModel.String)
		}
	}
	if err := config.Validate(); err != nil {
		return llm.ToolResultElisionConfig{}, fmt.Errorf("get tool result elision: %w", err)
	}
	return config, nil
}

func setToolResultElision(ctx context.Context, db settingWriter, config llm.ToolResultElisionConfig) error {
	userID, err := requireUserID(ctx)
	if err != nil {
		return fmt.Errorf("set tool result elision: %w", err)
	}
	if config.Mode == "" {
		config.Mode = llm.ToolResultElisionNone
	}
	config.SummaryModel = strings.TrimSpace(config.SummaryModel)
	if err := config.Validate(); err != nil {
		return fmt.Errorf("set tool result elision: %w", err)
	}

	var userTurns, tokenBudget, summaryModel any
	switch config.Mode {
	case llm.ToolResultElisionLastUserTurns:
		userTurns = config.UserTurns
	case llm.ToolResultElisionBudget:
		tokenBudget = config.TokenBudget
	case llm.ToolResultElisionSummarize:
		summaryModel = config.SummaryModel
	}
	if _, err := db.ExecContext(ctx, `
		UPDATE settings
		SET tool_result_elision_mode = ?,
			tool_result_elision_user_turns = ?,
			tool_result_elision_token_budget = ?,
			tool_result_elision_summary_model = ?
		WHERE id = ?
	`, string(config.Mode), userTurns, tokenBudget, summaryModel, userID); err != nil {
		return fmt.Errorf("set tool result elision: %w", err)
	}
	return nil
}

// CompactionConfig contains the account's conversation-compaction choices.
type CompactionConfig struct {
	Auto          bool
	KeepTokens    int
	BufferPercent int
	Model         string
}

// ValidateCompactionSettings checks adjustable compaction values.
func ValidateCompactionSettings(keepTokens, bufferPercent int) error {
	if keepTokens < 1 || keepTokens > 100000 {
		return fmt.Errorf("compaction keep tokens must be between 1 and 100000")
	}
	if bufferPercent < 1 || bufferPercent > 99 {
		return fmt.Errorf("compaction buffer must be between 1 and 99 percent")
	}
	return nil
}

// GetCompactionConfig returns the account's compaction settings. New accounts
// default to automatic compaction, a 15k tail, and 15% headroom.
func GetCompactionConfig(ctx context.Context, db *sql.DB) (CompactionConfig, error) {
	userID, err := requireUserID(ctx)
	if err != nil {
		return CompactionConfig{}, fmt.Errorf("get compaction config: %w", err)
	}
	var config CompactionConfig
	var model sql.NullString
	if err := db.QueryRowContext(ctx, `
		SELECT compaction_auto, compaction_keep_tokens, compaction_buffer_percent, compaction_model
		FROM settings WHERE id = ?
	`, userID).Scan(&config.Auto, &config.KeepTokens, &config.BufferPercent, &model); err != nil {
		return CompactionConfig{}, fmt.Errorf("get compaction config: %w", err)
	}
	config.Model = nullSettingString(model)
	return config, nil
}

// GetShowCompletionTime reports whether completed turns display their
// wall-clock duration.
func GetShowCompletionTime(ctx context.Context, db *sql.DB) (bool, error) {
	userID, err := requireUserID(ctx)
	if err != nil {
		return false, fmt.Errorf("get completion time display: %w", err)
	}
	var enabled bool
	if err := db.QueryRowContext(ctx, `SELECT show_completion_time FROM settings WHERE id = ?`, userID).Scan(&enabled); err != nil {
		return false, fmt.Errorf("get completion time display: %w", err)
	}
	return enabled, nil
}

// GetCompactionAuto reports whether automatic context compaction is enabled.
func GetCompactionAuto(ctx context.Context, db *sql.DB) (bool, error) {
	config, err := GetCompactionConfig(ctx, db)
	return config.Auto, err
}

// GetTitleGenerationSettings returns the stored chat-title generation choice.
func GetTitleGenerationSettings(ctx context.Context, db *sql.DB) (TitleGenerationSettings, error) {
	userID, err := requireUserID(ctx)
	if err != nil {
		return TitleGenerationSettings{}, fmt.Errorf("get title generation settings: %w", err)
	}
	var enabled bool
	var model sql.NullString
	var providerID sql.NullInt64
	var effort string
	if err := db.QueryRowContext(ctx, `
		SELECT title_generation_enabled, title_generation_model, title_provider_id, title_reasoning_effort
		FROM settings
		WHERE id = ?
	`, userID).Scan(&enabled, &model, &providerID, &effort); err != nil {
		return TitleGenerationSettings{}, fmt.Errorf("get title generation settings: %w", err)
	}
	return TitleGenerationSettings{
		Enabled:         enabled,
		Model:           nullSettingString(model),
		ProviderID:      nullSettingInt64(providerID),
		ReasoningEffort: effort,
	}, nil
}

// ValidateTitleGenerationSettings checks a title generation update without
// writing it.
func ValidateTitleGenerationSettings(update TitleGenerationSettingsUpdate) error {
	model := strings.TrimSpace(update.Model)
	if len(model) > 512 {
		return fmt.Errorf("set title generation settings: model must not exceed 512 bytes")
	}
	if update.Enabled && model == "" {
		return fmt.Errorf("set title generation settings: model is required when enabled")
	}
	return nil
}

func setTitleGeneration(ctx context.Context, db settingWriter, update TitleGenerationSettingsUpdate) error {
	if err := ValidateTitleGenerationSettings(update); err != nil {
		return err
	}
	userID, err := requireUserID(ctx)
	if err != nil {
		return fmt.Errorf("set title generation settings: %w", err)
	}
	model := strings.TrimSpace(update.Model)
	var modelValue any
	if model != "" {
		modelValue = model
	}
	if _, err := db.ExecContext(ctx, `
		UPDATE settings
		SET title_generation_enabled = ?, title_generation_model = ?
		WHERE id = ?
	`, update.Enabled, modelValue, userID); err != nil {
		return fmt.Errorf("set title generation settings: %w", err)
	}
	return nil
}

// GetImageGenerationSettings returns the optional model used by imagegen.
func GetImageGenerationSettings(ctx context.Context, db *sql.DB) (ImageGenerationSettings, error) {
	userID, err := requireUserID(ctx)
	if err != nil {
		return ImageGenerationSettings{}, fmt.Errorf("get image generation settings: %w", err)
	}
	var model sql.NullString
	var providerID sql.NullInt64
	if err := db.QueryRowContext(ctx, `
		SELECT image_generation_model, image_generation_provider_id
		FROM settings
		WHERE id = ?
	`, userID).Scan(&model, &providerID); err != nil {
		return ImageGenerationSettings{}, fmt.Errorf("get image generation settings: %w", err)
	}
	return ImageGenerationSettings{
		Model:      nullSettingString(model),
		ProviderID: nullSettingInt64(providerID),
	}, nil
}

// ValidateImageGenerationSettings checks an image generation settings update
// without writing it.
func ValidateImageGenerationSettings(update ImageGenerationSettingsUpdate) error {
	model := strings.TrimSpace(update.Model)
	if len(model) > 512 {
		return fmt.Errorf("set image generation settings: model must not exceed 512 bytes")
	}
	if update.ProviderID < 0 {
		return fmt.Errorf("set image generation settings: invalid provider")
	}
	return nil
}

func setImageGenerationSettings(ctx context.Context, db settingWriter, update ImageGenerationSettingsUpdate) error {
	if err := ValidateImageGenerationSettings(update); err != nil {
		return err
	}
	userID, err := requireUserID(ctx)
	if err != nil {
		return fmt.Errorf("set image generation settings: %w", err)
	}
	model := strings.TrimSpace(update.Model)
	providerID := update.ProviderID
	if model == "" {
		providerID = 0
	}
	if err := setProviderReference(ctx, db, "image_generation_provider_id", providerID); err != nil {
		return fmt.Errorf("set image generation settings: %w", err)
	}
	var modelValue any
	if model != "" {
		modelValue = model
	}
	if _, err := db.ExecContext(ctx, `
		UPDATE settings SET image_generation_model = ? WHERE id = ?
	`, modelValue, userID); err != nil {
		return fmt.Errorf("set image generation settings: %w", err)
	}
	if model == "" {
		if _, err := db.ExecContext(ctx, `DELETE FROM default_tools WHERE user_id = ? AND name = 'imagegen'`, userID); err != nil {
			return fmt.Errorf("remove default imagegen tool: %w", err)
		}
		if _, err := db.ExecContext(ctx, `
			DELETE FROM chat_tools
			WHERE name = 'imagegen' AND chat_id IN (SELECT id FROM chats WHERE user_id = ?)
		`, userID); err != nil {
			return fmt.Errorf("remove imagegen from chats: %w", err)
		}
	}
	return nil
}

// ValidateSystemPrompt checks the raw custom system prompt without writing it.
// Blank text is valid and resets the account to the built-in default.
func ValidateSystemPrompt(value string) error {
	if len([]byte(value)) > MaxSystemPromptBytes {
		return fmt.Errorf("set system prompt: prompt must not exceed %d bytes", MaxSystemPromptBytes)
	}
	return nil
}

// GetSystemPrompt returns the effective account system prompt base. NULL, blank,
// or the built-in default resolves to llm.DefaultSystemPrompt; custom nonblank
// text is returned exactly as stored.
func GetSystemPrompt(ctx context.Context, db *sql.DB) (string, error) {
	userID, err := requireUserID(ctx)
	if err != nil {
		return "", fmt.Errorf("get system prompt: %w", err)
	}
	var stored sql.NullString
	if err := db.QueryRowContext(ctx, `SELECT system_prompt FROM settings WHERE id = ?`, userID).Scan(&stored); err != nil {
		return "", fmt.Errorf("get system prompt: %w", err)
	}
	if !stored.Valid {
		return llm.DefaultSystemPrompt(), nil
	}
	decrypted, err := decryptSettingText(ctx, "settings.system_prompt", userID, stored.String)
	if err != nil {
		return "", fmt.Errorf("get system prompt: %w", err)
	}
	if strings.TrimSpace(decrypted) == "" {
		return llm.DefaultSystemPrompt(), nil
	}
	return decrypted, nil
}

// setSystemPrompt stores a custom prompt or NULL when the value is blank or
// merely restates the built-in default. Storing NULL keeps future default
// updates effective for the account.
func setSystemPrompt(ctx context.Context, db settingWriter, value string) error {
	if err := ValidateSystemPrompt(value); err != nil {
		return err
	}
	userID, err := requireUserID(ctx)
	if err != nil {
		return fmt.Errorf("set system prompt: %w", err)
	}
	var stored any
	if trimmed := strings.TrimSpace(value); trimmed != "" && trimmed != llm.DefaultSystemPrompt() {
		encrypted, err := encryptSettingText(ctx, "settings.system_prompt", userID, value)
		if err != nil {
			return fmt.Errorf("set system prompt: %w", err)
		}
		stored = encrypted
	}
	if _, err := db.ExecContext(ctx, `UPDATE settings SET system_prompt = ? WHERE id = ?`, stored, userID); err != nil {
		return fmt.Errorf("set system prompt: %w", err)
	}
	return nil
}

// ValidateCompactionPrompt checks the raw tool-result compaction prompt without
// writing it. Blank text is valid and resets the account to the built-in
// default.
func ValidateCompactionPrompt(value string) error {
	if len([]byte(value)) > MaxCompactionPromptBytes {
		return fmt.Errorf("set compaction prompt: prompt must not exceed %d bytes", MaxCompactionPromptBytes)
	}
	return nil
}

// GetCompactionPrompt returns the effective account prompt used to summarize
// older tool results. NULL, blank, or the built-in default resolves to
// llm.DefaultCompactionPrompt; custom nonblank text is returned exactly as
// stored.
func GetCompactionPrompt(ctx context.Context, db *sql.DB) (string, error) {
	userID, err := requireUserID(ctx)
	if err != nil {
		return "", fmt.Errorf("get compaction prompt: %w", err)
	}
	var stored sql.NullString
	if err := db.QueryRowContext(ctx, `SELECT compaction_prompt FROM settings WHERE id = ?`, userID).Scan(&stored); err != nil {
		return "", fmt.Errorf("get compaction prompt: %w", err)
	}
	if !stored.Valid {
		return llm.DefaultCompactionPrompt(), nil
	}
	decrypted, err := decryptSettingText(ctx, "settings.compaction_prompt", userID, stored.String)
	if err != nil {
		return "", fmt.Errorf("get compaction prompt: %w", err)
	}
	trimmed := strings.TrimSpace(decrypted)
	if trimmed == "" || trimmed == llm.DefaultCompactionPrompt() {
		return llm.DefaultCompactionPrompt(), nil
	}
	return decrypted, nil
}

// setCompactionPrompt stores a custom prompt or NULL when the value is blank or
// merely restates the built-in default. Storing NULL keeps future default
// updates effective for the account.
func setCompactionPrompt(ctx context.Context, db settingWriter, value string) error {
	if err := ValidateCompactionPrompt(value); err != nil {
		return err
	}
	userID, err := requireUserID(ctx)
	if err != nil {
		return fmt.Errorf("set compaction prompt: %w", err)
	}
	var stored any
	if trimmed := strings.TrimSpace(value); trimmed != "" && trimmed != llm.DefaultCompactionPrompt() {
		encrypted, err := encryptSettingText(ctx, "settings.compaction_prompt", userID, value)
		if err != nil {
			return fmt.Errorf("set compaction prompt: %w", err)
		}
		stored = encrypted
	}
	if _, err := db.ExecContext(ctx, `UPDATE settings SET compaction_prompt = ? WHERE id = ?`, stored, userID); err != nil {
		return fmt.Errorf("set compaction prompt: %w", err)
	}
	return nil
}

// GetTheme returns the stored theme slug or an empty string when unconfigured.
func GetTheme(ctx context.Context, db *sql.DB) (string, error) {
	userID, err := requireUserID(ctx)
	if err != nil {
		return "", fmt.Errorf("get theme: %w", err)
	}
	var theme sql.NullString
	if err := db.QueryRowContext(ctx, `SELECT theme FROM settings WHERE id = ?`, userID).Scan(&theme); err != nil {
		return "", fmt.Errorf("get theme: %w", err)
	}
	if !theme.Valid {
		return "", nil
	}
	return strings.TrimSpace(theme.String), nil
}

func setTheme(ctx context.Context, db settingWriter, theme string) error {
	theme = strings.TrimSpace(theme)
	if theme == "" {
		return fmt.Errorf("set theme: theme is required")
	}
	if _, err := themes.ByID(theme); err != nil {
		return fmt.Errorf("set theme: %w", err)
	}
	userID, err := requireUserID(ctx)
	if err != nil {
		return fmt.Errorf("set theme: %w", err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE settings SET theme = ? WHERE id = ?`, theme, userID); err != nil {
		return fmt.Errorf("set theme: %w", err)
	}
	return nil
}

// GetNtfySettings returns notification values safe for frontend rendering.
func GetNtfySettings(ctx context.Context, db *sql.DB) (NtfySettings, error) {
	userID, err := requireUserID(ctx)
	if err != nil {
		return NtfySettings{}, fmt.Errorf("get ntfy settings: %w", err)
	}
	var endpoint, topic sql.NullString
	var apiKeyConfigured bool
	if err := db.QueryRowContext(ctx, `
		SELECT ntfy_endpoint, ntfy_topic,
			CASE WHEN ntfy_api_key IS NOT NULL AND trim(ntfy_api_key) <> '' THEN 1 ELSE 0 END
		FROM settings
		WHERE id = ?
	`, userID).Scan(&endpoint, &topic, &apiKeyConfigured); err != nil {
		return NtfySettings{}, fmt.Errorf("get ntfy settings: %w", err)
	}
	decryptedEndpoint, err := decryptNullableSettingText(ctx, "settings.ntfy_endpoint", userID, endpoint)
	if err != nil {
		return NtfySettings{}, fmt.Errorf("get ntfy settings: %w", err)
	}
	decryptedTopic, err := decryptNullableSettingText(ctx, "settings.ntfy_topic", userID, topic)
	if err != nil {
		return NtfySettings{}, fmt.Errorf("get ntfy settings: %w", err)
	}
	return NtfySettings{
		Endpoint:         decryptedEndpoint,
		Topic:            decryptedTopic,
		APIKeyConfigured: apiKeyConfigured,
	}, nil
}

// GetNtfyPublishConfig returns notification credentials for backend use.
func GetNtfyPublishConfig(ctx context.Context, db *sql.DB) (NtfyPublishConfig, error) {
	config, err := getNtfyPublishConfig(ctx, db)
	if err != nil {
		return NtfyPublishConfig{}, fmt.Errorf("get ntfy publish config: %w", err)
	}
	return config, nil
}

type settingReader interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func getNtfyPublishConfig(ctx context.Context, db settingReader) (NtfyPublishConfig, error) {
	userID, err := requireUserID(ctx)
	if err != nil {
		return NtfyPublishConfig{}, err
	}
	var endpoint, topic, apiKey sql.NullString
	if err := db.QueryRowContext(ctx, `
		SELECT ntfy_endpoint, ntfy_topic, ntfy_api_key
		FROM settings
		WHERE id = ?
	`, userID).Scan(&endpoint, &topic, &apiKey); err != nil {
		return NtfyPublishConfig{}, err
	}
	decryptedEndpoint, err := decryptNullableSettingText(ctx, "settings.ntfy_endpoint", userID, endpoint)
	if err != nil {
		return NtfyPublishConfig{}, err
	}
	decryptedTopic, err := decryptNullableSettingText(ctx, "settings.ntfy_topic", userID, topic)
	if err != nil {
		return NtfyPublishConfig{}, err
	}
	decryptedAPIKey, err := decryptNullableSettingText(ctx, "settings.ntfy_api_key", userID, apiKey)
	if err != nil {
		return NtfyPublishConfig{}, err
	}
	return NtfyPublishConfig{
		Endpoint: decryptedEndpoint,
		Topic:    decryptedTopic,
		APIKey:   decryptedAPIKey,
	}, nil
}

func nullSettingString(value sql.NullString) string {
	if !value.Valid {
		return ""
	}
	return strings.TrimSpace(value.String)
}

func nullSettingInt64(value sql.NullInt64) int64 {
	if !value.Valid {
		return 0
	}
	return value.Int64
}

// setProviderReference stores one settings provider reference. A zero ID clears
// the column; a positive ID must name a provider owned by the current account.
// The synthetic environment provider is never stored.
func setProviderReference(ctx context.Context, db settingWriter, column string, providerID int64) error {
	if providerID < 0 {
		return fmt.Errorf("set provider reference: provider %d cannot be stored", providerID)
	}
	userID, err := requireUserID(ctx)
	if err != nil {
		return fmt.Errorf("set provider reference: %w", err)
	}
	var value any
	if providerID > 0 {
		value = providerID
	}
	result, err := db.ExecContext(ctx, `
		UPDATE settings
		SET `+column+` = ?
		WHERE id = ?
			AND (? = 0 OR EXISTS (
				SELECT 1 FROM providers WHERE id = ? AND user_id = ?
			))
	`, value, userID, providerID, providerID, userID)
	if err != nil {
		return fmt.Errorf("set provider reference: %w", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("set provider reference rows affected: %w", err)
	}
	if affected == 0 {
		return fmt.Errorf("set provider reference: provider %d is not owned by this account", providerID)
	}
	return nil
}

func getSettingsProviderID(ctx context.Context, db *sql.DB, column string) (int64, error) {
	userID, err := requireUserID(ctx)
	if err != nil {
		return 0, fmt.Errorf("get provider reference: %w", err)
	}
	var providerID sql.NullInt64
	if err := db.QueryRowContext(ctx, `SELECT `+column+` FROM settings WHERE id = ?`, userID).Scan(&providerID); err != nil {
		return 0, fmt.Errorf("get provider reference: %w", err)
	}
	return nullSettingInt64(providerID), nil
}

// GetDefaultProviderID returns the configured default provider, or 0 when the
// account has not selected one.
func GetDefaultProviderID(ctx context.Context, db *sql.DB) (int64, error) {
	return getSettingsProviderID(ctx, db, "default_provider_id")
}

// GetToolResultElisionSummaryProviderID returns the provider used for
// tool-result summaries, or 0 when unset.
func GetToolResultElisionSummaryProviderID(ctx context.Context, db *sql.DB) (int64, error) {
	return getSettingsProviderID(ctx, db, "tool_result_elision_summary_provider_id")
}

// SaveNtfySettings atomically updates notification destination and secret.
func SaveNtfySettings(ctx context.Context, db *sql.DB, update NtfySettingsUpdate) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin set ntfy settings: %w", err)
	}
	defer tx.Rollback()

	if err := setNtfySettings(ctx, tx, update); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit set ntfy settings: %w", err)
	}
	return nil
}

func setNtfySettings(ctx context.Context, db settingWriter, update NtfySettingsUpdate) error {
	userID, err := requireUserID(ctx)
	if err != nil {
		return fmt.Errorf("set ntfy settings: %w", err)
	}
	endpoint := strings.TrimSpace(update.Endpoint)
	topic := strings.TrimSpace(update.Topic)
	if (endpoint == "") != (topic == "") {
		return fmt.Errorf("set ntfy settings: endpoint and topic must both be set or empty")
	}

	if endpoint == "" {
		if _, err := db.ExecContext(ctx, `
			UPDATE settings
			SET ntfy_endpoint = NULL, ntfy_topic = NULL, ntfy_api_key = NULL
			WHERE id = ?
		`, userID); err != nil {
			return fmt.Errorf("clear ntfy settings: %w", err)
		}
	} else {
		encryptedEndpoint, err := encryptSettingText(ctx, "settings.ntfy_endpoint", userID, endpoint)
		if err != nil {
			return fmt.Errorf("set ntfy settings: %w", err)
		}
		encryptedTopic, err := encryptSettingText(ctx, "settings.ntfy_topic", userID, topic)
		if err != nil {
			return fmt.Errorf("set ntfy settings: %w", err)
		}
		if _, err := db.ExecContext(ctx, `
			UPDATE settings
			SET ntfy_endpoint = ?, ntfy_topic = ?
			WHERE id = ?
		`, encryptedEndpoint, encryptedTopic, userID); err != nil {
			return fmt.Errorf("set ntfy destination: %w", err)
		}

		switch update.APIKeyChange {
		case NtfyKeepAPIKey:
		case NtfyReplaceAPIKey:
			apiKey := strings.TrimSpace(update.APIKeyValue)
			var value any
			if apiKey != "" {
				encryptedKey, err := encryptSettingText(ctx, "settings.ntfy_api_key", userID, apiKey)
				if err != nil {
					return fmt.Errorf("set ntfy API key: %w", err)
				}
				value = encryptedKey
			}
			if _, err := db.ExecContext(ctx, `UPDATE settings SET ntfy_api_key = ? WHERE id = ?`, value, userID); err != nil {
				return fmt.Errorf("set ntfy API key: %w", err)
			}
		case NtfyClearAPIKey:
			if _, err := db.ExecContext(ctx, `UPDATE settings SET ntfy_api_key = NULL WHERE id = ?`, userID); err != nil {
				return fmt.Errorf("clear ntfy API key: %w", err)
			}
		default:
			return fmt.Errorf("set ntfy settings: unknown API key change mode %d", update.APIKeyChange)
		}
	}
	return nil
}

// GetLLMSettings returns LLM values safe for frontend rendering.
func GetLLMSettings(ctx context.Context, db *sql.DB) (LLMSettings, error) {
	userID, err := requireUserID(ctx)
	if err != nil {
		return LLMSettings{}, fmt.Errorf("get llm settings: %w", err)
	}
	var endpoint sql.NullString
	var apiKeyConfigured bool
	if err := db.QueryRowContext(ctx, `
		SELECT llm_endpoint,
			CASE WHEN llm_api_key IS NOT NULL AND trim(llm_api_key) <> '' THEN 1 ELSE 0 END
		FROM settings
		WHERE id = ?
	`, userID).Scan(&endpoint, &apiKeyConfigured); err != nil {
		return LLMSettings{}, fmt.Errorf("get llm settings: %w", err)
	}
	decryptedEndpoint, err := decryptNullableSettingText(ctx, "settings.llm_endpoint", userID, endpoint)
	if err != nil {
		return LLMSettings{}, fmt.Errorf("get llm settings: %w", err)
	}
	return LLMSettings{
		Endpoint:         decryptedEndpoint,
		APIKeyConfigured: apiKeyConfigured,
	}, nil
}

// GetLLMConfig returns LLM credentials for backend use.
func GetLLMConfig(ctx context.Context, db *sql.DB) (LLMConfig, error) {
	config, err := getLLMConfig(ctx, db)
	if err != nil {
		return LLMConfig{}, fmt.Errorf("get llm config: %w", err)
	}
	return config, nil
}

func getLLMConfig(ctx context.Context, db settingReader) (LLMConfig, error) {
	userID, err := requireUserID(ctx)
	if err != nil {
		return LLMConfig{}, err
	}
	var endpoint, apiKey sql.NullString
	if err := db.QueryRowContext(ctx, `
		SELECT llm_endpoint, llm_api_key
		FROM settings
		WHERE id = ?
	`, userID).Scan(&endpoint, &apiKey); err != nil {
		return LLMConfig{}, err
	}
	decryptedEndpoint, err := decryptNullableSettingText(ctx, "settings.llm_endpoint", userID, endpoint)
	if err != nil {
		return LLMConfig{}, err
	}
	decryptedAPIKey, err := decryptNullableSettingText(ctx, "settings.llm_api_key", userID, apiKey)
	if err != nil {
		return LLMConfig{}, err
	}
	return LLMConfig{
		Endpoint: decryptedEndpoint,
		APIKey:   decryptedAPIKey,
	}, nil
}

// SaveLLMSettings atomically updates LLM endpoint and secret.
func SaveLLMSettings(ctx context.Context, db *sql.DB, update LLMSettingsUpdate) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin set llm settings: %w", err)
	}
	defer tx.Rollback()

	if err := setLLMSettings(ctx, tx, update); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit set llm settings: %w", err)
	}
	return nil
}

// ValidateLLMSettings checks an LLM endpoint and key update without writes.
func ValidateLLMSettings(update LLMSettingsUpdate) error {
	endpoint := strings.TrimSpace(update.Endpoint)
	if len(endpoint) > 2048 {
		return fmt.Errorf("set llm settings: endpoint must not exceed 2048 bytes")
	}
	if endpoint != "" {
		parsed, err := url.Parse(endpoint)
		if err != nil {
			return fmt.Errorf("set llm settings: parse endpoint: %w", err)
		}
		if (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
			return fmt.Errorf("set llm settings: endpoint must be an absolute HTTP or HTTPS URL")
		}
		if parsed.Fragment != "" {
			return fmt.Errorf("set llm settings: endpoint must not contain a fragment")
		}
	}
	switch update.APIKeyChange {
	case LLMKeepAPIKey:
	case LLMReplaceAPIKey:
		if len(strings.TrimSpace(update.APIKeyValue)) > 16384 {
			return fmt.Errorf("set llm settings: API key must not exceed 16384 bytes")
		}
	case LLMClearAPIKey:
	default:
		return fmt.Errorf("set llm settings: unknown API key change mode %d", update.APIKeyChange)
	}
	return nil
}

func setLLMSettings(ctx context.Context, db settingWriter, update LLMSettingsUpdate) error {
	if err := ValidateLLMSettings(update); err != nil {
		return err
	}
	userID, err := requireUserID(ctx)
	if err != nil {
		return fmt.Errorf("set llm settings: %w", err)
	}
	endpoint := strings.TrimSpace(update.Endpoint)

	var endpointValue any
	if endpoint != "" {
		encryptedEndpoint, err := encryptSettingText(ctx, "settings.llm_endpoint", userID, endpoint)
		if err != nil {
			return fmt.Errorf("set llm endpoint: %w", err)
		}
		endpointValue = encryptedEndpoint
	}
	if _, err := db.ExecContext(ctx, `UPDATE settings SET llm_endpoint = ? WHERE id = ?`, endpointValue, userID); err != nil {
		return fmt.Errorf("set llm endpoint: %w", err)
	}

	switch update.APIKeyChange {
	case LLMKeepAPIKey:
	case LLMReplaceAPIKey:
		apiKey := strings.TrimSpace(update.APIKeyValue)
		var value any
		if apiKey != "" {
			encryptedKey, err := encryptSettingText(ctx, "settings.llm_api_key", userID, apiKey)
			if err != nil {
				return fmt.Errorf("set llm API key: %w", err)
			}
			value = encryptedKey
		}
		if _, err := db.ExecContext(ctx, `UPDATE settings SET llm_api_key = ? WHERE id = ?`, value, userID); err != nil {
			return fmt.Errorf("set llm API key: %w", err)
		}
	case LLMClearAPIKey:
		if _, err := db.ExecContext(ctx, `UPDATE settings SET llm_api_key = NULL WHERE id = ?`, userID); err != nil {
			return fmt.Errorf("clear llm API key: %w", err)
		}
	default:
		return fmt.Errorf("set llm settings: unknown API key change mode %d", update.APIKeyChange)
	}
	return nil
}

// GetDefaultModel returns the stored default model or fallback when unset.
func GetDefaultModel(ctx context.Context, db *sql.DB, fallback string) (string, error) {
	userID, err := requireUserID(ctx)
	if err != nil {
		return "", fmt.Errorf("get default model: %w", err)
	}
	var model sql.NullString
	if err := db.QueryRowContext(ctx, `SELECT default_model FROM settings WHERE id = ?`, userID).Scan(&model); err != nil {
		return "", fmt.Errorf("get default model: %w", err)
	}
	if !model.Valid {
		return strings.TrimSpace(fallback), nil
	}
	return strings.TrimSpace(model.String), nil
}

// EnsureDefaultModel stores model only when no default has been configured yet.
func EnsureDefaultModel(ctx context.Context, db *sql.DB, model string) error {
	model = strings.TrimSpace(model)
	if model == "" {
		return nil
	}
	userID, err := requireUserID(ctx)
	if err != nil {
		return fmt.Errorf("ensure default model: %w", err)
	}
	if _, err := db.ExecContext(ctx, `
		UPDATE settings SET default_model = ?
		WHERE id = ? AND default_model IS NULL
	`, model, userID); err != nil {
		return fmt.Errorf("ensure default model: %w", err)
	}
	return nil
}

func setDefaultModel(ctx context.Context, db settingWriter, model string) error {
	model = strings.TrimSpace(model)
	if model == "" {
		return fmt.Errorf("set default model: model is required")
	}
	userID, err := requireUserID(ctx)
	if err != nil {
		return fmt.Errorf("set default model: %w", err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE settings SET default_model = ? WHERE id = ?`, model, userID); err != nil {
		return fmt.Errorf("set default model: %w", err)
	}
	return nil
}

// GetMaxToolRounds returns the stored maximum consecutive tool-call rounds or
// fallback when unset.
func GetMaxToolRounds(ctx context.Context, db *sql.DB, fallback int) (int, error) {
	userID, err := requireUserID(ctx)
	if err != nil {
		return 0, fmt.Errorf("get max tool rounds: %w", err)
	}
	var rounds sql.NullInt64
	if err := db.QueryRowContext(ctx, `SELECT max_tool_rounds FROM settings WHERE id = ?`, userID).Scan(&rounds); err != nil {
		return 0, fmt.Errorf("get max tool rounds: %w", err)
	}
	if !rounds.Valid {
		return fallback, nil
	}
	return int(rounds.Int64), nil
}

func setMaxToolRounds(ctx context.Context, db settingWriter, rounds int) error {
	if err := validateMaxToolRounds(rounds); err != nil {
		return err
	}
	userID, err := requireUserID(ctx)
	if err != nil {
		return fmt.Errorf("set max tool rounds: %w", err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE settings SET max_tool_rounds = ? WHERE id = ?`, rounds, userID); err != nil {
		return fmt.Errorf("set max tool rounds: %w", err)
	}
	return nil
}

func validateMaxToolRounds(rounds int) error {
	if rounds < 1 || rounds > MaxConfigurableToolRounds {
		return fmt.Errorf("set max tool rounds: rounds must be between 1 and %d", MaxConfigurableToolRounds)
	}
	return nil
}

// GetDefaultEnabledTools returns tools enabled by default or fallback when the
// collection has never been configured.
func GetDefaultEnabledTools(ctx context.Context, db *sql.DB, fallback []string) ([]string, error) {
	userID, err := requireUserID(ctx)
	if err != nil {
		return nil, fmt.Errorf("get default enabled tools state: %w", err)
	}
	var configured bool
	if err := db.QueryRowContext(ctx, `SELECT default_tools_configured FROM settings WHERE id = ?`, userID).Scan(&configured); err != nil {
		return nil, fmt.Errorf("get default enabled tools state: %w", err)
	}
	if !configured {
		return fallback, nil
	}

	rows, err := db.QueryContext(ctx, `SELECT name FROM default_tools WHERE user_id = ? ORDER BY position`, userID)
	if err != nil {
		return nil, fmt.Errorf("get default enabled tools: %w", err)
	}
	defer rows.Close()
	names := []string{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, fmt.Errorf("scan default enabled tool: %w", err)
		}
		names = append(names, name)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate default enabled tools: %w", err)
	}
	return names, nil
}

func setDefaultEnabledTools(ctx context.Context, db settingWriter, names []string) error {
	userID, err := requireUserID(ctx)
	if err != nil {
		return fmt.Errorf("set default enabled tools: %w", err)
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM default_tools WHERE user_id = ?`, userID); err != nil {
		return fmt.Errorf("clear default enabled tools: %w", err)
	}
	for position, name := range names {
		if _, err := db.ExecContext(ctx, `INSERT INTO default_tools (user_id, position, name) VALUES (?, ?, ?)`, userID, position, name); err != nil {
			return fmt.Errorf("store default enabled tool %d: %w", position, err)
		}
	}
	if _, err := db.ExecContext(ctx, `UPDATE settings SET default_tools_configured = 1 WHERE id = ?`, userID); err != nil {
		return fmt.Errorf("mark default enabled tools configured: %w", err)
	}
	return nil
}
