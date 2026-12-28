package app

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"log"
	"net/http"
	"os"
	"strconv"

	kritui_db "seesharpsi/kritui/db"
	"seesharpsi/kritui/llm"
	"seesharpsi/kritui/templ"
	"seesharpsi/kritui/tools"
)

type promptAdmission struct {
	requestID string
	model     string
	tools     []string
	startedAt int64
	request   messageRequest
	tracker   *toolCallTracker
	messages  []llm.Message
	inbox     []kritui_db.InboxItem
}

var errCompletionStopping = errors.New("completion is stopping")

func admitPrompt(ctx context.Context, database *sql.DB, registry *tools.Registry, request messageRequest, store *toolCallStore, content string, attachments []llm.UserAttachment, appendIDs []string, autoAppendText, submissionID, delivery string) (promptAdmission, error) {
	store.workMu.Lock()
	defer store.workMu.Unlock()
	if active, ok := store.activeForUser(kritui_db.UserID(ctx), request.chatID); ok {
		if tracker, ok := store.getForUser(kritui_db.UserID(ctx), active.requestID); ok && tracker.isStopping() {
			return promptAdmission{}, errCompletionStopping
		}
	}
	if submissionID == "" {
		var token [16]byte
		if _, err := rand.Read(token[:]); err != nil {
			return promptAdmission{}, err
		}
		submissionID = hex.EncodeToString(token[:])
	}
	tx, err := database.BeginTx(ctx, nil)
	if err != nil {
		return promptAdmission{}, err
	}
	defer tx.Rollback()
	if err := validateMessageMCPTools(ctx, tx, request.toolNames); err != nil {
		return promptAdmission{}, err
	}
	appends, appendTexts, err := selectMessageAppends(ctx, tx, content, appendIDs, request.toolNames)
	if err != nil {
		return promptAdmission{}, err
	}
	appendTexts = appendPromptAppendText(appendTexts, autoAppendText)
	if oversized := appendPromptText(content, appendTexts); int64(len([]byte(oversized))) > maxMessageBodyBytes {
		return promptAdmission{}, errPromptAppendTooLarge
	}
	item, err := kritui_db.EnqueuePrompt(ctx, tx, request.chatID, kritui_db.InboxItem{
		SubmissionID: submissionID, Delivery: delivery, Model: request.model, ProviderID: request.providerID, ReasoningEffort: request.reasoningEffort,
		Tools: request.toolNames, AppendIDs: kritui_db.PromptAppendIDs(appends),
		Message: llm.Message{Role: "user", Content: content, Attachments: attachments, PromptAppendTexts: appendTexts},
	})
	if err != nil {
		return promptAdmission{}, err
	}
	if err := kritui_db.SetChatModelSelection(ctx, tx, request.chatID, request.providerID, request.model); err != nil {
		return promptAdmission{}, err
	}
	if err := tx.Commit(); err != nil {
		return promptAdmission{}, err
	}
	items, err := kritui_db.GetInbox(ctx, database, request.chatID)
	if err != nil {
		return promptAdmission{}, err
	}
	admission := promptAdmission{inbox: items}
	if active, ok := store.activeForUser(kritui_db.UserID(ctx), request.chatID); ok {
		if tracker, exists := store.getForUser(kritui_db.UserID(ctx), active.requestID); exists {
			messages, err := kritui_db.GetMessages(ctx, database, request.chatID)
			if err != nil {
				return promptAdmission{}, err
			}
			tracker.present(renderCompletionFragment(ctx, templates.ActiveCompletionResult(request.chat, messages, items,
				latestCompactionForDisplay(ctx, database, request.chatID))))
		}
		return admission, nil
	}
	if item.Status != "pending" {
		return admission, nil
	}
	snapshot, err := kritui_db.GetMessageSnapshot(ctx, database, request.chatID)
	if err != nil {
		return promptAdmission{}, err
	}
	state, err := kritui_db.GetCompletionState(ctx, database, request.chatID)
	if err != nil {
		return promptAdmission{}, err
	}
	if state.Pending {
		request.model, request.toolNames = state.Model, state.Tools
		request.providerID, request.reasoningEffort = state.ProviderID, state.ReasoningEffort
	} else if state.Stopped || len(snapshot.Messages) == 0 || snapshot.Messages[len(snapshot.Messages)-1].Role != "user" {
		state = nextInboxState(items)
		checkpoint, err := kritui_db.CheckpointCompletionWithState(ctx, database, request.chatID, snapshot, nil, "input", state)
		if err != nil {
			return promptAdmission{}, err
		}
		snapshot = checkpoint.Snapshot
		if len(checkpoint.Delivered) > 0 {
			first := checkpoint.Delivered[0]
			request.model, request.toolNames = first.Model, first.Tools
			request.providerID, request.reasoningEffort = first.ProviderID, first.ReasoningEffort
			if err := kritui_db.UpsertChat(ctx, database, request.chatID, normalizeChatTitle(first.Message.Content), first.Tools, first.AppendIDs); err != nil {
				return promptAdmission{}, err
			}
		}
	}
	if err := kritui_db.SetChatReasoningEffort(ctx, database, request.chatID, request.reasoningEffort); err != nil {
		return promptAdmission{}, err
	}
	// A pending turn can still have a recovery journal. The worker consumes it
	// before replacing the completion state.
	if !state.Pending {
		if err := kritui_db.SetCompletionState(ctx, database, request.chatID, kritui_db.CompletionState{Pending: true, Model: request.model, ProviderID: request.providerID, Tools: request.toolNames, ReasoningEffort: request.reasoningEffort}); err != nil {
			return promptAdmission{}, err
		}
	}
	admission.inbox, err = kritui_db.GetInbox(ctx, database, request.chatID)
	if err != nil {
		return promptAdmission{}, err
	}
	effectiveRegistry, err := accountToolRegistry(ctx, database, registry, request.chatID)
	if err != nil {
		return promptAdmission{}, err
	}
	preparedRequest, err := requestForInbox(effectiveRegistry, request.chatID, request.model, request.providerID, request.toolNames, request.reasoningEffort)
	if err != nil {
		return promptAdmission{}, err
	}
	id, err := store.createForUser(kritui_db.UserID(ctx), request.chatID, request.model, request.toolNames)
	if err != nil {
		return promptAdmission{}, err
	}
	tracker, claimed := store.claimForUser(kritui_db.UserID(ctx), id, request.chatID, request.model, request.toolNames)
	if !claimed {
		store.delete(id)
		return promptAdmission{}, errChatCompletionActive
	}
	admission.requestID, admission.model, admission.tools, admission.request, admission.tracker = id, request.model, request.toolNames, preparedRequest, tracker
	if active, ok := store.activeForUser(kritui_db.UserID(ctx), request.chatID); ok {
		admission.startedAt = active.startedAt
	}
	admission.messages = snapshot.Messages
	return admission, nil
}

func completionStopHandler(database *sql.DB, store *toolCallStore) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		chatID, ok := positiveID(r.PathValue("chat"))
		if !ok {
			http.NotFound(w, r)
			return
		}
		if !parseMessageForm(w, r, maxRetryBodyBytes) {
			return
		}
		defer removeMultipartForm(r)
		requestID := r.FormValue("request")
		store.workMu.Lock()
		defer store.workMu.Unlock()
		ctx := r.Context()
		owned, err := requireOwnedChat(ctx, database, chatID)
		if err != nil {
			log.Printf("check stop completion ownership: %v", err)
			http.Error(w, "Failed to check chat.", http.StatusInternalServerError)
			return
		}
		if !owned {
			http.NotFound(w, r)
			return
		}
		owner := kritui_db.UserID(ctx)
		active, ok := store.activeForUser(owner, chatID)
		tracker, found := store.getForUser(owner, requestID)
		if !ok || !found || active.requestID != requestID || tracker.isStopping() {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		state, err := kritui_db.GetCompletionState(ctx, database, chatID)
		if err == nil && state.Pending {
			state.Pending, state.Stopped = false, true
			err = kritui_db.SetCompletionState(ctx, database, chatID, state)
			if err == nil {
				tracker.stop()
			}
		}
		if err != nil {
			log.Printf("stop completion for chat %d: %v", chatID, err)
			http.Error(w, "Failed to stop completion.", http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

func requestForInbox(registry *tools.Registry, chatID int64, model string, providerID int64, names []string, effort string) (messageRequest, error) {
	var builtins, remote []string
	availableNames := make([]string, 0, len(names))
	for _, name := range names {
		if name == tools.ImageGenerationToolName && (registry == nil || !registry.HasCapability(name)) {
			continue
		}
		if _, ok := kritui_db.ParseMCPServerCapability(name); ok {
			remote = append(remote, name)
		} else {
			builtins = append(builtins, name)
		}
		availableNames = append(availableNames, name)
	}
	selected, err := registry.Select(builtins...)
	if err != nil {
		return messageRequest{}, err
	}
	return messageRequest{chat: strconv.FormatInt(chatID, 10), chatID: chatID, model: model, providerID: providerID, reasoningEffort: effort, toolNames: availableNames, selected: selected, mcpTools: remote}, nil
}

// runMessageCompletion owns an entire busy period. Follow-up turns start here,
// independently of SSE subscribers or the browser that submitted them.
func runMessageCompletion(ctx context.Context, database *sql.DB, registry *tools.Registry, request messageRequest, requestID string, tracker *toolCallTracker, store *toolCallStore, logger *log.Logger, timezone string) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	tracker.setCancel(cancel)
	settled := false
	terminal := ""
	defer func() {
		if recovered := recover(); recovered != nil {
			log.Printf("completion %s: complete message panic: %v", requestID, recovered)
			terminal = completionFailure(ctx, database, request, requestID, "The server encountered an unexpected error while completing this message. Check the server logs and retry the completion.")
		}
		if !settled {
			store.workMu.Lock()
			defer store.workMu.Unlock()
			renderCtx := context.WithoutCancel(ctx)
			if tracker.isStopping() {
				terminal = renderCompletionFragment(renderCtx, templates.CompletionStopped())
			}
			messages, _ := kritui_db.GetMessages(renderCtx, database, request.chatID)
			inbox, _ := kritui_db.GetInbox(renderCtx, database, request.chatID)
			store.finish(requestID, renderCompletionFragment(renderCtx, templates.CompletionResult(request.chat, messages, inbox,
				latestCompactionForDisplay(renderCtx, database, request.chatID)))+terminal)
		}
	}()
	store.workMu.Lock()
	err := ctx.Err()
	if err == nil {
		err = kritui_db.RecoverToolProgress(ctx, database, request.chatID)
	}
	if err == nil {
		err = kritui_db.SetCompletionState(ctx, database, request.chatID, kritui_db.CompletionState{Pending: true, Model: request.model, ProviderID: request.providerID, Tools: request.toolNames, ReasoningEffort: request.reasoningEffort})
	}
	store.workMu.Unlock()
	if err != nil {
		log.Printf("completion %s: prepare worker: %v", requestID, err)
		terminal = completionFailure(ctx, database, request, requestID, "Failed to prepare completion.")
		return
	}
	for {
		var succeeded bool
		var snapshot kritui_db.MessageSnapshot
		terminal, succeeded = runMessageCompletionTurn(ctx, database, request, requestID, tracker, store, logger, timezone, &snapshot)
		if !succeeded {
			return
		}
		store.workMu.Lock()
		if ctx.Err() != nil {
			store.workMu.Unlock()
			return
		}
		// Compare against the exact boundary this worker produced. The
		// transaction still verifies the digest before admitting queued input.
		next, err := kritui_db.CheckpointCompletionWithState(ctx, database, request.chatID, snapshot, nil, "input", kritui_db.CompletionState{Model: request.model, ProviderID: request.providerID, Tools: request.toolNames, ReasoningEffort: request.reasoningEffort})
		if err != nil {
			store.workMu.Unlock()
			terminal = completionFailure(ctx, database, request, requestID, "Failed to advance prompt inbox.")
			return
		}
		if len(next.Delivered) == 0 {
			err = kritui_db.SetCompletionState(ctx, database, request.chatID, kritui_db.CompletionState{Pending: false, Model: request.model, ProviderID: request.providerID, Tools: request.toolNames, ReasoningEffort: request.reasoningEffort})
			if err == nil {
				store.finish(requestID, renderCompletionFragment(ctx, templates.CompletionResult(request.chat, next.Snapshot.Messages, nil,
					latestCompactionForDisplay(ctx, database, request.chatID))))
				settled = true
			}
			store.workMu.Unlock()
			if err != nil {
				terminal = completionFailure(ctx, database, request, requestID, "Failed to finish completion.")
			}
			return
		}
		item := next.Delivered[0]
		if item.Delivery == "queue" {
			var nextRequest messageRequest
			queueRegistry, registryErr := accountToolRegistry(ctx, database, registry, request.chatID)
			if registryErr != nil {
				err = registryErr
			} else {
				nextRequest, err = requestForInbox(queueRegistry, request.chatID, item.Model, item.ProviderID, item.Tools, item.ReasoningEffort)
			}
			if err == nil {
				request = nextRequest
			}
		}
		if err == nil {
			err = kritui_db.SetCompletionState(ctx, database, request.chatID, kritui_db.CompletionState{Pending: true, Model: request.model, ProviderID: request.providerID, Tools: request.toolNames, ReasoningEffort: request.reasoningEffort})
		}
		if err == nil {
			store.setOptions(requestID, request.model, request.toolNames)
			inbox, inboxErr := kritui_db.GetInbox(ctx, database, request.chatID)
			err = inboxErr
			if err == nil {
				tracker.presentCheckpoint(ctx, request.chat, next.Snapshot.Messages, inbox,
					latestCompactionForDisplay(ctx, database, request.chatID))
			}
		}
		store.workMu.Unlock()
		if err != nil {
			terminal = completionFailure(ctx, database, request, requestID, "Failed to configure queued prompt.")
			return
		}
	}
}

func inboxMutationHandler(database *sql.DB, registry *tools.Registry, store *toolCallStore, logger *log.Logger) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		chatID, ok := positiveID(r.PathValue("chat"))
		inputID, inputOK := positiveID(r.PathValue("input"))
		if !ok || !inputOK {
			renderInboxMutationError(w, r, http.StatusBadRequest, "A valid chat and pending prompt are required.")
			return
		}
		if err := parseLimitedForm(w, r, maxRetryBodyBytes); err != nil {
			renderInboxMutationError(w, r, http.StatusBadRequest, "Invalid pending prompt request.")
			return
		}
		store.workMu.Lock()
		defer store.workMu.Unlock()
		var err error
		if r.Method == http.MethodDelete {
			err = kritui_db.CancelInboxPrompt(r.Context(), database, chatID, inputID)
		} else {
			delivery := r.FormValue("delivery")
			if delivery != "steer" && delivery != "queue" {
				renderInboxMutationError(w, r, http.StatusBadRequest, "Prompt delivery must be steer or queue.")
				return
			}
			err = kritui_db.SetInboxDelivery(r.Context(), database, chatID, inputID, delivery)
		}
		if err != nil {
			status := http.StatusInternalServerError
			if errors.Is(err, kritui_db.ErrChatNotFound) {
				status = http.StatusNotFound
			}
			if errors.Is(err, kritui_db.ErrInboxConflict) {
				status = http.StatusConflict
			}
			renderInboxMutationError(w, r, status, "Pending prompt is no longer available.")
			if errors.Is(err, kritui_db.ErrInboxConflict) {
				if items, loadErr := kritui_db.GetInbox(r.Context(), database, chatID); loadErr == nil {
					_ = templates.InboxCheckpoint(strconv.FormatInt(chatID, 10), items).Render(r.Context(), w)
				}
			}
			return
		}
		items, err := kritui_db.GetInbox(r.Context(), database, chatID)
		if err != nil {
			renderInboxMutationError(w, r, http.StatusInternalServerError, "Failed to load pending prompts.")
			return
		}
		active, running := store.activeForUser(kritui_db.UserID(r.Context()), chatID)
		if !running && r.Method == http.MethodPatch && r.FormValue("delivery") == "steer" {
			resumed, err := startInboxLocked(r.Context(), database, registry, store, logger, chatID, r.FormValue("client_timezone"))
			if err != nil {
				renderInboxMutationError(w, r, http.StatusConflict, "Failed to resume pending input.")
				return
			}
			items, _ = kritui_db.GetInbox(r.Context(), database, chatID)
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Header().Set("HX-Retarget", "#messages")
			w.Header().Set("HX-Reswap", "beforeend")
			_ = templates.ClearCompletionErrors().Render(r.Context(), w)
			compaction := latestCompactionForDisplay(r.Context(), database, chatID)
			_ = templates.ActiveCompletionResult(resumed.request.chat, resumed.snapshot.Messages, items, compaction).Render(r.Context(), w)
			_ = templates.CompletionWithHistoryStarted(resumed.request.chat, resumed.requestID, resumed.request.model, resumed.request.toolNames, false, resumed.startedAt, resumed.snapshot.Messages, compaction).Render(r.Context(), w)
			return
		}
		if running {
			if tracker, exists := store.getForUser(kritui_db.UserID(r.Context()), active.requestID); exists {
				messages, err := kritui_db.GetMessages(r.Context(), database, chatID)
				if err == nil {
					tracker.present(renderCompletionFragment(r.Context(), templates.ActiveCompletionResult(strconv.FormatInt(chatID, 10), messages, items,
						latestCompactionForDisplay(r.Context(), database, chatID))))
				}
			}
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_ = templates.PromptInbox(strconv.FormatInt(chatID, 10), items).Render(r.Context(), w)
	}
}

func renderInboxMutationError(w http.ResponseWriter, r *http.Request, status int, message string) {
	// Inbox controls replace their own panel on success. Error fragments belong
	// in the transcript so a failed mutation cannot remove the SSE update target.
	w.Header().Set("HX-Retarget", "#messages")
	w.Header().Set("HX-Reswap", "beforeend")
	renderMessageError(w, r, status, message)
}

func inboxResumeHandler(database *sql.DB, registry *tools.Registry, store *toolCallStore, logger *log.Logger) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		chatID, ok := positiveID(r.PathValue("chat"))
		if !ok {
			renderMessageError(w, r, http.StatusBadRequest, "A valid chat is required.")
			return
		}
		if !parseMessageForm(w, r, maxRetryBodyBytes) {
			return
		}
		store.workMu.Lock()
		defer store.workMu.Unlock()
		owned, err := requireOwnedChat(r.Context(), database, chatID)
		if err != nil || !owned {
			renderMessageError(w, r, http.StatusNotFound, "Chat not found.")
			return
		}
		if _, active := store.activeForUser(kritui_db.UserID(r.Context()), chatID); active {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		resumed, err := startInboxLocked(r.Context(), database, registry, store, logger, chatID, r.FormValue("client_timezone"))
		if err != nil {
			log.Printf("resume prompt inbox: %v", err)
			renderMessageError(w, r, http.StatusConflict, "No prompt is available to resume.")
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		items, _ := kritui_db.GetInbox(r.Context(), database, chatID)
		_ = templates.ClearCompletionErrors().Render(r.Context(), w)
		compaction := latestCompactionForDisplay(r.Context(), database, chatID)
		_ = templates.ActiveCompletionResult(resumed.request.chat, resumed.snapshot.Messages, items, compaction).Render(r.Context(), w)
		_ = templates.CompletionWithHistoryStarted(resumed.request.chat, resumed.requestID, resumed.request.model, resumed.request.toolNames, false, resumed.startedAt, resumed.snapshot.Messages, compaction).Render(r.Context(), w)
	}
}

type resumedPrompt struct {
	request   messageRequest
	requestID string
	startedAt int64
	snapshot  kritui_db.MessageSnapshot
}

// startInboxLocked starts parked work while the caller owns workMu.
func startInboxLocked(ctx context.Context, database *sql.DB, registry *tools.Registry, store *toolCallStore, logger *log.Logger, chatID int64, timezone string) (resumedPrompt, error) {
	state, err := kritui_db.GetCompletionState(ctx, database, chatID)
	if err != nil {
		return resumedPrompt{}, err
	}
	snapshot, err := kritui_db.GetMessageSnapshot(ctx, database, chatID)
	if err != nil {
		return resumedPrompt{}, err
	}
	if !state.Pending {
		if !state.Stopped && len(snapshot.Messages) > 0 && snapshot.Messages[len(snapshot.Messages)-1].Role == "user" {
			state.Model, err = kritui_db.GetDefaultModel(ctx, database, os.Getenv("LLM_MODEL"))
			if err == nil {
				state.Tools, err = kritui_db.GetChatTools(ctx, database, chatID)
			}
			if err == nil {
				state.ReasoningEffort, err = kritui_db.GetChatReasoningEffort(ctx, database, chatID)
			}
			if err != nil {
				return resumedPrompt{}, err
			}
		} else {
			items, err := kritui_db.GetInbox(ctx, database, chatID)
			if err != nil {
				return resumedPrompt{}, err
			}
			state = nextInboxState(items)
			checkpoint, err := kritui_db.CheckpointCompletionWithState(ctx, database, chatID, snapshot, nil, "input", state)
			if err != nil {
				return resumedPrompt{}, err
			}
			if len(checkpoint.Delivered) == 0 {
				return resumedPrompt{}, kritui_db.ErrInboxConflict
			}
			snapshot = checkpoint.Snapshot
			state.Model, state.Tools = checkpoint.Delivered[0].Model, checkpoint.Delivered[0].Tools
			state.ProviderID = checkpoint.Delivered[0].ProviderID
			state.ReasoningEffort = checkpoint.Delivered[0].ReasoningEffort
		}
	}
	effectiveRegistry, err := accountToolRegistry(ctx, database, registry, chatID)
	if err != nil {
		return resumedPrompt{}, err
	}
	request, err := requestForInbox(effectiveRegistry, chatID, state.Model, state.ProviderID, state.Tools, state.ReasoningEffort)
	if err != nil {
		return resumedPrompt{}, err
	}
	if !state.Pending {
		state.Pending = true
		if err := kritui_db.SetCompletionState(ctx, database, chatID, state); err != nil {
			return resumedPrompt{}, err
		}
	}
	id, err := store.createForUser(kritui_db.UserID(ctx), chatID, request.model, request.toolNames)
	if err != nil {
		return resumedPrompt{}, err
	}
	tracker, claimed := store.claimForUser(kritui_db.UserID(ctx), id, chatID, request.model, request.toolNames)
	if !claimed {
		store.delete(id)
		return resumedPrompt{}, errChatCompletionActive
	}
	startedAt := int64(0)
	if active, ok := store.activeForUser(kritui_db.UserID(ctx), chatID); ok {
		startedAt = active.startedAt
	}
	completionContext := kritui_db.WithUser(context.WithoutCancel(ctx), kritui_db.UserID(ctx))
	go runMessageCompletion(completionContext, database, effectiveRegistry, request, id, tracker, store, logger, timezone)
	return resumedPrompt{request: request, requestID: id, startedAt: startedAt, snapshot: snapshot}, nil
}

func nextInboxState(items []kritui_db.InboxItem) kritui_db.CompletionState {
	if len(items) == 0 {
		return kritui_db.CompletionState{}
	}
	first := items[0]
	for _, item := range items {
		if item.Delivery == "steer" {
			first = item
			break
		}
	}
	return kritui_db.CompletionState{Pending: true, Model: first.Model, ProviderID: first.ProviderID, Tools: first.Tools, ReasoningEffort: first.ReasoningEffort}
}

func (s *toolCallStore) setOptions(id, model string, tools []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if entry, ok := s.entries[id]; ok {
		entry.model = model
		entry.tools = append([]string(nil), tools...)
	}
}
