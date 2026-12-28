package app

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"log"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/a-h/templ"
	_ "golang.org/x/image/webp"
	"seesharpsi/kritui/commands"
	kritui_db "seesharpsi/kritui/db"
	"seesharpsi/kritui/llm"
	"seesharpsi/kritui/ntfy"
	"seesharpsi/kritui/templ"
	"seesharpsi/kritui/tools"
	"seesharpsi/kritui/tools/git"
	mcptools "seesharpsi/kritui/tools/mcp"
)

type messageRequest struct {
	chat            string
	chatID          int64
	model           string
	providerID      int64
	reasoningEffort string
	selected        *tools.Registry
	toolNames       []string
	mcpTools        []string
}

type persistedUserMessage struct {
	id      int64
	appends []kritui_db.PromptAppend
}

type attachmentUploadError struct {
	status  int
	message string
}

func (e *attachmentUploadError) Error() string { return e.message }

const (
	maxMessageBodyBytes    int64 = 1 << 20
	maxMessagePostBytes    int64 = 84 << 20
	maxAttachmentBytes     int64 = 20 << 20
	maxAttachmentsRawBytes int64 = 80 << 20
	maxAttachments               = 4
	maxImageDimension            = 8000
	maxImagePixels               = 40_000_000
	maxCompletionBodyBytes int64 = 16 << 10
	maxRetryBodyBytes      int64 = 16 << 10
	// accommodates 32 prompt appends and 36 tool prompts of 16 KiB each plus
	// form overhead
	maxSettingsBodyBytes int64 = 2 << 20
	maxRenameBodyBytes   int64 = 16 << 10
	maxChatTitleRunes          = 120
)

var (
	// errInvalidAppendSelection means a submitted prompt-append ID is unknown
	// or repeated against the definitions read inside the message transaction.
	errInvalidAppendSelection = errors.New("prompt append selection is invalid")
	// errInvalidToolSelection means a submitted MCP server was removed before
	// the message transaction could persist its chat selection.
	errInvalidToolSelection = errors.New("tool selection is invalid")
	// errPromptAppendTooLarge means the expanded message exceeds the body limit.
	errPromptAppendTooLarge = errors.New("message with prompt appends is too large")
)

func messageHandler(database *sql.DB, registry *tools.Registry, commandRegistry *commands.Registry, toolCalls *toolCallStore, loggers ...*log.Logger) http.HandlerFunc {
	toolCallLogger := firstLogger(loggers)
	return func(w http.ResponseWriter, r *http.Request) {
		if !parseMessageForm(w, r, maxMessagePostBytes) {
			return
		}
		defer removeMultipartForm(r)
		rawMessage := r.FormValue("message")
		if int64(len([]byte(rawMessage))) > maxMessageBodyBytes {
			renderMessageError(w, r, http.StatusRequestEntityTooLarge, "Message is too large.")
			return
		}
		attachments, err := uploadedAttachments(r)
		if err != nil {
			status := http.StatusBadRequest
			var uploadError *attachmentUploadError
			if errors.As(err, &uploadError) {
				status = uploadError.status
			}
			renderMessageError(w, r, status, err.Error())
			return
		}
		parsedCommand, isCommand, err := commands.Parse(rawMessage)
		if isCommand {
			if len(attachments) > 0 {
				renderMessageError(w, r, http.StatusBadRequest, "Slash commands cannot include attachments.")
				return
			}
			if err != nil {
				renderMessageError(w, r, http.StatusBadRequest, "Invalid slash command.")
				return
			}
			chatID, ok := positiveID(r.URL.Query().Get("chat"))
			if !ok {
				renderMessageError(w, r, http.StatusBadRequest, "A valid chat is required.")
				return
			}
			owned, err := requireOwnedChat(r.Context(), database, chatID)
			if err != nil {
				log.Printf("check command chat ownership: %v", err)
				renderMessageError(w, r, http.StatusInternalServerError, "Failed to execute command.")
				return
			}
			if !owned {
				renderMessageError(w, r, http.StatusNotFound, "Chat not found.")
				return
			}
			if parsedCommand.Name == "undo" || parsedCommand.Name == "redo" {
				toolCalls.workMu.Lock()
				defer toolCalls.workMu.Unlock()
				if _, active := toolCalls.activeForUser(kritui_db.UserID(r.Context()), chatID); active {
					renderMessageError(w, r, http.StatusConflict, "Wait for the active response before changing history.")
					return
				}
			}
			result, err := commandRegistry.Execute(r.Context(), parsedCommand, chatID)
			if err != nil {
				renderCommandError(w, r, parsedCommand.Name, err)
				return
			}
			if parsedCommand.Name == "undo" || parsedCommand.Name == "redo" {
				state, stateErr := kritui_db.GetCompletionState(r.Context(), database, chatID)
				if stateErr == nil {
					state.Pending, state.Stopped = false, false
					stateErr = kritui_db.SetCompletionState(r.Context(), database, chatID, state)
				}
				if stateErr != nil {
					renderMessageError(w, r, http.StatusInternalServerError, "Failed to update completion state.")
					return
				}
			}
			renderCommandResult(w, r, result)
			return
		}

		message := strings.TrimSpace(rawMessage)
		if message == "" && len(attachments) == 0 {
			renderMessageError(w, r, http.StatusBadRequest, "Message is required.")
			return
		}

		request, ok := parseMessageRequest(w, r, database, registry)
		if !ok {
			return
		}
		autoAppendText := ""
		if len(attachments) > 0 {
			effectiveConfig, configErr := resolveProviderConfig(r.Context(), database, request.providerID)
			if configErr == nil {
				support, known := modelSupport(r.Context(), effectiveConfig, request.model, strconv.FormatInt(request.chatID, 10))
				if known {
					if hasImageAttachments(attachments) && support.ImageSupport == llm.InputSupportUnsupported {
						renderMessageError(w, r, http.StatusBadRequest, "Selected model does not support images.")
						return
					}
					if hasPDFAttachments(attachments) && support.PDFSupport == llm.InputSupportUnsupported && support.ImageSupport == llm.InputSupportUnsupported {
						renderMessageError(w, r, http.StatusBadRequest, "This model doesn't support PDFs or images.")
						return
					}
					if hasPDFAttachments(attachments) && support.PDFSupport == llm.InputSupportUnsupported {
						autoAppendText = kritui_db.PDFImagesAppendText()
					}
				}
			}
		}
		delivery := r.FormValue("delivery")
		if delivery == "" {
			delivery = "steer"
		}
		if delivery != "steer" && delivery != "queue" {
			renderMessageError(w, r, http.StatusBadRequest, "Prompt delivery must be steer or queue.")
			return
		}
		submissionID := strings.TrimSpace(r.FormValue("submission"))
		if len(submissionID) > 128 {
			renderMessageError(w, r, http.StatusBadRequest, "Invalid submission ID.")
			return
		}
		admissionCtx, cancelAdmission := context.WithTimeout(context.WithoutCancel(r.Context()), 30*time.Second)
		admission, err := admitPrompt(admissionCtx, database, registry, request, toolCalls, message, attachments, r.Form["append"], autoAppendText, submissionID, delivery)
		cancelAdmission()
		if err != nil {
			switch {
			case errors.Is(err, errInvalidAppendSelection):
				renderMessageError(w, r, http.StatusBadRequest, "Prompt append selection is invalid.")
			case errors.Is(err, errInvalidToolSelection):
				renderMessageError(w, r, http.StatusBadRequest, "Tool selection is invalid.")
			case errors.Is(err, errPromptAppendTooLarge):
				renderMessageError(w, r, http.StatusRequestEntityTooLarge, "Message with prompt appends is too large.")
			case errors.Is(err, kritui_db.ErrInboxFull):
				renderMessageError(w, r, http.StatusConflict, "Prompt inbox is full. Remove pending prompts before adding more.")
			case errors.Is(err, errCompletionStopping):
				renderMessageError(w, r, http.StatusConflict, "The response is still stopping. Send again once it stops.")
			default:
				log.Printf("store user message: %v", err)
				renderMessageError(w, r, http.StatusInternalServerError, "Failed to store message.")
			}
			return
		}
		if admission.requestID != "" {
			startMessageCompletion(r.Context(), database, registry, admission.request, admission.requestID, admission.tracker, toolCalls, toolCallLogger, r.FormValue("client_timezone"))
		}

		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if admission.requestID != "" {
			_ = templates.ClearCompletionErrors().Render(r.Context(), w)
			compaction := latestCompactionForDisplay(r.Context(), database, request.chatID)
			_ = templates.ActiveCompletionResult(request.chat, admission.messages, admission.inbox, compaction).Render(r.Context(), w)
			_ = templates.CompletionWithHistoryStarted(request.chat, admission.requestID, admission.model, admission.tools, false, admission.startedAt, admission.messages, compaction).Render(r.Context(), w)
			if isInitialUserTurn(admission.messages) {
				settings, titleErr := kritui_db.GetTitleGenerationSettings(r.Context(), database)
				if titleErr != nil {
					log.Printf("load title generation settings: %v", titleErr)
				} else if settings.Enabled && strings.TrimSpace(settings.Model) != "" {
					_ = templates.ChatTitleRequest(request.chat).Render(r.Context(), w)
				}
			}
			_ = templates.MessageInput("", true).Render(r.Context(), w)
		} else if err := templates.InboxSubmission(request.chat, admission.inbox).Render(r.Context(), w); err != nil {
			log.Printf("render prompt inbox: %v", err)
		}
	}
}

func messageEditHandler(database *sql.DB, registry *tools.Registry, toolCalls *toolCallStore, loggers ...*log.Logger) http.HandlerFunc {
	toolCallLogger := firstLogger(loggers)
	return func(w http.ResponseWriter, r *http.Request) {
		messageID, ok := positiveID(r.PathValue("message"))
		if !ok {
			renderMessageError(w, r, http.StatusBadRequest, "A valid message is required.")
			return
		}
		if !parseMessageEditForm(w, r, messageID) {
			return
		}
		defer removeMultipartForm(r)
		if attachments, err := uploadedAttachments(r); err != nil || len(attachments) > 0 {
			if err == nil {
				err = errors.New("Attachments cannot be added while editing a message.")
			}
			renderMessageEditError(w, r, http.StatusBadRequest, messageID, err.Error())
			return
		}

		message := strings.TrimSpace(r.FormValue("message"))
		if message == "" {
			renderMessageEditError(w, r, http.StatusBadRequest, messageID, "Message is required.")
			return
		}
		chat := r.PathValue("chat")
		chatID, ok := positiveID(chat)
		if !ok {
			renderMessageEditError(w, r, http.StatusBadRequest, messageID, "A valid chat is required.")
			return
		}
		request, ok := parseMessageOptions(r, database, registry, chat, chatID, func(status int, message string) {
			renderMessageEditError(w, r, status, messageID, message)
		})
		if !ok {
			return
		}

		toolCalls.workMu.Lock()
		defer toolCalls.workMu.Unlock()
		requestID, err := toolCalls.createForUser(kritui_db.UserID(r.Context()), request.chatID, request.model, request.toolNames)
		if err != nil {
			if errors.Is(err, errChatCompletionActive) {
				renderMessageEditError(w, r, http.StatusConflict, messageID, "A response is already in progress.")
				return
			}
			log.Printf("create edited message tool-call tracker: %v", err)
			renderMessageEditError(w, r, http.StatusInternalServerError, messageID, "Failed to prepare edited message.")
			return
		}

		admissionCtx, cancelAdmission := context.WithTimeout(context.WithoutCancel(r.Context()), 30*time.Second)
		err = editUserMessage(admissionCtx, database, request.chatID, messageID, message, request.toolNames, r.Form["append"], kritui_db.CompletionState{Pending: true, Model: request.model, ProviderID: request.providerID, Tools: request.toolNames, ReasoningEffort: request.reasoningEffort})
		cancelAdmission()
		if err != nil {
			toolCalls.delete(requestID)
			switch {
			case errors.Is(err, errInvalidAppendSelection):
				renderMessageEditError(w, r, http.StatusBadRequest, messageID, "Prompt append selection is invalid.")
			case errors.Is(err, errInvalidToolSelection):
				renderMessageEditError(w, r, http.StatusBadRequest, messageID, "Tool selection is invalid.")
			case errors.Is(err, errPromptAppendTooLarge):
				renderMessageEditError(w, r, http.StatusRequestEntityTooLarge, messageID, "Message with prompt appends is too large.")
			case errors.Is(err, kritui_db.ErrChatNotFound), errors.Is(err, kritui_db.ErrMessageNotFound):
				renderMessageEditError(w, r, http.StatusNotFound, messageID, "Message no longer exists.")
			case errors.Is(err, kritui_db.ErrMessageNotEditable):
				renderMessageEditError(w, r, http.StatusConflict, messageID, "Only user messages can be edited.")
			default:
				log.Printf("edit user message: %v", err)
				renderMessageEditError(w, r, http.StatusInternalServerError, messageID, "Failed to edit message.")
			}
			return
		}
		tracker, claimed := toolCalls.claimForUser(kritui_db.UserID(r.Context()), requestID, request.chatID, request.model, request.toolNames)
		if !claimed {
			toolCalls.delete(requestID)
			renderMessageEditError(w, r, http.StatusConflict, messageID, "A response is already in progress.")
			return
		}
		startedAt := int64(0)
		if active, ok := toolCalls.activeForUser(kritui_db.UserID(r.Context()), request.chatID); ok {
			startedAt = active.startedAt
		}
		startMessageCompletion(r.Context(), database, registry, request, requestID, tracker, toolCalls, toolCallLogger, r.FormValue("client_timezone"))

		messages, err := kritui_db.GetMessages(r.Context(), database, request.chatID)
		if err != nil {
			log.Printf("reload edited conversation: %v", err)
			renderMessageEditError(w, r, http.StatusInternalServerError, messageID, "Message was edited, but the conversation could not be displayed.")
			return
		}
		var fragment bytes.Buffer
		if err := templates.EditedSubmissionStarted(request.chat, requestID, startedAt, messages, request.model, request.toolNames).Render(r.Context(), &fragment); err != nil {
			log.Printf("render edited conversation: %v", err)
			renderMessageEditError(w, r, http.StatusInternalServerError, messageID, "Message was edited, but the conversation could not be displayed.")
			return
		}

		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("HX-Retarget", "#messages")
		w.Header().Set("HX-Reswap", "innerHTML")
		w.Header().Set("HX-Trigger", "kritui:message-edited")
		_, _ = w.Write(fragment.Bytes())
	}
}

func generatedImageHandler(database *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		chatID, ok := positiveID(r.PathValue("chat"))
		if !ok {
			http.Error(w, "A valid chat is required.", http.StatusBadRequest)
			return
		}
		imageID, ok := positiveID(r.PathValue("image"))
		if !ok {
			http.Error(w, "A valid image is required.", http.StatusBadRequest)
			return
		}
		image, err := kritui_db.GetGeneratedImage(r.Context(), database, chatID, imageID)
		switch {
		case errors.Is(err, kritui_db.ErrMessageNotFound):
			http.Error(w, "Generated image not found.", http.StatusNotFound)
			return
		case err != nil:
			log.Printf("get generated image: %v", err)
			http.Error(w, "Failed to load generated image.", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", image.MediaType)
		http.ServeContent(w, r, "generated-image", time.Time{}, bytes.NewReader(image.Data))
	}
}

func messageAttachmentHandler(database *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")

		chatID, ok := positiveID(r.PathValue("chat"))
		if !ok {
			http.Error(w, "A valid chat is required.", http.StatusBadRequest)
			return
		}
		messageID, ok := positiveID(r.PathValue("message"))
		if !ok {
			http.Error(w, "A valid message is required.", http.StatusBadRequest)
			return
		}
		position, err := strconv.Atoi(r.PathValue("position"))
		if err != nil || position < 0 {
			http.Error(w, "A valid attachment position is required.", http.StatusBadRequest)
			return
		}

		attachment, err := kritui_db.GetMessageAttachment(r.Context(), database, chatID, messageID, position)
		switch {
		case errors.Is(err, kritui_db.ErrMessageNotFound):
			http.Error(w, "Attachment not found.", http.StatusNotFound)
			return
		case err != nil:
			log.Printf("get message attachment: %v", err)
			http.Error(w, "Failed to load attachment.", http.StatusInternalServerError)
			return
		}
		if r.URL.Query().Get("preview") == "1" {
			switch attachment.MediaType {
			case "image/png", "image/jpeg", "image/webp":
				w.Header().Set("Content-Type", attachment.MediaType)
				http.ServeContent(w, r, attachment.Filename, time.Time{}, bytes.NewReader(attachment.Data))
				return
			}
		}
		if attachment.MediaType != "application/pdf" {
			http.Error(w, "Attachment not found.", http.StatusNotFound)
			return
		}

		if disposition := mime.FormatMediaType("inline", map[string]string{"filename": attachment.Filename}); disposition != "" {
			w.Header().Set("Content-Disposition", disposition)
		}
		w.Header().Set("Content-Type", "application/pdf")
		http.ServeContent(w, r, attachment.Filename, time.Time{}, bytes.NewReader(attachment.Data))
	}
}

func renderCommandResult(w http.ResponseWriter, r *http.Request, result commands.Result) {
	var fragment bytes.Buffer
	if result.Body != nil {
		if err := result.Body.Render(r.Context(), &fragment); err != nil {
			log.Printf("render slash command: %v", err)
			renderMessageError(w, r, http.StatusInternalServerError, "Command completed, but its result could not be displayed.")
			return
		}
	}
	for name, values := range result.Header {
		for _, value := range values {
			w.Header().Add(name, value)
		}
	}
	if result.Body != nil && w.Header().Get("Content-Type") == "" {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
	}
	status := result.Status
	if status == 0 {
		status = http.StatusOK
	}
	w.WriteHeader(status)
	if status != http.StatusNoContent && status != http.StatusNotModified {
		_, _ = w.Write(fragment.Bytes())
	}
}

func renderCommandError(w http.ResponseWriter, r *http.Request, name string, err error) {
	if errors.Is(err, commands.ErrCommandNotFound) {
		renderMessageError(w, r, http.StatusBadRequest, fmt.Sprintf("Unknown command /%s.", name))
		return
	}
	var userError *commands.UserError
	if errors.As(err, &userError) {
		status := userError.Status
		if status < 400 || status > 499 {
			status = http.StatusBadRequest
		}
		renderMessageError(w, r, status, userError.Message)
		return
	}

	log.Printf("execute slash command %q: %v", name, err)
	renderMessageError(w, r, http.StatusInternalServerError, "Failed to execute command.")
}

func messageCompletionHandler(database *sql.DB, registry *tools.Registry, toolCalls *toolCallStore, toolCallLogger *log.Logger) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !parseMessageForm(w, r, maxCompletionBodyBytes) {
			return
		}
		request, ok := parseMessageRequest(w, r, database, registry)
		if !ok {
			return
		}

		requestID := strings.TrimSpace(r.FormValue("request"))
		selectedTools := request.toolNames
		userID := kritui_db.UserID(r.Context())
		tracker, ok := toolCalls.claimForUser(userID, requestID, request.chatID, request.model, selectedTools)
		if !ok {
			if active, running := toolCalls.activeForUser(userID, request.chatID); running && active.requestID == requestID && active.started {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			renderMessageError(w, r, http.StatusBadRequest, "This completion request is no longer valid.")
			return
		}
		clientTimezone := r.FormValue("client_timezone")
		startMessageCompletion(r.Context(), database, registry, request, requestID, tracker, toolCalls, toolCallLogger, clientTimezone)
		w.WriteHeader(http.StatusNoContent)
	}
}

func runMessageCompletionTurn(ctx context.Context, database *sql.DB, request messageRequest, requestID string, tracker *toolCallTracker, toolCalls *toolCallStore, toolCallLogger *log.Logger, clientTimezone string, completed *kritui_db.MessageSnapshot) (terminal string, succeeded bool) {
	turnStarted := time.Now()
	fail := func(message string) string {
		return completionFailure(ctx, database, request, requestID, message)
	}

	snapshot, err := kritui_db.GetMessageSnapshot(ctx, database, request.chatID)
	if err != nil {
		log.Printf("get messages: %v", err)
		terminal = fail("Failed to load conversation.")
		return
	}
	messages := snapshot.Messages
	state, err := kritui_db.GetCompletionState(ctx, database, request.chatID)
	if err != nil {
		terminal = fail("Failed to load completion state.")
		return
	}
	if len(messages) == 0 || (messages[len(messages)-1].Role != "user" && !state.Pending) {
		terminal = renderCompletionFragment(ctx, templates.MessageError("No message is waiting for completion."))
		return
	}
	systemPrompt, err := kritui_db.GetSystemPrompt(ctx, database)
	if err != nil {
		log.Printf("get system prompt: %v", err)
		terminal = fail("Failed to load settings.")
		return
	}
	provider, err := resolveProviderConfig(ctx, database, request.providerID)
	if err != nil {
		log.Printf("get provider config: %v", err)
		terminal = fail("Failed to load model settings.")
		return
	}
	effectiveConfig := providerConfig(provider)
	preferredEndpoint, err := kritui_db.GetModelEndpointType(ctx, database, provider.ID, request.model)
	if err != nil {
		log.Printf("get model endpoint type: %v", err)
		terminal = fail("Failed to load model settings.")
		return
	}
	var preview func(string)
	origin, _ := url.Parse(effectiveConfig.Endpoint)
	stream := origin != nil && origin.Scheme == "https" && (origin.Hostname() == "api.openai.com" || origin.Hostname() == "api.anthropic.com")
	if value, ok := os.LookupEnv("KRITUI_STREAMING"); ok {
		stream, _ = strconv.ParseBool(value)
	}
	if stream {
		preview = tracker.preview
	}
	client, err := llm.New(effectiveConfig.APIKey, request.model, effectiveConfig.Endpoint, llm.ClientOptions{
		StreamText:        preview,
		CacheScope:        fmt.Sprintf("kritui:%d:%d:%d", kritui_db.UserID(ctx), provider.ID, request.chatID),
		SessionID:         strconv.FormatInt(request.chatID, 10),
		ReasoningEffort:   request.reasoningEffort,
		PreferredEndpoint: preferredEndpoint,
		EstimateCost:      modelCostEstimator(effectiveConfig.Endpoint, request.model),
		EndpointSelected: func(endpointType llm.EndpointType) {
			if err := kritui_db.SetModelEndpointType(ctx, database, provider.ID, request.model, endpointType); err != nil {
				log.Printf("store model endpoint type: %v", err)
			}
		},
	})
	if err != nil {
		log.Printf("configure llm: %v", err)
		terminal = fail("Failed to configure model.")
		return
	}
	compaction, err := maybeCompactChat(ctx, database, request.chatID, provider, request.model, messages, false, estimatePromptOverhead(systemPrompt, request.selected))
	if err != nil {
		log.Printf("compact context: %v", err)
		terminal = fail("Failed to compact the conversation.")
		return
	}
	if compaction.created {
		logCompaction(request.chatID, compaction)
	}
	// The conversation may start with a synthetic checkpoint and a pinned
	// prompt. Only its suffix maps contiguously to the stored transcript.
	storedStart, conversationStart := 0, 0
	if keepID := compaction.compaction.KeepMessageID; keepID > 0 {
		isKeepMessage := func(message llm.Message) bool { return message.ID == keepID }
		if stored := slices.IndexFunc(snapshot.Messages, isKeepMessage); stored >= 0 {
			if outbound := slices.IndexFunc(compaction.messages, isKeepMessage); outbound >= 0 {
				storedStart, conversationStart = stored, outbound
			}
		}
	}
	messages = compaction.messages
	var modelInfo llm.ModelInfo
	modelInfoKnown := false
	if messagesHaveImageAttachments(messages) || messagesHavePDFAttachments(messages) {
		modelInfo, modelInfoKnown = modelSupport(ctx, provider, request.model, request.chat)
	}
	conversationMessages, err := prepareMessagesForModel(ctx, messages, modelInfo)
	if err != nil {
		log.Printf("prepare attachments: %v", err)
		terminal = fail(completionErrorMessage(err))
		return
	}
	conversationMessages = messagesWithPromptAppendTexts(conversationMessages)

	conversationRegistry := request.selected
	var mcpSession *mcptools.Session
	if len(request.mcpTools) > 0 {
		configs, err := kritui_db.GetMCPServerConfigs(ctx, database, request.mcpTools)
		if err != nil {
			log.Printf("get MCP server configs: %v", err)
			terminal = fail("Failed to load MCP server settings.")
			return
		}
		remoteConfigs := make([]mcptools.ServerConfig, 0, len(configs))
		for _, config := range configs {
			remoteConfigs = append(remoteConfigs, mcptools.ServerConfig{
				Name:               config.Name,
				URL:                config.URL,
				AuthorizationToken: config.AuthorizationToken,
				Capability:         kritui_db.MCPServerCapability(config.ID),
			})
		}
		mcpSession, err = mcptools.Connect(ctx, remoteConfigs)
		if err != nil {
			log.Printf("connect MCP servers: %v", err)
			terminal = fail("Failed to connect to MCP servers.")
			return
		}
		defer func() {
			if err := mcpSession.Close(); err != nil {
				log.Printf("close MCP servers: %v", err)
			}
		}()
		conversationRegistry, err = conversationRegistry.With(mcpSession.Tools()...)
		if err != nil {
			log.Printf("register MCP tools: %v", err)
			terminal = fail("Failed to configure MCP tools.")
			return
		}
	}

	conversation, err := llm.NewConversation(client, conversationRegistry, llm.PromptContext{
		SystemPrompt:   systemPrompt,
		CurrentTime:    time.Now(),
		ClientLocation: clientLocation(clientTimezone),
		PDFLinks:       pdfPromptLinks(request.chatID, messages),
		ImageLinks:     imageGenerationPromptLinks(request.selected, request.chatID, messages),
	}, conversationMessages...)
	if err != nil {
		log.Printf("configure conversation: %v", err)
		terminal = fail("Failed to configure conversation.")
		return
	}
	turnOverhead := estimatePromptOverhead(systemPrompt, request.selected)
	requestOverhead := turnOverhead
	presentCompaction := func(ctx context.Context, messages []llm.Message, compaction kritui_db.ChatCompaction) {
		toolCalls.workMu.Lock()
		defer toolCalls.workMu.Unlock()
		inbox, err := kritui_db.GetInbox(ctx, database, request.chatID)
		if err != nil {
			log.Printf("load inbox after compaction: %v", err)
			return
		}
		tracker.presentCheckpoint(ctx, request.chat, messages, inbox, &compaction)
	}
	conversation.SetRequestShaper(func(shapeContext context.Context, shapeMessages []llm.Message, definitions []tools.Definition) ([]llm.Message, error) {
		system := ""
		history := shapeMessages
		if len(history) > 0 && history[0].Role == "system" {
			system = history[0].Content
			history = history[1:]
		}
		// The round boundary has already saved generated messages. Restore their
		// IDs without discarding outbound-only attachment or tool-result shaping.
		compactionHistory, historyErr := historyWithCheckpointIDs(history, snapshot.Messages, conversationStart, storedStart)
		if historyErr != nil {
			return nil, historyErr
		}
		requestOverhead = estimateTextTokens(system) + estimateToolDefinitions(definitions)
		shaped, shapeErr := maybeCompactChat(shapeContext, database, request.chatID, provider, request.model, compactionHistory, false,
			requestOverhead)
		if shapeErr != nil {
			return nil, shapeErr
		}
		if shaped.created {
			logCompaction(request.chatID, shaped)
			presentCompaction(shapeContext, snapshot.Messages, shaped.compaction)
		}
		out := make([]llm.Message, 0, len(shaped.messages)+1)
		if system != "" {
			out = append(out, llm.Message{Role: "system", Content: system})
		}
		out = append(out, shaped.messages...)
		return out, nil
	})
	conversation.SetOverflowHandler(func(handlerContext context.Context) error {
		snapshot, snapshotErr := kritui_db.GetMessageSnapshot(handlerContext, database, request.chatID)
		if snapshotErr != nil {
			return snapshotErr
		}
		forced, forceErr := maybeCompactChat(handlerContext, database, request.chatID, provider, request.model,
			snapshot.Messages, true, requestOverhead)
		if forceErr != nil {
			return forceErr
		}
		if !forced.created {
			return ErrNothingToCompact
		}
		logCompaction(request.chatID, forced)
		presentCompaction(handlerContext, snapshot.Messages, forced.compaction)
		return nil
	})
	maxToolRounds, err := kritui_db.GetMaxToolRounds(ctx, database, llm.DefaultMaxToolCallRounds)
	if err != nil {
		log.Printf("get max tool rounds: %v", err)
		terminal = fail("Failed to load settings.")
		return
	}
	toolResultElision, err := kritui_db.GetToolResultElision(ctx, database)
	if err != nil {
		log.Printf("get tool result elision: %v", err)
		terminal = fail("Failed to load settings.")
		return
	}
	compactionPrompt, err := kritui_db.GetCompactionPrompt(ctx, database)
	if err != nil {
		log.Printf("get compaction prompt: %v", err)
		terminal = fail("Failed to load settings.")
		return
	}
	var summarizer *llm.Client
	if toolResultElision.Mode == llm.ToolResultElisionSummarize {
		summaryModel := toolResultElision.SummaryModel
		summaryProviderID, providerErr := kritui_db.GetToolResultElisionSummaryProviderID(ctx, database)
		if providerErr != nil {
			log.Printf("get summary provider: %v", providerErr)
			terminal = fail("Failed to load model settings.")
			return
		}
		summaryProvider, providerErr := resolveProviderConfig(ctx, database, summaryProviderID)
		if providerErr != nil {
			log.Printf("configure summary provider: %v", providerErr)
			terminal = fail("Failed to configure summary model.")
			return
		}
		summaryEndpoint, err := kritui_db.GetModelEndpointType(ctx, database, summaryProvider.ID, summaryModel)
		if err != nil {
			log.Printf("get summary model endpoint type: %v", err)
			terminal = fail("Failed to load model settings.")
			return
		}
		summarizer, err = llm.New(summaryProvider.APIKey, summaryModel, summaryProvider.Endpoint, llm.ClientOptions{
			SessionID:         strconv.FormatInt(request.chatID, 10),
			PreferredEndpoint: summaryEndpoint,
			EndpointSelected: func(endpointType llm.EndpointType) {
				if err := kritui_db.SetModelEndpointType(ctx, database, summaryProvider.ID, summaryModel, endpointType); err != nil {
					log.Printf("store summary model endpoint type: %v", err)
				}
			},
		})
		if err != nil {
			log.Printf("configure summary model: %v", err)
			terminal = fail("Failed to configure summary model.")
			return
		}
	}
	conversation.SetMaxToolRounds(maxToolRounds)
	if err := conversation.SetToolResultElision(toolResultElision, summarizer); err != nil {
		log.Printf("configure tool result elision: %v", err)
		terminal = fail("Failed to configure conversation.")
		return
	}
	conversation.SetToolResultSummaryPrompt(compactionPrompt)
	conversation.SetToolCallLogger(toolCallLogger)
	conversation.SetToolCallObserver(tracker.observe)
	conversation.SetBatchProgress(func(ctx context.Context, assistant llm.Message, results []llm.Message, started int) error {
		return kritui_db.SaveToolBatch(ctx, database, request.chatID, snapshot, assistant, results, started)
	})
	conversation.SetToolResultElisionObserver(func(observerContext context.Context, results []llm.ToolResultElision) error {
		toolCalls.workMu.Lock()
		defer toolCalls.workMu.Unlock()

		changed, err := applyToolResultElisions(observerContext, database, request.chatID, &snapshot,
			storedStart-conversationStart, results)
		if err != nil {
			return err
		}
		if !changed {
			return nil
		}
		inbox, err := kritui_db.GetInbox(observerContext, database, request.chatID)
		if err != nil {
			return fmt.Errorf("load inbox after tool result elision: %w", err)
		}
		tracker.presentCheckpoint(observerContext, request.chat, snapshot.Messages, inbox,
			latestCompactionForDisplay(observerContext, database, request.chatID))
		return nil
	})
	checkpointRound := func(boundaryContext context.Context, boundary llm.ConversationBoundary) ([]kritui_db.InboxItem, error) {
		toolCalls.workMu.Lock()
		defer toolCalls.workMu.Unlock()
		if err := boundaryContext.Err(); err != nil {
			return nil, err
		}
		checkpoint, err := kritui_db.CheckpointCompletion(boundaryContext, database, request.chatID, snapshot, boundary.Generated, "steer")
		if err != nil {
			return nil, err
		}
		snapshot = checkpoint.Snapshot
		inbox, err := kritui_db.GetInbox(boundaryContext, database, request.chatID)
		if err != nil {
			return nil, err
		}
		tracker.presentCheckpoint(boundaryContext, request.chat, snapshot.Messages, inbox,
			latestCompactionForDisplay(boundaryContext, database, request.chatID))
		return checkpoint.Delivered, nil
	}
	conversation.SetRoundBoundary(func(boundaryContext context.Context, boundary llm.ConversationBoundary) (llm.ConversationInput, error) {
		delivered, err := checkpointRound(boundaryContext, boundary)
		if err != nil {
			return llm.ConversationInput{}, err
		}
		if len(boundary.Generated) > 0 && boundary.NeedsContinuation && modelContextWindow(boundaryContext, provider, request.model) > 0 {
			// Display-only elision flags can change while the summary runs.
			history := slices.Clone(snapshot.Messages)
			for i := range history {
				history[i].ToolCalls = slices.Clone(history[i].ToolCalls)
			}
			go precomputeCompaction(boundaryContext, database, request.chatID, provider, request.model, history, requestOverhead)
		}
		input := llm.ConversationInput{}
		for _, item := range delivered {
			boundarySupport := modelInfo
			if !modelInfoKnown && (hasImageAttachments(item.Message.Attachments) || hasPDFAttachments(item.Message.Attachments)) {
				boundarySupport, _ = modelSupport(boundaryContext, provider, request.model, request.chat)
			}
			prepared, err := prepareMessagesForModel(boundaryContext, []llm.Message{item.Message}, boundarySupport)
			if err != nil {
				return llm.ConversationInput{}, err
			}
			input.Messages = append(input.Messages, messagesWithPromptAppendTexts(prepared)...)
		}
		if len(input.Messages) > 0 {
			input.PromptContext = &llm.PromptContext{
				SystemPrompt:   systemPrompt,
				CurrentTime:    time.Now(),
				ClientLocation: clientLocation(clientTimezone),
				PDFLinks:       pdfPromptLinks(request.chatID, snapshot.Messages),
				ImageLinks:     imageGenerationPromptLinks(request.selected, request.chatID, snapshot.Messages),
			}
		}
		return input, nil
	})
	completionContext := ctx
	var gitSession *git.GitSession
	if request.selected.HasCapability("git") {
		configs, err := kritui_db.GetGitHostConfigs(ctx, database)
		if err != nil {
			log.Printf("get git host configs: %v", err)
			terminal = fail("Failed to load Git settings.")
			return
		}
		hosts := make([]git.HostConfig, 0, len(configs))
		for _, config := range configs {
			hosts = append(hosts, git.HostConfig{Host: config.Host, Username: config.Username, Token: config.Token})
		}
		gitSession = git.NewGitSession(git.SessionConfig{
			UserID: kritui_db.UserID(ctx),
			Hosts:  hosts,
		})
		defer func() {
			if err := gitSession.Close(); err != nil {
				log.Printf("clean git session: %v", err)
			}
		}()
		completionContext = gitSession.Context(completionContext)
	}
	completionErr := conversation.Complete(completionContext)
	if completionErr != nil {
		if tracker.isStopping() {
			return
		}
		log.Printf("completion %s: complete message: %v", requestID, completionErr)
		message := completionErrorMessage(completionErr)
		if errors.Is(completionErr, kritui_db.ErrConversationConflict) {
			message = "Conversation changed while the response was being generated. Retry the completion."
		}
		terminal = fail(message)
		return
	}
	if err := kritui_db.SetLatestAssistantDuration(ctx, database, request.chatID, time.Since(turnStarted).Milliseconds()); err != nil {
		log.Printf("completion %s: record turn duration: %v", requestID, err)
	}
	go precomputeCompaction(context.WithoutCancel(ctx), database, request.chatID, provider, request.model, snapshot.Messages, turnOverhead)
	scheduleNtfyCompletion(ctx, database, request.chatID)
	*completed = snapshot
	terminal = ""
	succeeded = true
	return
}

// historyWithCheckpointIDs aligns prepared model messages with the already
// persisted tool-round snapshot. Stored messages before the initial keep
// boundary are included for checkpoint validation and never sent verbatim,
// except for a pinned user prompt, whose prepared form is kept here.
func historyWithCheckpointIDs(history, stored []llm.Message, conversationStart, storedStart int) ([]llm.Message, error) {
	if len(history)-conversationStart != len(stored)-storedStart {
		return nil, fmt.Errorf("align compaction history: %w", kritui_db.ErrConversationConflict)
	}
	out := slices.Clone(stored)
	for _, message := range history[:conversationStart] {
		if message.ID > 0 {
			if index := slices.IndexFunc(out[:storedStart], func(stored llm.Message) bool { return stored.ID == message.ID }); index >= 0 {
				out[index] = message
			}
		}
	}
	for index, message := range history[conversationStart:] {
		target := storedStart + index
		if message.Role != stored[target].Role || (message.ID != 0 && message.ID != stored[target].ID) {
			return nil, fmt.Errorf("align compaction history: %w", kritui_db.ErrConversationConflict)
		}
		message.ID = stored[target].ID
		out[target] = message
	}
	return out, nil
}

// toolResultElisionUpdate pairs a database update with its location in the
// in-memory snapshot so display flags can be refreshed after persistence.
type toolResultElisionUpdate struct {
	update        kritui_db.ToolCallElision
	messageIndex  int
	toolCallIndex int
}

// applyToolResultElisions persists display-only elision flags reported by the
// conversation and mirrors successful writes into the current snapshot. The
// conversation index includes the leading system message and may omit a
// compacted prefix, so messageIndexOffset maps it back to stored history.
// Snapshot versions and digests are intentionally unchanged: elision flags
// never affect provider payloads or conflict detection.
func applyToolResultElisions(ctx context.Context, database *sql.DB, chatID int64, snapshot *kritui_db.MessageSnapshot, messageIndexOffset int, results []llm.ToolResultElision) (bool, error) {
	updates := make([]toolResultElisionUpdate, 0, len(results))
	for _, result := range results {
		messageIndex := result.MessageIndex - 1 + messageIndexOffset
		if messageIndex < 0 || messageIndex >= len(snapshot.Messages) {
			return false, fmt.Errorf("tool result elision references message %d outside conversation", result.MessageIndex)
		}
		message := &snapshot.Messages[messageIndex]
		if message.Role != "assistant" {
			return false, fmt.Errorf("tool result elision references %s message %d", message.Role, result.MessageIndex)
		}
		if result.ToolCallIndex < 0 || result.ToolCallIndex >= len(message.ToolCalls) {
			return false, fmt.Errorf("tool result elision references call %d outside message %d", result.ToolCallIndex, result.MessageIndex)
		}
		if message.ToolCalls[result.ToolCallIndex].ResultElided == result.Elided {
			continue
		}
		if message.ID <= 0 {
			return false, fmt.Errorf("tool result elision references unstored message %d", result.MessageIndex)
		}
		updates = append(updates, toolResultElisionUpdate{
			update: kritui_db.ToolCallElision{
				MessageID: message.ID,
				Position:  result.ToolCallIndex,
				Elided:    result.Elided,
			},
			messageIndex:  messageIndex,
			toolCallIndex: result.ToolCallIndex,
		})
	}
	if len(updates) == 0 {
		return false, nil
	}

	stored := make([]kritui_db.ToolCallElision, len(updates))
	for index, pending := range updates {
		stored[index] = pending.update
	}
	if err := kritui_db.SetToolCallElisions(ctx, database, chatID, stored); err != nil {
		return false, fmt.Errorf("persist tool result elisions: %w", err)
	}
	for _, pending := range updates {
		snapshot.Messages[pending.messageIndex].ToolCalls[pending.toolCallIndex].ResultElided = pending.update.Elided
	}
	return true, nil
}

func scheduleNtfyCompletion(ctx context.Context, database *sql.DB, chatID int64) {
	config, err := kritui_db.GetNtfyPublishConfig(ctx, database)
	if err != nil {
		log.Printf("get ntfy publish config: %v", err)
		return
	}
	if strings.TrimSpace(config.Endpoint) == "" || strings.TrimSpace(config.Topic) == "" {
		return
	}
	go sendNtfyCompletion(context.WithoutCancel(ctx), config, chatID)
}

func sendNtfyCompletion(parent context.Context, config kritui_db.NtfyPublishConfig, chatID int64) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), 5*time.Second)
	defer cancel()
	if err := (ntfy.Client{}).Publish(ctx, ntfy.Config{
		Endpoint: config.Endpoint,
		Topic:    config.Topic,
		APIKey:   config.APIKey,
	}, "Kritui response ready", fmt.Sprintf("Chat %d has a response.", chatID)); err != nil {
		log.Printf("send ntfy notification: %v", err)
	}
}

func renderCompletionFragment(ctx context.Context, component templ.Component) string {
	var fragment bytes.Buffer
	if err := component.Render(ctx, &fragment); err == nil {
		return fragment.String()
	} else {
		log.Printf("render completion result: %v", err)
	}
	fragment.Reset()
	if err := templates.MessageError("Completion finished, but could not be displayed.").Render(ctx, &fragment); err != nil {
		log.Printf("render completion display error: %v", err)
	}
	return fragment.String()
}

func messageRetryHandler(database *sql.DB, registry *tools.Registry, toolCalls *toolCallStore, loggers ...*log.Logger) http.HandlerFunc {
	toolCallLogger := firstLogger(loggers)
	return func(w http.ResponseWriter, r *http.Request) {
		if !parseMessageForm(w, r, maxRetryBodyBytes) {
			return
		}
		request, ok := parseMessageRequest(w, r, database, registry)
		if !ok {
			return
		}
		toolCalls.workMu.Lock()
		defer toolCalls.workMu.Unlock()

		var role string
		err := database.QueryRowContext(r.Context(), `
			SELECT messages.role
			FROM messages
			JOIN chats ON chats.id = messages.chat_id
			WHERE messages.chat_id = ? AND chats.user_id = ? AND messages.undo_sequence IS NULL
			ORDER BY messages.position DESC
			LIMIT 1
		`, request.chatID, kritui_db.UserID(r.Context())).Scan(&role)
		if err == sql.ErrNoRows {
			renderMessageError(w, r, http.StatusConflict, "No message is waiting for completion.")
			return
		}
		if err != nil {
			log.Printf("get retry message: %v", err)
			renderCompletionError(w, r, http.StatusInternalServerError, request.chat, "Failed to prepare retry.", request.model, request.toolNames)
			return
		}
		state, stateErr := kritui_db.GetCompletionState(r.Context(), database, request.chatID)
		if stateErr != nil {
			renderMessageError(w, r, http.StatusInternalServerError, "Failed to load completion state.")
			return
		}
		if state.Stopped || (role != "user" && !state.Pending) {
			renderMessageError(w, r, http.StatusConflict, "No message is waiting for completion.")
			return
		}

		requestID, err := toolCalls.createForUser(kritui_db.UserID(r.Context()), request.chatID, request.model, request.toolNames)
		if err != nil {
			if errors.Is(err, errChatCompletionActive) {
				renderCompletionError(w, r, http.StatusConflict, request.chat, "A response is already in progress.", request.model, request.toolNames)
				return
			}
			log.Printf("create retry tracker: %v", err)
			renderCompletionError(w, r, http.StatusInternalServerError, request.chat, "Failed to prepare retry.", request.model, request.toolNames)
			return
		}
		tracker, claimed := toolCalls.claimForUser(kritui_db.UserID(r.Context()), requestID, request.chatID, request.model, request.toolNames)
		if !claimed {
			toolCalls.delete(requestID)
			renderCompletionError(w, r, http.StatusConflict, request.chat, "A response is already in progress.", request.model, request.toolNames)
			return
		}
		startedAt := int64(0)
		if active, ok := toolCalls.activeForUser(kritui_db.UserID(r.Context()), request.chatID); ok {
			startedAt = active.startedAt
		}
		startMessageCompletion(r.Context(), database, registry, request, requestID, tracker, toolCalls, toolCallLogger, r.FormValue("client_timezone"))

		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if err := templates.ActiveCompletionStarted(request.chat, requestID, request.model, request.toolNames, startedAt).Render(r.Context(), w); err != nil {
			log.Printf("render retry: %v", err)
		}
	}
}

func firstLogger(loggers []*log.Logger) *log.Logger {
	if len(loggers) == 0 {
		return nil
	}
	return loggers[0]
}

func startMessageCompletion(ctx context.Context, database *sql.DB, registry *tools.Registry, request messageRequest, requestID string, tracker *toolCallTracker, store *toolCallStore, logger *log.Logger, timezone string) {
	completionContext := kritui_db.WithUser(context.WithoutCancel(ctx), kritui_db.UserID(ctx))
	go runMessageCompletion(completionContext, database, registry, request, requestID, tracker, store, logger, timezone)
}

func clientLocation(name string) *time.Location {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil
	}
	location, err := time.LoadLocation(name)
	if err != nil {
		return nil
	}
	return location
}

func parseMessageRequest(w http.ResponseWriter, r *http.Request, database *sql.DB, registry *tools.Registry) (messageRequest, bool) {
	chat := r.URL.Query().Get("chat")
	chatID, ok := positiveID(chat)
	if !ok {
		renderMessageError(w, r, http.StatusBadRequest, "A valid chat is required.")
		return messageRequest{}, false
	}
	return parseMessageOptions(r, database, registry, chat, chatID, func(status int, message string) {
		renderMessageError(w, r, status, message)
	})
}

func parseMessageOptions(r *http.Request, database *sql.DB, registry *tools.Registry, chat string, chatID int64, renderError func(int, string)) (messageRequest, bool) {
	owned, err := requireOwnedChat(r.Context(), database, chatID)
	if err != nil {
		log.Printf("check message chat ownership: %v", err)
		renderError(http.StatusInternalServerError, "Failed to load settings.")
		return messageRequest{}, false
	}
	if !owned {
		renderError(http.StatusNotFound, "Chat not found.")
		return messageRequest{}, false
	}
	modelValue := strings.TrimSpace(r.FormValue("model"))
	providerID, model := parseModelSelection(modelValue)
	effort := strings.ToLower(strings.TrimSpace(r.FormValue("reasoning_effort")))
	_, effortSubmitted := r.Form["reasoning_effort"]
	captured := false
	if r.URL.Path == "/messages/complete" || r.URL.Path == "/messages/retry" {
		state, stateErr := kritui_db.GetCompletionState(r.Context(), database, chatID)
		if stateErr != nil {
			renderError(http.StatusInternalServerError, "Failed to load completion state.")
			return messageRequest{}, false
		}
		if state.Pending && state.Model != "" {
			model, effort, providerID, captured = state.Model, state.ReasoningEffort, state.ProviderID, true
			r.Form["tool"] = state.Tools
		}
	}
	entries, err := loadProviderEntries(r.Context(), database)
	if err != nil {
		log.Printf("load providers for message: %v", err)
		renderError(http.StatusInternalServerError, "Failed to load model settings.")
		return messageRequest{}, false
	}
	defaultID := defaultProviderID(r.Context(), database, entries)
	if model == "" {
		model, err = kritui_db.GetDefaultModel(r.Context(), database, os.Getenv("LLM_MODEL"))
		if err != nil {
			log.Printf("get default model: %v", err)
			renderError(http.StatusInternalServerError, "Failed to load settings.")
			return messageRequest{}, false
		}
		providerID = 0
	}
	if providerID == 0 {
		chatProviderID, chatModel, selectionErr := kritui_db.GetChatModelSelection(r.Context(), database, chatID)
		if selectionErr == nil && chatModel == model && chatProviderID > 0 {
			providerID = chatProviderID
		}
	}
	providerID = selectionProviderID(entries, providerID, defaultID)
	if !captured {
		endpoint := providerEndpoint(entries, providerID, defaultID)
		if !effortSubmitted {
			effort, err = kritui_db.GetChatReasoningEffort(r.Context(), database, chatID)
			if err != nil {
				renderError(http.StatusInternalServerError, "Failed to load thinking level.")
				return messageRequest{}, false
			}
			// An inherited preference may not apply to the submitted model.
			if validateModelReasoning(endpoint, model, effort) != nil {
				effort = ""
			}
		} else if err := validateModelReasoning(endpoint, model, effort); err != nil {
			renderError(http.StatusBadRequest, fmt.Sprintf("Thinking selection is invalid: %v.", err))
			return messageRequest{}, false
		}
	}
	effectiveRegistry, registryErr := accountToolRegistry(r.Context(), database, registry, chatID)
	if registryErr != nil {
		log.Printf("load tools for message: %v", registryErr)
		renderError(http.StatusInternalServerError, "Failed to load tool settings.")
		return messageRequest{}, false
	}
	registry = effectiveRegistry
	mcpRequested := false
	for _, name := range r.Form["tool"] {
		if _, ok := kritui_db.ParseMCPServerCapability(strings.TrimSpace(name)); ok {
			mcpRequested = true
			break
		}
	}
	if !mcpRequested {
		selected, err := registry.Select(r.Form["tool"]...)
		if err != nil {
			renderError(http.StatusBadRequest, "Tool selection is invalid.")
			return messageRequest{}, false
		}
		return messageRequest{
			chat:            chat,
			chatID:          chatID,
			model:           model,
			providerID:      providerID,
			reasoningEffort: effort,
			selected:        selected,
			toolNames:       selected.Names(),
		}, true
	}

	mcpServers, err := kritui_db.GetMCPServers(r.Context(), database)
	if err != nil {
		log.Printf("get MCP servers: %v", err)
		renderError(http.StatusInternalServerError, "Failed to load tool settings.")
		return messageRequest{}, false
	}
	selectedNames, err := selectedDefaultTools(registry, mcpServers, r.Form["tool"])
	if err != nil {
		renderError(http.StatusBadRequest, "Tool selection is invalid.")
		return messageRequest{}, false
	}
	builtinNames := make([]string, 0, len(selectedNames))
	mcpNames := make([]string, 0, len(selectedNames))
	for _, name := range selectedNames {
		if _, ok := kritui_db.ParseMCPServerCapability(name); ok {
			mcpNames = append(mcpNames, name)
		} else {
			builtinNames = append(builtinNames, name)
		}
	}
	selected, err := registry.Select(builtinNames...)
	if err != nil {
		renderError(http.StatusBadRequest, "Tool selection is invalid.")
		return messageRequest{}, false
	}
	return messageRequest{
		chat:            chat,
		chatID:          chatID,
		model:           model,
		providerID:      providerID,
		reasoningEffort: effort,
		selected:        selected,
		toolNames:       selectedNames,
		mcpTools:        mcpNames,
	}, true
}

// persistUserMessage resolves submitted prompt-append IDs against the current
// definitions inside the same transaction that writes the chat and inserts the
// message. Resolving in-transaction means a settings save that removes an ID
// cannot slip between validation and persistence, so stale references are never
// reintroduced into chat selections. It returns the stored message ID and the
// resolved append definitions used for rendering.
func persistUserMessage(ctx context.Context, database *sql.DB, chatID int64, message string, attachments []llm.UserAttachment, tools []string, appendIDs []string) (persistedUserMessage, error) {
	tx, err := database.BeginTx(ctx, nil)
	if err != nil {
		return persistedUserMessage{}, fmt.Errorf("begin user message transaction: %w", err)
	}
	defer tx.Rollback()

	if err := validateMessageMCPTools(ctx, tx, tools); err != nil {
		return persistedUserMessage{}, err
	}
	selectedAppends, appendTexts, err := selectMessageAppends(ctx, tx, message, appendIDs, tools)
	if err != nil {
		return persistedUserMessage{}, err
	}

	if err := kritui_db.UpsertChat(ctx, tx, chatID, normalizeChatTitle(message), tools, kritui_db.PromptAppendIDs(selectedAppends)); err != nil {
		return persistedUserMessage{}, err
	}
	if err := kritui_db.DiscardUndoneMessages(ctx, tx, chatID); err != nil {
		return persistedUserMessage{}, err
	}

	var position int
	if err := tx.QueryRowContext(ctx, `
		SELECT COALESCE(MAX(messages.position) + 1, 0)
		FROM messages
		JOIN chats ON chats.id = messages.chat_id
		WHERE messages.chat_id = ? AND chats.user_id = ?
	`, chatID, kritui_db.UserID(ctx)).Scan(&position); err != nil {
		return persistedUserMessage{}, fmt.Errorf("get user message position: %w", err)
	}
	id, err := kritui_db.InsertMessage(ctx, tx, chatID, position, llm.Message{
		Role:              "user",
		Content:           message,
		Attachments:       attachments,
		PromptAppendTexts: appendTexts,
	})
	if err != nil {
		return persistedUserMessage{}, fmt.Errorf("insert user message: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return persistedUserMessage{}, fmt.Errorf("commit user message: %w", err)
	}
	return persistedUserMessage{id: id, appends: selectedAppends}, nil
}

func editUserMessage(ctx context.Context, database *sql.DB, chatID, messageID int64, message string, tools []string, appendIDs []string, completion kritui_db.CompletionState) error {
	tx, err := database.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin message edit transaction: %w", err)
	}
	defer tx.Rollback()

	if err := validateMessageMCPTools(ctx, tx, tools); err != nil {
		return err
	}
	selectedAppends, appendTexts, err := selectMessageAppends(ctx, tx, message, appendIDs, tools)
	if err != nil {
		return err
	}
	existingAppendTexts, err := kritui_db.GetMessagePromptAppendTexts(ctx, tx, chatID, messageID)
	if err != nil {
		return err
	}
	if slices.Contains(existingAppendTexts, kritui_db.PDFImagesAppendText()) {
		appendTexts = appendPromptAppendText(appendTexts, kritui_db.PDFImagesAppendText())
	}
	if oversized := appendPromptText(message, appendTexts); int64(len([]byte(oversized))) > maxMessageBodyBytes {
		return errPromptAppendTooLarge
	}
	if err := kritui_db.ReplaceUserMessage(ctx, tx, chatID, messageID, llm.Message{
		Role:              "user",
		Content:           message,
		PromptAppendTexts: appendTexts,
	}); err != nil {
		return err
	}
	if err := kritui_db.UpsertChat(ctx, tx, chatID, normalizeChatTitle(message), tools, kritui_db.PromptAppendIDs(selectedAppends)); err != nil {
		return err
	}
	if err := kritui_db.SetChatReasoningEffort(ctx, tx, chatID, completion.ReasoningEffort); err != nil {
		return err
	}
	if err := kritui_db.SetChatModelSelection(ctx, tx, chatID, completion.ProviderID, completion.Model); err != nil {
		return err
	}
	if err := kritui_db.SetCompletionState(ctx, tx, chatID, completion); err != nil {
		return err
	}
	// Truncation removes boundaries after the edit. Earlier checkpoints
	// summarize only the unchanged prefix before their retained message.
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit message edit: %w", err)
	}
	invalidatePrecomputed(database, chatID)
	return nil
}

func validateMessageMCPTools(ctx context.Context, database *sql.Tx, names []string) error {
	mcpNames := make([]string, 0, len(names))
	for _, name := range names {
		if _, ok := kritui_db.ParseMCPServerCapability(name); ok {
			mcpNames = append(mcpNames, name)
		}
	}
	if len(mcpNames) == 0 {
		return nil
	}
	if _, err := kritui_db.GetMCPServerConfigs(ctx, database, mcpNames); err != nil {
		return fmt.Errorf("%w: %v", errInvalidToolSelection, err)
	}
	return nil
}

func selectMessageAppends(ctx context.Context, database *sql.Tx, message string, appendIDs, toolNames []string) ([]kritui_db.PromptAppend, []string, error) {
	var selectedAppends []kritui_db.PromptAppend
	if len(appendIDs) > 0 {
		promptAppends, err := kritui_db.GetPromptAppends(ctx, database)
		if err != nil {
			return nil, nil, fmt.Errorf("get prompt appends: %w", err)
		}
		selectedAppends, err = kritui_db.SelectPromptAppends(promptAppends, appendIDs)
		if err != nil {
			return nil, nil, fmt.Errorf("%w: %v", errInvalidAppendSelection, err)
		}
	}
	appendTexts := promptAppendTexts(selectedAppends)
	if len(toolNames) > 0 {
		toolPrompts, err := kritui_db.GetToolPrompts(ctx, database)
		if err != nil {
			return nil, nil, fmt.Errorf("get tool prompts: %w", err)
		}
		for _, text := range kritui_db.ToolPromptTexts(toolPrompts, toolNames) {
			appendTexts = appendPromptAppendText(appendTexts, text)
		}
	}
	if oversized := appendPromptText(message, appendTexts); int64(len([]byte(oversized))) > maxMessageBodyBytes {
		return nil, nil, errPromptAppendTooLarge
	}
	return selectedAppends, appendTexts, nil
}

func appendPromptText(message string, texts []string) string {
	if len(texts) == 0 {
		return message
	}

	var builder strings.Builder
	builder.WriteString(message)
	for _, text := range texts {
		builder.WriteString("\n\n")
		builder.WriteString(text)
	}
	return builder.String()
}

func messagesWithPromptAppendTexts(messages []llm.Message) []llm.Message {
	expanded := make([]llm.Message, len(messages))
	for index, message := range messages {
		expanded[index] = message
		if message.Role == "user" && len(message.PromptAppendTexts) > 0 {
			expanded[index].Content = appendPromptText(message.Content, message.PromptAppendTexts)
		}
	}
	return expanded
}

func promptAppendTexts(values []kritui_db.PromptAppend) []string {
	texts := make([]string, 0, len(values))
	for _, value := range values {
		texts = append(texts, value.Text)
	}
	return texts
}

func parseLimitedForm(w http.ResponseWriter, r *http.Request, limit int64) error {
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	if contentType := r.Header.Get("Content-Type"); contentType != "" {
		mediaType, _, err := mime.ParseMediaType(contentType)
		if err != nil {
			return err
		}
		if mediaType == "multipart/form-data" {
			if err := r.ParseMultipartForm(256 << 10); err != nil {
				removeMultipartForm(r)
				return err
			}
			return nil
		}
	}
	return r.ParseForm()
}

func removeMultipartForm(r *http.Request) {
	if r.MultipartForm != nil {
		_ = r.MultipartForm.RemoveAll()
	}
}

func uploadedAttachments(r *http.Request) ([]llm.UserAttachment, error) {
	if r.MultipartForm == nil {
		return nil, nil
	}
	for name := range r.MultipartForm.File {
		if name != "image" {
			return nil, fmt.Errorf("unsupported upload field %q", name)
		}
	}
	files := r.MultipartForm.File["image"]
	if len(files) > maxAttachments {
		return nil, &attachmentUploadError{status: http.StatusRequestEntityTooLarge, message: "Too many attachments."}
	}
	var total int64
	attachments := make([]llm.UserAttachment, 0, len(files))
	for _, header := range files {
		if header.Size > maxAttachmentBytes {
			return nil, &attachmentUploadError{status: http.StatusRequestEntityTooLarge, message: "Attachment is too large."}
		}
		file, err := header.Open()
		if err != nil {
			return nil, errors.New("invalid attachment upload")
		}
		data, readErr := io.ReadAll(io.LimitReader(file, maxAttachmentBytes+1))
		closeErr := file.Close()
		if readErr != nil || closeErr != nil || int64(len(data)) > maxAttachmentBytes {
			return nil, &attachmentUploadError{status: http.StatusRequestEntityTooLarge, message: "Attachment is too large."}
		}
		total += int64(len(data))
		if total > maxAttachmentsRawBytes {
			return nil, &attachmentUploadError{status: http.StatusRequestEntityTooLarge, message: "Attachments are too large."}
		}
		var (
			media         string
			width, height int
		)
		if isPDFData(data) {
			media = "application/pdf"
		} else {
			config, format, err := image.DecodeConfig(bytes.NewReader(data))
			if err != nil {
				return nil, errors.New("invalid attachment data")
			}
			if config.Width <= 0 || config.Height <= 0 || config.Width > maxImageDimension || config.Height > maxImageDimension || int64(config.Width)*int64(config.Height) > maxImagePixels {
				return nil, errors.New("image dimensions are too large")
			}
			media = map[string]string{"png": "image/png", "jpeg": "image/jpeg", "webp": "image/webp"}[format]
			if media == "" {
				return nil, errors.New("unsupported image format")
			}
			width, height = config.Width, config.Height
		}
		name := path.Base(strings.ReplaceAll(header.Filename, `\`, "/"))
		runes := []rune(name)
		if len(runes) > 255 {
			name = string(runes[:255])
		}
		attachments = append(attachments, llm.UserAttachment{Filename: name, MediaType: media, Width: width, Height: height, Data: data})
	}
	return attachments, nil
}

// isPDFData detects PDF uploads by their content signature instead of trusting
// a filename or declared media type.
func isPDFData(data []byte) bool {
	return bytes.HasPrefix(data, []byte("%PDF-"))
}

// hasImageAttachments reports whether any attachment needs image-input support.
// PDF attachments are validated by the provider and are not gated by image
// capability metadata.
func hasImageAttachments(attachments []llm.UserAttachment) bool {
	for _, attachment := range attachments {
		if strings.HasPrefix(attachment.MediaType, "image/") {
			return true
		}
	}
	return false
}

func messagesHaveImageAttachments(messages []llm.Message) bool {
	for _, message := range messages {
		if hasImageAttachments(message.Attachments) {
			return true
		}
	}
	return false
}

// pdfPromptLinks lists PDFs from the active conversation so the model can cite
// their canonical attachment URLs. Attachment indices include mixed images and
// PDFs, matching the stored positions served by the attachment endpoint.
func pdfPromptLinks(chatID int64, messages []llm.Message) []llm.PDFLink {
	chat := strconv.FormatInt(chatID, 10)
	var links []llm.PDFLink
	for _, message := range messages {
		if message.Role != "user" || message.ID <= 0 {
			continue
		}
		for index, attachment := range message.Attachments {
			if attachment.MediaType != "application/pdf" {
				continue
			}
			links = append(links, llm.PDFLink{
				Filename: attachment.Filename,
				URL:      templates.MessageAttachmentURL(chat, message.ID, index),
			})
		}
	}
	return links
}

// imageGenerationPromptLinks exposes image attachments only when the request
// can invoke imagegen, avoiding extra prompt tokens for other chats.
func imageGenerationPromptLinks(selected *tools.Registry, chatID int64, messages []llm.Message) []llm.PDFLink {
	if selected == nil || !selected.HasCapability(tools.ImageGenerationToolName) {
		return nil
	}
	return imagePromptLinks(chatID, messages)
}

// imagePromptLinks lists image attachments in the active conversation so the
// model can pass them to the optional imagegen tool as reference images.
func imagePromptLinks(chatID int64, messages []llm.Message) []llm.PDFLink {
	chat := strconv.FormatInt(chatID, 10)
	var links []llm.PDFLink
	for _, message := range messages {
		if message.Role != "user" || message.ID <= 0 {
			continue
		}
		for index, attachment := range message.Attachments {
			if !strings.HasPrefix(attachment.MediaType, "image/") {
				continue
			}
			links = append(links, llm.PDFLink{
				Filename: attachment.Filename,
				URL:      templates.MessageAttachmentURL(chat, message.ID, index),
			})
		}
	}
	return links
}

func parseMessageForm(w http.ResponseWriter, r *http.Request, limit int64) bool {
	if mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err == nil && mediaType != "multipart/form-data" && limit > maxMessageBodyBytes {
		limit = maxMessageBodyBytes
	}
	if r.ContentLength > limit {
		renderMessageError(w, r, http.StatusRequestEntityTooLarge, "Request body is too large.")
		return false
	}
	if err := parseLimitedForm(w, r, limit); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			renderMessageError(w, r, http.StatusRequestEntityTooLarge, "Request body is too large.")
			return false
		}
		renderMessageError(w, r, http.StatusBadRequest, "Invalid message form.")
		return false
	}
	return true
}

func parseMessageEditForm(w http.ResponseWriter, r *http.Request, messageID int64) bool {
	if err := parseLimitedForm(w, r, maxMessageBodyBytes); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			renderMessageEditError(w, r, http.StatusRequestEntityTooLarge, messageID, "Request body is too large.")
			return false
		}
		renderMessageEditError(w, r, http.StatusBadRequest, messageID, "Invalid message form.")
		return false
	}
	return true
}

func normalizeChatTitle(value string) string {
	for _, line := range strings.Split(strings.TrimSpace(value), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		runes := []rune(line)
		if len(runes) > maxChatTitleRunes {
			runes = runes[:maxChatTitleRunes]
		}
		return string(runes)
	}
	return ""
}

func renderMessageError(w http.ResponseWriter, r *http.Request, status int, message string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	if err := templates.MessageError(message).Render(r.Context(), w); err != nil {
		log.Printf("render message error: %v", err)
	}
}

func renderMessageEditError(w http.ResponseWriter, r *http.Request, status int, messageID int64, message string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	if err := templates.MessageEditError(messageID, message).Render(r.Context(), w); err != nil {
		log.Printf("render message edit error: %v", err)
	}
}

func completionFailure(ctx context.Context, database *sql.DB, request messageRequest, requestID, message string) string {
	failure := kritui_db.CompletionFailure{Message: message, RequestID: requestID}
	if err := kritui_db.SaveCompletionFailure(ctx, database, request.chatID, failure); err != nil && ctx.Err() == nil {
		log.Printf("completion %s: save diagnostic: %v", requestID, err)
	}
	return renderCompletionFragment(ctx, templates.CompletionErrorWithReference(request.chat, message, requestID, request.model, request.toolNames))
}

func completionErrorMessage(err error) string {
	const fallback = "An unexpected provider or server error occurred while completing the message. Check the server logs and retry the completion."

	if err == nil {
		return fallback
	}
	switch {
	case errors.Is(err, llm.ErrEmptyResponse):
		return "The model returned no assistant text or tool calls. Retry the completion."
	case errors.Is(err, llm.ErrInvalidResponse):
		return "The model returned an invalid assistant response or tool call. Retry the completion."
	case errors.Is(err, llm.ErrIncompleteResponse):
		return "The model stopped before finishing its response. Check the output limit or request a shorter answer."
	case errors.Is(err, llm.ErrFilteredResponse):
		return "The provider filtered the response. Revise the request."
	case errors.Is(err, llm.ErrRepeatedToolFailure):
		return "The model repeated the same failed tool calls three times. Check the tool errors before retrying."
	case errors.Is(err, ErrNothingToCompact), errors.Is(err, llm.ErrOverflowUnchanged):
		return "The request exceeds the model context window and cannot be reduced further. Shorten the input or use a larger context window."
	case errors.Is(err, io.ErrUnexpectedEOF), errors.Is(err, io.EOF):
		return "The provider connection closed before the response was complete. Retry the completion."
	}
	if errors.Is(err, context.Canceled) {
		return "Completion request was canceled. Retry the completion."
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "Completion request timed out. Check the model endpoint and retry the completion."
	}
	if errors.Is(err, errSelectedModelDoesNotSupportImages) {
		return "Selected model does not support images."
	}
	if errors.Is(err, errModelDoesNotSupportPDFsOrImages) {
		return "This model doesn't support PDFs or images."
	}
	var pdfError *pdfConversionError
	if errors.As(err, &pdfError) {
		return pdfError.message
	}
	var urlError *url.Error
	if errors.As(err, &urlError) {
		return "Could not reach the model endpoint. Check its URL, DNS/TLS, network access, and provider availability."
	}
	var syntaxError *json.SyntaxError
	if errors.As(err, &syntaxError) {
		return "The model endpoint returned a malformed JSON response. Check the endpoint URL and whether it supports the selected API protocol."
	}
	var apiError *llm.APIError
	if errors.As(err, &apiError) && apiError != nil {
		message := sanitizeProviderMessage(apiError.Message)
		if message == "" {
			message = http.StatusText(apiError.StatusCode)
		}
		if message == "" {
			if apiError.StatusCode > 0 {
				return fmt.Sprintf("Model endpoint returned HTTP %d.", apiError.StatusCode)
			}
			return "Model endpoint returned an error without details."
		}
		if apiError.StatusCode > 0 {
			return fmt.Sprintf("Model endpoint returned HTTP %d: %s", apiError.StatusCode, endSentence(message))
		}
		return fmt.Sprintf("Model endpoint returned an error: %s", endSentence(message))
	}
	var limitError *llm.MaxToolRoundsError
	if errors.As(err, &limitError) {
		return fmt.Sprintf("The model reached the limit of %d consecutive tool-call rounds. Increase Max tool-call rounds in Settings → Chat defaults, or retry with a simpler request.", limitError.Limit)
	}
	return fallback
}

// sanitizeProviderMessage keeps provider text readable without exposing control
// characters or an unbounded amount of detail. Provider response bodies are
// never included.
func sanitizeProviderMessage(message string) string {
	var builder strings.Builder
	builder.Grow(len(message))
	for _, character := range message {
		switch {
		case character == '\n' || character == '\r' || character == '\t':
			builder.WriteRune(' ')
		case character < 0x20 || character == 0x7f:
			// Drop other control characters.
		default:
			builder.WriteRune(character)
		}
	}
	sanitized := strings.Join(strings.Fields(builder.String()), " ")
	const maxRunes = 240
	runes := []rune(sanitized)
	if len(runes) > maxRunes {
		sanitized = strings.TrimSpace(string(runes[:maxRunes])) + "..."
	}
	return sanitized
}

// endSentence ensures provider text ends with one sentence terminator. Text
// already ending in terminal punctuation, including a truncation ellipsis, is
// left unchanged.
func endSentence(message string) string {
	message = strings.TrimSpace(message)
	if message == "" {
		return message
	}
	runes := []rune(message)
	switch runes[len(runes)-1] {
	case '.', '!', '?', '…':
		return message
	}
	return message + "."
}

func renderCompletionError(w http.ResponseWriter, r *http.Request, status int, chatID string, message string, model string, tools []string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	if err := templates.CompletionError(chatID, message, model, tools).Render(r.Context(), w); err != nil {
		log.Printf("render completion error: %v", err)
	}
}
