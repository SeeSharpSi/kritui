package app

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"

	kritui_db "seesharpsi/kritui/db"
	"seesharpsi/kritui/llm"
	"seesharpsi/kritui/tools"
)

type imageGenerationTestProvider struct {
	server       *httptest.Server
	mu           sync.Mutex
	chatCalls    int
	imageCalls   int
	editCalls    int
	toolsSeen    [][]string
	toolResult   string
	systemPrompt string
	toolArgs     string
	imageRequest struct {
		Model  string
		Prompt string
	}
	editRequest struct {
		Model       string
		Prompt      string
		Filename    string
		ContentType string
		Image       []byte
	}
	imageData []byte
}

func (p *imageGenerationTestProvider) setToolArgs(args string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.toolArgs = args
}

func newImageGenerationTestProvider(t *testing.T, models []string) *imageGenerationTestProvider {
	t.Helper()
	provider := &imageGenerationTestProvider{imageData: testImageBytes(t, "png", 4, 3)}
	provider.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/models"):
			items := make([]string, 0, len(models))
			for _, model := range models {
				items = append(items, fmt.Sprintf(`{"id":%q}`, model))
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"data":[`+strings.Join(items, ",")+`]}`)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/images/generations"):
			var payload struct {
				Model  string `json:"model"`
				Prompt string `json:"prompt"`
			}
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				http.Error(w, "bad image request", http.StatusBadRequest)
				return
			}
			provider.mu.Lock()
			provider.imageCalls++
			provider.imageRequest.Model = payload.Model
			provider.imageRequest.Prompt = payload.Prompt
			provider.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"data":[{"b64_json":"`+base64.StdEncoding.EncodeToString(provider.imageData)+`"}]}`)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/images/edits"):
			if err := r.ParseMultipartForm(20 << 20); err != nil {
				http.Error(w, "bad edit request", http.StatusBadRequest)
				return
			}
			file, header, err := r.FormFile("image")
			if err != nil {
				http.Error(w, "missing edit image", http.StatusBadRequest)
				return
			}
			data, _ := io.ReadAll(file)
			file.Close()
			provider.mu.Lock()
			provider.editCalls++
			provider.editRequest.Model = r.FormValue("model")
			provider.editRequest.Prompt = r.FormValue("prompt")
			provider.editRequest.Filename = header.Filename
			provider.editRequest.ContentType = header.Header.Get("Content-Type")
			provider.editRequest.Image = append([]byte(nil), data...)
			provider.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"data":[{"b64_json":"`+base64.StdEncoding.EncodeToString(provider.imageData)+`"}]}`)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/chat/completions"):
			var payload struct {
				Messages []json.RawMessage `json:"messages"`
				Tools    []struct {
					Function struct {
						Name string `json:"name"`
					} `json:"function"`
				} `json:"tools"`
			}
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				http.Error(w, "bad chat request", http.StatusBadRequest)
				return
			}
			var names []string
			for _, tool := range payload.Tools {
				names = append(names, tool.Function.Name)
			}
			for _, raw := range payload.Messages {
				var message llm.Message
				if json.Unmarshal(raw, &message) == nil {
					switch message.Role {
					case "system":
						provider.mu.Lock()
						provider.systemPrompt = message.Content
						provider.mu.Unlock()
					case "tool":
						provider.mu.Lock()
						provider.toolResult = message.Content
						provider.mu.Unlock()
					}
				}
			}
			provider.mu.Lock()
			provider.chatCalls++
			call := provider.chatCalls
			toolArgs := provider.toolArgs
			if toolArgs == "" {
				toolArgs = `{"prompt":"a red fox"}`
			}
			provider.toolsSeen = append(provider.toolsSeen, names)
			provider.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			if call == 1 {
				encodedArgs, _ := json.Marshal(toolArgs)
				_, _ = fmt.Fprintf(w, `{
					"model":"chat-model",
					"choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","content":"","tool_calls":[{
						"id":"call-image-1","type":"function","function":{"name":"imagegen","arguments":%s}
					}]}}]
				}`, encodedArgs)
				return
			}
			_, _ = io.WriteString(w, `{
				"model":"chat-model",
				"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"Here is your fox."}}]
			}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(provider.server.Close)
	return provider
}

func TestImageGenerationSettingsControlsToolAndAutoEnable(t *testing.T) {
	database := openTestDatabase(t)
	seedCurrentChat(t, database, 8)
	seedDefaultModel(t, database, "chat-model")
	provider := newImageGenerationTestProvider(t, []string{"chat-model", "image-model"})
	ctx := context.Background()
	ids, err := kritui_db.SaveProviders(ctx, database, []kritui_db.ProviderDraft{{
		Name: "Images", Endpoint: provider.server.URL + "/v1/chat/completions", APIKeyChange: kritui_db.LLMReplaceAPIKey, APIKeyValue: "test-key",
	}})
	if err != nil {
		t.Fatalf("SaveProviders() error: %v", err)
	}
	providerID := ids[0]
	handler := settingsHandler(database, newTestToolRegistry(t))
	response := httptest.NewRecorder()
	handler(response, httptest.NewRequest(http.MethodGet, "/settings?chat=8", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("settings GET status = %d: %s", response.Code, response.Body.String())
	}
	body := response.Body.String()
	requireContains(t, body, `id="image-generation-model"`, `name="image_generation_form" value="1"`, `aria-label="Enable imagegen for new chats"`)
	requireNotContains(t, body, `name="tool" value="imagegen"`)

	// Selecting a model makes imagegen available for chats, but does not
	// enable it automatically unless the switch is on.
	response = postForm(t, handler, "/settings?chat=8", url.Values{
		"model":                  {"chat-model"},
		"max_tool_rounds":        {"16"},
		"image_generation_form":  {"1"},
		"image_generation_model": {fmt.Sprintf("%d/image-model", providerID)},
	})
	if response.Code != http.StatusOK {
		t.Fatalf("image model POST status = %d: %s", response.Code, response.Body.String())
	}
	settings, err := kritui_db.GetImageGenerationSettings(ctx, database)
	if err != nil {
		t.Fatalf("GetImageGenerationSettings() error: %v", err)
	}
	if settings.Model != "image-model" || settings.ProviderID != providerID {
		t.Fatalf("image generation settings = %#v", settings)
	}
	defaultTools, err := kritui_db.GetDefaultEnabledTools(ctx, database, nil)
	if err != nil {
		t.Fatalf("GetDefaultEnabledTools() error: %v", err)
	}
	if len(defaultTools) != 0 {
		t.Fatalf("default tools = %v, want none without auto-enable", defaultTools)
	}
	home := httptest.NewRecorder()
	homeHandler(database, newTestToolRegistry(t), newTestCommandRegistry(t, database), newToolCallStore())(home, httptest.NewRequest(http.MethodGet, "/?chat=8", nil))
	if home.Code != http.StatusOK {
		t.Fatalf("home status = %d: %s", home.Code, home.Body.String())
	}
	requireContains(t, home.Body.String(), `name="tool" value="imagegen"`)
	requireNotContains(t, home.Body.String(), `name="tool" value="imagegen" form="message-form" checked`)

	// Auto-enable adds imagegen to new chat allocations.
	response = postForm(t, handler, "/settings?chat=8", url.Values{
		"model":                    {"chat-model"},
		"max_tool_rounds":          {"16"},
		"image_generation_form":    {"1"},
		"image_generation_model":   {fmt.Sprintf("%d/image-model", providerID)},
		"image_generation_default": {"1"},
	})
	if response.Code != http.StatusOK {
		t.Fatalf("auto-enable POST status = %d: %s", response.Code, response.Body.String())
	}
	if !providerModelToggleChecked(t, response.Body.String(), "image_generation_default", "1") {
		t.Error("auto-enable switch should render checked")
	}
	defaultTools, err = kritui_db.GetDefaultEnabledTools(ctx, database, nil)
	if err != nil {
		t.Fatalf("GetDefaultEnabledTools() error: %v", err)
	}
	if len(defaultTools) != 1 || defaultTools[0] != tools.ImageGenerationToolName {
		t.Fatalf("default tools = %v, want imagegen", defaultTools)
	}
	home = httptest.NewRecorder()
	homeHandler(database, newTestToolRegistry(t), newTestCommandRegistry(t, database), newToolCallStore())(home, httptest.NewRequest(http.MethodGet, "/", nil))
	if home.Code != http.StatusOK {
		t.Fatalf("new chat home status = %d: %s", home.Code, home.Body.String())
	}
	requireContains(t, home.Body.String(), `name="tool" value="imagegen" form="message-form" checked`)

	// Clearing the model removes imagegen from settings and rejects its use.
	response = postForm(t, handler, "/settings?chat=8", url.Values{
		"model":                  {"chat-model"},
		"max_tool_rounds":        {"16"},
		"image_generation_form":  {"1"},
		"image_generation_model": {""},
	})
	if response.Code != http.StatusOK {
		t.Fatalf("clear image model POST status = %d: %s", response.Code, response.Body.String())
	}
	settings, err = kritui_db.GetImageGenerationSettings(ctx, database)
	if err != nil {
		t.Fatalf("GetImageGenerationSettings() after clear error: %v", err)
	}
	if settings.Model != "" || settings.ProviderID != 0 {
		t.Fatalf("image generation settings after clear = %#v", settings)
	}
	home = httptest.NewRecorder()
	homeHandler(database, newTestToolRegistry(t), newTestCommandRegistry(t, database), newToolCallStore())(home, httptest.NewRequest(http.MethodGet, "/?chat=8", nil))
	if home.Code != http.StatusOK {
		t.Fatalf("home after clear status = %d: %s", home.Code, home.Body.String())
	}
	requireNotContains(t, home.Body.String(), `value="imagegen"`)
	message := postForm(t, messageHandler(database, newTestToolRegistry(t), newTestCommandRegistry(t, database), newToolCallStore()), "/messages?chat=8", url.Values{
		"message": {"Draw a fox"}, "model": {"chat-model"}, "tool": {"imagegen"},
	})
	if message.Code != http.StatusBadRequest {
		t.Fatalf("message with cleared imagegen status = %d, want 400; body = %s", message.Code, message.Body.String())
	}
	requireContains(t, message.Body.String(), "Tool selection is invalid.")
}

func TestImageGenerationToolRunsEndToEndAndServesImage(t *testing.T) {
	database := openTestDatabase(t)
	provider := newImageGenerationTestProvider(t, []string{"chat-model", "image-model"})
	ctx := context.Background()
	ids, err := kritui_db.SaveProviders(ctx, database, []kritui_db.ProviderDraft{{
		Name: "Images", Endpoint: provider.server.URL + "/v1/chat/completions", APIKeyChange: kritui_db.LLMReplaceAPIKey, APIKeyValue: "test-key",
	}})
	if err != nil {
		t.Fatalf("SaveProviders() error: %v", err)
	}
	providerID := ids[0]
	if err := kritui_db.SaveSettings(ctx, database, kritui_db.SettingsUpdate{
		Model:             "chat-model",
		MaxToolRounds:     16,
		DefaultProviderID: &providerID,
		ImageGeneration:   &kritui_db.ImageGenerationSettingsUpdate{Model: "image-model", ProviderID: providerID},
	}); err != nil {
		t.Fatalf("SaveSettings() error: %v", err)
	}
	chatID := seedChat(t, database, "", []string{tools.ImageGenerationToolName}, nil)
	insertAcceptedUser(t, database, chatID, "Draw a red fox")
	toolCalls := newToolCallStore()
	requestID := newToolCallRequest(t, toolCalls, chatID)
	form := url.Values{
		"model":   {fmt.Sprintf("%d/chat-model", providerID)},
		"tool":    {tools.ImageGenerationToolName},
		"request": {requestID},
	}
	response := completeForm(t, messageCompletionHandler(database, newTestToolRegistry(t), toolCalls, nil), toolCalls,
		"/messages/complete?chat="+strconv.FormatInt(chatID, 10), form)
	if response.Code != http.StatusOK {
		t.Fatalf("completion status = %d: %s", response.Code, response.Body.String())
	}
	body := response.Body.String()
	requireContains(t, body, "Here is your fox.", `class="message-generated-images"`, `src="/chats/`+strconv.FormatInt(chatID, 10)+`/generated-images/1"`)
	provider.mu.Lock()
	imageCalls, chatCalls, imageRequest := provider.imageCalls, provider.chatCalls, provider.imageRequest
	toolResult := provider.toolResult
	toolsSeen := append([][]string(nil), provider.toolsSeen...)
	provider.mu.Unlock()
	if imageCalls != 1 || chatCalls != 2 {
		t.Fatalf("provider calls = image %d chat %d, want 1 and 2", imageCalls, chatCalls)
	}
	if imageRequest.Model != "image-model" || imageRequest.Prompt != "a red fox" {
		t.Fatalf("image request = %#v", imageRequest)
	}
	if len(toolsSeen) != 2 || len(toolsSeen[0]) != 1 || toolsSeen[0][0] != tools.ImageGenerationToolName {
		t.Fatalf("tool definitions = %#v, want imagegen", toolsSeen)
	}
	if !strings.Contains(toolResult, "Image generated successfully") || strings.Contains(toolResult, base64.StdEncoding.EncodeToString(provider.imageData)) {
		t.Fatalf("tool result = %q", toolResult)
	}

	imageResponse := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/chats/"+strconv.FormatInt(chatID, 10)+"/generated-images/1", nil)
	request.SetPathValue("chat", strconv.FormatInt(chatID, 10))
	request.SetPathValue("image", "1")
	generatedImageHandler(database)(imageResponse, request)
	if imageResponse.Code != http.StatusOK || imageResponse.Header().Get("Content-Type") != "image/png" || !bytes.Equal(imageResponse.Body.Bytes(), provider.imageData) {
		t.Fatalf("generated image response = status %d type %q bytes %d", imageResponse.Code, imageResponse.Header().Get("Content-Type"), imageResponse.Body.Len())
	}
}

func TestImageGenerationToolEditsChatImageAttachment(t *testing.T) {
	database := openTestDatabase(t)
	provider := newImageGenerationTestProvider(t, []string{"chat-model", "image-model"})
	ctx := context.Background()
	ids, err := kritui_db.SaveProviders(ctx, database, []kritui_db.ProviderDraft{{
		Name: "Images", Endpoint: provider.server.URL + "/v1/chat/completions", APIKeyChange: kritui_db.LLMReplaceAPIKey, APIKeyValue: "test-key",
	}})
	if err != nil {
		t.Fatalf("SaveProviders() error: %v", err)
	}
	providerID := ids[0]
	if err := kritui_db.SaveSettings(ctx, database, kritui_db.SettingsUpdate{
		Model:             "chat-model",
		MaxToolRounds:     16,
		DefaultProviderID: &providerID,
		ImageGeneration:   &kritui_db.ImageGenerationSettingsUpdate{Model: "image-model", ProviderID: providerID},
	}); err != nil {
		t.Fatalf("SaveSettings() error: %v", err)
	}
	chatID := seedChat(t, database, "", []string{tools.ImageGenerationToolName}, nil)
	sourceImage := testImageBytes(t, "png", 6, 4)
	messageID, err := kritui_db.InsertMessage(ctx, database, chatID, 0, llm.Message{
		Role:    "user",
		Content: "Make the image blue.",
		Attachments: []llm.UserAttachment{{
			Filename: "apple.png", MediaType: "image/png", Width: 6, Height: 4, Data: sourceImage,
		}},
	})
	if err != nil {
		t.Fatalf("InsertMessage() error: %v", err)
	}
	attachmentURL := fmt.Sprintf("/chats/%d/messages/%d/attachments/0", chatID, messageID)
	args, _ := json.Marshal(map[string]string{"prompt": "Make the image blue", "image": attachmentURL})
	provider.setToolArgs(string(args))
	toolCalls := newToolCallStore()
	requestID := newToolCallRequest(t, toolCalls, chatID)
	form := url.Values{
		"model":   {fmt.Sprintf("%d/chat-model", providerID)},
		"tool":    {tools.ImageGenerationToolName},
		"request": {requestID},
	}
	response := completeForm(t, messageCompletionHandler(database, newTestToolRegistry(t), toolCalls, nil), toolCalls,
		"/messages/complete?chat="+strconv.FormatInt(chatID, 10), form)
	if response.Code != http.StatusOK {
		t.Fatalf("completion status = %d: %s", response.Code, response.Body.String())
	}
	body := response.Body.String()
	requireContains(t, body, "Here is your fox.", `class="message-generated-images"`, `src="/chats/`+strconv.FormatInt(chatID, 10)+`/generated-images/1"`)
	provider.mu.Lock()
	editCalls, editRequest, systemPrompt := provider.editCalls, provider.editRequest, provider.systemPrompt
	provider.mu.Unlock()
	if editCalls != 1 {
		t.Fatalf("edit calls = %d, want 1", editCalls)
	}
	if editRequest.Model != "image-model" || editRequest.Prompt != "Make the image blue" || editRequest.Filename != "input.png" || editRequest.ContentType != "image/png" || !bytes.Equal(editRequest.Image, sourceImage) {
		t.Fatalf("edit request = %#v", editRequest)
	}
	for _, want := range []string{"## Image attachments", `Filename: "apple.png"`, attachmentURL} {
		if !strings.Contains(systemPrompt, want) {
			t.Errorf("system prompt missing %q: %s", want, systemPrompt)
		}
	}
}

func TestMigrateDatabaseAddsImageGenerationFromVersion46(t *testing.T) {
	previous := strings.Replace(schema, "PRAGMA user_version = 47;", "PRAGMA user_version = 46;", 1)
	start := strings.Index(previous, "CREATE TABLE IF NOT EXISTS generated_images (")
	if start < 0 {
		t.Fatal("schema fixture has no generated_images table")
	}
	end := strings.Index(previous[start:], ") STRICT;")
	if end < 0 {
		t.Fatal("schema fixture has no generated_images terminator")
	}
	previous = previous[:start] + previous[start+end+len(") STRICT;"):]
	previous = strings.Replace(previous, `,
    image_generation_model TEXT
        CHECK (image_generation_model IS NULL OR
            (trim(image_generation_model) <> '' AND length(CAST(image_generation_model AS BLOB)) <= 512)),
    image_generation_provider_id INTEGER REFERENCES providers(id) ON DELETE SET NULL
) STRICT;`, `
) STRICT;`, 1)
	if strings.Contains(previous, "image_generation_model") || strings.Contains(previous, "generated_images") {
		t.Fatal("schema fixture still contains image generation state")
	}
	database, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	database.SetMaxOpenConns(1)
	if _, err := database.Exec(previous); err != nil {
		t.Fatalf("initialize version 46 database: %v", err)
	}
	if err := migrateDatabase(database); err != nil {
		t.Fatalf("migrateDatabase() error: %v", err)
	}
	var version, tableCount, columnCount int
	if err := database.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
		t.Fatal(err)
	}
	if version != 47 {
		t.Fatalf("user_version = %d, want 47", version)
	}
	if err := database.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'generated_images'`).Scan(&tableCount); err != nil {
		t.Fatal(err)
	}
	if tableCount != 1 {
		t.Fatal("generated_images table was not created")
	}
	if err := database.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('settings') WHERE name IN ('image_generation_model', 'image_generation_provider_id')`).Scan(&columnCount); err != nil {
		t.Fatal(err)
	}
	if columnCount != 2 {
		t.Fatalf("image generation settings columns = %d, want 2", columnCount)
	}
}
