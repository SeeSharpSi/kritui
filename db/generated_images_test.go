package kritui_db

import (
	"bytes"
	"errors"
	"slices"
	"testing"

	"seesharpsi/kritui/llm"
)

func TestGeneratedImagesEncryptAndLoadToolCallReference(t *testing.T) {
	database := openMessagesTestDatabase(t, "")
	cipher := newEncryptedStorageTestCipher(t)
	ctx := encryptedStorageTestContext(LegacyOwnerID, cipher)
	chatID, err := AllocateChat(ctx, database, nil, nil)
	if err != nil {
		t.Fatalf("AllocateChat() error: %v", err)
	}
	imageData := []byte{0x89, 'P', 'N', 'G', 1, 2, 3, 4}
	const toolCallID = "call-image-1"
	if _, err := InsertMessage(ctx, database, chatID, 0, llm.Message{
		Role: "assistant",
		ToolCalls: []llm.ToolCall{{
			ID: toolCallID, Type: "function", Function: llm.FunctionCall{Name: "imagegen", Arguments: `{"prompt":"x"}`},
		}},
	}); err != nil {
		t.Fatalf("InsertMessage() error: %v", err)
	}
	imageID, err := SaveGeneratedImage(ctx, database, chatID, toolCallID, "image/png", 32, 24, imageData)
	if err != nil {
		t.Fatalf("SaveGeneratedImage() error: %v", err)
	}
	var stored []byte
	if err := database.QueryRow(`SELECT data FROM generated_images WHERE id = ?`, imageID).Scan(&stored); err != nil {
		t.Fatalf("read raw generated image: %v", err)
	}
	if bytes.Equal(stored, imageData) {
		t.Fatal("generated image bytes were stored in plaintext")
	}
	image, err := GetGeneratedImage(ctx, database, chatID, imageID)
	if err != nil {
		t.Fatalf("GetGeneratedImage() error: %v", err)
	}
	if image.MediaType != "image/png" || image.Width != 32 || image.Height != 24 || !bytes.Equal(image.Data, imageData) {
		t.Fatalf("generated image = %#v", image)
	}
	if _, err := GetGeneratedImage(encryptedStorageTestContext(LegacyOwnerID+1, cipher), database, chatID, imageID); !errors.Is(err, ErrMessageNotFound) {
		t.Fatalf("foreign GetGeneratedImage() error = %v, want ErrMessageNotFound", err)
	}
	if _, err := SaveGeneratedImage(encryptedStorageTestContext(LegacyOwnerID+1, cipher), database, chatID, "call-foreign", "image/png", 1, 1, imageData); !errors.Is(err, ErrChatNotFound) {
		t.Fatalf("foreign SaveGeneratedImage() error = %v, want ErrChatNotFound", err)
	}
	messages, err := GetMessages(ctx, database, chatID)
	if err != nil {
		t.Fatalf("GetMessages() error: %v", err)
	}
	if len(messages) != 1 || len(messages[0].ToolCalls) != 1 || messages[0].ToolCalls[0].GeneratedImageID != imageID {
		t.Fatalf("messages = %#v, want tool call image %d", messages, imageID)
	}
}

func TestSaveSettingsImageGenerationRoundTripAndClearPrunesDefault(t *testing.T) {
	database := openMessagesTestDatabase(t, "")
	cipher := newEncryptedStorageTestCipher(t)
	ctx := encryptedStorageTestContext(LegacyOwnerID, cipher)
	chatID, err := AllocateChat(ctx, database, nil, nil)
	if err != nil {
		t.Fatalf("AllocateChat() error: %v", err)
	}
	if err := SaveSettings(ctx, database, SettingsUpdate{
		Model:           "chat-model",
		MaxToolRounds:   16,
		DefaultTools:    []string{"websearch", "imagegen"},
		ImageGeneration: &ImageGenerationSettingsUpdate{Model: "image-model"},
	}); err != nil {
		t.Fatalf("SaveSettings() error: %v", err)
	}
	settings, err := GetImageGenerationSettings(ctx, database)
	if err != nil {
		t.Fatalf("GetImageGenerationSettings() error: %v", err)
	}
	if settings.Model != "image-model" || settings.ProviderID != 0 {
		t.Fatalf("image generation settings = %#v", settings)
	}
	names, err := GetDefaultEnabledTools(ctx, database, nil)
	if err != nil {
		t.Fatalf("GetDefaultEnabledTools() error: %v", err)
	}
	if !slices.Contains(names, "imagegen") {
		t.Fatalf("default tools = %v, want imagegen", names)
	}
	if _, err := database.Exec(`INSERT INTO chat_tools (chat_id, position, name) VALUES (?, 0, 'imagegen')`, chatID); err != nil {
		t.Fatalf("seed chat imagegen tool: %v", err)
	}
	if err := SaveSettings(ctx, database, SettingsUpdate{
		Model:           "chat-model",
		MaxToolRounds:   16,
		DefaultTools:    []string{"websearch", "imagegen"},
		ImageGeneration: &ImageGenerationSettingsUpdate{},
	}); err != nil {
		t.Fatalf("SaveSettings(clear) error: %v", err)
	}
	settings, err = GetImageGenerationSettings(ctx, database)
	if err != nil {
		t.Fatalf("GetImageGenerationSettings() after clear error: %v", err)
	}
	if settings.Model != "" || settings.ProviderID != 0 {
		t.Fatalf("image generation settings after clear = %#v", settings)
	}
	names, err = GetDefaultEnabledTools(ctx, database, nil)
	if err != nil {
		t.Fatalf("GetDefaultEnabledTools() after clear error: %v", err)
	}
	if slices.Contains(names, "imagegen") {
		t.Fatalf("default tools after clear = %v, imagegen should be removed", names)
	}
	var imageTools int
	if err := database.QueryRow(`SELECT COUNT(*) FROM chat_tools WHERE chat_id = ? AND name = 'imagegen'`, chatID).Scan(&imageTools); err != nil {
		t.Fatalf("count chat tools: %v", err)
	}
	if imageTools != 0 {
		t.Fatalf("chat imagegen rows = %d, want 0", imageTools)
	}
	if err := SaveSettings(ctx, database, SettingsUpdate{
		Model:           "chat-model",
		MaxToolRounds:   16,
		DefaultTools:    []string{"websearch"},
		ImageGeneration: &ImageGenerationSettingsUpdate{Model: "image-model", ProviderID: 99999},
	}); err == nil {
		t.Fatal("SaveSettings() accepted a foreign image generation provider")
	}
}
