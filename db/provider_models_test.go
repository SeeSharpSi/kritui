package kritui_db

import (
	"reflect"
	"testing"
)

func TestProviderDisabledModelsRoundTripAndCleanup(t *testing.T) {
	database := openMessagesTestDatabase(t, "")
	cipher := newEncryptedStorageTestCipher(t)
	ctx := encryptedStorageTestContext(LegacyOwnerID, cipher)

	ids, err := SaveProviders(ctx, database, []ProviderDraft{
		{Name: "First", Endpoint: "https://first.example/v1", APIKeyChange: LLMKeepAPIKey},
		{Name: "Second", Endpoint: "https://second.example/v1", APIKeyChange: LLMKeepAPIKey},
	})
	if err != nil {
		t.Fatalf("SaveProviders() error: %v", err)
	}
	drafts := []ProviderDraft{
		{ID: ids[0], Name: "First", Endpoint: "https://first.example/v1", APIKeyChange: LLMKeepAPIKey},
		{ID: ids[1], Name: "Second", Endpoint: "https://second.example/v1", APIKeyChange: LLMKeepAPIKey},
	}
	if _, err := SaveProvidersAndDisabledModels(ctx, database, drafts, map[int64][]string{
		ids[0]:        {"beta", "alpha", " beta "},
		EnvProviderID: {"env-model"},
	}); err != nil {
		t.Fatalf("SaveProvidersAndDisabledModels() error: %v", err)
	}
	disabled, err := GetDisabledProviderModels(ctx, database)
	if err != nil {
		t.Fatalf("GetDisabledProviderModels() error: %v", err)
	}
	if !reflect.DeepEqual(disabled, map[int64]map[string]bool{
		ids[0]:        {"alpha": true, "beta": true},
		EnvProviderID: {"env-model": true},
	}) {
		t.Fatalf("disabled models = %#v", disabled)
	}

	if _, err := SaveProvidersAndDisabledModels(ctx, database, drafts[1:], map[int64][]string{
		ids[0]:        {"removed-provider-model"},
		ids[1]:        {"gamma"},
		EnvProviderID: {"env-model"},
	}); err != nil {
		t.Fatalf("SaveProvidersAndDisabledModels() cleanup error: %v", err)
	}
	disabled, err = GetDisabledProviderModels(ctx, database)
	if err != nil {
		t.Fatalf("GetDisabledProviderModels() after cleanup error: %v", err)
	}
	if !reflect.DeepEqual(disabled, map[int64]map[string]bool{
		ids[1]:        {"gamma": true},
		EnvProviderID: {"env-model": true},
	}) {
		t.Fatalf("disabled models after cleanup = %#v", disabled)
	}

	var oldRows int
	if err := database.QueryRow(`SELECT COUNT(*) FROM provider_disabled_models WHERE provider_id = ?`, ids[0]).Scan(&oldRows); err != nil {
		t.Fatalf("count removed provider rows: %v", err)
	}
	if oldRows != 0 {
		t.Fatalf("removed provider disabled model rows = %d, want 0", oldRows)
	}
}

func TestProviderDisabledModelsAreAccountScoped(t *testing.T) {
	database := openMessagesTestDatabase(t, "")
	cipher := newEncryptedStorageTestCipher(t)
	_, alicePlain := createIsolationUser(t, database, "Alice")
	_, bobPlain := createIsolationUser(t, database, "Bob")
	alice := WithStorageCipher(alicePlain, cipher)
	bob := WithStorageCipher(bobPlain, cipher)

	ids, err := SaveProviders(alice, database, []ProviderDraft{{
		Name: "Alice provider", Endpoint: "https://alice.example/v1", APIKeyChange: LLMKeepAPIKey,
	}})
	if err != nil {
		t.Fatalf("SaveProviders() error: %v", err)
	}
	drafts := []ProviderDraft{{
		ID: ids[0], Name: "Alice provider", Endpoint: "https://alice.example/v1", APIKeyChange: LLMKeepAPIKey,
	}}
	if _, err := SaveProvidersAndDisabledModels(alice, database, drafts, map[int64][]string{
		ids[0]: {"alpha"},
	}); err != nil {
		t.Fatalf("SaveProvidersAndDisabledModels() error: %v", err)
	}
	disabled, err := GetDisabledProviderModels(bob, database)
	if err != nil {
		t.Fatalf("GetDisabledProviderModels(Bob) error: %v", err)
	}
	if len(disabled) != 0 {
		t.Fatalf("Bob sees Alice disabled models: %#v", disabled)
	}
	if _, err := SaveProvidersAndDisabledModels(bob, database, nil, map[int64][]string{
		ids[0]: {"hijack"},
	}); err == nil {
		t.Fatal("SaveProvidersAndDisabledModels() accepted another account's provider")
	}
	disabled, err = GetDisabledProviderModels(alice, database)
	if err != nil || !reflect.DeepEqual(disabled, map[int64]map[string]bool{ids[0]: {"alpha": true}}) {
		t.Fatalf("Alice disabled models after Bob attempt = %#v, %v", disabled, err)
	}
}

func TestProviderDisabledModelsRejectInvalidEntries(t *testing.T) {
	database := openMessagesTestDatabase(t, "")
	cipher := newEncryptedStorageTestCipher(t)
	ctx := encryptedStorageTestContext(LegacyOwnerID, cipher)

	if _, err := SaveProvidersAndDisabledModels(ctx, database, nil, map[int64][]string{
		EnvProviderID: {string(make([]byte, maxProviderModelBytes+1))},
	}); err == nil {
		t.Fatal("SaveProvidersAndDisabledModels() accepted oversized model name")
	}
	if _, err := SaveProvidersAndDisabledModels(ctx, database, nil, map[int64][]string{
		-2: {"model"},
	}); err == nil {
		t.Fatal("SaveProvidersAndDisabledModels() accepted invalid synthetic provider ID")
	}
}
