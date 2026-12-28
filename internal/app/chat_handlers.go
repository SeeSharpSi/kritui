package app

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"

	"seesharpsi/kritui/commands"
	kritui_db "seesharpsi/kritui/db"
	"seesharpsi/kritui/llm"
	"seesharpsi/kritui/ntfy"
	"seesharpsi/kritui/templ"
	"seesharpsi/kritui/themes"
	"seesharpsi/kritui/tools"
)

const (
	defaultHistoryPageSize = 10
	maxHistoryPageSize     = 50
	maxHistoryActivityIDs  = 100
)

func homeHandler(database *sql.DB, toolRegistry *tools.Registry, commandRegistry *commands.Registry, toolCalls *toolCallStore) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		chat := r.URL.Query().Get("chat")
		requestedChat := chat != ""
		chatURL := ""
		var promptAppends []kritui_db.PromptAppend
		var defaultTools []string
		defaultToolsLoaded := false
		if chat == "" {
			var err error
			defaultTools, err = kritui_db.GetDefaultEnabledTools(r.Context(), database, nil)
			if err != nil {
				log.Printf("get default tools: %v", err)
				renderPageError(w, r, http.StatusInternalServerError, "Failed to load settings.")
				return
			}
			defaultToolsLoaded = true
			promptAppends, err = kritui_db.GetPromptAppends(r.Context(), database)
			if err != nil {
				log.Printf("get prompt appends: %v", err)
				renderPageError(w, r, http.StatusInternalServerError, "Failed to load settings.")
				return
			}
			chatID, err := kritui_db.AllocateChat(r.Context(), database, defaultTools, kritui_db.DefaultPromptAppendIDs(promptAppends))
			if err != nil {
				log.Printf("allocate chat: %v", err)
				renderPageError(w, r, http.StatusInternalServerError, "Failed to allocate chat.")
				return
			}

			chat = strconv.FormatInt(chatID, 10)
			query := r.URL.Query()
			query.Set("chat", chat)
			target := *r.URL
			target.RawQuery = query.Encode()
			chatURL = target.String()
		}

		chatID, ok := positiveID(chat)
		if !ok {
			renderPageError(w, r, http.StatusBadRequest, "A valid chat is required.")
			return
		}
		if requestedChat {
			owned, err := requireOwnedChat(r.Context(), database, chatID)
			if err != nil {
				log.Printf("check chat ownership: %v", err)
				renderPageError(w, r, http.StatusInternalServerError, "Failed to load chat.")
				return
			}
			if !owned {
				renderPageError(w, r, http.StatusNotFound, "Chat not found.")
				return
			}
		}
		effectiveRegistry, registryErr := accountToolRegistry(r.Context(), database, toolRegistry, chatID)
		if registryErr != nil {
			log.Printf("load tools for chat: %v", registryErr)
			effectiveRegistry = toolRegistry
		}
		messages, err := kritui_db.DisplayMessages(r.Context(), database, chatID)
		if err != nil {
			log.Printf("get messages: %v", err)
			renderPageError(w, r, http.StatusInternalServerError, "Failed to load messages.")
			return
		}
		completion, completionActive := toolCalls.activeForUser(kritui_db.UserID(r.Context()), chatID)
		if !completionActive && len(messages) > 0 && messages[len(messages)-1].Role == "user" {
			// Completion persistence happens before the active marker is released.
			// Re-read once to close the small race between those two observations.
			messages, err = kritui_db.DisplayMessages(r.Context(), database, chatID)
			if err != nil {
				log.Printf("reload messages after completion: %v", err)
				renderPageError(w, r, http.StatusInternalServerError, "Failed to load messages.")
				return
			}
		}
		if len(messages) == 0 {
			completion = activeCompletion{}
			completionActive = false
		}
		completionState, err := kritui_db.GetCompletionState(r.Context(), database, chatID)
		if err != nil {
			log.Printf("get completion state: %v", err)
			renderPageError(w, r, http.StatusInternalServerError, "Failed to load completion state.")
			return
		}
		inbox, err := kritui_db.GetInbox(r.Context(), database, chatID)
		if err != nil {
			log.Printf("get prompt inbox: %v", err)
			renderPageError(w, r, http.StatusInternalServerError, "Failed to load pending prompts.")
			return
		}
		if !completion.started && !completionState.Pending && len(inbox) == 0 && len(messages) > 0 {
			last := messages[len(messages)-1]
			if last.Role == "assistant" && len(last.ToolCalls) == 0 {
				completion = activeCompletion{}
				completionActive = false
			}
		}
		enabledTools, err := kritui_db.GetChatTools(r.Context(), database, chatID)
		if err != nil {
			log.Printf("get chat tools: %v", err)
			renderPageError(w, r, http.StatusInternalServerError, "Failed to load chat tools.")
			return
		}
		enabledAppendIDs, err := kritui_db.GetChatPromptAppendIDs(r.Context(), database, chatID)
		if err != nil {
			log.Printf("get chat prompt append IDs: %v", err)
			renderPageError(w, r, http.StatusInternalServerError, "Failed to load chat appends.")
			return
		}
		renderSettings, err := loadHomeRenderSettings(r.Context(), database, promptAppends, defaultTools, defaultToolsLoaded)
		if err != nil {
			log.Printf("load home render settings: %v", err)
			renderPageError(w, r, http.StatusInternalServerError, "Failed to load settings.")
			return
		}
		selectedProviderID, selectedModel, err := kritui_db.GetChatModelSelection(r.Context(), database, chatID)
		if err != nil {
			log.Printf("get chat model selection: %v", err)
			renderPageError(w, r, http.StatusInternalServerError, "Failed to load model settings.")
			return
		}
		selectedEffort, err := kritui_db.GetChatReasoningEffort(r.Context(), database, chatID)
		if err != nil {
			renderPageError(w, r, http.StatusInternalServerError, "Failed to load thinking level.")
			return
		}
		if completionState.Pending {
			selectedEffort = completionState.ReasoningEffort
		}
		if selectedModel == "" {
			for index := len(messages) - 1; index >= 0; index-- {
				if messages[index].Role == "assistant" && strings.TrimSpace(messages[index].Model) != "" {
					selectedModel = messages[index].Model
					break
				}
			}
		}
		if completionActive {
			if completion.model != "" {
				selectedModel = completion.model
			}
			enabledTools = completion.tools
		} else if completionState.Pending {
			if completionState.Model != "" {
				selectedModel = completionState.Model
				selectedProviderID = completionState.ProviderID
			}
			enabledTools = completionState.Tools
		}
		if selectedModel == "" {
			selectedModel = renderSettings.defaultModel
		}
		catalog, catalogErr := buildModelCatalog(r.Context(), database, chat, selectedProviderID, selectedModel)
		if catalogErr != nil {
			log.Printf("build model catalog: %v", catalogErr)
			catalog = modelCatalog{}
		}
		defaultID := defaultProviderID(r.Context(), database, catalog.Entries)
		selectedProviderID = selectionProviderID(catalog.Entries, selectedProviderID, defaultID)
		selectedProviderID, selectedModel = resolveDisabledModelSelection(&catalog, selectedProviderID, selectedModel)
		defaultProviderSetting, err := kritui_db.GetDefaultProviderID(r.Context(), database)
		if err != nil {
			log.Printf("get default provider: %v", err)
		}
		defaultSelectedProvider := selectionProviderID(catalog.Entries, defaultProviderSetting, defaultID)
		defaultModel := renderSettings.defaultModel
		defaultSelectedProvider, defaultModel = resolveDisabledModelSelection(&catalog, defaultSelectedProvider, defaultModel)
		ensureCatalogOption(&catalog, catalog.Entries, defaultSelectedProvider, defaultID, defaultModel)
		models, modelNames, modelProviders, modelDetails, _ := modelCatalogData(catalog, selectedProviderID, selectedModel)
		chatTitle, err := kritui_db.GetChatTitle(r.Context(), database, chatID)
		if err != nil {
			log.Printf("get chat title: %v", err)
			renderPageError(w, r, http.StatusInternalServerError, "Failed to load chat title.")
			return
		}
		compactionView := latestCompactionForDisplay(r.Context(), database, chatID)

		var page bytes.Buffer
		home := templates.HomeData{
			ChatID:                  chat,
			ChatTitle:               chatTitle,
			Compaction:              compactionView,
			ChatURL:                 chatURL,
			Messages:                messages,
			Models:                  models,
			ModelListFallback:       catalog.Fallback,
			ModelDetails:            modelDetails,
			ModelNames:              modelNames,
			ModelProviders:          modelProviders,
			SelectedModel:           selectedModel,
			SelectedModelValue:      modelSelectionValue(selectedProviderID, selectedModel),
			SelectedProviderID:      selectedProviderID,
			SelectedReasoningEffort: selectedEffort,
			DefaultReasoningEffort:  renderSettings.reasoningEffort,
			DefaultModel:            defaultModel,
			DefaultModelValue:       modelSelectionValue(defaultSelectedProvider, defaultModel),
			DefaultProviderID:       defaultSelectedProvider,
			Providers:               catalog.Providers,
			ShowCompletionTime:      renderSettings.showCompletionTime,
			Tools:                   effectiveRegistry.Names(),
			EnabledTools:            enabledTools,
			DefaultTools:            renderSettings.defaultTools,
			MCPServers:              renderSettings.mcpServers,
			PromptAppends:           renderSettings.promptAppends,
			EnabledAppendIDs:        enabledAppendIDs,
			CompletionRequestID:     completion.requestID,
			CompletionStarted:       completion.started,
			CompletionStartedAt:     completion.startedAt,
			CompletionInterrupted:   completionState.Pending && !completionActive,
			CompletionFailure:       completionState.Failure,
			CompletionStopped:       completionState.Stopped && !completionActive,
			Inbox:                   inbox,
			CommandDefinitions:      commandRegistry.Definitions(),
			Theme:                   renderSettings.theme,
		}
		if err := templates.Home(home).Render(r.Context(), &page); err != nil {
			log.Printf("render page: %v", err)
			renderPageError(w, r, http.StatusInternalServerError, "Failed to render page.")
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(page.Bytes())
	}
}

// homeRenderSettings gathers the configuration values the chat page renders.
// Prompt appends and default tools may arrive preloaded from chat allocation.
type homeRenderSettings struct {
	reasoningEffort    string
	promptAppends      []kritui_db.PromptAppend
	defaultModel       string
	showCompletionTime bool
	defaultTools       []string
	mcpServers         []kritui_db.MCPServer
	theme              themes.Theme
}

// loadHomeRenderSettings fetches every not-yet-loaded settings value in the
// page's historical query order. All failures collapse to one error because
// the handler renders the same message for each of them; specific causes stay
// in the log.
func loadHomeRenderSettings(ctx context.Context, database *sql.DB, promptAppends []kritui_db.PromptAppend, defaultTools []string, defaultToolsLoaded bool) (homeRenderSettings, error) {
	settings := homeRenderSettings{
		promptAppends: promptAppends,
		defaultTools:  defaultTools,
	}
	var err error
	if settings.reasoningEffort, err = kritui_db.GetDefaultReasoningEffort(ctx, database); err != nil {
		return homeRenderSettings{}, err
	}
	if settings.promptAppends == nil {
		if settings.promptAppends, err = kritui_db.GetPromptAppends(ctx, database); err != nil {
			log.Printf("get prompt appends: %v", err)
			return homeRenderSettings{}, fmt.Errorf("load prompt appends: %w", err)
		}
	}
	if settings.defaultModel, err = kritui_db.GetDefaultModel(ctx, database, os.Getenv("LLM_MODEL")); err != nil {
		log.Printf("get default model: %v", err)
		return homeRenderSettings{}, fmt.Errorf("load default model: %w", err)
	}
	if settings.showCompletionTime, err = kritui_db.GetShowCompletionTime(ctx, database); err != nil {
		log.Printf("get completion time display: %v", err)
		return homeRenderSettings{}, fmt.Errorf("load completion time display: %w", err)
	}
	if !defaultToolsLoaded {
		if settings.defaultTools, err = kritui_db.GetDefaultEnabledTools(ctx, database, nil); err != nil {
			log.Printf("get default tools: %v", err)
			return homeRenderSettings{}, fmt.Errorf("load default tools: %w", err)
		}
	}
	if settings.mcpServers, err = kritui_db.GetMCPServers(ctx, database); err != nil {
		log.Printf("get MCP servers: %v", err)
		return homeRenderSettings{}, fmt.Errorf("load MCP servers: %w", err)
	}
	if settings.theme, err = loadStoredTheme(ctx, database); err != nil {
		log.Printf("load theme: %v", err)
		return homeRenderSettings{}, fmt.Errorf("load theme: %w", err)
	}
	return settings, nil
}

// loadStoredTheme resolves the persisted theme slug to a built-in theme,
// falling back to the default when unset or unrecognized.
func loadStoredTheme(ctx context.Context, database *sql.DB) (themes.Theme, error) {
	stored, err := kritui_db.GetTheme(ctx, database)
	if err != nil {
		return themes.Theme{}, fmt.Errorf("get stored theme: %w", err)
	}
	theme, err := themes.ByID(stored)
	if err != nil {
		theme = themes.Default()
	}
	return theme, nil
}

// chatSummaryHandler renders presentation metadata from the current stored chat.
// Tool protocol messages and hidden undo groups do not count as visible messages.
func chatSummaryHandler(database *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		chatID, ok := positiveID(r.PathValue("chat"))
		if !ok {
			http.Error(w, "A valid chat is required.", http.StatusBadRequest)
			return
		}
		owned, err := requireOwnedChat(r.Context(), database, chatID)
		if err != nil {
			log.Printf("check chat summary ownership: %v", err)
			http.Error(w, "Failed to load chat summary.", http.StatusInternalServerError)
			return
		}
		if !owned {
			http.Error(w, "Chat not found.", http.StatusNotFound)
			return
		}
		var title string
		var count int
		err = database.QueryRowContext(r.Context(), `
			SELECT title, (
				SELECT COUNT(*) FROM messages
				WHERE chat_id = chats.id AND undo_sequence IS NULL AND role != 'tool'
				AND NOT EXISTS (SELECT 1 FROM message_tool_calls WHERE message_id = messages.id)
			) FROM chats WHERE id = ? AND user_id = ?
		`, chatID, kritui_db.UserID(r.Context())).Scan(&title, &count)
		if errors.Is(err, sql.ErrNoRows) {
			http.Error(w, "Chat not found.", http.StatusNotFound)
			return
		}
		if err != nil {
			log.Printf("get chat summary: %v", err)
			http.Error(w, "Failed to load chat summary.", http.StatusInternalServerError)
			return
		}
		if strings.TrimSpace(title) != "" {
			title, err = kritui_db.DecryptStorageText(r.Context(), "chats.title", strconv.FormatInt(chatID, 10), title)
			if err != nil {
				log.Printf("decrypt chat summary title: %v", err)
				http.Error(w, "Failed to load chat summary.", http.StatusInternalServerError)
				return
			}
		}
		if strings.TrimSpace(title) == "" {
			title = "New chat"
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		if err := templates.ChatSummary(title, count).Render(r.Context(), w); err != nil {
			log.Printf("render chat summary: %v", err)
		}
	}
}

// chatStateHandler returns a read-only, server-rendered snapshot of a chat's
// transcript and prompt inbox. workMu keeps the persisted checkpoint and live
// completion marker from being observed on opposite sides of a boundary.
func chatStateHandler(database *sql.DB, toolCalls *toolCallStore) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		chatID, ok := positiveID(r.PathValue("chat"))
		if !ok {
			renderPageError(w, r, http.StatusBadRequest, "A valid chat is required.")
			return
		}

		var (
			owned           bool
			messages        []llm.Message
			inbox           []kritui_db.InboxItem
			completionState kritui_db.CompletionState
			completion      activeCompletion
			active          bool
			readErr         error
		)
		func() {
			toolCalls.workMu.Lock()
			defer toolCalls.workMu.Unlock()
			owned, readErr = requireOwnedChat(r.Context(), database, chatID)
			if readErr != nil || !owned {
				return
			}
			messages, readErr = kritui_db.DisplayMessages(r.Context(), database, chatID)
			if readErr != nil {
				return
			}
			inbox, readErr = kritui_db.GetInbox(r.Context(), database, chatID)
			if readErr != nil {
				return
			}
			completionState, readErr = kritui_db.GetCompletionState(r.Context(), database, chatID)
			if readErr != nil {
				return
			}
			completion, active = toolCalls.activeForUser(kritui_db.UserID(r.Context()), chatID)
		}()
		if readErr != nil {
			log.Printf("read chat state: %v", readErr)
			renderPageError(w, r, http.StatusInternalServerError, "Failed to load chat state.")
			return
		}
		if !owned {
			renderPageError(w, r, http.StatusNotFound, "Chat not found.")
			return
		}

		stopped := !active && completionState.Stopped
		interrupted := !active && !stopped && (completionState.Pending || len(messages) > 0 && messages[len(messages)-1].Role == "user")
		model, tools := completion.model, completion.tools
		if !active && completionState.Pending {
			model, tools = completionState.Model, completionState.Tools
		}
		if interrupted && strings.TrimSpace(model) == "" {
			var err error
			model, err = kritui_db.GetDefaultModel(r.Context(), database, os.Getenv("LLM_MODEL"))
			if err != nil {
				log.Printf("get chat state retry model: %v", err)
				renderPageError(w, r, http.StatusInternalServerError, "Failed to load chat state.")
				return
			}
		}
		if interrupted && !completionState.Pending {
			var err error
			tools, err = kritui_db.GetChatTools(r.Context(), database, chatID)
			if err != nil {
				log.Printf("get chat state retry tools: %v", err)
				renderPageError(w, r, http.StatusInternalServerError, "Failed to load chat state.")
				return
			}
		}

		var snapshot bytes.Buffer
		chat := strconv.FormatInt(chatID, 10)
		compactionView := latestCompactionForDisplay(r.Context(), database, chatID)
		if err := templates.ChatStateWithFailure(chat, messages, inbox, compactionView, completion.requestID, model, tools, completion.startedAt, active, interrupted, stopped, completionState.Failure).Render(r.Context(), &snapshot); err != nil {
			log.Printf("render chat state snapshot: %v", err)
			renderPageError(w, r, http.StatusInternalServerError, "Failed to render chat state.")
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(snapshot.Bytes())
	}
}

func earlierMessagesHandler(database *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		chat := r.PathValue("chat")
		id, ok := positiveID(chat)
		before, valid := positiveID(r.URL.Query().Get("before"))
		if !ok || !valid {
			http.Error(w, "Invalid message cursor.", 400)
			return
		}
		messages, err := kritui_db.DisplayMessagesBefore(r.Context(), database, id, before)
		if err != nil {
			http.Error(w, "Chat unavailable.", 404)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if err := templates.MessagesWithCompaction(chat, latestCompactionForDisplay(r.Context(), database, id), messages...).Render(r.Context(), w); err != nil {
			log.Printf("render older messages: %v", err)
		}
	}
}

func historyHandler(database *sql.DB, toolCalls *toolCallStore) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		chat := r.URL.Query().Get("chat")
		chatID, ok := positiveID(chat)
		if !ok {
			renderHistoryLoadError(w, r, http.StatusBadRequest, "A valid chat is required.")
			return
		}

		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		beforeUpdatedAt := r.URL.Query().Get("before")
		beforeID, beforePinned, ok := historyCursor(r, beforeUpdatedAt)
		if !ok {
			renderHistoryLoadError(w, r, http.StatusBadRequest, "A valid history cursor is required.")
			return
		}
		limit, ok := historyPageLimit(r)
		if !ok {
			renderHistoryLoadError(w, r, http.StatusBadRequest, "A valid history limit is required.")
			return
		}
		owned, err := requireOwnedChat(r.Context(), database, chatID)
		if err != nil {
			log.Printf("check history chat ownership: %v", err)
			renderHistoryLoadError(w, r, http.StatusInternalServerError, "Failed to load chat history.")
			return
		}
		if !owned {
			renderHistoryLoadError(w, r, http.StatusNotFound, "Chat not found.")
			return
		}
		if err := renderHistoryEntries(r.Context(), w, database, toolCalls, chat, beforeUpdatedAt, beforeID, beforePinned, limit); err != nil {
			log.Printf("render chat history: %v", err)
			renderHistoryLoadError(w, r, http.StatusInternalServerError, "Failed to load chat history.")
		}
	}
}

func historyActivityHandler(toolCalls *toolCallStore) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ids, err := historyActivityIDs(r.URL.Query().Get("ids"))
		if err != nil {
			http.Error(w, "Invalid chat IDs.", http.StatusBadRequest)
			return
		}
		active := toolCalls.activeChatIDs(kritui_db.UserID(r.Context()), ids)
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		known := r.URL.Query().Get("known")
		for i, chatID := range ids {
			if len(known) == len(ids) && ((known[i] == '1' && active[chatID]) || (known[i] == '0' && !active[chatID])) {
				continue
			}
			if err := templates.HistoryActivity(chatID, active[chatID], true).Render(r.Context(), w); err != nil {
				log.Printf("render history activity for chat %d: %v", chatID, err)
				return
			}
		}
	}
}

func historyActivityIDs(raw string) ([]int64, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	parts := strings.Split(raw, ",")
	if len(parts) > maxHistoryActivityIDs {
		return nil, fmt.Errorf("too many chat IDs")
	}
	ids := make([]int64, 0, len(parts))
	seen := make(map[int64]struct{}, len(parts))
	for _, part := range parts {
		chatID, ok := positiveID(strings.TrimSpace(part))
		if !ok {
			return nil, fmt.Errorf("invalid chat ID")
		}
		if _, duplicate := seen[chatID]; duplicate {
			continue
		}
		seen[chatID] = struct{}{}
		ids = append(ids, chatID)
	}
	return ids, nil
}

func settingsHandler(database *sql.DB, registry *tools.Registry) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		effectiveRegistry := registry
		page := templates.SettingsPanelData{
			ChatID:                  r.URL.Query().Get("chat"),
			SelectedModel:           os.Getenv("LLM_MODEL"),
			CompactionAuto:          true,
			CompactionKeepTokens:    15000,
			CompactionBufferPercent: 15,
			CompactionModel:         "",
			MaxToolRounds:           llm.DefaultMaxToolCallRounds,
			SystemPrompt:            llm.DefaultSystemPrompt(),
			CompactionPrompt:        llm.DefaultCompactionPrompt(),
			ToolNames:               registry.Names(),
			PromptAppends:           kritui_db.DefaultPromptAppends(),
			Themes:                  themes.Options(),
		}
		render := func(status int, message string) {
			page.ErrorMessage = message
			renderSettingsPage(w, r, status, page, database)
		}
		if r.Method == http.MethodPost && r.ContentLength > maxSettingsBodyBytes {
			render(http.StatusRequestEntityTooLarge, "Request body is too large.")
			return
		}
		chatID, ok := positiveID(page.ChatID)
		if !ok {
			render(http.StatusBadRequest, "A valid chat is required.")
			return
		}
		owned, err := requireOwnedChat(r.Context(), database, chatID)
		if err != nil {
			log.Printf("check settings chat ownership: %v", err)
			render(http.StatusInternalServerError, "Failed to load settings.")
			return
		}
		if !owned {
			render(http.StatusNotFound, "Chat not found.")
			return
		}

		selectedModel, err := kritui_db.GetDefaultModel(r.Context(), database, page.SelectedModel)
		if err != nil {
			log.Printf("get default model: %v", err)
			render(http.StatusInternalServerError, "Failed to load settings.")
			return
		}
		page.SelectedModel = selectedModel
		page.SelectedProviderID, err = kritui_db.GetDefaultProviderID(r.Context(), database)
		if err != nil {
			log.Printf("get default provider: %v", err)
			render(http.StatusInternalServerError, "Failed to load settings.")
			return
		}
		page.SelectedModelValue = modelSelectionValue(page.SelectedProviderID, page.SelectedModel)
		page.ReasoningEffort, err = kritui_db.GetDefaultReasoningEffort(r.Context(), database)
		if err != nil {
			render(http.StatusInternalServerError, "Failed to load thinking level.")
			return
		}
		maxToolRounds, err := kritui_db.GetMaxToolRounds(r.Context(), database, page.MaxToolRounds)
		if err != nil {
			log.Printf("get max tool rounds: %v", err)
			render(http.StatusInternalServerError, "Failed to load settings.")
			return
		}
		page.MaxToolRounds = maxToolRounds
		toolResultElision, err := kritui_db.GetToolResultElision(r.Context(), database)
		if err != nil {
			log.Printf("get tool result elision: %v", err)
			render(http.StatusInternalServerError, "Failed to load settings.")
			return
		}
		page.ToolResultElision = toolResultElision
		page.SummaryProviderID, err = kritui_db.GetToolResultElisionSummaryProviderID(r.Context(), database)
		if err != nil {
			log.Printf("get summary provider: %v", err)
			render(http.StatusInternalServerError, "Failed to load settings.")
			return
		}
		titleGeneration, err := kritui_db.GetTitleGenerationSettings(r.Context(), database)
		if err != nil {
			log.Printf("get title generation settings: %v", err)
			render(http.StatusInternalServerError, "Failed to load settings.")
			return
		}
		page.TitleGenerationEnabled = titleGeneration.Enabled
		page.TitleGenerationModel = titleGeneration.Model
		page.TitleGenerationProviderID = titleGeneration.ProviderID
		page.TitleReasoningEffort = titleGeneration.ReasoningEffort
		imageGeneration, err := kritui_db.GetImageGenerationSettings(r.Context(), database)
		if err != nil {
			log.Printf("get image generation settings: %v", err)
			render(http.StatusInternalServerError, "Failed to load settings.")
			return
		}
		page.ImageGenerationModel = imageGeneration.Model
		page.ImageGenerationProviderID = imageGeneration.ProviderID
		effectiveRegistry, err = accountToolRegistry(r.Context(), database, registry, chatID)
		if err != nil {
			log.Printf("load tools for settings: %v", err)
			effectiveRegistry = registry
		}
		page.ToolNames = effectiveRegistry.Names()
		compactionSettings, err := kritui_db.GetCompactionConfig(r.Context(), database)
		if err != nil {
			log.Printf("get compaction config: %v", err)
			render(http.StatusInternalServerError, "Failed to load settings.")
			return
		}
		page.CompactionAuto = compactionSettings.Auto
		page.CompactionKeepTokens = compactionSettings.KeepTokens
		page.CompactionBufferPercent = compactionSettings.BufferPercent
		page.CompactionModel = compactionSettings.Model
		page.ShowCompletionTime, err = kritui_db.GetShowCompletionTime(r.Context(), database)
		if err != nil {
			log.Printf("get completion time display: %v", err)
			render(http.StatusInternalServerError, "Failed to load settings.")
			return
		}
		defaultTools, err := kritui_db.GetDefaultEnabledTools(r.Context(), database, nil)
		if err != nil {
			log.Printf("get default tools: %v", err)
			render(http.StatusInternalServerError, "Failed to load settings.")
			return
		}
		page.DefaultTools = defaultTools
		promptAppends, err := kritui_db.GetPromptAppends(r.Context(), database)
		if err != nil {
			log.Printf("get prompt appends: %v", err)
			render(http.StatusInternalServerError, "Failed to load settings.")
			return
		}
		page.PromptAppends = promptAppends
		mcpServers, err := kritui_db.GetMCPServers(r.Context(), database)
		if err != nil {
			log.Printf("get MCP servers: %v", err)
			render(http.StatusInternalServerError, "Failed to load settings.")
			return
		}
		page.MCPServers = mcpServers
		toolPrompts, err := kritui_db.GetToolPrompts(r.Context(), database)
		if err != nil {
			log.Printf("get tool prompts: %v", err)
			render(http.StatusInternalServerError, "Failed to load settings.")
			return
		}
		page.ToolPrompts = toolPrompts
		gitHosts, err := kritui_db.GetGitHosts(r.Context(), database)
		if err != nil {
			log.Printf("get git hosts: %v", err)
			render(http.StatusInternalServerError, "Failed to load settings.")
			return
		}
		page.GitHosts = gitHosts
		ntfySettings, err := kritui_db.GetNtfySettings(r.Context(), database)
		if err != nil {
			log.Printf("get ntfy settings: %v", err)
			render(http.StatusInternalServerError, "Failed to load settings.")
			return
		}
		page.NtfySettings = ntfySettings
		llmSettings, err := kritui_db.GetLLMSettings(r.Context(), database)
		if err != nil {
			log.Printf("get llm settings: %v", err)
			render(http.StatusInternalServerError, "Failed to load settings.")
			return
		}
		page.LLMSettings = llmSettings
		page.LLMEnvironmentConfigured = llmEnvironmentConfigured()
		entries, err := loadProviderEntries(r.Context(), database)
		if err != nil {
			log.Printf("load providers: %v", err)
			render(http.StatusInternalServerError, "Failed to load settings.")
			return
		}
		page.Providers = providerCards(entries)
		systemPrompt, err := kritui_db.GetSystemPrompt(r.Context(), database)
		if err != nil {
			log.Printf("get system prompt: %v", err)
			render(http.StatusInternalServerError, "Failed to load settings.")
			return
		}
		page.SystemPrompt = systemPrompt
		compactionPrompt, err := kritui_db.GetCompactionPrompt(r.Context(), database)
		if err != nil {
			log.Printf("get compaction prompt: %v", err)
			render(http.StatusInternalServerError, "Failed to load settings.")
			return
		}
		page.CompactionPrompt = compactionPrompt
		theme, err := loadStoredTheme(r.Context(), database)
		if err != nil {
			log.Printf("load theme: %v", err)
			render(http.StatusInternalServerError, "Failed to load settings.")
			return
		}
		page.SelectedTheme = theme
		if r.Method == http.MethodPost {
			if err := parseLimitedForm(w, r, maxSettingsBodyBytes); err != nil {
				var tooLarge *http.MaxBytesError
				if errors.As(err, &tooLarge) {
					render(http.StatusRequestEntityTooLarge, "Request body is too large.")
					return
				}
				render(http.StatusBadRequest, "Invalid settings form.")
				return
			}

			providersSubmitted := r.FormValue("providers_form") == "1" || len(r.Form["provider_name"]) > 0
			if providersSubmitted {
				disabledModels, disabledErr := providerDisabledModelsFromForm(r, entries)
				if disabledErr != nil {
					render(http.StatusBadRequest, fmt.Sprintf("Provider settings are invalid: %v.", disabledErr))
					return
				}
				drafts, draftErr := providerDraftsFromForm(r, entries)
				if draftErr != nil {
					render(http.StatusBadRequest, fmt.Sprintf("Provider settings are invalid: %v.", draftErr))
					return
				}
				if _, saveErr := kritui_db.SaveProvidersAndDisabledModels(r.Context(), database, drafts, disabledModels); saveErr != nil {
					render(http.StatusBadRequest, fmt.Sprintf("Provider settings are invalid: %v.", saveErr))
					return
				}
				entries, err = loadProviderEntries(r.Context(), database)
				if err != nil {
					log.Printf("reload providers: %v", err)
					render(http.StatusInternalServerError, "Failed to load settings.")
					return
				}
				page.Providers = providerCards(entries)
			}
			defaultProvider := defaultProviderID(r.Context(), database, entries)
			if page.SummaryProviderID != 0 {
				page.SummaryProviderID = selectionProviderID(entries, page.SummaryProviderID, defaultProvider)
			}
			systemPromptSubmitted := r.FormValue("system_prompt_form") == "1"
			if _, ok := r.Form["system_prompt"]; ok {
				systemPromptSubmitted = true
			}
			var submittedSystemPrompt *string
			if systemPromptSubmitted {
				value := r.FormValue("system_prompt")
				submittedSystemPrompt = &value
				page.SystemPrompt = value
			}

			compactionPromptSubmitted := r.FormValue("compaction_prompt_form") == "1"
			if _, ok := r.Form["compaction_prompt"]; ok {
				compactionPromptSubmitted = true
			}
			var submittedCompactionPrompt *string
			if compactionPromptSubmitted {
				value := r.FormValue("compaction_prompt")
				submittedCompactionPrompt = &value
				page.CompactionPrompt = value
			}

			if submittedSystemPrompt != nil {
				if err := kritui_db.ValidateSystemPrompt(*submittedSystemPrompt); err != nil {
					render(http.StatusBadRequest, fmt.Sprintf("System prompt is invalid: %v.", err))
					return
				}
			}
			if submittedCompactionPrompt != nil {
				if err := kritui_db.ValidateCompactionPrompt(*submittedCompactionPrompt); err != nil {
					render(http.StatusBadRequest, fmt.Sprintf("Compaction prompt is invalid: %v.", err))
					return
				}
			}

			toolResultElisionSubmitted := r.FormValue("tool_result_elision_form") == "1"
			if _, ok := r.Form["tool_result_elision_mode"]; ok {
				toolResultElisionSubmitted = true
			}
			if toolResultElisionSubmitted {
				page.ToolResultElision = toolResultElisionFromForm(r)
				summaryValue := page.ToolResultElision.SummaryModel
				summaryProviderID, summaryModel := parseModelSelection(summaryValue)
				if summaryValue != "" && summaryProviderID == 0 {
					if submitted := strings.TrimSpace(r.FormValue("tool_result_elision_summary_provider")); submitted != "" {
						if id, parseErr := strconv.ParseInt(submitted, 10, 64); parseErr == nil {
							summaryProviderID = id
						}
					}
				}
				if summaryModel == "" {
					summaryProviderID = 0
				} else {
					summaryProviderID = selectionProviderID(entries, summaryProviderID, defaultProvider)
				}
				page.ToolResultElision.SummaryModel = summaryModel
				page.SummaryProviderID = summaryProviderID
			}
			page.TitleGenerationEnabled = r.FormValue("title_generation_enabled") == "1"
			titleValue := strings.TrimSpace(r.FormValue("title_generation_model"))
			titleProviderID, titleModel := parseModelSelection(titleValue)
			if titleValue != "" && titleProviderID == 0 {
				if submitted := strings.TrimSpace(r.FormValue("title_model_provider")); submitted != "" {
					if id, parseErr := strconv.ParseInt(submitted, 10, 64); parseErr == nil {
						titleProviderID = id
					}
				}
			}
			if titleModel == "" {
				titleProviderID = 0
			} else {
				titleProviderID = selectionProviderID(entries, titleProviderID, defaultProvider)
			}
			page.TitleGenerationModel = titleModel
			page.TitleGenerationProviderID = titleProviderID
			page.TitleGenerationModelValue = modelSelectionValue(titleProviderID, titleModel)
			imageGenerationValue, imageGenerationSubmitted := imageGenerationSettingsFromRequest(r, entries, defaultProvider)
			var imageGenerationUpdate *kritui_db.ImageGenerationSettingsUpdate
			if imageGenerationSubmitted {
				value := imageGenerationValue
				imageGenerationUpdate = &value
				if err := kritui_db.ValidateImageGenerationSettings(value); err != nil {
					render(http.StatusBadRequest, fmt.Sprintf("Image generation settings are invalid: %v.", err))
					return
				}
				candidateSettings := kritui_db.ImageGenerationSettings{Model: value.Model, ProviderID: value.ProviderID}
				candidateRegistry, registryErr := registryWithImageGeneration(r.Context(), database, registry, candidateSettings, 0)
				if registryErr != nil {
					render(http.StatusBadRequest, fmt.Sprintf("Image generation settings are invalid: %v.", registryErr))
					return
				}
				effectiveRegistry = candidateRegistry
				page.ToolNames = effectiveRegistry.Names()
				page.ImageGenerationModel = value.Model
				page.ImageGenerationProviderID = value.ProviderID
				page.ImageGenerationModelValue = modelSelectionValue(value.ProviderID, value.Model)
			}
			compactionSubmitted := r.FormValue("compaction_form") == "1"
			var compactionAuto *bool
			var compactionKeep, compactionBuffer *int
			var compactionModel *string
			if compactionSubmitted {
				value := r.FormValue("compaction_auto") == "1"
				page.CompactionAuto = value
				compactionAuto = &value
				keep := page.CompactionKeepTokens
				buffer := page.CompactionBufferPercent
				if value := strings.TrimSpace(r.FormValue("compaction_keep_tokens")); value != "" {
					parsed, parseErr := strconv.Atoi(value)
					if parseErr != nil {
						render(http.StatusBadRequest, "Compaction settings are invalid.")
						return
					}
					keep = parsed
				}
				if value := strings.TrimSpace(r.FormValue("compaction_buffer_percent")); value != "" {
					parsed, parseErr := strconv.Atoi(value)
					if parseErr != nil {
						render(http.StatusBadRequest, "Compaction settings are invalid.")
						return
					}
					buffer = parsed
				}
				if err := kritui_db.ValidateCompactionSettings(keep, buffer); err != nil {
					render(http.StatusBadRequest, fmt.Sprintf("Compaction settings are invalid: %v.", err))
					return
				}
				page.CompactionKeepTokens = keep
				page.CompactionBufferPercent = buffer
				compactionKeep, compactionBuffer = &keep, &buffer
				compactionModelValue := strings.TrimSpace(r.FormValue("compaction_model"))
				page.CompactionModel = compactionModelValue
				compactionModel = &compactionModelValue
			}
			showCompletionTime := r.FormValue("show_completion_time") == "1"
			page.ShowCompletionTime = showCompletionTime
			var submittedEffort, submittedTitleEffort *string
			if _, present := r.Form["default_reasoning_effort"]; present {
				page.ReasoningEffort = strings.ToLower(strings.TrimSpace(r.FormValue("default_reasoning_effort")))
				submittedEffort = &page.ReasoningEffort
			}
			if _, present := r.Form["title_reasoning_effort"]; present {
				page.TitleReasoningEffort = strings.ToLower(strings.TrimSpace(r.FormValue("title_reasoning_effort")))
				submittedTitleEffort = &page.TitleReasoningEffort
			}

			submittedModelValue := strings.TrimSpace(r.FormValue("model"))
			submittedProviderID, submittedModel := parseModelSelection(submittedModelValue)
			if submittedModelValue != "" && submittedProviderID == 0 {
				if submitted := strings.TrimSpace(r.FormValue("model_provider")); submitted != "" {
					if id, parseErr := strconv.ParseInt(submitted, 10, 64); parseErr == nil {
						submittedProviderID = id
					}
				}
			}
			if submittedModel == "" {
				submittedProviderID = 0
			} else {
				submittedProviderID = selectionProviderID(entries, submittedProviderID, defaultProvider)
			}
			page.SelectedModel = submittedModel
			page.SelectedProviderID = submittedProviderID
			page.SelectedModelValue = modelSelectionValue(submittedProviderID, submittedModel)
			submittedRounds, _ := strconv.Atoi(strings.TrimSpace(r.FormValue("max_tool_rounds")))
			submittedTheme := strings.TrimSpace(r.FormValue("theme"))
			actionTheme := page.SelectedTheme
			themeUnknown := false
			if submittedTheme != "" {
				if theme, themeErr := themes.ByID(submittedTheme); themeErr == nil {
					actionTheme = theme
				} else {
					themeUnknown = true
				}
			}

			ntfySubmitted := r.FormValue("ntfy_form") == "1"
			ntfyAPIKey := ""
			clearNtfyAPIKey := false
			if ntfySubmitted {
				page.NtfySettings.Endpoint = strings.TrimSpace(r.FormValue("ntfy_endpoint"))
				page.NtfySettings.Topic = strings.TrimSpace(r.FormValue("ntfy_topic"))
				ntfyAPIKey = strings.TrimSpace(r.FormValue("ntfy_api_key"))
				clearNtfyAPIKey = r.FormValue("clear_ntfy_api_key") == "1"
				page.ClearNtfyAPIKey = clearNtfyAPIKey
			}

			llmEnvManaged := llmEnvironmentConfigured()
			llmSubmitted := !llmEnvManaged && r.FormValue("llm_form") == "1"
			llmAPIKey := ""
			clearLLMAPIKey := false
			if llmSubmitted {
				page.LLMSettings.Endpoint = strings.TrimSpace(r.FormValue("llm_endpoint"))
				llmAPIKey = strings.TrimSpace(r.FormValue("llm_api_key"))
				clearLLMAPIKey = r.FormValue("clear_llm_api_key") == "1"
				page.ClearLLMAPIKey = clearLLMAPIKey
			}

			submittedAppends := page.PromptAppends
			if r.FormValue("append_form") == "1" {
				submittedAppends, err = promptAppendsFromForm(r)
				if err != nil {
					page.SelectedModel = submittedModel
					page.PromptAppends = submittedAppends
					render(http.StatusBadRequest, fmt.Sprintf("Prompt append form is invalid: %v.", err))
					return
				}
			}

			mcpSubmitted := r.FormValue("mcp_form") == "1"
			submittedMCPServers := page.MCPServers
			var submittedMCPUpdates []kritui_db.MCPServerUpdate
			if mcpSubmitted {
				submittedMCPUpdates, err = mcpServersFromForm(r, page.MCPServers)
				submittedMCPServers = mcpServersFromUpdates(submittedMCPUpdates)
				page.MCPServers = submittedMCPServers
				page.MCPServersOpen = true
				page.ClearMCPAuthorizationIDs = mcpAuthorizationClearIDs(submittedMCPUpdates)
				if err != nil {
					page.SelectedModel = submittedModel
					render(http.StatusBadRequest, fmt.Sprintf("MCP server form is invalid: %v.", err))
					return
				}
			}

			submittedToolPrompts := make(map[string]string)
			toolPromptsSubmitted := false
			for _, tool := range page.ToolNames {
				values, ok := r.Form["tool_prompt_"+tool]
				if !ok {
					continue
				}
				toolPromptsSubmitted = true
				submittedToolPrompts[tool] = strings.TrimSpace(values[0])
			}
			if mcpSubmitted {
				for _, server := range submittedMCPServers {
					values, ok := r.Form["mcp_prompt_"+server.ID]
					if !ok {
						continue
					}
					toolPromptsSubmitted = true
					submittedToolPrompts[kritui_db.MCPServerCapability(server.ID)] = strings.TrimSpace(values[0])
				}
			}
			if toolPromptsSubmitted {
				if page.ToolPrompts == nil {
					page.ToolPrompts = make(map[string]string)
				}
				for tool, text := range submittedToolPrompts {
					if text == "" {
						delete(page.ToolPrompts, tool)
					} else {
						page.ToolPrompts[tool] = text
					}
				}
			}

			gitSubmitted := r.FormValue("git_form") == "1"
			submittedGitHosts := page.GitHosts
			var submittedGitUpdates []kritui_db.GitHostUpdate
			if gitSubmitted {
				submittedGitUpdates, err = gitHostsFromForm(r, page.GitHosts)
				submittedGitHosts = gitHostsFromUpdates(submittedGitUpdates)
				page.GitHosts = submittedGitHosts
				page.GitHostsOpen = true
				page.ClearGitTokenIDs = gitTokenClearIDs(submittedGitUpdates)
				if err != nil {
					page.SelectedModel = submittedModel
					render(http.StatusBadRequest, fmt.Sprintf("Git host form is invalid: %v.", err))
					return
				}
			}

			submittedTools, submittedToolsErr := selectedDefaultTools(effectiveRegistry, submittedMCPServers, r.Form["default_tool"])
			if submittedToolsErr == nil {
				submittedTools = slices.DeleteFunc(submittedTools, func(name string) bool {
					return name == tools.ImageGenerationToolName
				})
				if imageGenerationSubmitted {
					if imageGenerationUpdate.Model != "" && r.FormValue("image_generation_default") == "1" {
						submittedTools = append(submittedTools, tools.ImageGenerationToolName)
					}
				} else if strings.TrimSpace(page.ImageGenerationModel) != "" && slices.Contains(page.DefaultTools, tools.ImageGenerationToolName) {
					submittedTools = append(submittedTools, tools.ImageGenerationToolName)
				}
			}
			actionModel, actionRounds, actionTools := page.SelectedModel, page.MaxToolRounds, page.DefaultTools
			if submittedModel != "" {
				actionModel = submittedModel
			}
			if submittedRounds >= 1 && submittedRounds <= kritui_db.MaxConfigurableToolRounds {
				actionRounds = submittedRounds
			}
			if submittedToolsErr == nil {
				actionTools = submittedTools
			}
			actionPage := func() templates.SettingsPanelData {
				value := page
				value.SelectedModel = actionModel
				value.MaxToolRounds = actionRounds
				value.DefaultTools = actionTools
				value.SelectedTheme = actionTheme
				value.PromptAppends = submittedAppends
				value.MCPServers = submittedMCPServers
				value.GitHosts = submittedGitHosts
				return value
			}

			if r.FormValue("git_action") == "add" {
				id, err := newGitHostID()
				if err != nil {
					log.Printf("create Git host ID: %v", err)
					value := actionPage()
					value.ErrorMessage = "Failed to add Git host."
					value.GitHostsOpen = true
					renderSettingsPage(w, r, http.StatusInternalServerError, value, database)
					return
				}
				renderGitHostEditor(w, r, http.StatusOK, kritui_db.GitHost{ID: id})
				return
			}
			if removeID := strings.TrimSpace(r.FormValue("remove_git_host")); removeID != "" {
				if err := kritui_db.ValidateGitHostID(removeID); err != nil {
					render(http.StatusBadRequest, fmt.Sprintf("Git host remove is invalid: %v.", err))
					return
				}
				filtered := submittedGitHosts[:0]
				for _, host := range submittedGitHosts {
					if host.ID != removeID {
						filtered = append(filtered, host)
					}
				}
				value := actionPage()
				value.GitHosts = filtered
				value.GitHostsOpen = true
				renderSettingsPage(w, r, http.StatusOK, value, database)
				return
			}

			if r.FormValue("mcp_action") == "add" {
				id, err := newMCPServerID()
				if err != nil {
					log.Printf("create MCP server ID: %v", err)
					value := actionPage()
					value.ErrorMessage = "Failed to add MCP server."
					value.MCPServersOpen = true
					renderSettingsPage(w, r, http.StatusInternalServerError, value, database)
					return
				}
				renderMCPServerEditor(w, r, http.StatusOK, kritui_db.MCPServer{ID: id, Name: "new server"}, "")
				return
			}
			if removeID := strings.TrimSpace(r.FormValue("remove_mcp_server")); removeID != "" {
				if err := kritui_db.ValidateMCPServerID(removeID); err != nil {
					render(http.StatusBadRequest, fmt.Sprintf("MCP server remove is invalid: %v.", err))
					return
				}
				filtered := submittedMCPServers[:0]
				for _, server := range submittedMCPServers {
					if server.ID != removeID {
						filtered = append(filtered, server)
					}
				}
				removedCapability := kritui_db.MCPServerCapability(removeID)
				delete(page.ToolPrompts, removedCapability)
				delete(submittedToolPrompts, removedCapability)
				actionTools = slices.DeleteFunc(actionTools, func(name string) bool { return name == removedCapability })
				value := actionPage()
				value.DefaultTools = actionTools
				value.MCPServers = filtered
				value.MCPServersOpen = true
				renderSettingsPage(w, r, http.StatusOK, value, database)
				return
			}

			if r.FormValue("append_action") == "add" {
				id, err := newPromptAppendID()
				if err != nil {
					log.Printf("create prompt append ID: %v", err)
					value := actionPage()
					value.ErrorMessage = "Failed to add prompt append."
					renderSettingsPage(w, r, http.StatusInternalServerError, value, database)
					return
				}
				submittedAppends = append(submittedAppends, kritui_db.PromptAppend{ID: id, Name: "new append"})
				value := actionPage()
				value.PromptAppends = submittedAppends
				renderSettingsPage(w, r, http.StatusOK, value, database)
				return
			}
			if removeID := strings.TrimSpace(r.FormValue("remove_append")); removeID != "" {
				if err := kritui_db.ValidatePromptAppendID(removeID); err != nil {
					render(http.StatusBadRequest, fmt.Sprintf("Prompt append remove is invalid: %v.", err))
					return
				}
				filtered := submittedAppends[:0]
				for _, value := range submittedAppends {
					if value.ID != removeID {
						filtered = append(filtered, value)
					}
				}
				value := actionPage()
				value.PromptAppends = filtered
				renderSettingsPage(w, r, http.StatusOK, value, database)
				return
			}

			page.SelectedModel = submittedModel
			page.SelectedTheme = actionTheme
			page.MaxToolRounds = submittedRounds
			page.DefaultTools = submittedTools
			page.PromptAppends = submittedAppends
			page.MCPServers = submittedMCPServers
			if page.SelectedModel == "" {
				render(http.StatusBadRequest, "A model is required.")
				return
			}
			if submittedRounds < 1 || submittedRounds > kritui_db.MaxConfigurableToolRounds {
				render(http.StatusBadRequest, fmt.Sprintf("Max tool-call rounds must be between 1 and %d.", kritui_db.MaxConfigurableToolRounds))
				return
			}
			if themeUnknown {
				render(http.StatusBadRequest, "Theme selection is invalid.")
				return
			}
			if submittedToolsErr != nil {
				render(http.StatusBadRequest, "Tool selection is invalid.")
				return
			}
			var toolResultElisionUpdate *llm.ToolResultElisionConfig
			if toolResultElisionSubmitted {
				if err := page.ToolResultElision.Validate(); err != nil {
					render(http.StatusBadRequest, fmt.Sprintf("Tool-result elision settings are invalid: %v.", err))
					return
				}
				toolResultElisionUpdate = &page.ToolResultElision
			}
			titleGenerationUpdate := kritui_db.TitleGenerationSettingsUpdate{
				Enabled: page.TitleGenerationEnabled,
				Model:   page.TitleGenerationModel,
			}
			if err := kritui_db.ValidateTitleGenerationSettings(titleGenerationUpdate); err != nil {
				render(http.StatusBadRequest, fmt.Sprintf("Title generation settings are invalid: %v.", err))
				return
			}
			if r.FormValue("append_form") == "1" {
				if err := kritui_db.ValidatePromptAppends(submittedAppends); err != nil {
					render(http.StatusBadRequest, fmt.Sprintf("Prompt append settings are invalid: %v.", err))
					return
				}
			}
			if toolPromptsSubmitted {
				if err := kritui_db.ValidateToolPrompts(submittedToolPrompts); err != nil {
					render(http.StatusBadRequest, fmt.Sprintf("Tool prompt settings are invalid: %v.", err))
					return
				}
			}
			if mcpSubmitted {
				if err := kritui_db.ValidateMCPServers(submittedMCPUpdates); err != nil {
					render(http.StatusBadRequest, fmt.Sprintf("MCP server settings are invalid: %v.", err))
					return
				}
			}
			if gitSubmitted {
				if err := kritui_db.ValidateGitHosts(submittedGitUpdates); err != nil {
					render(http.StatusBadRequest, fmt.Sprintf("Git host settings are invalid: %v.", err))
					return
				}
			}

			var ntfyUpdate *kritui_db.NtfySettingsUpdate
			if ntfySubmitted {
				endpoint := page.NtfySettings.Endpoint
				topic := page.NtfySettings.Topic
				if (endpoint == "") != (topic == "") {
					render(http.StatusBadRequest, "Endpoint and topic must both be set or empty.")
					return
				}
				if endpoint == "" && ntfyAPIKey != "" {
					render(http.StatusBadRequest, "Endpoint and topic are required when setting an API key.")
					return
				}
				if clearNtfyAPIKey && ntfyAPIKey != "" {
					render(http.StatusBadRequest, "Choose replacing or clearing API key, not both.")
					return
				}
				if endpoint != "" {
					if err := (ntfy.Config{Endpoint: endpoint, Topic: topic}).Validate(); err != nil {
						render(http.StatusBadRequest, fmt.Sprintf("Notification settings are invalid: %v.", err))
						return
					}
				}
				value := kritui_db.NtfySettingsUpdate{Endpoint: endpoint, Topic: topic}
				switch {
				case clearNtfyAPIKey:
					value.APIKeyChange = kritui_db.NtfyClearAPIKey
					page.NtfySettings.APIKeyConfigured = false
				case ntfyAPIKey != "":
					value.APIKeyChange = kritui_db.NtfyReplaceAPIKey
					value.APIKeyValue = ntfyAPIKey
					page.NtfySettings.APIKeyConfigured = true
				case endpoint == "":
					page.NtfySettings.APIKeyConfigured = false
				}
				ntfyUpdate = &value
			}

			var llmUpdate *kritui_db.LLMSettingsUpdate
			if llmSubmitted {
				if clearLLMAPIKey && llmAPIKey != "" {
					render(http.StatusBadRequest, "Choose replacing or clearing model API key, not both.")
					return
				}
				value := kritui_db.LLMSettingsUpdate{Endpoint: page.LLMSettings.Endpoint}
				switch {
				case clearLLMAPIKey:
					value.APIKeyChange = kritui_db.LLMClearAPIKey
				case llmAPIKey != "":
					value.APIKeyChange = kritui_db.LLMReplaceAPIKey
					value.APIKeyValue = llmAPIKey
				}
				if err := kritui_db.ValidateLLMSettings(value); err != nil {
					render(http.StatusBadRequest, fmt.Sprintf("Model connection settings are invalid: %v.", err))
					return
				}
				if clearLLMAPIKey {
					page.LLMSettings.APIKeyConfigured = false
				} else if llmAPIKey != "" {
					page.LLMSettings.APIKeyConfigured = true
				}
				llmUpdate = &value
			}

			if providersSubmitted {
				catalog, catalogErr := buildModelCatalog(r.Context(), database, page.ChatID, page.SelectedProviderID, page.SelectedModel)
				if catalogErr != nil {
					log.Printf("build model catalog after provider save: %v", catalogErr)
				} else {
					page.SelectedProviderID, page.SelectedModel = resolveDisabledModelSelection(&catalog, page.SelectedProviderID, page.SelectedModel)
					page.SelectedModelValue = modelSelectionValue(page.SelectedProviderID, page.SelectedModel)
					if page.TitleGenerationModel != "" {
						page.TitleGenerationProviderID, page.TitleGenerationModel = resolveDisabledModelSelection(&catalog, page.TitleGenerationProviderID, page.TitleGenerationModel)
						page.TitleGenerationModelValue = modelSelectionValue(page.TitleGenerationProviderID, page.TitleGenerationModel)
					}
					if imageGenerationUpdate != nil && imageGenerationUpdate.Model != "" {
						resolvedProviderID, resolvedModel := resolveDisabledModelSelection(&catalog, imageGenerationUpdate.ProviderID, imageGenerationUpdate.Model)
						if resolvedProviderID < 0 {
							resolvedProviderID = 0
						}
						imageGenerationUpdate.ProviderID = resolvedProviderID
						imageGenerationUpdate.Model = resolvedModel
						page.ImageGenerationProviderID = resolvedProviderID
						page.ImageGenerationModel = resolvedModel
						page.ImageGenerationModelValue = modelSelectionValue(resolvedProviderID, resolvedModel)
					}
				}
			}
			for _, choice := range []struct {
				model      string
				providerID int64
				effort     *string
			}{
				{page.SelectedModel, page.SelectedProviderID, submittedEffort},
				{page.TitleGenerationModel, page.TitleGenerationProviderID, submittedTitleEffort},
			} {
				if choice.effort != nil {
					endpoint := providerEndpoint(entries, choice.providerID, defaultProvider)
					if err := validateModelReasoning(endpoint, choice.model, *choice.effort); err != nil {
						render(http.StatusBadRequest, fmt.Sprintf("Thinking selection is invalid: %v.", err))
						return
					}
				}
			}
			defaultProviderValue := page.SelectedProviderID
			if defaultProviderValue < 0 {
				defaultProviderValue = 0
			}
			titleProviderValue := page.TitleGenerationProviderID
			if titleProviderValue < 0 || page.TitleGenerationModel == "" {
				titleProviderValue = 0
			}
			summaryProviderValue := page.SummaryProviderID
			if summaryProviderValue < 0 || page.ToolResultElision.SummaryModel == "" {
				summaryProviderValue = 0
			}
			update := kritui_db.SettingsUpdate{
				ReasoningEffort:         submittedEffort,
				TitleReasoningEffort:    submittedTitleEffort,
				Model:                   page.SelectedModel,
				DefaultProviderID:       &defaultProviderValue,
				TitleProviderID:         &titleProviderValue,
				SummaryProviderID:       &summaryProviderValue,
				MaxToolRounds:           page.MaxToolRounds,
				DefaultTools:            page.DefaultTools,
				Ntfy:                    ntfyUpdate,
				LLM:                     llmUpdate,
				ToolResultElision:       toolResultElisionUpdate,
				TitleGeneration:         &titleGenerationUpdate,
				ImageGeneration:         imageGenerationUpdate,
				CompactionAuto:          compactionAuto,
				CompactionKeepTokens:    compactionKeep,
				CompactionBufferPercent: compactionBuffer,
				CompactionModel:         compactionModel,
				ShowCompletionTime:      &showCompletionTime,
				SystemPrompt:            submittedSystemPrompt,
				CompactionPrompt:        submittedCompactionPrompt,
				Theme:                   submittedTheme,
			}
			if r.FormValue("append_form") == "1" {
				update.PromptAppends = submittedAppends
			}
			if toolPromptsSubmitted {
				update.ToolPrompts = submittedToolPrompts
			}
			if mcpSubmitted {
				update.MCPServers = submittedMCPUpdates
			}
			if gitSubmitted {
				update.GitHosts = submittedGitUpdates
			}
			if err := kritui_db.SaveSettings(r.Context(), database, update); err != nil {
				log.Printf("save settings: %v", err)
				render(http.StatusInternalServerError, "Failed to save settings.")
				return
			}
			if mcpSubmitted {
				page.MCPServers = mcpServersAfterSave(submittedMCPUpdates)
				page.ClearMCPAuthorizationIDs = nil
			}
			if gitSubmitted {
				page.GitHosts = gitHostsAfterSave(submittedGitUpdates)
				page.ClearGitTokenIDs = nil
			}
			if llmSubmitted {
				page.ClearLLMAPIKey = false
				page.LLMEnvironmentConfigured = llmEnvironmentConfigured()
			}
			if providersSubmitted {
				page.Providers = providerCards(entries)
			}
			if submittedSystemPrompt != nil {
				if trimmed := strings.TrimSpace(*submittedSystemPrompt); trimmed == "" || trimmed == llm.DefaultSystemPrompt() {
					page.SystemPrompt = llm.DefaultSystemPrompt()
				} else {
					page.SystemPrompt = *submittedSystemPrompt
				}
			}
			if submittedCompactionPrompt != nil {
				if trimmed := strings.TrimSpace(*submittedCompactionPrompt); trimmed == "" || trimmed == llm.DefaultCompactionPrompt() {
					page.CompactionPrompt = llm.DefaultCompactionPrompt()
				} else {
					page.CompactionPrompt = *submittedCompactionPrompt
				}
			}
			page.Saved = true
		}

		if page.Saved && r.Header.Get("HX-Request") == "true" {
			if r.FormValue("tool_selection") == "1" {
				page.EnabledToolNames, _ = selectedDefaultTools(effectiveRegistry, page.MCPServers, r.Form["tool"])
			} else {
				chatID, _ := positiveID(page.ChatID)
				page.EnabledToolNames, err = kritui_db.GetChatTools(r.Context(), database, chatID)
				if err != nil {
					log.Printf("get chat tools after settings save: %v", err)
					failurePage := page
					failurePage.Saved = false
					failurePage.ErrorMessage = "Failed to load chat tools."
					renderSettingsPage(w, r, http.StatusInternalServerError, failurePage, database)
					return
				}
			}
			if r.FormValue("append_selection") == "1" {
				available := make(map[string]struct{}, len(page.PromptAppends))
				for _, value := range page.PromptAppends {
					available[value.ID] = struct{}{}
				}
				seen := make(map[string]struct{}, len(r.Form["append"]))
				for _, id := range r.Form["append"] {
					if _, ok := available[id]; !ok {
						continue
					}
					if _, ok := seen[id]; ok {
						continue
					}
					seen[id] = struct{}{}
					page.EnabledAppendIDs = append(page.EnabledAppendIDs, id)
				}
			} else {
				chatID, _ := positiveID(page.ChatID)
				page.EnabledAppendIDs, err = kritui_db.GetChatPromptAppendIDs(r.Context(), database, chatID)
				if err != nil {
					log.Printf("get chat prompt append IDs after settings save: %v", err)
					failurePage := page
					failurePage.Saved = false
					failurePage.ErrorMessage = "Failed to load chat appends."
					renderSettingsPage(w, r, http.StatusInternalServerError, failurePage, database)
					return
				}
			}
		}
		render(http.StatusOK, "")
	}
}

// selectedDefaultTools returns submitted capability names after validating
// them against built-in tools and configured MCP servers. Unknown capabilities
// return an error.
func selectedDefaultTools(registry *tools.Registry, mcpServers []kritui_db.MCPServer, names []string) ([]string, error) {
	availableMCP := make(map[string]struct{}, len(mcpServers))
	for _, server := range mcpServers {
		availableMCP[kritui_db.MCPServerCapability(server.ID)] = struct{}{}
	}
	selected := make([]string, 0, len(names))
	seen := make(map[string]struct{}, len(names))
	for _, name := range names {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		_, isMCPServer := availableMCP[name]
		if !registry.HasCapability(name) && !isMCPServer {
			return nil, fmt.Errorf("unknown tool %q", name)
		}
		if _, duplicate := seen[name]; duplicate {
			continue
		}
		seen[name] = struct{}{}
		selected = append(selected, name)
	}
	return selected, nil
}

func deleteChatHandler(database *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		chatID, ok := positiveID(r.PathValue("chat"))
		if !ok {
			renderHistoryMutationError(w, r, http.StatusBadRequest, "A valid chat is required.")
			return
		}
		current := r.URL.Query().Get("current")
		currentChatID, ok := positiveID(current)
		if !ok {
			renderHistoryMutationError(w, r, http.StatusBadRequest, "A valid current chat is required.")
			return
		}
		for _, id := range []int64{chatID, currentChatID} {
			owned, err := requireOwnedChat(r.Context(), database, id)
			if err != nil {
				log.Printf("check delete chat ownership: %v", err)
				renderHistoryMutationError(w, r, http.StatusInternalServerError, "Failed to delete chat.")
				return
			}
			if !owned {
				renderHistoryMutationError(w, r, http.StatusNotFound, "Chat not found.")
				return
			}
		}

		if _, err := database.ExecContext(r.Context(), `DELETE FROM chats WHERE id = ? AND user_id = ?`, chatID, kritui_db.UserID(r.Context())); err != nil {
			log.Printf("delete chat: %v", err)
			renderHistoryMutationError(w, r, http.StatusInternalServerError, "Failed to delete chat.")
			return
		}
		count, err := chatHistoryCount(r.Context(), database)
		if err != nil {
			log.Printf("count chat history after delete: %v", err)
			renderHistoryMutationError(w, r, http.StatusInternalServerError, "Chat was deleted, but history could not be refreshed.")
			return
		}
		if err := renderHistoryDeletion(r.Context(), w, count, chatID == currentChatID); err != nil {
			log.Printf("render chat history after delete: %v", err)
			renderHistoryMutationError(w, r, http.StatusInternalServerError, "Chat was deleted, but history could not be refreshed.")
		}
	}
}

func renameChatHandler(database *sql.DB, toolCalls *toolCallStore) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		chatID, ok := positiveID(r.PathValue("chat"))
		if !ok {
			renderHistoryMutationError(w, r, http.StatusBadRequest, "A valid chat is required.")
			return
		}
		current := r.URL.Query().Get("current")
		currentChatID, ok := positiveID(current)
		if !ok {
			renderHistoryMutationError(w, r, http.StatusBadRequest, "A valid current chat is required.")
			return
		}

		if err := parseLimitedForm(w, r, maxRenameBodyBytes); err != nil {
			var tooLarge *http.MaxBytesError
			if errors.As(err, &tooLarge) {
				renderHistoryMutationError(w, r, http.StatusRequestEntityTooLarge, "Request body is too large.")
				return
			}
			renderHistoryMutationError(w, r, http.StatusBadRequest, "Invalid rename form.")
			return
		}
		title := normalizeChatTitle(r.FormValue("title"))
		if title == "" {
			renderHistoryMutationError(w, r, http.StatusBadRequest, "A title is required.")
			return
		}
		for _, id := range []int64{chatID, currentChatID} {
			owned, err := requireOwnedChat(r.Context(), database, id)
			if err != nil {
				log.Printf("check rename chat ownership: %v", err)
				renderHistoryMutationError(w, r, http.StatusInternalServerError, "Failed to rename chat.")
				return
			}
			if !owned {
				renderHistoryMutationError(w, r, http.StatusNotFound, "Chat not found.")
				return
			}
		}

		if err := kritui_db.RenameChat(r.Context(), database, chatID, title); err != nil {
			if errors.Is(err, kritui_db.ErrChatNotFound) {
				renderHistoryMutationError(w, r, http.StatusNotFound, "Chat not found.")
				return
			}
			log.Printf("rename chat: %v", err)
			renderHistoryMutationError(w, r, http.StatusInternalServerError, "Failed to rename chat.")
			return
		}

		if err := renderHistoryEntries(r.Context(), w, database, toolCalls, current, "", 0, false, defaultHistoryPageSize); err != nil {
			log.Printf("render chat history after rename: %v", err)
			renderHistoryMutationError(w, r, http.StatusInternalServerError, "Chat was renamed, but history could not be refreshed.")
		}
	}
}

func pinChatHandler(database *sql.DB, toolCalls *toolCallStore) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		chatID, ok := positiveID(r.PathValue("chat"))
		if !ok {
			renderHistoryMutationError(w, r, http.StatusBadRequest, "A valid chat is required.")
			return
		}
		current := r.URL.Query().Get("current")
		currentChatID, ok := positiveID(current)
		if !ok {
			renderHistoryMutationError(w, r, http.StatusBadRequest, "A valid current chat is required.")
			return
		}

		if err := parseLimitedForm(w, r, maxRenameBodyBytes); err != nil {
			var tooLarge *http.MaxBytesError
			if errors.As(err, &tooLarge) {
				renderHistoryMutationError(w, r, http.StatusRequestEntityTooLarge, "Request body is too large.")
				return
			}
			renderHistoryMutationError(w, r, http.StatusBadRequest, "Invalid pin form.")
			return
		}
		var pinned bool
		switch r.FormValue("pinned") {
		case "0":
			pinned = false
		case "1":
			pinned = true
		default:
			renderHistoryMutationError(w, r, http.StatusBadRequest, "Invalid pin state.")
			return
		}
		for _, id := range []int64{chatID, currentChatID} {
			owned, err := requireOwnedChat(r.Context(), database, id)
			if err != nil {
				log.Printf("check pin chat ownership: %v", err)
				renderHistoryMutationError(w, r, http.StatusInternalServerError, "Failed to update chat pin.")
				return
			}
			if !owned {
				renderHistoryMutationError(w, r, http.StatusNotFound, "Chat not found.")
				return
			}
		}

		if err := kritui_db.SetChatPinned(r.Context(), database, chatID, pinned); err != nil {
			if errors.Is(err, kritui_db.ErrChatNotFound) {
				renderHistoryMutationError(w, r, http.StatusNotFound, "Chat not found.")
				return
			}
			log.Printf("set chat pin: %v", err)
			renderHistoryMutationError(w, r, http.StatusInternalServerError, "Failed to update chat pin.")
			return
		}

		if err := renderHistoryEntries(r.Context(), w, database, toolCalls, current, "", 0, false, defaultHistoryPageSize); err != nil {
			log.Printf("render chat history after pin change: %v", err)
			renderHistoryMutationError(w, r, http.StatusInternalServerError, "Chat pin was updated, but history could not be refreshed.")
		}
	}
}

func renderHistoryDeletion(ctx context.Context, w http.ResponseWriter, count int, clearCurrent bool) error {
	var fragment bytes.Buffer
	if err := templates.HistoryDeletion(count).Render(ctx, &fragment); err != nil {
		return fmt.Errorf("render history deletion: %w", err)
	}
	if clearCurrent {
		if err := templates.MessageList("", nil, true, nil).Render(ctx, &fragment); err != nil {
			return fmt.Errorf("render cleared message list: %w", err)
		}
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if _, err := io.WriteString(w, fragment.String()); err != nil {
		return fmt.Errorf("write history deletion: %w", err)
	}
	return nil
}

func renderHistoryEntries(ctx context.Context, w http.ResponseWriter, database *sql.DB, toolCalls *toolCallStore, current, beforeUpdatedAt string, beforeID int64, beforePinned bool, limit int) error {
	fragment, err := historyEntriesFragment(ctx, database, toolCalls, current, beforeUpdatedAt, beforeID, beforePinned, limit)
	if err != nil {
		return err
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if _, err := io.WriteString(w, fragment); err != nil {
		return fmt.Errorf("write history entries: %w", err)
	}
	return nil
}

func historyEntriesFragment(ctx context.Context, database *sql.DB, toolCalls *toolCallStore, current, beforeUpdatedAt string, beforeID int64, beforePinned bool, limit int) (string, error) {
	chats, err := kritui_db.GetChatsPage(ctx, database, beforeUpdatedAt, beforeID, beforePinned, limit+1)
	if err != nil {
		return "", fmt.Errorf("get chats: %w", err)
	}
	hasMore := len(chats) > limit
	if hasMore {
		chats = chats[:limit]
	}
	active := historyActiveChatIDs(ctx, toolCalls, chats)

	var fragment bytes.Buffer
	if err := templates.HistoryEntries(current, chats, active, beforeUpdatedAt == "", hasMore).Render(ctx, &fragment); err != nil {
		return "", fmt.Errorf("render history entries: %w", err)
	}
	if err := templates.HistoryError("", true).Render(ctx, &fragment); err != nil {
		return "", fmt.Errorf("render history status: %w", err)
	}
	if beforeUpdatedAt != "" {
		return fragment.String(), nil
	}
	count, err := chatHistoryCount(ctx, database)
	if err != nil {
		return "", err
	}
	if err := templates.HistoryCount(count).Render(ctx, &fragment); err != nil {
		return "", fmt.Errorf("render history count: %w", err)
	}
	return fragment.String(), nil
}

func historyActiveChatIDs(ctx context.Context, toolCalls *toolCallStore, chats []kritui_db.Chat) map[int64]bool {
	ids := make([]int64, len(chats))
	for index, chat := range chats {
		ids[index] = chat.ID
	}
	return toolCalls.activeChatIDs(kritui_db.UserID(ctx), ids)
}

// renderHistoryRefresh renders an account-scoped history list for a completion
// SSE update, targeting the same #history-entries node used by panel reloads.
func renderHistoryRefresh(ctx context.Context, database *sql.DB, toolCalls *toolCallStore, current string) (string, error) {
	const limit = defaultHistoryPageSize
	chats, err := kritui_db.GetChatsPage(ctx, database, "", 0, false, limit+1)
	if err != nil {
		return "", fmt.Errorf("get chats: %w", err)
	}
	hasMore := len(chats) > limit
	if hasMore {
		chats = chats[:limit]
	}
	active := historyActiveChatIDs(ctx, toolCalls, chats)
	count, err := chatHistoryCount(ctx, database)
	if err != nil {
		return "", err
	}
	var fragment bytes.Buffer
	if err := templates.HistoryRefresh(current, chats, active, true, hasMore, count).Render(ctx, &fragment); err != nil {
		return "", fmt.Errorf("render history refresh: %w", err)
	}
	return fragment.String(), nil
}

func chatHistoryCount(ctx context.Context, database *sql.DB) (int, error) {
	var count int
	if err := database.QueryRowContext(ctx, `SELECT COUNT(*) FROM chats WHERE user_id = ? AND EXISTS (
		SELECT 1 FROM messages WHERE messages.chat_id = chats.id
	)`, kritui_db.UserID(ctx)).Scan(&count); err != nil {
		return 0, fmt.Errorf("count chat history: %w", err)
	}
	return count, nil
}

func renderPageError(w http.ResponseWriter, r *http.Request, status int, message string) {
	var page bytes.Buffer
	if err := templates.PageError(message).Render(r.Context(), &page); err != nil {
		log.Printf("render page error: %v", err)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(page.Bytes())
}

func promptAppendsFromForm(r *http.Request) ([]kritui_db.PromptAppend, error) {
	defaultIDs := make([]string, 0, len(r.Form["default_append"]))
	defaults := make(map[string]struct{}, len(r.Form["default_append"]))
	for _, id := range r.Form["default_append"] {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		if err := kritui_db.ValidatePromptAppendID(id); err != nil {
			return nil, err
		}
		if _, ok := defaults[id]; ok {
			continue
		}
		defaults[id] = struct{}{}
		defaultIDs = append(defaultIDs, id)
	}

	ids := r.Form["append_id"]
	values := make([]kritui_db.PromptAppend, 0, len(ids))
	seen := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" {
			return nil, fmt.Errorf("prompt append ID is required")
		}
		if err := kritui_db.ValidatePromptAppendID(id); err != nil {
			return nil, err
		}
		if _, ok := seen[id]; ok {
			return nil, fmt.Errorf("prompt append %q is duplicated", id)
		}
		seen[id] = struct{}{}
		_, enabledByDefault := defaults[id]
		values = append(values, kritui_db.PromptAppend{
			ID:               id,
			Name:             r.FormValue("append_name_" + id),
			Text:             r.FormValue("append_text_" + id),
			EnabledByDefault: enabledByDefault,
		})
	}
	for _, id := range defaultIDs {
		if _, ok := seen[id]; !ok {
			return values, fmt.Errorf("unknown default prompt append %q", id)
		}
	}
	return values, nil
}

func newPromptAppendID() (string, error) {
	var value [8]byte
	if _, err := rand.Read(value[:]); err != nil {
		return "", err
	}
	return "append-" + hex.EncodeToString(value[:]), nil
}

func mcpServersFromForm(r *http.Request, stored []kritui_db.MCPServer) ([]kritui_db.MCPServerUpdate, error) {
	storedByID := make(map[string]kritui_db.MCPServer, len(stored))
	for _, server := range stored {
		storedByID[server.ID] = server
	}
	clearIDs := make(map[string]struct{}, len(r.Form["clear_mcp_authorization"]))
	for _, id := range r.Form["clear_mcp_authorization"] {
		id = strings.TrimSpace(id)
		if err := kritui_db.ValidateMCPServerID(id); err != nil {
			return nil, err
		}
		clearIDs[id] = struct{}{}
	}

	ids := r.Form["mcp_id"]
	updates := make([]kritui_db.MCPServerUpdate, 0, len(ids))
	seen := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if err := kritui_db.ValidateMCPServerID(id); err != nil {
			return updates, err
		}
		if _, ok := seen[id]; ok {
			return updates, fmt.Errorf("MCP server %q is duplicated", id)
		}
		seen[id] = struct{}{}
		server := kritui_db.MCPServer{
			ID:   id,
			Name: r.FormValue("mcp_name_" + id),
			URL:  r.FormValue("mcp_url_" + id),
		}
		if previous, ok := storedByID[id]; ok {
			server.AuthorizationConfigured = previous.AuthorizationConfigured
		}
		value := strings.TrimSpace(r.FormValue("mcp_authorization_" + id))
		_, clear := clearIDs[id]
		update := kritui_db.MCPServerUpdate{Server: server}
		switch {
		case clear && value != "":
			updates = append(updates, update)
			return updates, fmt.Errorf("choose replacing or clearing authorization token for %q, not both", server.Name)
		case clear:
			update.AuthorizationChange = kritui_db.MCPClearAuthorization
		case value != "":
			update.AuthorizationChange = kritui_db.MCPReplaceAuthorization
			update.AuthorizationValue = value
			update.Server.AuthorizationConfigured = true
		}
		updates = append(updates, update)
	}
	for id := range clearIDs {
		if _, ok := seen[id]; !ok {
			return updates, fmt.Errorf("unknown MCP server authorization clear %q", id)
		}
	}
	return updates, nil
}

func mcpServersFromUpdates(updates []kritui_db.MCPServerUpdate) []kritui_db.MCPServer {
	servers := make([]kritui_db.MCPServer, 0, len(updates))
	for _, update := range updates {
		servers = append(servers, update.Server)
	}
	return servers
}

func mcpAuthorizationClearIDs(updates []kritui_db.MCPServerUpdate) []string {
	ids := make([]string, 0, len(updates))
	for _, update := range updates {
		if update.AuthorizationChange == kritui_db.MCPClearAuthorization {
			ids = append(ids, update.Server.ID)
		}
	}
	return ids
}

func mcpServersAfterSave(updates []kritui_db.MCPServerUpdate) []kritui_db.MCPServer {
	servers := make([]kritui_db.MCPServer, 0, len(updates))
	for _, update := range updates {
		server := update.Server
		switch update.AuthorizationChange {
		case kritui_db.MCPClearAuthorization:
			server.AuthorizationConfigured = false
		case kritui_db.MCPReplaceAuthorization:
			server.AuthorizationConfigured = true
		}
		servers = append(servers, server)
	}
	return servers
}

func newMCPServerID() (string, error) {
	var value [8]byte
	if _, err := rand.Read(value[:]); err != nil {
		return "", err
	}
	return "mcp-" + hex.EncodeToString(value[:]), nil
}

func gitHostsFromForm(r *http.Request, stored []kritui_db.GitHost) ([]kritui_db.GitHostUpdate, error) {
	storedByID := make(map[string]kritui_db.GitHost, len(stored))
	for _, host := range stored {
		storedByID[host.ID] = host
	}
	clearIDs := make(map[string]struct{}, len(r.Form["clear_git_token"]))
	for _, id := range r.Form["clear_git_token"] {
		id = strings.TrimSpace(id)
		if err := kritui_db.ValidateGitHostID(id); err != nil {
			return nil, err
		}
		clearIDs[id] = struct{}{}
	}

	ids := r.Form["git_host_id"]
	updates := make([]kritui_db.GitHostUpdate, 0, len(ids))
	seen := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if err := kritui_db.ValidateGitHostID(id); err != nil {
			return updates, err
		}
		if _, ok := seen[id]; ok {
			return updates, fmt.Errorf("Git host %q is duplicated", id)
		}
		seen[id] = struct{}{}
		host := kritui_db.GitHost{
			ID:       id,
			Host:     r.FormValue("git_host_" + id),
			Username: r.FormValue("git_username_" + id),
		}
		if previous, ok := storedByID[id]; ok {
			host.TokenConfigured = previous.TokenConfigured
		}
		value := strings.TrimSpace(r.FormValue("git_token_" + id))
		_, clear := clearIDs[id]
		update := kritui_db.GitHostUpdate{Host: host}
		switch {
		case clear && value != "":
			updates = append(updates, update)
			return updates, fmt.Errorf("choose replacing or clearing token for %q, not both", host.Host)
		case clear:
			update.TokenChange = kritui_db.GitClearToken
		case value != "":
			update.TokenChange = kritui_db.GitReplaceToken
			update.TokenValue = value
			update.Host.TokenConfigured = true
		}
		updates = append(updates, update)
	}
	for id := range clearIDs {
		if _, ok := seen[id]; !ok {
			return updates, fmt.Errorf("unknown Git host token clear %q", id)
		}
	}
	return updates, nil
}

func gitHostsFromUpdates(updates []kritui_db.GitHostUpdate) []kritui_db.GitHost {
	hosts := make([]kritui_db.GitHost, 0, len(updates))
	for _, update := range updates {
		hosts = append(hosts, update.Host)
	}
	return hosts
}

func gitTokenClearIDs(updates []kritui_db.GitHostUpdate) []string {
	ids := make([]string, 0, len(updates))
	for _, update := range updates {
		if update.TokenChange == kritui_db.GitClearToken {
			ids = append(ids, update.Host.ID)
		}
	}
	return ids
}

func gitHostsAfterSave(updates []kritui_db.GitHostUpdate) []kritui_db.GitHost {
	hosts := make([]kritui_db.GitHost, 0, len(updates))
	for _, update := range updates {
		host := update.Host
		switch update.TokenChange {
		case kritui_db.GitClearToken:
			host.TokenConfigured = false
		case kritui_db.GitReplaceToken:
			host.TokenConfigured = true
		}
		hosts = append(hosts, host)
	}
	return hosts
}

func newGitHostID() (string, error) {
	var value [8]byte
	if _, err := rand.Read(value[:]); err != nil {
		return "", err
	}
	return "git-" + hex.EncodeToString(value[:]), nil
}

func renderGitHostEditor(w http.ResponseWriter, r *http.Request, status int, host kritui_db.GitHost) {
	var page bytes.Buffer
	if err := templates.GitHostEditor(host, false).Render(r.Context(), &page); err != nil {
		log.Printf("render Git host editor: %v", err)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(page.Bytes())
}

func renderSettingsPage(w http.ResponseWriter, r *http.Request, status int, data templates.SettingsPanelData, database *sql.DB) {
	data.Visible = true
	entries, err := loadProviderEntries(r.Context(), database)
	if err != nil {
		log.Printf("load providers for settings: %v", err)
	}
	defaultID := int64(0)
	if err == nil {
		defaultID = defaultProviderID(r.Context(), database, entries)
		data.SelectedProviderID = selectionProviderID(entries, data.SelectedProviderID, defaultID)
		data.TitleGenerationProviderID = selectionProviderID(entries, data.TitleGenerationProviderID, defaultID)
		if data.TitleGenerationModel == "" {
			data.TitleGenerationProviderID = 0
		}
		data.ImageGenerationProviderID = selectionProviderID(entries, data.ImageGenerationProviderID, defaultID)
		if data.ImageGenerationModel == "" {
			data.ImageGenerationProviderID = 0
		}
		catalog, catalogErr := buildModelCatalog(r.Context(), database, data.ChatID, data.SelectedProviderID, data.SelectedModel)
		if catalogErr != nil {
			log.Printf("build model catalog for settings: %v", catalogErr)
		} else {
			data.SelectedProviderID, data.SelectedModel = resolveDisabledModelSelection(&catalog, data.SelectedProviderID, data.SelectedModel)
			ensureCatalogOption(&catalog, catalog.Entries, data.SelectedProviderID, defaultID, data.SelectedModel)
			if data.TitleGenerationModel != "" {
				data.TitleGenerationProviderID, data.TitleGenerationModel = resolveDisabledModelSelection(&catalog, data.TitleGenerationProviderID, data.TitleGenerationModel)
				ensureCatalogOption(&catalog, catalog.Entries, data.TitleGenerationProviderID, defaultID, data.TitleGenerationModel)
			}
			if data.ImageGenerationModel != "" {
				data.ImageGenerationProviderID, data.ImageGenerationModel = resolveDisabledModelSelection(&catalog, data.ImageGenerationProviderID, data.ImageGenerationModel)
				ensureCatalogOption(&catalog, catalog.Entries, data.ImageGenerationProviderID, defaultID, data.ImageGenerationModel)
			}
			data.Providers = catalog.Providers
			models, names, providers, details, _ := modelCatalogData(catalog, data.SelectedProviderID, data.SelectedModel)
			data.Models = models
			data.ModelNames = names
			data.ModelProviders = providers
			data.ModelDetails = details
			data.ModelListFallback = catalog.Fallback
		}
	}
	if data.Models == nil {
		data.Models = []string{}
	}
	data.SelectedModelValue = modelSelectionValue(data.SelectedProviderID, data.SelectedModel)
	data.TitleGenerationModelValue = modelSelectionValue(data.TitleGenerationProviderID, data.TitleGenerationModel)
	data.ImageGenerationModelValue = modelSelectionValue(data.ImageGenerationProviderID, data.ImageGenerationModel)
	var page bytes.Buffer
	if err := templates.SettingsPage(data).Render(r.Context(), &page); err != nil {
		log.Printf("render settings: %v", err)
		return
	}
	if data.Saved && r.Header.Get("HX-Request") == "true" {
		if err := templates.ToolPicker(data.ToolNames, data.MCPServers, data.EnabledToolNames, true).Render(r.Context(), &page); err != nil {
			log.Printf("render tools: %v", err)
			return
		}
		if err := templates.AppendsPicker(data.PromptAppends, data.EnabledAppendIDs, true).Render(r.Context(), &page); err != nil {
			log.Printf("render prompt appends: %v", err)
			return
		}
		if err := renderChatModelPickers(r, database, &page, data.ChatID); err != nil {
			log.Printf("render chat model pickers: %v", err)
		}
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(page.Bytes())
}

func renderChatModelPickers(r *http.Request, database *sql.DB, page *bytes.Buffer, chatIDText string) error {
	chatID, ok := positiveID(chatIDText)
	if !ok {
		return nil
	}
	ctx := r.Context()
	providerID, model, err := kritui_db.GetChatModelSelection(ctx, database, chatID)
	if err != nil {
		return err
	}
	effort, err := kritui_db.GetChatReasoningEffort(ctx, database, chatID)
	if err != nil {
		return err
	}
	state, err := kritui_db.GetCompletionState(ctx, database, chatID)
	if err != nil {
		return err
	}
	if state.Pending {
		if state.Model != "" {
			providerID, model = state.ProviderID, state.Model
		}
		effort = state.ReasoningEffort
	}
	if model == "" {
		messages, err := kritui_db.DisplayMessages(ctx, database, chatID)
		if err != nil {
			return err
		}
		for index := len(messages) - 1; index >= 0; index-- {
			if messages[index].Role == "assistant" && strings.TrimSpace(messages[index].Model) != "" {
				model = messages[index].Model
				break
			}
		}
	}
	if model == "" {
		model, err = kritui_db.GetDefaultModel(ctx, database, os.Getenv("LLM_MODEL"))
		if err != nil {
			return err
		}
	}
	entries, err := loadProviderEntries(ctx, database)
	if err != nil {
		return err
	}
	defaultID := defaultProviderID(ctx, database, entries)
	providerID = selectionProviderID(entries, providerID, defaultID)
	catalog, err := buildModelCatalog(ctx, database, chatIDText, providerID, model)
	if err != nil {
		return err
	}
	providerID, model = resolveDisabledModelSelection(&catalog, providerID, model)
	models, names, providers, details, _ := modelCatalogData(catalog, providerID, model)
	if err := templates.ChatModelPicker(models, names, providers, details, catalog.Fallback, model, modelSelectionValue(providerID, model), true).Render(ctx, page); err != nil {
		return err
	}
	detail := catalog.Details[modelSelectionValue(providerID, model)]
	return templates.ThinkingPickerOutOfBand("chat", detail, effort).Render(ctx, page)
}

func toolResultElisionFromForm(r *http.Request) llm.ToolResultElisionConfig {
	config := llm.ToolResultElisionConfig{
		Mode: llm.ToolResultElisionMode(strings.TrimSpace(r.FormValue("tool_result_elision_mode"))),
	}
	if config.Mode == "" {
		config.Mode = llm.ToolResultElisionNone
	}
	switch config.Mode {
	case llm.ToolResultElisionLastUserTurns:
		config.UserTurns, _ = strconv.Atoi(strings.TrimSpace(r.FormValue("tool_result_elision_user_turns")))
	case llm.ToolResultElisionBudget:
		config.TokenBudget, _ = strconv.Atoi(strings.TrimSpace(r.FormValue("tool_result_elision_token_budget")))
	case llm.ToolResultElisionSummarize:
		config.SummaryModel = strings.TrimSpace(r.FormValue("tool_result_elision_summary_model"))
	}
	return config
}

func renderMCPServerEditor(w http.ResponseWriter, r *http.Request, status int, server kritui_db.MCPServer, prompt string) {
	var page bytes.Buffer
	if err := templates.MCPServerEditor(server, false, false, prompt).Render(r.Context(), &page); err != nil {
		log.Printf("render MCP server editor: %v", err)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(page.Bytes())
}

func renderHistoryLoadError(w http.ResponseWriter, r *http.Request, status int, message string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	if err := templates.HistoryLoadError(message).Render(r.Context(), w); err != nil {
		log.Printf("render history load error: %v", err)
	}
}

func renderHistoryMutationError(w http.ResponseWriter, r *http.Request, status int, message string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("HX-Retarget", "#history-error")
	w.Header().Set("HX-Reswap", "outerHTML")
	w.WriteHeader(status)
	if err := templates.HistoryError(message, false).Render(r.Context(), w); err != nil {
		log.Printf("render history mutation error: %v", err)
	}
}

func historyCursor(r *http.Request, beforeUpdatedAt string) (int64, bool, bool) {
	idValue := r.URL.Query().Get("before_id")
	pinnedValue := r.URL.Query().Get("before_pinned")
	if beforeUpdatedAt == "" {
		return 0, false, idValue == "" && pinnedValue == ""
	}
	id, ok := positiveID(idValue)
	if !ok {
		return 0, false, false
	}
	switch pinnedValue {
	case "0":
		return id, false, true
	case "1":
		return id, true, true
	default:
		return 0, false, false
	}
}

func historyPageLimit(r *http.Request) (int, bool) {
	value := r.URL.Query().Get("limit")
	if value == "" {
		return defaultHistoryPageSize, true
	}
	limit, err := strconv.Atoi(value)
	return limit, err == nil && limit > 0 && limit <= maxHistoryPageSize
}

func positiveID(value string) (int64, bool) {
	id, err := strconv.ParseInt(value, 10, 64)
	return id, err == nil && id > 0
}

// llmEnvironmentConfigured reports when both LLM environment values are set.
func llmEnvironmentConfigured() bool {
	return strings.TrimSpace(os.Getenv("LLM_KEY")) != "" && strings.TrimSpace(os.Getenv("LLM_ENDPOINT")) != ""
}

// effectiveLLMConfig loads stored LLM values with field-by-field environment overrides.
func effectiveLLMConfig(ctx context.Context, database *sql.DB) (kritui_db.LLMConfig, error) {
	config, err := kritui_db.GetLLMConfig(ctx, database)
	if err != nil {
		return kritui_db.LLMConfig{}, err
	}
	if endpoint := strings.TrimSpace(os.Getenv("LLM_ENDPOINT")); endpoint != "" {
		config.Endpoint = endpoint
	}
	if apiKey := strings.TrimSpace(os.Getenv("LLM_KEY")); apiKey != "" {
		config.APIKey = apiKey
	}
	return config, nil
}

func availableModels(r *http.Request, database *sql.DB, selected string) ([]string, string, bool) {
	selected = strings.TrimSpace(selected)
	sessionID := ""
	if id, ok := positiveID(r.URL.Query().Get("chat")); ok {
		sessionID = strconv.FormatInt(id, 10)
	}
	config, err := effectiveLLMConfig(r.Context(), database)
	if err != nil {
		log.Printf("get LLM config: %v", err)
		return selectedModelList(selected), selected, false
	}
	client, err := llm.New(config.APIKey, selected, config.Endpoint, llm.ClientOptions{SessionID: sessionID})
	if err != nil {
		log.Printf("configure model list: %v", err)
		fallback, _, ok := catalogModelsForSelection(config.Endpoint, selected)
		if ok {
			log.Printf("configure model list: using models.dev fallback (%d models)", len(fallback))
			return fallback, selected, true
		}
		return selectedModelList(selected), selected, false
	}

	models, err := client.Models(r.Context())
	if err == nil && len(models) > 0 {
		return mergeSelectedModel(models, selected), selected, false
	}
	if err != nil {
		log.Printf("get models: %v", err)
	} else {
		log.Printf("get models: provider returned no models")
	}
	fallback, _, ok := catalogModelsForSelection(config.Endpoint, selected)
	if ok {
		log.Printf("get models: using models.dev fallback (%d models)", len(fallback))
		return fallback, selected, true
	}
	return selectedModelList(selected), selected, false
}

func catalogModelsForSelection(endpoint, selected string) ([]string, string, bool) {
	if modelsDevService == nil {
		return selectedModelList(selected), selected, false
	}
	models, ok := modelsDevService.Models(endpoint)
	if !ok || len(models) == 0 {
		return selectedModelList(selected), selected, false
	}
	return mergeSelectedModel(models, selected), selected, true
}

func selectedModelList(selected string) []string {
	if selected == "" {
		return nil
	}
	return []string{selected}
}

func mergeSelectedModel(models []string, selected string) []string {
	if selected == "" || slices.Contains(models, selected) {
		return models
	}
	return append([]string{selected}, models...)
}
