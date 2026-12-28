package app

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"golang.org/x/net/html"

	kritui_db "seesharpsi/kritui/db"
)

func newProviderModelFixture(t *testing.T, models ...string) string {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || !strings.HasSuffix(r.URL.Path, "/models") {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		items := make([]string, 0, len(models))
		for _, model := range models {
			items = append(items, fmt.Sprintf(`{"id":%q}`, model))
		}
		fmt.Fprintf(w, `{"data":[%s]}`, strings.Join(items, ","))
	}))
	t.Cleanup(server.Close)
	return server.URL + "/v1/chat/completions"
}

func TestBuildModelCatalogOmitsDisabledModelsAndListsProviderModels(t *testing.T) {
	database := openTestDatabase(t)
	endpoint := newProviderModelFixture(t, "alpha", "beta")
	ctx := context.Background()
	ids, err := kritui_db.SaveProviders(ctx, database, []kritui_db.ProviderDraft{{
		Name: "Primary", Endpoint: endpoint, APIKeyChange: kritui_db.LLMReplaceAPIKey, APIKeyValue: "test-key",
	}})
	if err != nil {
		t.Fatalf("SaveProviders() error: %v", err)
	}
	providerID := ids[0]
	if _, err := kritui_db.SaveProvidersAndDisabledModels(ctx, database, []kritui_db.ProviderDraft{{
		ID: providerID, Name: "Primary", Endpoint: endpoint, APIKeyChange: kritui_db.LLMReplaceAPIKey, APIKeyValue: "test-key",
	}}, map[int64][]string{providerID: {"beta", "stale"}}); err != nil {
		t.Fatalf("SaveProvidersAndDisabledModels() error: %v", err)
	}

	catalog, err := buildModelCatalog(ctx, database, "", providerID, "beta")
	if err != nil {
		t.Fatalf("buildModelCatalog() error: %v", err)
	}
	if len(catalog.Options) != 1 || catalog.Options[0].Model != "alpha" {
		t.Fatalf("catalog options = %#v, want only alpha", catalog.Options)
	}
	if len(catalog.Providers) != 1 {
		t.Fatalf("provider cards = %#v, want one", catalog.Providers)
	}
	wantModels := []struct {
		name     string
		disabled bool
	}{
		{"alpha", false},
		{"beta", true},
		{"stale", true},
	}
	models := catalog.Providers[0].Models
	if len(models) != len(wantModels) {
		t.Fatalf("provider models = %#v, want %#v", models, wantModels)
	}
	for index, want := range wantModels {
		if models[index].Name != want.name || models[index].Disabled != want.disabled {
			t.Errorf("provider model %d = %#v, want %s disabled=%v", index, models[index], want.name, want.disabled)
		}
	}

	ensureCatalogOption(&catalog, catalog.Entries, providerID, providerID, "beta")
	if len(catalog.Options) != 1 || catalog.Options[0].Model != "alpha" {
		t.Fatalf("ensureCatalogOption re-added disabled model: %#v", catalog.Options)
	}
}

func TestSettingsHandlerRendersAndSavesProviderModelToggles(t *testing.T) {
	database := openTestDatabase(t)
	seedCurrentChat(t, database, 8)
	seedDefaultModel(t, database, "alpha")
	endpoint := newProviderModelFixture(t, "alpha", "beta")
	ctx := context.Background()
	ids, err := kritui_db.SaveProviders(ctx, database, []kritui_db.ProviderDraft{{
		Name: "Primary", Endpoint: endpoint, APIKeyChange: kritui_db.LLMReplaceAPIKey, APIKeyValue: "test-key",
	}})
	if err != nil {
		t.Fatalf("SaveProviders() error: %v", err)
	}
	providerID := ids[0]
	if _, err := kritui_db.SaveProvidersAndDisabledModels(ctx, database, []kritui_db.ProviderDraft{{
		ID: providerID, Name: "Primary", Endpoint: endpoint, APIKeyChange: kritui_db.LLMReplaceAPIKey, APIKeyValue: "test-key",
	}}, map[int64][]string{providerID: {"beta"}}); err != nil {
		t.Fatalf("SaveProvidersAndDisabledModels() error: %v", err)
	}

	handler := settingsHandler(database, newTestToolRegistry(t))
	response := httptest.NewRecorder()
	handler(response, httptest.NewRequest(http.MethodGet, "/settings?chat=8", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("GET status = %d: %s", response.Code, response.Body.String())
	}
	body := response.Body.String()
	requireContains(t, body,
		`class="settings-provider-models"`,
		`name="provider_model_candidate_`+fmt.Sprint(providerID)+`"`,
		`name="provider_model_enabled_`+fmt.Sprint(providerID)+`"`,
		`value="beta"`,
		`aria-label="Show alpha in model pickers"`,
		`aria-label="Show beta in model pickers"`,
	)
	if !providerModelToggleChecked(t, body, "provider_model_enabled_"+fmt.Sprint(providerID), "alpha") {
		t.Error("alpha toggle is not checked")
	}
	if providerModelToggleChecked(t, body, "provider_model_enabled_"+fmt.Sprint(providerID), "beta") {
		t.Error("beta toggle should be unchecked")
	}

	// Saving with only alpha enabled preserves the disabled state.
	response = postForm(t, handler, "/settings?chat=8", url.Values{
		"model":             {"alpha"},
		"max_tool_rounds":   {"16"},
		"providers_form":    {"1"},
		"provider_id":       {fmt.Sprint(providerID)},
		"provider_name":     {"Primary"},
		"provider_endpoint": {endpoint},
		"provider_api_key":  {""},
		"provider_model_candidate_" + fmt.Sprint(providerID): {"alpha", "beta"},
		"provider_model_enabled_" + fmt.Sprint(providerID):   {"alpha"},
	})
	if response.Code != http.StatusOK {
		t.Fatalf("disable POST status = %d: %s", response.Code, response.Body.String())
	}
	disabled, err := kritui_db.GetDisabledProviderModels(ctx, database)
	if err != nil {
		t.Fatalf("GetDisabledProviderModels() error: %v", err)
	}
	if !disabled[providerID]["beta"] || disabled[providerID]["alpha"] || len(disabled[providerID]) != 1 {
		t.Fatalf("disabled after save = %#v, want only beta", disabled)
	}

	// Re-enabling submits both checkboxes and clears the disabled rows.
	response = postForm(t, handler, "/settings?chat=8", url.Values{
		"model":             {"alpha"},
		"max_tool_rounds":   {"16"},
		"providers_form":    {"1"},
		"provider_id":       {fmt.Sprint(providerID)},
		"provider_name":     {"Primary"},
		"provider_endpoint": {endpoint},
		"provider_api_key":  {""},
		"provider_model_candidate_" + fmt.Sprint(providerID): {"alpha", "beta"},
		"provider_model_enabled_" + fmt.Sprint(providerID):   {"alpha", "beta"},
	})
	if response.Code != http.StatusOK {
		t.Fatalf("enable POST status = %d: %s", response.Code, response.Body.String())
	}
	disabled, err = kritui_db.GetDisabledProviderModels(ctx, database)
	if err != nil {
		t.Fatalf("GetDisabledProviderModels() after enable error: %v", err)
	}
	if len(disabled[providerID]) != 0 {
		t.Fatalf("disabled after re-enable = %#v, want none", disabled)
	}
}

func TestHomeModelPickerHidesDisabledModels(t *testing.T) {
	database := openTestDatabase(t)
	seedCurrentChat(t, database, 8)
	seedDefaultModel(t, database, "alpha")
	endpoint := newProviderModelFixture(t, "alpha", "beta")
	ctx := context.Background()
	ids, err := kritui_db.SaveProviders(ctx, database, []kritui_db.ProviderDraft{{
		Name: "Primary", Endpoint: endpoint, APIKeyChange: kritui_db.LLMReplaceAPIKey, APIKeyValue: "test-key",
	}})
	if err != nil {
		t.Fatalf("SaveProviders() error: %v", err)
	}
	providerID := ids[0]
	if _, err := kritui_db.SaveProvidersAndDisabledModels(ctx, database, []kritui_db.ProviderDraft{{
		ID: providerID, Name: "Primary", Endpoint: endpoint, APIKeyChange: kritui_db.LLMReplaceAPIKey, APIKeyValue: "test-key",
	}}, map[int64][]string{providerID: {"beta"}}); err != nil {
		t.Fatalf("SaveProvidersAndDisabledModels() error: %v", err)
	}
	request := httptest.NewRequest(http.MethodGet, "/?chat=8", nil)
	response := httptest.NewRecorder()
	homeHandler(database, newTestToolRegistry(t), newTestCommandRegistry(t, database), newToolCallStore())(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", response.Code, response.Body.String())
	}
	body := response.Body.String()
	requireContains(t, body, `value="`+fmt.Sprint(providerID)+`/alpha"`)
	requireNotContains(t, body, `value="`+fmt.Sprint(providerID)+`/beta"`)
}

func TestProviderModelTogglesDefaultOnAndCollapsed(t *testing.T) {
	database := openTestDatabase(t)
	seedCurrentChat(t, database, 8)
	seedDefaultModel(t, database, "alpha")
	endpoint := newProviderModelFixture(t, "alpha", "beta")
	ctx := context.Background()
	if _, err := kritui_db.SaveProviders(ctx, database, []kritui_db.ProviderDraft{{
		Name: "Primary", Endpoint: endpoint, APIKeyChange: kritui_db.LLMReplaceAPIKey, APIKeyValue: "test-key",
	}}); err != nil {
		t.Fatalf("SaveProviders() error: %v", err)
	}
	handler := settingsHandler(database, newTestToolRegistry(t))
	response := httptest.NewRecorder()
	handler(response, httptest.NewRequest(http.MethodGet, "/settings?chat=8", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("GET status = %d: %s", response.Code, response.Body.String())
	}
	body := response.Body.String()
	details := findElementByClass(t, body, "settings-provider-models")
	if _, open := elementAttribute(details, "open"); open {
		t.Error("provider model section should start collapsed")
	}
	if got := strings.TrimSpace(nodeText(details)); !strings.HasPrefix(got, "Models") || !strings.Contains(got, "2 models") {
		t.Errorf("provider model summary = %q", got)
	}
	name := "provider_model_enabled_1"
	if !providerModelToggleChecked(t, body, name, "alpha") || !providerModelToggleChecked(t, body, name, "beta") {
		t.Error("discovered models should default to enabled")
	}
}

func TestDisabledSelectionsUseEnabledFallback(t *testing.T) {
	database := openTestDatabase(t)
	seedCurrentChat(t, database, 8)
	seedDefaultModel(t, database, "alpha")
	endpoint := newProviderModelFixture(t, "alpha", "beta")
	ctx := context.Background()
	ids, err := kritui_db.SaveProviders(ctx, database, []kritui_db.ProviderDraft{{
		Name: "Primary", Endpoint: endpoint, APIKeyChange: kritui_db.LLMReplaceAPIKey, APIKeyValue: "test-key",
	}})
	if err != nil {
		t.Fatalf("SaveProviders() error: %v", err)
	}
	providerID := ids[0]
	if _, err := kritui_db.SaveProvidersAndDisabledModels(ctx, database, []kritui_db.ProviderDraft{{
		ID: providerID, Name: "Primary", Endpoint: endpoint, APIKeyChange: kritui_db.LLMReplaceAPIKey, APIKeyValue: "test-key",
	}}, map[int64][]string{providerID: {"alpha"}}); err != nil {
		t.Fatalf("SaveProvidersAndDisabledModels() error: %v", err)
	}
	if err := kritui_db.SetChatModelSelection(ctx, database, 8, providerID, "alpha"); err != nil {
		t.Fatalf("SetChatModelSelection() error: %v", err)
	}
	if err := kritui_db.SaveSettings(ctx, database, kritui_db.SettingsUpdate{
		Model:             "alpha",
		MaxToolRounds:     16,
		TitleGeneration:   &kritui_db.TitleGenerationSettingsUpdate{Enabled: true, Model: "alpha"},
		TitleProviderID:   &providerID,
		DefaultProviderID: &providerID,
	}); err != nil {
		t.Fatalf("SaveSettings() error: %v", err)
	}

	handler := settingsHandler(database, newTestToolRegistry(t))
	response := httptest.NewRecorder()
	handler(response, httptest.NewRequest(http.MethodGet, "/settings?chat=8", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("settings status = %d: %s", response.Code, response.Body.String())
	}
	body := response.Body.String()
	assertPickerOptions(t, body, "default-model", []string{fmt.Sprintf("%d/beta", providerID)}, fmt.Sprintf("%d/beta", providerID))
	assertPickerOptions(t, body, "title-generation-model", []string{"", fmt.Sprintf("%d/beta", providerID)}, fmt.Sprintf("%d/beta", providerID))

	response = httptest.NewRecorder()
	homeHandler(database, newTestToolRegistry(t), newTestCommandRegistry(t, database), newToolCallStore())(response, httptest.NewRequest(http.MethodGet, "/?chat=8", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("home status = %d: %s", response.Code, response.Body.String())
	}
	body = response.Body.String()
	assertPickerOptions(t, body, "chat-model-picker", []string{fmt.Sprintf("%d/beta", providerID)}, fmt.Sprintf("%d/beta", providerID))
	requireContains(t, body, fmt.Sprintf(`value="%d/beta"`, providerID))
	requireNotContains(t, body, fmt.Sprintf(`value="%d/alpha"`, providerID))
}

func TestSettingsSaveRefreshesChatPickerAndPersistsFallback(t *testing.T) {
	database := openTestDatabase(t)
	seedCurrentChat(t, database, 8)
	seedDefaultModel(t, database, "alpha")
	endpoint := newProviderModelFixture(t, "alpha", "beta")
	ctx := context.Background()
	ids, err := kritui_db.SaveProviders(ctx, database, []kritui_db.ProviderDraft{{
		Name: "Primary", Endpoint: endpoint, APIKeyChange: kritui_db.LLMReplaceAPIKey, APIKeyValue: "test-key",
	}})
	if err != nil {
		t.Fatalf("SaveProviders() error: %v", err)
	}
	providerID := ids[0]
	if err := kritui_db.SetChatModelSelection(ctx, database, 8, providerID, "beta"); err != nil {
		t.Fatalf("SetChatModelSelection() error: %v", err)
	}
	form := url.Values{
		"model":             {"alpha"},
		"max_tool_rounds":   {"16"},
		"providers_form":    {"1"},
		"provider_id":       {fmt.Sprint(providerID)},
		"provider_name":     {"Primary"},
		"provider_endpoint": {endpoint},
		"provider_api_key":  {""},
		"provider_model_candidate_" + fmt.Sprint(providerID): {"alpha", "beta"},
		"provider_model_enabled_" + fmt.Sprint(providerID):   {"alpha"},
	}
	request := httptest.NewRequest(http.MethodPost, "/settings?chat=8", strings.NewReader(form.Encode()))
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	request.Header.Set("HX-Request", "true")
	response := httptest.NewRecorder()
	settingsHandler(database, newTestToolRegistry(t))(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("POST status = %d: %s", response.Code, response.Body.String())
	}
	body := response.Body.String()
	assertPickerOptions(t, body, "chat-model-picker", []string{fmt.Sprintf("%d/alpha", providerID)}, fmt.Sprintf("%d/alpha", providerID))
	picker := findElementByID(t, body, "chat-model-picker")
	if got, _ := elementAttribute(picker, "hx-swap-oob"); got != "outerHTML" {
		t.Errorf("chat picker hx-swap-oob = %q, want outerHTML", got)
	}
	if got, _ := elementAttribute(findElementByID(t, body, "chat-thinking"), "hx-swap-oob"); got != "outerHTML" {
		t.Errorf("thinking picker hx-swap-oob = %q, want outerHTML", got)
	}
	// The disabled submitted default model falls back to an enabled one when saved.
	response = postForm(t, settingsHandler(database, newTestToolRegistry(t)), "/settings?chat=8", url.Values{
		"model":             {"beta"},
		"max_tool_rounds":   {"16"},
		"providers_form":    {"1"},
		"provider_id":       {fmt.Sprint(providerID)},
		"provider_name":     {"Primary"},
		"provider_endpoint": {endpoint},
		"provider_api_key":  {""},
		"provider_model_candidate_" + fmt.Sprint(providerID): {"alpha", "beta"},
		"provider_model_enabled_" + fmt.Sprint(providerID):   {"alpha"},
	})
	if response.Code != http.StatusOK {
		t.Fatalf("fallback POST status = %d: %s", response.Code, response.Body.String())
	}
	model, err := kritui_db.GetDefaultModel(ctx, database, "fallback")
	if err != nil {
		t.Fatalf("GetDefaultModel() error: %v", err)
	}
	if model != "alpha" {
		t.Fatalf("saved default model = %q, want alpha", model)
	}
}

func TestAllProviderModelsDisabledLeavesPickersEmpty(t *testing.T) {
	database := openTestDatabase(t)
	seedCurrentChat(t, database, 8)
	seedDefaultModel(t, database, "alpha")
	endpoint := newProviderModelFixture(t, "alpha", "beta")
	ctx := context.Background()
	ids, err := kritui_db.SaveProviders(ctx, database, []kritui_db.ProviderDraft{{
		Name: "Primary", Endpoint: endpoint, APIKeyChange: kritui_db.LLMReplaceAPIKey, APIKeyValue: "test-key",
	}})
	if err != nil {
		t.Fatalf("SaveProviders() error: %v", err)
	}
	providerID := ids[0]
	if _, err := kritui_db.SaveProvidersAndDisabledModels(ctx, database, []kritui_db.ProviderDraft{{
		ID: providerID, Name: "Primary", Endpoint: endpoint, APIKeyChange: kritui_db.LLMReplaceAPIKey, APIKeyValue: "test-key",
	}}, map[int64][]string{providerID: {"alpha", "beta"}}); err != nil {
		t.Fatalf("SaveProvidersAndDisabledModels() error: %v", err)
	}
	response := httptest.NewRecorder()
	settingsHandler(database, newTestToolRegistry(t))(response, httptest.NewRequest(http.MethodGet, "/settings?chat=8", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("settings status = %d: %s", response.Code, response.Body.String())
	}
	requireContains(t, response.Body.String(), `id="default-model"`, `placeholder="Provider model ID"`)
	response = httptest.NewRecorder()
	homeHandler(database, newTestToolRegistry(t), newTestCommandRegistry(t, database), newToolCallStore())(response, httptest.NewRequest(http.MethodGet, "/?chat=8", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("home status = %d: %s", response.Code, response.Body.String())
	}
	assertPickerOptions(t, response.Body.String(), "chat-model-picker", nil, "")
	requireContains(t, response.Body.String(), "No models available.")
}

func TestMigrateDatabaseAddsProviderDisabledModelsFromVersion45(t *testing.T) {
	database := openTestDatabase(t)
	if _, err := database.Exec(`DROP TABLE provider_disabled_models; PRAGMA user_version = 45;`); err != nil {
		t.Fatalf("prepare version 45 database: %v", err)
	}
	if err := migrateDatabase(database); err != nil {
		t.Fatalf("migrateDatabase() error: %v", err)
	}
	var count, version int
	if err := database.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'provider_disabled_models'`).Scan(&count); err != nil {
		t.Fatalf("check provider_disabled_models table: %v", err)
	}
	if count != 1 {
		t.Fatal("provider_disabled_models table was not created")
	}
	if err := database.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
		t.Fatalf("read user_version: %v", err)
	}
	if version != len(databaseMigrations) {
		t.Fatalf("user_version = %d, want %d", version, len(databaseMigrations))
	}
}

func findElementByID(t *testing.T, markup, id string) *html.Node {
	t.Helper()
	document, err := html.Parse(strings.NewReader(markup))
	if err != nil {
		t.Fatal(err)
	}
	var find func(*html.Node) *html.Node
	find = func(node *html.Node) *html.Node {
		if node.Type == html.ElementNode {
			if value, ok := elementAttribute(node, "id"); ok && value == id {
				return node
			}
		}
		for child := node.FirstChild; child != nil; child = child.NextSibling {
			if found := find(child); found != nil {
				return found
			}
		}
		return nil
	}
	found := find(document)
	if found == nil {
		t.Fatalf("element #%s not found", id)
	}
	return found
}

func findElementByClass(t *testing.T, markup, class string) *html.Node {
	t.Helper()
	document, err := html.Parse(strings.NewReader(markup))
	if err != nil {
		t.Fatal(err)
	}
	var find func(*html.Node) *html.Node
	find = func(node *html.Node) *html.Node {
		if node.Type == html.ElementNode {
			value, _ := elementAttribute(node, "class")
			for _, name := range strings.Fields(value) {
				if name == class {
					return node
				}
			}
		}
		for child := node.FirstChild; child != nil; child = child.NextSibling {
			if found := find(child); found != nil {
				return found
			}
		}
		return nil
	}
	found := find(document)
	if found == nil {
		t.Fatalf("element .%s not found", class)
	}
	return found
}

func elementAttribute(node *html.Node, key string) (string, bool) {
	for _, attr := range node.Attr {
		if attr.Key == key {
			return attr.Val, true
		}
	}
	return "", false
}

func nodeText(node *html.Node) string {
	var text strings.Builder
	var walk func(*html.Node)
	walk = func(current *html.Node) {
		if current.Type == html.TextNode {
			text.WriteString(current.Data)
		}
		for child := current.FirstChild; child != nil; child = child.NextSibling {
			walk(child)
		}
	}
	walk(node)
	return text.String()
}

func assertPickerOptions(t *testing.T, markup, id string, wantValues []string, wantChecked string) {
	t.Helper()
	picker := findElementByID(t, markup, id)
	var values []string
	var checked []string
	var walk func(*html.Node)
	walk = func(node *html.Node) {
		if node.Type == html.ElementNode && node.Data == "input" {
			if kind, _ := elementAttribute(node, "type"); kind == "radio" {
				value, _ := elementAttribute(node, "value")
				values = append(values, value)
				if _, ok := elementAttribute(node, "checked"); ok {
					checked = append(checked, value)
				}
			}
		}
		for child := node.FirstChild; child != nil; child = child.NextSibling {
			walk(child)
		}
	}
	walk(picker)
	if len(values) != len(wantValues) {
		t.Errorf("%s radio values = %q, want %q", id, values, wantValues)
	} else {
		for index := range values {
			if values[index] != wantValues[index] {
				t.Errorf("%s radio values = %q, want %q", id, values, wantValues)
				break
			}
		}
	}
	if wantChecked == "" {
		if len(checked) != 0 {
			t.Errorf("%s checked values = %q, want none", id, checked)
		}
	} else if len(checked) != 1 || checked[0] != wantChecked {
		t.Errorf("%s checked values = %q, want [%s]", id, checked, wantChecked)
	}
}

func providerModelToggleChecked(t *testing.T, markup, name, value string) bool {
	t.Helper()
	document, err := html.Parse(strings.NewReader(markup))
	if err != nil {
		t.Fatal(err)
	}
	found := false
	checked := false
	var walk func(*html.Node)
	walk = func(node *html.Node) {
		if node.Type == html.ElementNode && node.Data == "input" {
			attrs := make(map[string]string)
			for _, attr := range node.Attr {
				attrs[attr.Key] = attr.Val
			}
			if attrs["type"] == "checkbox" && attrs["name"] == name && attrs["value"] == value {
				found = true
				_, checked = attrs["checked"]
			}
		}
		for child := node.FirstChild; child != nil; child = child.NextSibling {
			walk(child)
		}
	}
	walk(document)
	if !found {
		t.Fatalf("checkbox %s=%s not found", name, value)
	}
	return checked
}
