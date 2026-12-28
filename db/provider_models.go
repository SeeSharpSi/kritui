package kritui_db

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
)

const maxProviderModelBytes = 512

// GetDisabledProviderModels returns each provider's hidden model IDs for the
// current account. Keys include stored provider IDs plus synthetic provider 0
// and EnvProviderID.
func GetDisabledProviderModels(ctx context.Context, db *sql.DB) (map[int64]map[string]bool, error) {
	userID, err := requireUserID(ctx)
	if err != nil {
		return nil, fmt.Errorf("get disabled provider models: %w", err)
	}
	rows, err := db.QueryContext(ctx, `
		SELECT provider_id, model
		FROM provider_disabled_models
		WHERE user_id = ?
		ORDER BY provider_id, model
	`, userID)
	if err != nil {
		return nil, fmt.Errorf("get disabled provider models: %w", err)
	}
	defer rows.Close()

	disabled := make(map[int64]map[string]bool)
	for rows.Next() {
		var providerID int64
		var model string
		if err := rows.Scan(&providerID, &model); err != nil {
			return nil, fmt.Errorf("scan disabled provider model: %w", err)
		}
		if disabled[providerID] == nil {
			disabled[providerID] = make(map[string]bool)
		}
		disabled[providerID][model] = true
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate disabled provider models: %w", err)
	}
	return disabled, nil
}

func normalizeDisabledProviderModels(models []string) ([]string, error) {
	seen := make(map[string]struct{}, len(models))
	normalized := make([]string, 0, len(models))
	for _, raw := range models {
		model := strings.TrimSpace(raw)
		if model == "" {
			continue
		}
		if len([]byte(model)) > maxProviderModelBytes {
			return nil, fmt.Errorf("model must not exceed %d bytes", maxProviderModelBytes)
		}
		if _, ok := seen[model]; ok {
			continue
		}
		seen[model] = struct{}{}
		normalized = append(normalized, model)
	}
	return normalized, nil
}

// prepareDisabledProviderModels validates account ownership and normalizes
// visibility overrides for writing inside a provider-save transaction.
func prepareDisabledProviderModels(disabled map[int64][]string, owned, kept map[int64]struct{}) (map[int64][]string, error) {
	if len(disabled) == 0 {
		return nil, nil
	}
	normalized := make(map[int64][]string, len(disabled))
	for providerID, models := range disabled {
		switch {
		case providerID > 0:
			if _, ok := owned[providerID]; !ok {
				return nil, fmt.Errorf("save disabled models: provider %d is not owned by this account", providerID)
			}
			if _, ok := kept[providerID]; !ok {
				continue
			}
		case providerID == 0 || providerID == EnvProviderID:
		default:
			return nil, fmt.Errorf("save disabled models: provider %d is invalid", providerID)
		}
		normalizedModels, err := normalizeDisabledProviderModels(models)
		if err != nil {
			return nil, fmt.Errorf("save disabled models for provider %d: %w", providerID, err)
		}
		normalized[providerID] = normalizedModels
	}
	return normalized, nil
}

func writeDisabledProviderModels(ctx context.Context, tx *sql.Tx, userID int64, disabled map[int64][]string) error {
	for providerID, models := range disabled {
		if _, err := tx.ExecContext(ctx, `
			DELETE FROM provider_disabled_models
			WHERE user_id = ? AND provider_id = ?
		`, userID, providerID); err != nil {
			return fmt.Errorf("clear disabled models for provider %d: %w", providerID, err)
		}
		for _, model := range models {
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO provider_disabled_models (user_id, provider_id, model)
				VALUES (?, ?, ?)
			`, userID, providerID, model); err != nil {
				return fmt.Errorf("store disabled model %q for provider %d: %w", model, providerID, err)
			}
		}
	}
	return nil
}
