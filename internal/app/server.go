package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/a-h/templ"

	"seesharpsi/kritui/commands"
	kritui_db "seesharpsi/kritui/db"
	"seesharpsi/kritui/llm"
	"seesharpsi/kritui/templ"
	"seesharpsi/kritui/tools"
	"seesharpsi/kritui/tools/git"

	_ "modernc.org/sqlite"
)

var staticFiles fs.FS
var schema string

const (
	serverReadHeaderTimeout = 5 * time.Second
	serverIdleTimeout       = 2 * time.Minute
	databaseBusyTimeout     = 5 * time.Second

	staticAssetCacheControl = "public, max-age=31536000, immutable"
)

// Run starts the application using the supplied static assets and database
// schema. The assets must contain the static/ paths served by the application.
// Run opens or creates data.db in the working directory, applies migrations,
// and then blocks while serving HTTP on :8080.
func Run(files fs.FS, schemaSQL string) error {
	key, err := storageEncryptionKeyFromEnvironment()
	if err != nil {
		return err
	}
	// Production never allows the compatibility plaintext fallback. Install the
	// one-way guard after key validation and before opening the database so a
	// lost request or worker context fails instead of writing plaintext.
	kritui_db.RequireStorageEncryption()
	storage, err := kritui_db.NewStorageCipher(key)
	clear(key)
	if err != nil {
		return fmt.Errorf("configure storage encryption: %w", err)
	}

	staticFiles = files
	schema = schemaSQL

	databaseExists := true
	if _, err := os.Stat("data.db"); errors.Is(err, os.ErrNotExist) {
		databaseExists = false
	} else if err != nil {
		return fmt.Errorf("check database: %w", err)
	}

	database, err := openDatabase("data.db")
	if err != nil {
		return err
	}
	defer database.Close()

	startupContext := context.Background()
	if err := ensureStorageEncryption(startupContext, database, storage, databaseExists); err != nil {
		return err
	}
	ownerContext := kritui_db.WithStorageCipher(
		kritui_db.WithUser(startupContext, kritui_db.LegacyOwnerID),
		storage,
	)
	if err := kritui_db.MigrateLegacyProviderConfig(ownerContext, database); err != nil {
		return fmt.Errorf("migrate legacy provider config: %w", err)
	}
	if err := kritui_db.EnsureDefaultModel(ownerContext, database, os.Getenv("LLM_MODEL")); err != nil {
		return fmt.Errorf("initialize settings: %w", err)
	}
	toolList := []tools.Tool{
		tools.NewWebFetchTool(),
		tools.NewWebSearchTool(os.Getenv("SEARXNG_URL")),
	}
	toolList = append(toolList, git.NewGitTools()...)
	toolRegistry, err := tools.NewRegistry(toolList...)
	if err != nil {
		return fmt.Errorf("register tools: %w", err)
	}
	commandRegistry, err := newCommandRegistry(database)
	if err != nil {
		return fmt.Errorf("register commands: %w", err)
	}
	var toolCallLogger *log.Logger
	switch value := os.Getenv("SHOW_TOOLCALLS"); value {
	case "", "false":
	case "true":
		toolCallLogger = log.Default()
	default:
		return fmt.Errorf("SHOW_TOOLCALLS must be true or false, got %q", value)
	}

	secureCookies, err := secureCookiesFromEnvironment()
	if err != nil {
		return fmt.Errorf("configure secure cookies: %w", err)
	}
	toolCalls := newToolCallStore()
	auth := newAuthService(database, secureCookies)
	configureModelsDev(startupContext, database)
	mux := newMux(database, toolRegistry, commandRegistry, toolCalls, toolCallLogger, auth)
	handler := withStorageEncryption(storage, mux)

	log.Println("listening on http://localhost:8080")
	server := newHTTPServer(handler)
	// SSE responses intentionally have no server-wide write deadline.
	return server.ListenAndServe()
}

// newMux registers every application route, the account routes, and wraps the
// whole application in session authentication and cross-origin request
// protection. The returned handler is the only production entrypoint.
func newMux(database *sql.DB, toolRegistry *tools.Registry, commandRegistry *commands.Registry, toolCalls *toolCallStore, toolCallLogger *log.Logger, auth *authService) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", healthHandler(database))
	mux.HandleFunc("GET /s/{token}", sharedResponseHandler(database))
	mux.HandleFunc("GET /{$}", homeHandler(database, toolRegistry, commandRegistry, toolCalls))
	mux.HandleFunc("GET /history", historyHandler(database, toolCalls))
	mux.HandleFunc("GET /history/activity", historyActivityHandler(toolCalls))
	mux.HandleFunc("GET /settings", settingsHandler(database, toolRegistry))
	mux.HandleFunc("GET /thinking", thinkingPickerHandler(database))
	mux.HandleFunc("POST /settings", settingsHandler(database, toolRegistry))
	mux.HandleFunc("DELETE /chats/{chat}", deleteChatHandler(database))
	mux.HandleFunc("PUT /chats/{chat}", renameChatHandler(database, toolCalls))
	mux.HandleFunc("PUT /chats/{chat}/pin", pinChatHandler(database, toolCalls))
	mux.HandleFunc("GET /chats/{chat}/summary", chatSummaryHandler(database))
	mux.HandleFunc("GET /chats/{chat}/state", chatStateHandler(database, toolCalls))
	mux.HandleFunc("POST /chats/{chat}/completion/stop", completionStopHandler(database, toolCalls))
	mux.HandleFunc("POST /chats/{chat}/title", chatTitleHandler(database, toolCalls))
	mux.HandleFunc("POST /messages", messageHandler(database, toolRegistry, commandRegistry, toolCalls, toolCallLogger))
	mux.HandleFunc("GET /chats/{chat}/earlier", earlierMessagesHandler(database))
	mux.HandleFunc("PUT /chats/{chat}/messages/{message}", messageEditHandler(database, toolRegistry, toolCalls, toolCallLogger))
	mux.HandleFunc("POST /chats/{chat}/messages/{message}/share", messageShareHandler(database))
	mux.HandleFunc("POST /chats/{chat}/messages/{message}/share/publish", messageSharePublishHandler(database))
	mux.HandleFunc("GET /chats/{chat}/messages/{message}/attachments/{position}", messageAttachmentHandler(database))
	mux.HandleFunc("GET /chats/{chat}/generated-images/{image}", generatedImageHandler(database))
	mux.HandleFunc("POST /messages/retry", messageRetryHandler(database, toolRegistry, toolCalls, toolCallLogger))
	mux.HandleFunc("POST /messages/complete", messageCompletionHandler(database, toolRegistry, toolCalls, toolCallLogger))
	mux.HandleFunc("GET /messages/tools", messageToolStreamHandler(toolCalls))
	mux.HandleFunc("PATCH /chats/{chat}/inbox/{input}", inboxMutationHandler(database, toolRegistry, toolCalls, toolCallLogger))
	mux.HandleFunc("DELETE /chats/{chat}/inbox/{input}", inboxMutationHandler(database, toolRegistry, toolCalls, toolCallLogger))
	mux.HandleFunc("POST /chats/{chat}/inbox/resume", inboxResumeHandler(database, toolRegistry, toolCalls, toolCallLogger))
	mux.Handle("GET /static/", staticHandler(staticFiles))
	mux.HandleFunc("GET /logo.png", logoHandler(staticFiles))
	mux.HandleFunc("GET /favicon.ico", faviconHandler(staticFiles))
	mux.HandleFunc("GET /sw.js", serviceWorkerHandler(staticFiles))
	auth.registerRoutes(mux)

	protected := auth.middleware(mux)
	return http.NewCrossOriginProtection().Handler(protected)
}

func newCommandRegistry(database *sql.DB) (*commands.Registry, error) {
	newCommand, err := commands.NewRedirectCommand("new", "Start a new chat", "/")
	if err != nil {
		return nil, err
	}
	undo, err := commands.NewMessageHistoryCommand("undo", "Undo the last message", func(ctx context.Context, chatID int64) (templ.Component, error) {
		result, err := kritui_db.UndoLatestTurn(ctx, database, chatID)
		switch {
		case errors.Is(err, kritui_db.ErrNothingToUndo):
			return nil, &commands.UserError{Status: http.StatusConflict, Message: "Nothing to undo."}
		case errors.Is(err, kritui_db.ErrChatNotFound):
			return nil, &commands.UserError{Status: http.StatusNotFound, Message: "Chat not found."}
		case err != nil:
			return nil, fmt.Errorf("undo current chat: %w", err)
		}
		invalidatePrecomputed(database, chatID)
		return templates.MessageHistoryResult(strconv.FormatInt(chatID, 10), result.Messages, result.Message.Content, latestCompactionForDisplay(ctx, database, chatID)), nil
	})
	if err != nil {
		return nil, err
	}
	redo, err := commands.NewMessageHistoryCommand("redo", "Redo the last undone message", func(ctx context.Context, chatID int64) (templ.Component, error) {
		messages, err := kritui_db.RedoLatestTurn(ctx, database, chatID)
		switch {
		case errors.Is(err, kritui_db.ErrNothingToRedo):
			return nil, &commands.UserError{Status: http.StatusConflict, Message: "Nothing to redo."}
		case errors.Is(err, kritui_db.ErrChatNotFound):
			return nil, &commands.UserError{Status: http.StatusNotFound, Message: "Chat not found."}
		case err != nil:
			return nil, fmt.Errorf("redo current chat: %w", err)
		}
		invalidatePrecomputed(database, chatID)
		return templates.MessageHistoryResult(strconv.FormatInt(chatID, 10), messages, "", latestCompactionForDisplay(ctx, database, chatID)), nil
	})
	if err != nil {
		return nil, err
	}
	compact, err := commands.NewMessageHistoryCommand("compact", "Summarize older context", func(ctx context.Context, chatID int64) (templ.Component, error) {
		_, err := manualCompaction(ctx, database, chatID)
		switch {
		case errors.Is(err, ErrCompactionInProgress):
			return nil, &commands.UserError{Status: http.StatusConflict, Message: "Wait for the current response to finish before compacting."}
		case errors.Is(err, ErrNothingToCompact):
			return nil, &commands.UserError{Status: http.StatusConflict, Message: "Nothing to compact yet."}
		case errors.Is(err, ErrCompactionUnavailable):
			return nil, &commands.UserError{Status: http.StatusBadRequest, Message: "Configure a model provider before compacting."}
		case errors.Is(err, kritui_db.ErrChatNotFound):
			return nil, &commands.UserError{Status: http.StatusNotFound, Message: "Chat not found."}
		case err != nil:
			return nil, fmt.Errorf("compact current chat: %w", err)
		}
		messages, err := kritui_db.GetMessages(ctx, database, chatID)
		if err != nil {
			return nil, fmt.Errorf("load compacted chat: %w", err)
		}
		return templates.CompactionResult(strconv.FormatInt(chatID, 10), messages, latestCompactionForDisplay(ctx, database, chatID)), nil
	})
	if err != nil {
		return nil, err
	}
	history, err := commands.NewPanelCommand("history", "Open chat history", "history-page")
	if err != nil {
		return nil, err
	}
	settings, err := commands.NewPanelCommand("settings", "Open settings", "settings-page")
	if err != nil {
		return nil, err
	}
	rename, err := commands.NewRenameCommand(func(ctx context.Context, chatID int64, title string) error {
		title = normalizeChatTitle(title)
		if title == "" {
			return &commands.UserError{Status: http.StatusBadRequest, Message: "Usage: /rename <title>."}
		}
		err := kritui_db.RenameChat(ctx, database, chatID, title)
		switch {
		case errors.Is(err, kritui_db.ErrChatNotFound):
			return &commands.UserError{Status: http.StatusNotFound, Message: "Chat not found."}
		case err != nil:
			return fmt.Errorf("rename current chat: %w", err)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return commands.NewRegistry(newCommand, undo, redo, compact, history, settings, rename)
}

func openDatabase(path string) (*sql.DB, error) {
	parameters := url.Values{}
	parameters.Add("_pragma", "foreign_keys(1)")
	parameters.Add("_pragma", fmt.Sprintf("busy_timeout(%d)", databaseBusyTimeout.Milliseconds()))
	parameters.Add("_pragma", "journal_mode(DELETE)")
	parameters.Add("_pragma", "secure_delete(1)")
	parameters.Add("_pragma", "temp_store(MEMORY)")
	dataSourceName := (&url.URL{Scheme: "file", Opaque: path, RawQuery: parameters.Encode()}).String()
	database, err := sql.Open("sqlite", dataSourceName)
	if err != nil {
		return nil, err
	}
	// One rollback-journal connection serializes in-process writes.
	database.SetMaxOpenConns(1)
	database.SetMaxIdleConns(1)
	return database, nil
}

func newHTTPServer(handler http.Handler) *http.Server {
	return &http.Server{
		Addr:              ":8080",
		Handler:           handler,
		ReadHeaderTimeout: serverReadHeaderTimeout,
		IdleTimeout:       serverIdleTimeout,
	}
}

func staticHandler(files fs.FS) http.Handler {
	fileServer := http.FileServer(http.FS(files))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", staticAssetCacheControl)
		if unversioned, ok := unversionedStaticPath(r.URL.Path); ok {
			request := r.Clone(r.Context())
			request.URL.Path = unversioned
			fileServer.ServeHTTP(w, request)
			return
		}
		fileServer.ServeHTTP(w, r)
	})
}

// unversionedStaticPath removes the /static/v<digits>/ prefix from a versioned
// asset path so proxies that ignore query strings cannot serve stale files.
func unversionedStaticPath(path string) (string, bool) {
	rest, ok := strings.CutPrefix(path, "/static/v")
	if !ok {
		return "", false
	}
	slash := strings.IndexByte(rest, '/')
	if slash <= 0 {
		return "", false
	}
	for _, char := range rest[:slash] {
		if char < '0' || char > '9' {
			return "", false
		}
	}
	return "/static/" + rest[slash+1:], true
}

func faviconHandler(files fs.FS) http.HandlerFunc {
	icon, err := fs.ReadFile(files, "static/favicon.ico")
	if err != nil {
		panic("embedded favicon missing")
	}
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/x-icon")
		w.Header().Set("Cache-Control", "public, max-age=86400")
		_, _ = w.Write(icon)
	}
}

func logoHandler(files fs.FS) http.HandlerFunc {
	logo, err := fs.ReadFile(files, "static/logo.png")
	if err != nil {
		panic("embedded logo missing")
	}
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		w.Header().Set("Content-Disposition", `attachment; filename="kritui-logo.png"`)
		w.Header().Set("Cache-Control", "public, max-age=86400")
		_, _ = w.Write(logo)
	}
}

func serviceWorkerHandler(files fs.FS) http.HandlerFunc {
	worker, err := fs.ReadFile(files, "static/sw.js")
	if err != nil {
		panic("embedded service worker missing")
	}
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Service-Worker-Allowed", "/")
		_, _ = w.Write(worker)
	}
}

func healthHandler(database *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		var value int
		if err := database.QueryRowContext(r.Context(), `SELECT 1`).Scan(&value); err != nil || value != 1 {
			if err != nil {
				log.Printf("health check database: %v", err)
			} else {
				log.Printf("health check database returned %d", value)
			}
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = fmt.Fprintln(w, "unhealthy")
			return
		}
		_, _ = fmt.Fprintln(w, "ok")
	}
}

func migrateDatabase(database *sql.DB) error {
	ctx := context.Background()
	tx, err := database.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin migration: %w", err)
	}
	defer tx.Rollback()

	var version int
	if err := tx.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&version); err != nil {
		return fmt.Errorf("read schema version: %w", err)
	}
	if version > len(databaseMigrations) {
		return fmt.Errorf("database schema version %d is newer than supported version %d", version, len(databaseMigrations))
	}

	for version < len(databaseMigrations) {
		nextVersion := version + 1
		if err := databaseMigrations[version](ctx, tx); err != nil {
			return fmt.Errorf("migrate database to version %d: %w", nextVersion, err)
		}
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`PRAGMA user_version = %d`, nextVersion)); err != nil {
			return fmt.Errorf("record schema version %d: %w", nextVersion, err)
		}
		version = nextVersion
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit migration: %w", err)
	}
	return nil
}

var databaseMigrations = []func(context.Context, *sql.Tx) error{
	func(ctx context.Context, tx *sql.Tx) error {
		return addColumnIfMissing(ctx, tx, "messages", "model", `TEXT`)
	},
	func(ctx context.Context, tx *sql.Tx) error {
		return addColumnIfMissing(ctx, tx, "chats", "tools", `TEXT NOT NULL DEFAULT '[]' CHECK (
			CASE
				WHEN json_valid(tools) THEN json_type(tools) = 'array'
				ELSE 0
			END
		)`)
	},
	func(ctx context.Context, tx *sql.Tx) error {
		if err := addColumnIfMissing(ctx, tx, "messages", "total_tokens", `INTEGER`); err != nil {
			return err
		}
		return addColumnIfMissing(ctx, tx, "messages", "cost", `REAL`)
	},
	func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS settings (
			name TEXT PRIMARY KEY,
			value TEXT NOT NULL
		) STRICT`)
		return err
	},
	func(ctx context.Context, tx *sql.Tx) error {
		return addColumnIfMissing(ctx, tx, "messages", "provider_metadata", `TEXT CHECK (
			provider_metadata IS NULL OR
			CASE
				WHEN role = 'assistant' AND json_valid(provider_metadata) THEN json_type(provider_metadata) = 'object'
				ELSE 0
			END
		)`)
	},
	func(ctx context.Context, tx *sql.Tx) error {
		return addColumnIfMissing(ctx, tx, "chats", "appends", `TEXT NOT NULL DEFAULT '[]' CHECK (
			CASE
				WHEN json_valid(appends) THEN json_type(appends) = 'array'
				ELSE 0
			END
		)`)
	},
	func(ctx context.Context, tx *sql.Tx) error {
		return addColumnIfMissing(ctx, tx, "messages", "prompt_appends", `TEXT CHECK (
			prompt_appends IS NULL OR
			CASE
				WHEN json_valid(prompt_appends) THEN json_type(prompt_appends) = 'array'
				ELSE 0
			END
		) CHECK (prompt_appends IS NULL OR role = 'user')`)
	},
	migrateNormalizedDatabaseStorage,
	func(ctx context.Context, tx *sql.Tx) error {
		return addColumnIfMissing(ctx, tx, "messages", "undo_sequence", `INTEGER CHECK (undo_sequence IS NULL OR undo_sequence > 0)`)
	},
	func(ctx context.Context, tx *sql.Tx) error {
		var tableCount int
		if err := tx.QueryRowContext(ctx, `
			SELECT COUNT(*)
			FROM sqlite_master
			WHERE type = 'table' AND name = 'settings'
		`).Scan(&tableCount); err != nil {
			return fmt.Errorf("inspect settings table: %w", err)
		}
		if tableCount == 0 {
			return nil
		}
		if err := addColumnIfMissing(ctx, tx, "settings", "ntfy_endpoint", `TEXT`); err != nil {
			return err
		}
		if err := addColumnIfMissing(ctx, tx, "settings", "ntfy_topic", `TEXT`); err != nil {
			return err
		}
		return addColumnIfMissing(ctx, tx, "settings", "ntfy_api_key", `TEXT`)
	},
	func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS model_endpoint_preferences (
			model TEXT PRIMARY KEY CHECK (trim(model) <> ''),
			endpoint_type TEXT NOT NULL CHECK (endpoint_type IN ('responses', 'messages', 'chat_completions'))
		) STRICT`)
		return err
	},
	func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS message_user_images (
			message_id INTEGER NOT NULL, message_role TEXT NOT NULL DEFAULT 'user' CHECK (message_role = 'user'),
			position INTEGER NOT NULL CHECK (position >= 0), filename TEXT NOT NULL,
			media_type TEXT NOT NULL CHECK (media_type <> ''), width INTEGER NOT NULL CHECK (width >= 0),
			height INTEGER NOT NULL CHECK (height >= 0), data BLOB NOT NULL CHECK (length(data) > 0),
			PRIMARY KEY (message_id, position),
			FOREIGN KEY (message_id, message_role) REFERENCES messages(id, role) ON DELETE CASCADE
		) STRICT`)
		return err
	},
	func(ctx context.Context, tx *sql.Tx) error {
		var tableCount int
		if err := tx.QueryRowContext(ctx, `
			SELECT COUNT(*)
			FROM sqlite_master
			WHERE type = 'table' AND name = 'settings'
		`).Scan(&tableCount); err != nil {
			return fmt.Errorf("inspect settings table: %w", err)
		}
		if tableCount == 0 {
			return nil
		}
		return addColumnIfMissing(ctx, tx, "settings", "theme", `TEXT CHECK (theme IS NULL OR theme IN ('rose-pine', 'nord', 'tokyo-night'))`)
	},
	migrateSettingsThemeRosePineDark,
	migrateSettingsThemeOG,
	migrateSettingsThemeForestNight,
	func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS mcp_servers (
			id TEXT PRIMARY KEY CHECK (id <> ''),
			position INTEGER NOT NULL UNIQUE CHECK (position >= 0),
			name TEXT NOT NULL CHECK (name <> ''),
			url TEXT NOT NULL CHECK (url <> ''),
			authorization_token TEXT
		) STRICT`)
		return err
	},
	func(ctx context.Context, tx *sql.Tx) error {
		return rebuildSettingsThemeConstraint(ctx, tx, "settings_theme_18",
			[]string{"rose-pine", "rose-pine-dark", "nord", "tokyo-night", "og", "forest-night", "omarchy"})
	},
	migrateSettingsThemeMatteBlack,
	migrateSettingsTheme1975,
	migrateSettingsThemeRemoveTokyoNight,
	func(ctx context.Context, tx *sql.Tx) error {
		var tableCount int
		if err := tx.QueryRowContext(ctx, `
			SELECT COUNT(*)
			FROM sqlite_master
			WHERE type = 'table' AND name = 'settings'
		`).Scan(&tableCount); err != nil {
			return fmt.Errorf("inspect settings table: %w", err)
		}
		if tableCount == 0 {
			return nil
		}
		if err := addColumnIfMissing(ctx, tx, "settings", "llm_endpoint", `TEXT`); err != nil {
			return err
		}
		return addColumnIfMissing(ctx, tx, "settings", "llm_api_key", `TEXT`)
	},
	func(ctx context.Context, tx *sql.Tx) error {
		var tableCount int
		if err := tx.QueryRowContext(ctx, `
			SELECT COUNT(*)
			FROM sqlite_master
			WHERE type = 'table' AND name = 'settings'
		`).Scan(&tableCount); err != nil {
			return fmt.Errorf("inspect settings table: %w", err)
		}
		if tableCount == 0 {
			return nil
		}
		if err := addColumnIfMissing(ctx, tx, "settings", "tool_result_elision_mode", `TEXT NOT NULL DEFAULT 'none' CHECK (
			tool_result_elision_mode IN ('none', 'current_turn', 'last_user_turns', 'tool_result_budget', 'summarize')
		)`); err != nil {
			return err
		}
		if err := addColumnIfMissing(ctx, tx, "settings", "tool_result_elision_user_turns", `INTEGER CHECK (
			tool_result_elision_user_turns IS NULL OR tool_result_elision_user_turns BETWEEN 1 AND 1000
		)`); err != nil {
			return err
		}
		if err := addColumnIfMissing(ctx, tx, "settings", "tool_result_elision_token_budget", `INTEGER CHECK (
			tool_result_elision_token_budget IS NULL OR tool_result_elision_token_budget BETWEEN 1 AND 10000000
		)`); err != nil {
			return err
		}
		return addColumnIfMissing(ctx, tx, "settings", "tool_result_elision_summary_model", `TEXT CHECK (
			tool_result_elision_summary_model IS NULL OR
			(trim(tool_result_elision_summary_model) <> '' AND length(CAST(tool_result_elision_summary_model AS BLOB)) <= 512)
		)`)
	},
	migrateUserAccounts,
	migrateLegacyAccountIdentity,
	kritui_db.MigrateInbox,
	migrateChatPins,
	migrateTitleGenerationSettings,
	kritui_db.MigrateSharedResponses,
	kritui_db.MigrateEncryptedSharedResponses,
	migrateStorageFormat31,
	migrateToolCallResultElided,
	migrateSystemPromptSettings,
	migrateCompactionPromptSettings,
	migrateMessageUsageAndModelsDevCache,
	migrateGitHosts,
	migrateReasoningEffort,
	migrateProviders,
	migrateChatCompactions,
	migrateCompactionSettings,
	migrateCompactionModel,
	migrateCompletionDuration,
	migrateCompletionStopped,
	migrateToolPrompts,
	func(ctx context.Context, tx *sql.Tx) error {
		if err := addColumnIfMissing(ctx, tx, "completion_state", "failure", "TEXT"); err != nil {
			return err
		}
		return addColumnIfMissing(ctx, tx, "completion_state", "tool_progress", "TEXT")
	},
	migrateProviderDisabledModels,
	migrateImageGenerationSettings,
}

// migrateImageGenerationSettings adds the optional image generation model and
// encrypted image storage used by the imagegen tool.
func migrateImageGenerationSettings(ctx context.Context, tx *sql.Tx) error {
	if err := addColumnIfMissing(ctx, tx, "settings", "image_generation_model", `TEXT CHECK (
		image_generation_model IS NULL OR
		(trim(image_generation_model) <> '' AND length(CAST(image_generation_model AS BLOB)) <= 512)
	)`); err != nil {
		return err
	}
	if err := addColumnIfMissing(ctx, tx, "settings", "image_generation_provider_id", `INTEGER REFERENCES providers(id) ON DELETE SET NULL`); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS generated_images (
		id INTEGER PRIMARY KEY,
		user_id INTEGER NOT NULL DEFAULT 1 REFERENCES users(id) ON DELETE CASCADE,
		chat_id INTEGER NOT NULL REFERENCES chats(id) ON DELETE CASCADE,
		tool_call_id TEXT NOT NULL CHECK (tool_call_id <> ''),
		media_type TEXT NOT NULL CHECK (media_type IN ('image/png', 'image/jpeg', 'image/webp')),
		width INTEGER NOT NULL CHECK (width > 0),
		height INTEGER NOT NULL CHECK (height > 0),
		data BLOB NOT NULL CHECK (length(data) > 0),
		created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')),
		UNIQUE (chat_id, tool_call_id)
	) STRICT`)
	return err
}

// migrateProviderDisabledModels adds per-account model visibility overrides for
// each provider. Synthetic provider IDs (0 and -1) are allowed alongside stored
// providers, mirroring model_endpoint_preferences.
func migrateProviderDisabledModels(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS provider_disabled_models (
		user_id INTEGER NOT NULL DEFAULT 1 REFERENCES users(id) ON DELETE CASCADE,
		provider_id INTEGER NOT NULL DEFAULT 0,
		model TEXT NOT NULL CHECK (trim(model) <> '' AND length(CAST(model AS BLOB)) <= 512),
		PRIMARY KEY (user_id, provider_id, model)
	) STRICT`)
	return err
}

// migrateProviders adds custom LLM providers, provider references on settings,
// chats, inbox items, and completion state, and provider-scoped model endpoint
// preferences. Existing endpoint preferences keep provider_id 0.
func migrateProviders(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS providers (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		position INTEGER NOT NULL CHECK (position >= 0),
		name TEXT NOT NULL COLLATE NOCASE CHECK (trim(name) <> '' AND length(CAST(name AS BLOB)) <= 100),
		endpoint TEXT NOT NULL CHECK (endpoint <> ''),
		api_key TEXT,
		UNIQUE (user_id, position),
		UNIQUE (user_id, name)
	) STRICT`); err != nil {
		return fmt.Errorf("create providers table: %w", err)
	}

	columns := []struct {
		table      string
		column     string
		definition string
	}{
		{"settings", "default_provider_id", `INTEGER REFERENCES providers(id) ON DELETE SET NULL`},
		{"settings", "title_provider_id", `INTEGER REFERENCES providers(id) ON DELETE SET NULL`},
		{"settings", "tool_result_elision_summary_provider_id", `INTEGER REFERENCES providers(id) ON DELETE SET NULL`},
		{"chats", "model", `TEXT CHECK (model IS NULL OR (trim(model) <> '' AND length(CAST(model AS BLOB)) <= 512))`},
		{"chats", "provider_id", `INTEGER REFERENCES providers(id) ON DELETE SET NULL`},
		{"inbox_items", "provider_id", `INTEGER REFERENCES providers(id) ON DELETE SET NULL`},
		{"completion_state", "provider_id", `INTEGER REFERENCES providers(id) ON DELETE SET NULL`},
	}
	for _, column := range columns {
		exists, err := tableExists(ctx, tx, column.table)
		if err != nil {
			return err
		}
		if !exists {
			continue
		}
		if err := addColumnIfMissing(ctx, tx, column.table, column.column, column.definition); err != nil {
			return err
		}
	}
	return rebuildModelEndpointPreferenceProviders(ctx, tx)
}

// rebuildModelEndpointPreferenceProviders widens the endpoint preference
// primary key to include provider_id. Existing rows belong to provider 0.
func rebuildModelEndpointPreferenceProviders(ctx context.Context, tx *sql.Tx) error {
	exists, err := tableExists(ctx, tx, "model_endpoint_preferences")
	if err != nil {
		return err
	}
	if !exists {
		_, err := tx.ExecContext(ctx, `CREATE TABLE model_endpoint_preferences (
			user_id INTEGER NOT NULL DEFAULT 1 REFERENCES users(id) ON DELETE CASCADE,
			provider_id INTEGER NOT NULL DEFAULT 0,
			model TEXT NOT NULL CHECK (trim(model) <> ''),
			endpoint_type TEXT NOT NULL CHECK (endpoint_type IN ('responses', 'messages', 'chat_completions')),
			PRIMARY KEY (user_id, provider_id, model)
		) STRICT`)
		return err
	}

	columns, err := tableColumns(ctx, tx, "model_endpoint_preferences")
	if err != nil {
		return err
	}
	if columns["provider_id"] {
		return nil
	}

	if _, err := tx.ExecContext(ctx, `DROP TABLE IF EXISTS model_endpoint_preferences_v38`); err != nil {
		return fmt.Errorf("remove stale provider preference table: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `CREATE TABLE model_endpoint_preferences_v38 (
		user_id INTEGER NOT NULL DEFAULT 1 REFERENCES users(id) ON DELETE CASCADE,
		provider_id INTEGER NOT NULL DEFAULT 0,
		model TEXT NOT NULL CHECK (trim(model) <> ''),
		endpoint_type TEXT NOT NULL CHECK (endpoint_type IN ('responses', 'messages', 'chat_completions')),
		PRIMARY KEY (user_id, provider_id, model)
	) STRICT`); err != nil {
		return fmt.Errorf("create provider preference table: %w", err)
	}
	userExpression := "1"
	if columns["user_id"] {
		userExpression = "user_id"
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO model_endpoint_preferences_v38 (user_id, provider_id, model, endpoint_type)
		SELECT `+userExpression+`, 0, model, endpoint_type
		FROM model_endpoint_preferences
	`); err != nil {
		return fmt.Errorf("copy provider preferences: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DROP TABLE model_endpoint_preferences`); err != nil {
		return fmt.Errorf("remove legacy provider preferences: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `ALTER TABLE model_endpoint_preferences_v38 RENAME TO model_endpoint_preferences`); err != nil {
		return fmt.Errorf("rename provider preference table: %w", err)
	}
	return nil
}

// migrateChatCompactions adds durable conversation-summary checkpoints and the
// default-on automatic compaction toggle. A compaction stores only the summary
// and the first message kept beside it; original messages stay intact.
func migrateChatCompactions(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS chat_compactions (
		id INTEGER PRIMARY KEY,
		chat_id INTEGER NOT NULL REFERENCES chats(id) ON DELETE CASCADE,
		provider_id INTEGER REFERENCES providers(id) ON DELETE SET NULL,
		model TEXT CHECK (model IS NULL OR length(CAST(model AS BLOB)) <= 512),
		keep_message_id INTEGER REFERENCES messages(id) ON DELETE SET NULL,
		last_message_id INTEGER REFERENCES messages(id) ON DELETE SET NULL,
		summary TEXT NOT NULL CHECK (summary <> ''),
		created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now'))
	) STRICT`); err != nil {
		return fmt.Errorf("create chat compactions table: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `CREATE INDEX IF NOT EXISTS chat_compactions_chat_id_idx
		ON chat_compactions (chat_id, id DESC)`); err != nil {
		return fmt.Errorf("create chat compactions index: %w", err)
	}
	exists, err := tableExists(ctx, tx, "settings")
	if err != nil {
		return err
	}
	if !exists {
		return nil
	}
	return addColumnIfMissing(ctx, tx, "settings", "compaction_auto",
		`INTEGER NOT NULL DEFAULT 1 CHECK (compaction_auto IN (0, 1))`)
}

// migrateCompactionSettings adds adjustable recent-tail and headroom values
// for conversation compaction. Defaults preserve the original behavior.
func migrateCompactionSettings(ctx context.Context, tx *sql.Tx) error {
	exists, err := tableExists(ctx, tx, "settings")
	if err != nil || !exists {
		return err
	}
	if err := addColumnIfMissing(ctx, tx, "settings", "compaction_keep_tokens",
		`INTEGER NOT NULL DEFAULT 15000 CHECK (compaction_keep_tokens BETWEEN 1 AND 100000)`); err != nil {
		return err
	}
	if err := addColumnIfMissing(ctx, tx, "settings", "compaction_buffer_percent",
		`INTEGER NOT NULL DEFAULT 15 CHECK (compaction_buffer_percent BETWEEN 1 AND 99)`); err != nil {
		return err
	}
	exists, err = tableExists(ctx, tx, "chat_compactions")
	if err != nil || !exists {
		return err
	}
	for _, column := range []struct {
		name       string
		definition string
	}{
		{"input_tokens", `INTEGER CHECK (input_tokens IS NULL OR input_tokens >= 0)`},
		{"output_tokens", `INTEGER CHECK (output_tokens IS NULL OR output_tokens >= 0)`},
		{"cost", `REAL`},
		{"cost_estimated", `INTEGER NOT NULL DEFAULT 0 CHECK (cost_estimated IN (0, 1))`},
	} {
		if err := addColumnIfMissing(ctx, tx, "chat_compactions", column.name, column.definition); err != nil {
			return err
		}
	}
	return nil
}

// migrateCompactionModel adds the optional summary model override. It is
// separate from migrateCompactionSettings because schema version 40 shipped
// without this column.
func migrateCompactionModel(ctx context.Context, tx *sql.Tx) error {
	exists, err := tableExists(ctx, tx, "settings")
	if err != nil || !exists {
		return err
	}
	return addColumnIfMissing(ctx, tx, "settings", "compaction_model",
		`TEXT CHECK (compaction_model IS NULL OR length(CAST(compaction_model AS BLOB)) <= 512)`)
}

// migrateCompletionDuration adds the display-only completion time and its
// account-wide visibility toggle.
func migrateCompletionDuration(ctx context.Context, tx *sql.Tx) error {
	exists, err := tableExists(ctx, tx, "messages")
	if err != nil {
		return err
	}
	if exists {
		if err := addColumnIfMissing(ctx, tx, "messages", "duration_ms",
			`INTEGER CHECK (duration_ms IS NULL OR duration_ms >= 0)`); err != nil {
			return err
		}
	}
	exists, err = tableExists(ctx, tx, "settings")
	if err != nil || !exists {
		return err
	}
	return addColumnIfMissing(ctx, tx, "settings", "show_completion_time",
		`INTEGER NOT NULL DEFAULT 0 CHECK (show_completion_time IN (0, 1))`)
}

// migrateCompletionStopped adds the durable user-stop marker. Normal starts
// clear it, while the stop path records stopped with pending false.
func migrateCompletionStopped(ctx context.Context, tx *sql.Tx) error {
	return addColumnIfMissing(ctx, tx, "completion_state", "stopped",
		`INTEGER NOT NULL DEFAULT 0 CHECK (stopped IN (0, 1))`)
}

// migrateToolPrompts adds prompts attached to built-in tools and MCP servers.
func migrateToolPrompts(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS tool_prompts (
		user_id INTEGER NOT NULL DEFAULT 1 REFERENCES users(id) ON DELETE CASCADE,
		tool TEXT NOT NULL CHECK (tool <> ''),
		text TEXT NOT NULL CHECK (text <> ''),
		PRIMARY KEY (user_id, tool)
	) STRICT`)
	if err != nil {
		return fmt.Errorf("create tool prompts table: %w", err)
	}
	return nil
}

func migrateReasoningEffort(ctx context.Context, tx *sql.Tx) error {
	for _, column := range []struct{ table, name, definition string }{
		{"settings", "default_reasoning_effort", `TEXT NOT NULL DEFAULT ''`},
		{"settings", "title_reasoning_effort", `TEXT NOT NULL DEFAULT ''`},
		{"chats", "reasoning_effort", `TEXT`},
		{"inbox_items", "reasoning_effort", `TEXT NOT NULL DEFAULT ''`},
		{"completion_state", "reasoning_effort", `TEXT NOT NULL DEFAULT ''`},
	} {
		if err := addColumnIfMissing(ctx, tx, column.table, column.name, column.definition); err != nil {
			return err
		}
	}
	return nil
}

// migrateStorageFormat31 reserves schema version 31 as the storage-format
// boundary. Version 30 and older databases may contain plaintext sensitive
// fields; this no-op intentionally does not create the encryption marker or
// require a cipher because the mandatory-key migration runs immediately after
// schema migration in Run. Bumping the version makes an older v30 binary refuse
// to open a database whose fields may now be encrypted, instead of silently
// writing new plaintext values into it.
func migrateStorageFormat31(_ context.Context, _ *sql.Tx) error {
	return nil
}

// migrateToolCallResultElided adds display-only metadata recording whether a
// stored tool result was elided from a provider request. Existing tool calls
// default to showing their full result. The flag is not part of message
// content or completion snapshot digests, and this migration does not rewrite
// any encrypted values.
func migrateToolCallResultElided(ctx context.Context, tx *sql.Tx) error {
	var tableCount int
	if err := tx.QueryRowContext(ctx, `
		SELECT COUNT(*)
		FROM sqlite_master
		WHERE type = 'table' AND name = 'message_tool_calls'
	`).Scan(&tableCount); err != nil {
		return fmt.Errorf("inspect message_tool_calls table: %w", err)
	}
	if tableCount == 0 {
		return nil
	}
	return addColumnIfMissing(ctx, tx, "message_tool_calls", "result_elided",
		`INTEGER NOT NULL DEFAULT 0 CHECK (result_elided IN (0, 1))`)
}

// migrateSystemPromptSettings adds the optional per-account system prompt base.
// Existing and new accounts default to NULL, which uses the built-in prompt.
func migrateSystemPromptSettings(ctx context.Context, tx *sql.Tx) error {
	var tableCount int
	if err := tx.QueryRowContext(ctx, `
		SELECT COUNT(*)
		FROM sqlite_master
		WHERE type = 'table' AND name = 'settings'
	`).Scan(&tableCount); err != nil {
		return fmt.Errorf("inspect settings table: %w", err)
	}
	if tableCount == 0 {
		return nil
	}
	return addColumnIfMissing(ctx, tx, "settings", "system_prompt", `TEXT`)
}

// migrateCompactionPromptSettings adds the optional per-account prompt used to
// summarize older tool results. Existing and new accounts default to NULL,
// which uses the built-in prompt.
func migrateCompactionPromptSettings(ctx context.Context, tx *sql.Tx) error {
	var tableCount int
	if err := tx.QueryRowContext(ctx, `
		SELECT COUNT(*)
		FROM sqlite_master
		WHERE type = 'table' AND name = 'settings'
	`).Scan(&tableCount); err != nil {
		return fmt.Errorf("inspect settings table: %w", err)
	}
	if tableCount == 0 {
		return nil
	}
	return addColumnIfMissing(ctx, tx, "settings", "compaction_prompt", `TEXT`)
}

// migrateGitHosts adds the per-account provider allowlist and its configured
// flag. Existing accounts keep built-in public defaults until they save a
// custom list. The table stores one optional username and token per allowed
// host.
func migrateGitHosts(ctx context.Context, tx *sql.Tx) error {
	var tableCount int
	if err := tx.QueryRowContext(ctx, `
		SELECT COUNT(*)
		FROM sqlite_master
		WHERE type = 'table' AND name = 'settings'
	`).Scan(&tableCount); err != nil {
		return fmt.Errorf("inspect settings table: %w", err)
	}
	if tableCount > 0 {
		if err := addColumnIfMissing(ctx, tx, "settings", "git_hosts_configured",
			`INTEGER NOT NULL DEFAULT 0 CHECK (git_hosts_configured IN (0, 1))`); err != nil {
			return err
		}
	}
	_, err := tx.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS git_hosts (
		user_id INTEGER NOT NULL DEFAULT 1 REFERENCES users(id) ON DELETE CASCADE,
		id TEXT NOT NULL CHECK (id <> ''),
		position INTEGER NOT NULL CHECK (position >= 0),
		host TEXT NOT NULL CHECK (host <> ''),
		username TEXT,
		token TEXT,
		PRIMARY KEY (user_id, id),
		UNIQUE (user_id, position)
	) STRICT`)
	if err != nil {
		return err
	}
	return addColumnIfMissing(ctx, tx, "git_hosts", "username", `TEXT`)
}

// migrateMessageUsageAndModelsDevCache records detailed provider token usage,
// estimated-cost provenance, and the public models.dev catalog cache. Existing
// messages keep NULL usage fields and non-estimated provider costs.
func migrateMessageUsageAndModelsDevCache(ctx context.Context, tx *sql.Tx) error {
	var tableCount int
	if err := tx.QueryRowContext(ctx, `
		SELECT COUNT(*)
		FROM sqlite_master
		WHERE type = 'table' AND name = 'messages'
	`).Scan(&tableCount); err != nil {
		return fmt.Errorf("inspect messages table: %w", err)
	}
	if tableCount > 0 {
		for _, column := range []struct {
			name       string
			definition string
		}{
			{"input_tokens", `INTEGER CHECK (input_tokens IS NULL OR input_tokens >= 0)`},
			{"output_tokens", `INTEGER CHECK (output_tokens IS NULL OR output_tokens >= 0)`},
			{"cached_input_tokens", `INTEGER CHECK (cached_input_tokens IS NULL OR cached_input_tokens >= 0)`},
			{"cache_write_tokens", `INTEGER CHECK (cache_write_tokens IS NULL OR cache_write_tokens >= 0)`},
			{"reasoning_tokens", `INTEGER CHECK (reasoning_tokens IS NULL OR reasoning_tokens >= 0)`},
			{"cost_estimated", `INTEGER NOT NULL DEFAULT 0 CHECK (cost_estimated IN (0, 1))`},
		} {
			if err := addColumnIfMissing(ctx, tx, "messages", column.name, column.definition); err != nil {
				return err
			}
		}
	}
	_, err := tx.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS models_dev_cache (
		id INTEGER PRIMARY KEY CHECK (id = 1),
		etag TEXT NOT NULL DEFAULT '',
		fetched_at INTEGER NOT NULL,
		payload BLOB NOT NULL
	) STRICT`)
	return err
}

// migrateTitleGenerationSettings adds the opt-in chat-title generation toggle
// and its selected model. Existing accounts default to disabled.
func migrateTitleGenerationSettings(ctx context.Context, tx *sql.Tx) error {
	if err := addColumnIfMissing(ctx, tx, "settings", "title_generation_enabled", `INTEGER NOT NULL DEFAULT 0 CHECK (title_generation_enabled IN (0, 1))`); err != nil {
		return err
	}
	return addColumnIfMissing(ctx, tx, "settings", "title_generation_model", `TEXT CHECK (
		title_generation_model IS NULL OR
		(trim(title_generation_model) <> '' AND length(CAST(title_generation_model AS BLOB)) <= 512)
	)`)
}

// migrateChatPins adds the durable per-chat pin flag and its history index.
// Existing chats default to unpinned, and the operation never touches
// updated_at, so pinning does not reorder chats by recency.
func migrateChatPins(ctx context.Context, tx *sql.Tx) error {
	if err := addColumnIfMissing(ctx, tx, "chats", "pinned", `INTEGER NOT NULL DEFAULT 0 CHECK (pinned IN (0, 1))`); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DROP INDEX IF EXISTS chats_user_updated_idx`); err != nil {
		return fmt.Errorf("remove legacy chat history index: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `CREATE INDEX IF NOT EXISTS chats_user_pinned_updated_idx
		ON chats (user_id, pinned DESC, updated_at DESC, id DESC)`); err != nil {
		return fmt.Errorf("create pinned chat history index: %w", err)
	}
	return nil
}

// rebuildSettingsThemeConstraint rebuilds the settings table so its theme
// CHECK accepts allowedThemes, which SQLite cannot change in place. Existing
// settings values are preserved, the copied column list adapts to the columns
// present in the old table, and the rebuild is safe to run when no settings
// table exists yet. The transaction rolls back any partial rebuild on error.
func rebuildSettingsThemeConstraint(ctx context.Context, tx *sql.Tx, tableName string, allowedThemes []string) error {
	var tableCount int
	if err := tx.QueryRowContext(ctx, `
		SELECT COUNT(*)
		FROM sqlite_master
		WHERE type = 'table' AND name = 'settings'
	`).Scan(&tableCount); err != nil {
		return fmt.Errorf("inspect settings table: %w", err)
	}
	if tableCount == 0 {
		return nil
	}

	columns := map[string]bool{}
	rows, err := tx.QueryContext(ctx, `SELECT name FROM pragma_table_info('settings')`)
	if err != nil {
		return fmt.Errorf("inspect settings columns: %w", err)
	}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			return fmt.Errorf("scan settings column: %w", err)
		}
		columns[name] = true
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close settings columns: %w", err)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate settings columns: %w", err)
	}

	knownColumns := []string{
		"id", "default_model", "max_tool_rounds", "default_tools_configured",
		"prompt_appends_configured", "ntfy_endpoint", "ntfy_topic", "ntfy_api_key", "theme",
	}
	copiedColumns := make([]string, 0, len(knownColumns))
	for _, name := range knownColumns {
		if columns[name] {
			copiedColumns = append(copiedColumns, name)
		}
	}
	if len(copiedColumns) == 0 {
		return fmt.Errorf("settings table has no known columns")
	}

	quotedThemes := make([]string, len(allowedThemes))
	for index, slug := range allowedThemes {
		quotedThemes[index] = "'" + slug + "'"
	}
	if _, err := tx.ExecContext(ctx, `CREATE TABLE `+tableName+` (
		id INTEGER PRIMARY KEY CHECK (id = 1),
		default_model TEXT,
		max_tool_rounds INTEGER CHECK (max_tool_rounds IS NULL OR max_tool_rounds BETWEEN 1 AND 100),
		default_tools_configured INTEGER NOT NULL DEFAULT 0 CHECK (default_tools_configured IN (0, 1)),
		prompt_appends_configured INTEGER NOT NULL DEFAULT 0 CHECK (prompt_appends_configured IN (0, 1)),
		ntfy_endpoint TEXT,
		ntfy_topic TEXT,
		ntfy_api_key TEXT,
		theme TEXT CHECK (theme IS NULL OR theme IN (`+strings.Join(quotedThemes, ", ")+`))
	) STRICT`); err != nil {
		return fmt.Errorf("create rebuilt settings table: %w", err)
	}
	statements := []string{
		`INSERT INTO ` + tableName + ` (` + strings.Join(copiedColumns, ", ") + `)
			SELECT ` + strings.Join(copiedColumns, ", ") + `
			FROM settings`,
		`DROP TABLE settings`,
		`ALTER TABLE ` + tableName + ` RENAME TO settings`,
	}
	for _, statement := range statements {
		if _, err := tx.ExecContext(ctx, statement); err != nil {
			return fmt.Errorf("rebuild settings table: %w", err)
		}
	}
	return nil
}

// migrateSettingsThemeRosePineDark upgrades the settings theme CHECK from the
// three original slugs to the four-theme set including rose-pine-dark.
func migrateSettingsThemeRosePineDark(ctx context.Context, tx *sql.Tx) error {
	return rebuildSettingsThemeConstraint(ctx, tx, "settings_theme_14",
		[]string{"rose-pine", "rose-pine-dark", "nord", "tokyo-night"})
}

// migrateSettingsThemeOG upgrades the settings theme CHECK from the four-theme
// set to the five-theme set including og.
func migrateSettingsThemeOG(ctx context.Context, tx *sql.Tx) error {
	return rebuildSettingsThemeConstraint(ctx, tx, "settings_theme_15",
		[]string{"rose-pine", "rose-pine-dark", "nord", "tokyo-night", "og"})
}

// migrateSettingsThemeForestNight upgrades the settings theme CHECK from the
// five-theme set to the six-theme set including forest-night.
func migrateSettingsThemeForestNight(ctx context.Context, tx *sql.Tx) error {
	return rebuildSettingsThemeConstraint(ctx, tx, "settings_theme_16",
		[]string{"rose-pine", "rose-pine-dark", "nord", "tokyo-night", "og", "forest-night"})
}

// migrateSettingsThemeMatteBlack renames the omarchy slug to matte-black and
// the og slug to rose-pine-dark, replacing the previous rose-pine-dark palette
// with the former og colors. Stored rose-pine-dark values already use the
// surviving slug, so only omarchy and og rows are remapped.
func migrateSettingsThemeMatteBlack(ctx context.Context, tx *sql.Tx) error {
	var tableCount int
	if err := tx.QueryRowContext(ctx, `
		SELECT COUNT(*)
		FROM sqlite_master
		WHERE type = 'table' AND name = 'settings'
	`).Scan(&tableCount); err != nil {
		return fmt.Errorf("inspect settings table: %w", err)
	}
	if tableCount == 0 {
		return nil
	}

	columns := map[string]bool{}
	rows, err := tx.QueryContext(ctx, `SELECT name FROM pragma_table_info('settings')`)
	if err != nil {
		return fmt.Errorf("inspect settings columns: %w", err)
	}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			return fmt.Errorf("scan settings column: %w", err)
		}
		columns[name] = true
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close settings columns: %w", err)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate settings columns: %w", err)
	}

	knownColumns := []string{
		"id", "default_model", "max_tool_rounds", "default_tools_configured",
		"prompt_appends_configured", "ntfy_endpoint", "ntfy_topic", "ntfy_api_key", "theme",
	}
	copiedColumns := make([]string, 0, len(knownColumns))
	for _, name := range knownColumns {
		if columns[name] {
			copiedColumns = append(copiedColumns, name)
		}
	}
	if len(copiedColumns) == 0 {
		return fmt.Errorf("settings table has no known columns")
	}

	if _, err := tx.ExecContext(ctx, `CREATE TABLE settings_theme_19 (
		id INTEGER PRIMARY KEY CHECK (id = 1),
		default_model TEXT,
		max_tool_rounds INTEGER CHECK (max_tool_rounds IS NULL OR max_tool_rounds BETWEEN 1 AND 100),
		default_tools_configured INTEGER NOT NULL DEFAULT 0 CHECK (default_tools_configured IN (0, 1)),
		prompt_appends_configured INTEGER NOT NULL DEFAULT 0 CHECK (prompt_appends_configured IN (0, 1)),
		ntfy_endpoint TEXT,
		ntfy_topic TEXT,
		ntfy_api_key TEXT,
		theme TEXT CHECK (theme IS NULL OR theme IN ('rose-pine', 'rose-pine-dark', 'nord', 'tokyo-night', 'forest-night', 'matte-black'))
	) STRICT`); err != nil {
		return fmt.Errorf("create rebuilt settings table: %w", err)
	}
	selectColumns := make([]string, 0, len(copiedColumns))
	for _, name := range copiedColumns {
		if name == "theme" {
			selectColumns = append(selectColumns, `CASE WHEN theme = 'omarchy' THEN 'matte-black' WHEN theme = 'og' THEN 'rose-pine-dark' ELSE theme END AS theme`)
		} else {
			selectColumns = append(selectColumns, name)
		}
	}
	statements := []string{
		`INSERT INTO settings_theme_19 (` + strings.Join(copiedColumns, ", ") + `)
			SELECT ` + strings.Join(selectColumns, ", ") + `
			FROM settings`,
		`DROP TABLE settings`,
		`ALTER TABLE settings_theme_19 RENAME TO settings`,
	}
	for _, statement := range statements {
		if _, err := tx.ExecContext(ctx, statement); err != nil {
			return fmt.Errorf("rebuild settings table: %w", err)
		}
	}
	return nil
}

// migrateSettingsTheme1975 upgrades the settings theme CHECK from the
// six-theme set to the seven-theme set including 1975.
func migrateSettingsTheme1975(ctx context.Context, tx *sql.Tx) error {
	return rebuildSettingsThemeConstraint(ctx, tx, "settings_theme_20",
		[]string{"rose-pine", "rose-pine-dark", "nord", "tokyo-night", "forest-night", "matte-black", "1975"})
}

// migrateSettingsThemeRemoveTokyoNight drops the tokyo-night slug from the
// settings theme CHECK, remapping stored values to the matte-black default.
func migrateSettingsThemeRemoveTokyoNight(ctx context.Context, tx *sql.Tx) error {
	var tableCount int
	if err := tx.QueryRowContext(ctx, `
		SELECT COUNT(*)
		FROM sqlite_master
		WHERE type = 'table' AND name = 'settings'
	`).Scan(&tableCount); err != nil {
		return fmt.Errorf("inspect settings table: %w", err)
	}
	if tableCount == 0 {
		return nil
	}

	columns := map[string]bool{}
	rows, err := tx.QueryContext(ctx, `SELECT name FROM pragma_table_info('settings')`)
	if err != nil {
		return fmt.Errorf("inspect settings columns: %w", err)
	}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			return fmt.Errorf("scan settings column: %w", err)
		}
		columns[name] = true
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close settings columns: %w", err)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate settings columns: %w", err)
	}

	knownColumns := []string{
		"id", "default_model", "max_tool_rounds", "default_tools_configured",
		"prompt_appends_configured", "ntfy_endpoint", "ntfy_topic", "ntfy_api_key", "theme",
	}
	copiedColumns := make([]string, 0, len(knownColumns))
	for _, name := range knownColumns {
		if columns[name] {
			copiedColumns = append(copiedColumns, name)
		}
	}
	if len(copiedColumns) == 0 {
		return fmt.Errorf("settings table has no known columns")
	}

	if _, err := tx.ExecContext(ctx, `CREATE TABLE settings_theme_21 (
		id INTEGER PRIMARY KEY CHECK (id = 1),
		default_model TEXT,
		max_tool_rounds INTEGER CHECK (max_tool_rounds IS NULL OR max_tool_rounds BETWEEN 1 AND 100),
		default_tools_configured INTEGER NOT NULL DEFAULT 0 CHECK (default_tools_configured IN (0, 1)),
		prompt_appends_configured INTEGER NOT NULL DEFAULT 0 CHECK (prompt_appends_configured IN (0, 1)),
		ntfy_endpoint TEXT,
		ntfy_topic TEXT,
		ntfy_api_key TEXT,
		theme TEXT CHECK (theme IS NULL OR theme IN ('rose-pine', 'rose-pine-dark', 'nord', 'forest-night', 'matte-black', '1975'))
	) STRICT`); err != nil {
		return fmt.Errorf("create rebuilt settings table: %w", err)
	}
	selectColumns := make([]string, 0, len(copiedColumns))
	for _, name := range copiedColumns {
		if name == "theme" {
			selectColumns = append(selectColumns, `CASE WHEN theme = 'tokyo-night' THEN 'matte-black' ELSE theme END AS theme`)
		} else {
			selectColumns = append(selectColumns, name)
		}
	}
	statements := []string{
		`INSERT INTO settings_theme_21 (` + strings.Join(copiedColumns, ", ") + `)
			SELECT ` + strings.Join(selectColumns, ", ") + `
			FROM settings`,
		`DROP TABLE settings`,
		`ALTER TABLE settings_theme_21 RENAME TO settings`,
	}
	for _, statement := range statements {
		if _, err := tx.ExecContext(ctx, statement); err != nil {
			return fmt.Errorf("rebuild settings table: %w", err)
		}
	}
	return nil
}

type legacyChatCollections struct {
	id      int64
	tools   []string
	appends []string
}

type legacyMessageCollections struct {
	id             int64
	toolCalls      []llm.ToolCall
	promptAppends  []string
	providerOutput []json.RawMessage
}

func migrateNormalizedDatabaseStorage(ctx context.Context, tx *sql.Tx) error {
	settingsValues := make(map[string]string)
	rows, err := tx.QueryContext(ctx, `SELECT name, value FROM settings`)
	if err != nil {
		return fmt.Errorf("read legacy settings: %w", err)
	}
	for rows.Next() {
		var name, value string
		if err := rows.Scan(&name, &value); err != nil {
			rows.Close()
			return fmt.Errorf("scan legacy setting: %w", err)
		}
		settingsValues[name] = value
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close legacy settings: %w", err)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate legacy settings: %w", err)
	}

	var defaultTools []string
	defaultToolsConfigured := false
	if encoded, ok := settingsValues["default_tools"]; ok {
		// The legacy getter treated malformed tool JSON as unset and returned
		// its caller-provided fallback.
		if err := json.Unmarshal([]byte(encoded), &defaultTools); err == nil {
			defaultToolsConfigured = true
		}
	}
	if defaultTools == nil {
		defaultTools = []string{}
	}

	var promptAppends []kritui_db.PromptAppend
	promptAppendsConfigured := false
	if encoded, ok := settingsValues["prompt_appends"]; ok {
		if err := json.Unmarshal([]byte(encoded), &promptAppends); err != nil {
			return fmt.Errorf("decode legacy prompt appends: %w", err)
		}
		if err := kritui_db.ValidatePromptAppends(promptAppends); err != nil {
			return fmt.Errorf("validate legacy prompt appends: %w", err)
		}
		promptAppendsConfigured = true
	}
	if promptAppends == nil {
		promptAppends = []kritui_db.PromptAppend{}
	}

	var chats []legacyChatCollections
	rows, err = tx.QueryContext(ctx, `SELECT id, tools, appends FROM chats ORDER BY id`)
	if err != nil {
		return fmt.Errorf("read legacy chat collections: %w", err)
	}
	for rows.Next() {
		var chat legacyChatCollections
		var encodedTools, encodedAppends string
		if err := rows.Scan(&chat.id, &encodedTools, &encodedAppends); err != nil {
			rows.Close()
			return fmt.Errorf("scan legacy chat collections: %w", err)
		}
		if err := json.Unmarshal([]byte(encodedTools), &chat.tools); err != nil {
			rows.Close()
			return fmt.Errorf("decode tools for legacy chat %d: %w", chat.id, err)
		}
		if err := json.Unmarshal([]byte(encodedAppends), &chat.appends); err != nil {
			rows.Close()
			return fmt.Errorf("decode prompt appends for legacy chat %d: %w", chat.id, err)
		}
		if chat.tools == nil {
			chat.tools = []string{}
		}
		if chat.appends == nil {
			chat.appends = []string{}
		}
		chats = append(chats, chat)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close legacy chat collections: %w", err)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate legacy chat collections: %w", err)
	}

	var messages []legacyMessageCollections
	rows, err = tx.QueryContext(ctx, `
		SELECT id, tool_calls, provider_metadata, prompt_appends
		FROM messages
		ORDER BY id
	`)
	if err != nil {
		return fmt.Errorf("read legacy message collections: %w", err)
	}
	for rows.Next() {
		var message legacyMessageCollections
		var encodedToolCalls, encodedProviderMetadata, encodedPromptAppends sql.NullString
		if err := rows.Scan(&message.id, &encodedToolCalls, &encodedProviderMetadata, &encodedPromptAppends); err != nil {
			rows.Close()
			return fmt.Errorf("scan legacy message collections: %w", err)
		}
		if encodedToolCalls.Valid {
			if err := json.Unmarshal([]byte(encodedToolCalls.String), &message.toolCalls); err != nil {
				rows.Close()
				return fmt.Errorf("decode tool calls for legacy message %d: %w", message.id, err)
			}
		}
		if encodedPromptAppends.Valid {
			if err := json.Unmarshal([]byte(encodedPromptAppends.String), &message.promptAppends); err != nil {
				rows.Close()
				return fmt.Errorf("decode prompt appends for legacy message %d: %w", message.id, err)
			}
		}
		if encodedProviderMetadata.Valid {
			var metadata llm.ProviderMetadata
			if err := json.Unmarshal([]byte(encodedProviderMetadata.String), &metadata); err != nil {
				rows.Close()
				return fmt.Errorf("decode provider metadata for legacy message %d: %w", message.id, err)
			}
			message.providerOutput = metadata.ResponsesOutput()
		}
		messages = append(messages, message)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close legacy message collections: %w", err)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate legacy message collections: %w", err)
	}

	if _, err := tx.ExecContext(ctx, `
		DROP TRIGGER IF EXISTS messages_touch_chat_after_insert;
		DROP TRIGGER IF EXISTS messages_touch_chat_after_update;
		DROP TRIGGER IF EXISTS messages_touch_chat_after_delete;
		DROP INDEX IF EXISTS messages_chat_created_at_idx;
		ALTER TABLE messages RENAME TO legacy_messages;
		ALTER TABLE chats RENAME TO legacy_chats;
		ALTER TABLE settings RENAME TO legacy_settings;
	`); err != nil {
		return fmt.Errorf("rename legacy tables: %w", err)
	}
	if _, err := tx.ExecContext(ctx, schema); err != nil {
		return fmt.Errorf("create normalized schema: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO chats (id, title, created_at, updated_at)
		SELECT id, title, created_at, updated_at FROM legacy_chats;

		INSERT INTO messages (id, chat_id, position, role, content, model, total_tokens, cost, tool_call_id, created_at)
		SELECT id, chat_id, position, role, content, model, total_tokens, cost, tool_call_id, created_at
		FROM legacy_messages;

		UPDATE chats
		SET updated_at = (SELECT updated_at FROM legacy_chats WHERE legacy_chats.id = chats.id);
	`); err != nil {
		return fmt.Errorf("copy normalized records: %w", err)
	}

	var defaultModel any
	if value, ok := settingsValues["default_model"]; ok {
		defaultModel = value
	}
	var maxToolRounds any
	if value, ok := settingsValues["max_tool_rounds"]; ok {
		if rounds, parseErr := strconv.Atoi(strings.TrimSpace(value)); parseErr == nil && rounds >= 1 && rounds <= kritui_db.MaxConfigurableToolRounds {
			maxToolRounds = rounds
		}
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE settings
		SET default_model = ?, max_tool_rounds = ?, default_tools_configured = ?, prompt_appends_configured = ?
		WHERE id = 1
	`, defaultModel, maxToolRounds, defaultToolsConfigured, promptAppendsConfigured); err != nil {
		return fmt.Errorf("migrate typed settings: %w", err)
	}
	for position, name := range defaultTools {
		if _, err := tx.ExecContext(ctx, `INSERT INTO default_tools (position, name) VALUES (?, ?)`, position, name); err != nil {
			return fmt.Errorf("migrate default tool %d: %w", position, err)
		}
	}
	for position, value := range promptAppends {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO prompt_appends (id, position, name, text, enabled_by_default)
			VALUES (?, ?, ?, ?, ?)
		`, value.ID, position, value.Name, value.Text, value.EnabledByDefault); err != nil {
			return fmt.Errorf("migrate prompt append %q: %w", value.ID, err)
		}
	}
	for _, chat := range chats {
		for position, name := range chat.tools {
			if _, err := tx.ExecContext(ctx, `INSERT INTO chat_tools (chat_id, position, name) VALUES (?, ?, ?)`, chat.id, position, name); err != nil {
				return fmt.Errorf("migrate tool %d for chat %d: %w", position, chat.id, err)
			}
		}
		for position, id := range chat.appends {
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO chat_prompt_appends (chat_id, position, prompt_append_id)
				VALUES (?, ?, ?)
			`, chat.id, position, id); err != nil {
				return fmt.Errorf("migrate prompt append %d for chat %d: %w", position, chat.id, err)
			}
		}
	}
	for _, message := range messages {
		for position, call := range message.toolCalls {
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO message_tool_calls
					(message_id, message_role, position, call_id, call_type, function_name, arguments)
				VALUES (?, 'assistant', ?, ?, ?, ?, ?)
			`, message.id, position, call.ID, call.Type, call.Function.Name, call.Function.Arguments); err != nil {
				return fmt.Errorf("migrate tool call %d for message %d: %w", position, message.id, err)
			}
		}
		for position, text := range message.promptAppends {
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO message_prompt_appends (message_id, message_role, position, text)
				VALUES (?, 'user', ?, ?)
			`, message.id, position, text); err != nil {
				return fmt.Errorf("migrate prompt append %d for message %d: %w", position, message.id, err)
			}
		}
		for position, output := range message.providerOutput {
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO message_provider_outputs (message_id, message_role, position, payload)
				VALUES (?, 'assistant', ?, ?)
			`, message.id, position, string(output)); err != nil {
				return fmt.Errorf("migrate provider output %d for message %d: %w", position, message.id, err)
			}
		}
	}

	if _, err := tx.ExecContext(ctx, `
		DROP TABLE legacy_messages;
		DROP TABLE legacy_chats;
		DROP TABLE legacy_settings;
	`); err != nil {
		return fmt.Errorf("remove legacy tables: %w", err)
	}
	return nil
}

func addColumnIfMissing(ctx context.Context, tx *sql.Tx, table, column, definition string) error {
	rows, err := tx.QueryContext(ctx, fmt.Sprintf(`PRAGMA table_info(%q)`, table))
	if err != nil {
		return fmt.Errorf("inspect table %s: %w", table, err)
	}

	tableExists := false
	columnExists := false
	for rows.Next() {
		tableExists = true
		var cid int
		var name, columnType string
		var notNull, primaryKey int
		var defaultValue any
		if err := rows.Scan(&cid, &name, &columnType, &notNull, &defaultValue, &primaryKey); err != nil {
			rows.Close()
			return fmt.Errorf("inspect table %s: %w", table, err)
		}
		if name == column {
			columnExists = true
		}
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("inspect table %s: %w", table, err)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("inspect table %s: %w", table, err)
	}
	if !tableExists {
		return fmt.Errorf("required table %s does not exist", table)
	}
	if columnExists {
		return nil
	}

	if _, err := tx.ExecContext(ctx, fmt.Sprintf(`ALTER TABLE %q ADD COLUMN %q %s`, table, column, definition)); err != nil {
		return fmt.Errorf("add %s.%s: %w", table, column, err)
	}
	return nil
}
