// Package llm provides a client for OpenAI-compatible Chat Completions and
// Responses APIs.
package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"seesharpsi/kritui/tools"
)

const (
	maxErrorBodySize           = 1 << 20
	defaultMaxResponseBodySize = 16 << 20
	defaultModelsTimeout       = 5 * time.Second
	defaultCompletionTimeout   = 10 * time.Minute
	providerConnectTimeout     = 10 * time.Second

	openCodeSessionHeader     = "X-OpenCode-Session"
	openCodeGoModelsSessionID = "models"
	krituiUserAgent           = "kritui/1.0"
)

// EndpointType identifies a provider request and response protocol.
type EndpointType string

const (
	EndpointResponses       EndpointType = "responses"
	EndpointMessages        EndpointType = "messages"
	EndpointChatCompletions EndpointType = "chat_completions"
)

type endpointCandidate struct {
	typeName     EndpointType
	url          string
	alternateURL string
}

var endpointDefinitions = []struct {
	typeName EndpointType
	suffix   string
}{
	{typeName: EndpointResponses, suffix: "/responses"},
	{typeName: EndpointMessages, suffix: "/chat/messages"},
	{typeName: EndpointChatCompletions, suffix: "/chat/completions"},
}

// Message is one message in a chat completion conversation.
type Message struct {
	// ID is local storage identity and is never sent to providers.
	ID          int64            `json:"-"`
	Role        string           `json:"role"`
	Content     string           `json:"content"`
	Attachments []UserAttachment `json:"-"`
	HasEarlier  bool             `json:"-"` // Display pagination only.
	Model       string           `json:"-"`
	TotalTokens *int             `json:"-"`
	Cost        *float64         `json:"-"`
	// CostEstimated marks Cost as a catalog-derived estimate rather than a
	// provider-reported charge.
	CostEstimated bool `json:"-"`
	// DurationMS is server-measured completion wall time. It is display
	// metadata and never affects provider payloads.
	DurationMS        *int64 `json:"-"`
	InputTokens       *int   `json:"-"`
	OutputTokens      *int   `json:"-"`
	CachedInputTokens *int   `json:"-"`
	CacheWriteTokens  *int   `json:"-"`
	ReasoningTokens   *int   `json:"-"`
	// PromptAppendTexts contains snapshotted append text expanded before
	// provider requests.
	PromptAppendTexts []string         `json:"-"`
	ToolCalls         []ToolCall       `json:"tool_calls,omitempty"`
	ToolCallID        string           `json:"tool_call_id,omitempty"`
	ProviderMetadata  ProviderMetadata `json:"-"`
}

// UserAttachment is validated file content attached to a user message. Images
// carry pixel dimensions; PDF attachments use zero dimensions.
type UserAttachment struct {
	Filename  string
	MediaType string
	Width     int
	Height    int
	Data      []byte
}

const pdfMediaType = "application/pdf"

func validateAttachment(attachment UserAttachment) error {
	if len(attachment.Data) == 0 || strings.TrimSpace(attachment.MediaType) == "" {
		return errors.New("llm: attachment data and media type are required")
	}
	if isPDFAttachment(attachment) || strings.HasPrefix(attachment.MediaType, "image/") {
		return nil
	}
	return fmt.Errorf("llm: unsupported attachment media type %q", attachment.MediaType)
}

func isPDFAttachment(attachment UserAttachment) bool {
	return attachment.MediaType == pdfMediaType
}

// InputSupport reports provider knowledge about one model input modality.
type InputSupport uint8

const (
	// InputSupportUnknown means provider model metadata did not declare support.
	InputSupportUnknown InputSupport = iota
	// InputSupportUnsupported means provider metadata explicitly excludes the modality.
	InputSupportUnsupported
	// InputSupportSupported means provider metadata explicitly includes the modality.
	InputSupportSupported
)

// ImageSupport is retained as the image-specific name for InputSupport.
type ImageSupport = InputSupport

const (
	ImageSupportUnknown     = InputSupportUnknown
	ImageSupportUnsupported = InputSupportUnsupported
	ImageSupportSupported   = InputSupportSupported
)

// ModelInfo contains model identity and discovered input capabilities.
type ModelInfo struct {
	ID            string
	ImageSupport  InputSupport
	PDFSupport    InputSupport
	ContextWindow int
}

type modelListResponse struct {
	Data []struct {
		ID               string `json:"id"`
		ContextLength    int    `json:"context_length"`
		ContextWindow    int    `json:"context_window"`
		MaxContextLength int    `json:"max_context_length"`
		MaxModelLen      int    `json:"max_model_len"`
		ContextSize      int    `json:"context_size"`
		Modalities       struct {
			Input []string `json:"input"`
		} `json:"modalities"`
		Architecture struct {
			InputModalities []string `json:"input_modalities"`
		} `json:"architecture"`
		Capabilities struct {
			ImageInput struct {
				Supported *bool `json:"supported"`
			} `json:"image_input"`
			DocumentInput struct {
				Supported *bool `json:"supported"`
			} `json:"document_input"`
			FileInput struct {
				Supported *bool `json:"supported"`
			} `json:"file_input"`
		} `json:"capabilities"`
	} `json:"data"`
	HasMore bool   `json:"has_more"`
	LastID  string `json:"last_id"`
}

func firstPositiveInt(values ...int) int {
	for _, value := range values {
		if value > 0 {
			return value
		}
	}
	return 0
}

// ProviderMetadata retains provider-specific state needed for later requests.
// Its zero value contains no metadata.
type ProviderMetadata struct {
	responsesOutput []json.RawMessage
}

type storedProviderMetadata struct {
	ResponsesOutput []json.RawMessage `json:"responses_output"`
}

// NewResponsesProviderMetadata validates provider output items and returns
// metadata suitable for restoring a Responses API conversation.
func NewResponsesProviderMetadata(output []json.RawMessage) (ProviderMetadata, error) {
	if err := validateResponsesOutput(output); err != nil {
		return ProviderMetadata{}, err
	}
	return ProviderMetadata{responsesOutput: cloneRawMessages(output)}, nil
}

// ResponsesOutput returns a deep copy of stored Responses API output items.
func (m ProviderMetadata) ResponsesOutput() []json.RawMessage {
	return cloneRawMessages(m.responsesOutput)
}

// IsZero reports whether metadata contains no provider state.
func (m ProviderMetadata) IsZero() bool {
	return len(m.responsesOutput) == 0
}

// MarshalJSON encodes validated provider metadata for durable storage.
func (m ProviderMetadata) MarshalJSON() ([]byte, error) {
	if err := validateResponsesOutput(m.responsesOutput); err != nil {
		return nil, err
	}
	return json.Marshal(storedProviderMetadata{ResponsesOutput: m.responsesOutput})
}

// UnmarshalJSON restores and validates provider metadata from durable storage.
func (m *ProviderMetadata) UnmarshalJSON(data []byte) error {
	if m == nil {
		return errors.New("llm: provider metadata destination is nil")
	}
	var encoded struct {
		ResponsesOutput json.RawMessage `json:"responses_output"`
	}
	if err := json.Unmarshal(data, &encoded); err != nil {
		return fmt.Errorf("llm: decode provider metadata: %w", err)
	}
	if len(encoded.ResponsesOutput) == 0 || bytes.Equal(bytes.TrimSpace(encoded.ResponsesOutput), []byte("null")) {
		return errors.New("llm: provider metadata responses_output must be a non-empty JSON array")
	}
	var stored storedProviderMetadata
	if err := json.Unmarshal(data, &stored); err != nil {
		return fmt.Errorf("llm: decode provider metadata: %w", err)
	}
	if err := validateResponsesOutput(stored.ResponsesOutput); err != nil {
		return err
	}
	m.responsesOutput = cloneRawMessages(stored.ResponsesOutput)
	return nil
}

func (m ProviderMetadata) clone() ProviderMetadata {
	return ProviderMetadata{responsesOutput: cloneRawMessages(m.responsesOutput)}
}

func validateResponsesOutput(output []json.RawMessage) error {
	if len(output) == 0 {
		return errors.New("llm: provider metadata responses_output must contain at least one item")
	}
	for index, raw := range output {
		var item struct {
			Type string `json:"type"`
		}
		trimmed := bytes.TrimSpace(raw)
		if len(trimmed) == 0 || trimmed[0] != '{' || json.Unmarshal(trimmed, &item) != nil {
			return fmt.Errorf("llm: Responses output item %d must be a JSON object", index)
		}
		if strings.TrimSpace(item.Type) == "" {
			return fmt.Errorf("llm: Responses output item %d has no type", index)
		}
	}
	return nil
}

// ToolCall is a function invocation requested by an assistant message.
type ToolCall struct {
	ID       string       `json:"id"`
	Type     string       `json:"type"`
	Function FunctionCall `json:"function"`
	// ResultElided is display-only state and is never sent to providers.
	ResultElided bool `json:"-"`
	// GeneratedImageID identifies an image produced by this call for inline
	// display. It is local display metadata and never sent to providers.
	GeneratedImageID int64 `json:"-"`
}

// FunctionCall identifies a tool and contains its JSON-encoded arguments.
type FunctionCall struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// OpenCodeUsageMetadata is the provider billing metadata nested under usage.
// ListCost is the model's list-price equivalent, matching the per-request cost
// OpenCode clients calculate from their model catalog. Allowance is
// intentionally omitted because it measures plan-meter consumption, not price.
type OpenCodeUsageMetadata struct {
	BillingSource string   `json:"billing_source,omitempty"`
	ListCost      *float64 `json:"list_cost,omitempty"`
}

// Usage reports the persisted token accounting returned by the endpoint.
// InputTokens is the total prompt token count, including cached and
// cache-write tokens. OutputTokens includes reasoning tokens.
type Usage struct {
	InputTokens       int                   `json:"-"`
	OutputTokens      int                   `json:"-"`
	CachedInputTokens int                   `json:"-"`
	CacheWriteTokens  int                   `json:"-"`
	ReasoningTokens   int                   `json:"-"`
	TotalTokens       int                   `json:"-"`
	Cost              *float64              `json:"-"`
	OpenCode          OpenCodeUsageMetadata `json:"-"`
}

// APIError describes a non-successful response from the endpoint.
type APIError struct {
	RetryAfter string
	StatusCode int
	Message    string
	Body       string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("llm: endpoint returned HTTP %d: %s", e.StatusCode, e.Message)
}

// IsContextOverflowError reports provider rejections caused by a request that
// exceeds the model's context window.
func IsContextOverflowError(err error) bool {
	var apiError *APIError
	if !errors.As(err, &apiError) {
		return false
	}
	switch apiError.StatusCode {
	case http.StatusBadRequest, http.StatusRequestEntityTooLarge, http.StatusUnprocessableEntity:
	default:
		return false
	}
	text := strings.ToLower(apiError.Message + " " + apiError.Body)
	for _, marker := range []string{
		"context length", "context_length", "context window", "maximum context",
		"available context size",
		"too many tokens", "too long", "prompt is too long", "input is too long",
		"reduce the length", "maximum number of tokens", "token limit exceeded",
		"request too large", "string too long",
	} {
		if strings.Contains(text, marker) {
			return true
		}
	}
	return false
}

// Client sends requests to OpenAI-compatible Responses, Anthropic Messages,
// and Chat Completions endpoints. It is safe for concurrent use.
type Client struct {
	apiKey              string
	model               string
	reasoningEffort     string
	sessionID           string
	cacheKey            string
	cacheMessages       bool
	streamText          func(string)
	openCodeGo          bool
	endpoints           []endpointCandidate
	configuredEndpoint  EndpointType
	modelsEndpoint      string
	httpClient          *http.Client
	modelsTimeout       time.Duration
	completeTimeout     time.Duration
	maxResponseBodySize int64
	estimateCost        func(Usage) (float64, bool)
	endpointSelected    func(EndpointType)
	endpointMu          sync.RWMutex
	preferredEndpoint   EndpointType
	selectedEndpoint    EndpointType
	selectedURL         string
}

// ClientOptions configures provider request deadlines and response limits.
// Zero values use secure defaults.
type ClientOptions struct {
	// ReasoningEffort requests a model-supported effort. Empty leaves the
	// provider's default unchanged. Callers validate model capabilities.
	ReasoningEffort     string
	HTTPClient          *http.Client
	ModelsTimeout       time.Duration
	CompletionTimeout   time.Duration
	MaxResponseBodySize int64
	// PreferredEndpoint is attempted first when the configured URL has a
	// recognized endpoint suffix.
	PreferredEndpoint EndpointType
	// EndpointSelected runs after a protocol produces a valid completion and
	// differs from PreferredEndpoint. It must be safe for synchronous use.
	EndpointSelected func(EndpointType)
	// EstimateCost estimates USD cost when the provider response omits cost.
	// The boolean reports whether pricing was available.
	EstimateCost func(Usage) (float64, bool)
	// SessionID is a stable per-conversation ID (plain chat ID decimal for
	// completions, "models" fallback for model listing); only sent to
	// OpenCode Go endpoints.
	SessionID string
	// CacheScope is an opaque per-account conversation identifier. Only
	// known provider routes receive protocol-specific cache fields.
	CacheScope string
	// StreamText receives provisional text snapshots. Empty clears the preview.
	StreamText func(string)
}

// New creates a client. Endpoint must be a full Responses, Messages, or Chat
// Completions URL. Recognized suffixes enable fallback through sibling protocol
// URLs on HTTP 500 or an explicit structured unsupported-protocol HTTP 400;
// custom paths retain their previous Chat Completions behavior.
func New(apiKey, model, endpoint string, options ...ClientOptions) (*Client, error) {
	if len(options) > 1 {
		return nil, errors.New("llm: at most one client options value is allowed")
	}
	if strings.TrimSpace(apiKey) == "" {
		return nil, errors.New("llm: API key is required")
	}
	if strings.TrimSpace(model) == "" {
		return nil, errors.New("llm: model is required")
	}
	if strings.TrimSpace(endpoint) == "" {
		return nil, errors.New("llm: endpoint is required")
	}

	parsedEndpoint, err := url.Parse(endpoint)
	if err != nil {
		return nil, fmt.Errorf("llm: parse endpoint: %w", err)
	}
	if (parsedEndpoint.Scheme != "http" && parsedEndpoint.Scheme != "https") || parsedEndpoint.Host == "" {
		return nil, errors.New("llm: endpoint must be an absolute HTTP or HTTPS URL")
	}
	if parsedEndpoint.Fragment != "" {
		return nil, errors.New("llm: endpoint must not contain a fragment")
	}

	endpoints, configuredEndpoint, modelsEndpoint := configureEndpoints(parsedEndpoint, endpoint)

	configuration := ClientOptions{}
	if len(options) == 1 {
		configuration = options[0]
	}
	if configuration.ModelsTimeout < 0 {
		return nil, errors.New("llm: models timeout must not be negative")
	}
	configuration.ReasoningEffort = strings.ToLower(strings.TrimSpace(configuration.ReasoningEffort))
	if err := ValidateReasoningEffort(configuration.ReasoningEffort); err != nil {
		return nil, err
	}
	if configuration.CompletionTimeout < 0 {
		return nil, errors.New("llm: completion timeout must not be negative")
	}
	if configuration.MaxResponseBodySize < 0 {
		return nil, errors.New("llm: maximum response body size must not be negative")
	}
	if configuration.PreferredEndpoint != "" && !validEndpointType(configuration.PreferredEndpoint) {
		return nil, fmt.Errorf("llm: unsupported preferred endpoint type %q", configuration.PreferredEndpoint)
	}
	if configuration.ModelsTimeout == 0 {
		configuration.ModelsTimeout = defaultModelsTimeout
	}
	if configuration.CompletionTimeout == 0 {
		configuration.CompletionTimeout = defaultCompletionTimeout
	}
	if configuration.MaxResponseBodySize == 0 {
		configuration.MaxResponseBodySize = defaultMaxResponseBodySize
	}
	if configuration.HTTPClient == nil {
		configuration.HTTPClient = sharedProviderHTTPClient
	}

	var cacheKey string
	origin := strings.ToLower(parsedEndpoint.Hostname())
	if origin == "api.openai.com" && parsedEndpoint.Scheme == "https" {
		cacheKey = configuration.CacheScope
	}
	return &Client{
		streamText:          configuration.StreamText,
		cacheKey:            cacheKey,
		cacheMessages:       origin == "api.anthropic.com" && parsedEndpoint.Scheme == "https" && configuration.CacheScope != "",
		apiKey:              apiKey,
		model:               model,
		reasoningEffort:     configuration.ReasoningEffort,
		sessionID:           strings.TrimSpace(configuration.SessionID),
		openCodeGo:          isOpenCodeGoEndpoint(parsedEndpoint),
		endpoints:           endpoints,
		configuredEndpoint:  configuredEndpoint,
		modelsEndpoint:      modelsEndpoint,
		httpClient:          configuration.HTTPClient,
		modelsTimeout:       configuration.ModelsTimeout,
		completeTimeout:     configuration.CompletionTimeout,
		maxResponseBodySize: configuration.MaxResponseBodySize,
		estimateCost:        configuration.EstimateCost,
		endpointSelected:    configuration.EndpointSelected,
		preferredEndpoint:   configuration.PreferredEndpoint,
	}, nil
}

func isOpenCodeGoEndpoint(u *url.URL) bool {
	if u == nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	if host != "opencode.ai" && !strings.HasSuffix(host, ".opencode.ai") {
		return false
	}
	return strings.Contains(strings.ToLower(u.Path), "/go/")
}

func (c *Client) applyProviderHeaders(req *http.Request) {
	// User-Agent identifies client everywhere; session header Go-only.
	req.Header.Set("User-Agent", krituiUserAgent)
	if c.openCodeGo {
		session := strings.TrimSpace(c.sessionID)
		if session == "" {
			session = openCodeGoModelsSessionID
		}
		req.Header.Set(openCodeSessionHeader, session)
	}
}

// CompleteText performs one stateless provider request with exactly the given
// system prompt and user content. It sends no tools and returns the assistant
// text, rejecting tool-call responses.
func (c *Client) CompleteText(ctx context.Context, systemPrompt, userContent string) (string, error) {
	if c == nil {
		return "", errors.New("llm: client is required")
	}
	if strings.TrimSpace(systemPrompt) == "" {
		return "", errors.New("llm: system prompt is required")
	}
	completion, err := c.complete(ctx, []Message{
		{Role: "system", Content: systemPrompt},
		{Role: "user", Content: userContent},
	}, nil)
	if err != nil {
		return "", err
	}
	if err := validateAssistantMessage(completion); err != nil {
		return "", err
	}
	if len(completion.ToolCalls) > 0 {
		return "", errors.New("llm: text completion returned tool calls")
	}
	return completion.Content, nil
}

// CompleteMessages performs one provider request with the supplied message
// history and no tools. It returns the assistant message, including usage, and
// rejects tool-call responses.
func (c *Client) CompleteMessages(ctx context.Context, messages []Message) (Message, error) {
	if c == nil {
		return Message{}, errors.New("llm: client is required")
	}
	completion, err := c.complete(ctx, messages, nil)
	if err != nil {
		return Message{}, err
	}
	if err := validateAssistantMessage(completion); err != nil {
		return Message{}, err
	}
	if len(completion.ToolCalls) > 0 {
		return Message{}, errors.New("llm: message completion returned tool calls")
	}
	return completion, nil
}

func (c *Client) complete(ctx context.Context, messages []Message, definitions []tools.Definition) (Message, error) {
	if len(messages) == 0 {
		return Message{}, errors.New("llm: at least one message is required")
	}
	ctx, cancel := context.WithTimeout(ctx, c.completeTimeout)
	defer cancel()

	endpoints := c.orderedEndpoints()
	for index, endpoint := range endpoints {
		candidate := endpoint
		message, err := c.completeEndpoint(ctx, candidate, messages, definitions)
		if endpoint.typeName == EndpointMessages && endpoint.alternateURL != "" && isHTTP404Or405(err) {
			candidate.url, candidate.alternateURL = candidate.alternateURL, candidate.url
			message, err = c.completeEndpoint(ctx, candidate, messages, definitions)
		}
		if err == nil {
			c.rememberEndpoint(candidate)
			return message, nil
		}
		if index == len(endpoints)-1 || !canFallback(err) {
			return Message{}, err
		}
	}
	return Message{}, errors.New("llm: no completion endpoints are configured")
}

func (c *Client) completeEndpoint(ctx context.Context, endpoint endpointCandidate, messages []Message, definitions []tools.Definition) (Message, error) {
	for attempt := 0; ; attempt++ {
		message, err := c.completeEndpointOnce(ctx, endpoint, messages, definitions)
		if !errors.Is(err, ErrEmptyResponse) {
			return message, err
		}
		delay, ok := retryDelay(err, attempt)
		if !ok || ctx.Err() != nil {
			return Message{}, err
		}
		if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) <= delay {
			return Message{}, err
		}
		select {
		case <-ctx.Done():
			return Message{}, ctx.Err()
		case <-time.After(delay):
		}
	}
}

func (c *Client) completeEndpointOnce(ctx context.Context, endpoint endpointCandidate, messages []Message, definitions []tools.Definition) (Message, error) {
	switch endpoint.typeName {
	case EndpointResponses:
		return c.completeResponse(ctx, endpoint, messages, definitions)
	case EndpointMessages:
		return c.completeMessages(ctx, endpoint, messages, definitions)
	case EndpointChatCompletions:
		return c.completeChat(ctx, endpoint, messages, definitions)
	default:
		return Message{}, fmt.Errorf("llm: unsupported endpoint type %q", endpoint.typeName)
	}
}

func (c *Client) Models(ctx context.Context) ([]string, error) {
	infos, err := c.ModelInfos(ctx)
	if err != nil {
		return nil, err
	}
	ids := make([]string, len(infos))
	for i := range infos {
		ids[i] = infos[i].ID
	}
	return ids, nil
}

// ModelInfos lists provider models and input capability metadata when
// available. A top-level modalities list is authoritative for both images and
// PDFs; architecture and capability fields are used as fallbacks.
func (c *Client) ModelInfos(ctx context.Context) ([]ModelInfo, error) {
	ctx, cancel := context.WithTimeout(ctx, c.modelsTimeout)
	defer cancel()

	modelsURL, err := url.Parse(c.modelsEndpoint)
	if err != nil {
		return nil, fmt.Errorf("llm: parse models endpoint: %w", err)
	}

	var models []ModelInfo
	seenModels := make(map[string]struct{})
	seenCursors := make(map[string]struct{})
	for {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, modelsURL.String(), nil)
		if err != nil {
			return nil, fmt.Errorf("llm: create models request: %w", err)
		}
		req.Header.Set("Authorization", "Bearer "+c.apiKey)
		req.Header.Set("Accept", "application/json")
		if c.configuredEndpoint == EndpointMessages {
			req.Header.Set("X-Api-Key", c.apiKey)
			req.Header.Set("Anthropic-Version", "2023-06-01")
		}
		c.applyProviderHeaders(req)

		resp, err := c.httpClient.Do(req)
		if err != nil {
			return nil, fmt.Errorf("llm: send models request: %w", err)
		}
		if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
			err := endpointError(resp)
			resp.Body.Close()
			return nil, err
		}

		var response modelListResponse
		decodeErr := decodeJSONBody(resp.Body, c.maxResponseBodySize, &response)
		closeErr := resp.Body.Close()
		if decodeErr != nil {
			return nil, fmt.Errorf("llm: decode models response: %w", decodeErr)
		}
		if closeErr != nil {
			return nil, fmt.Errorf("llm: close models response: %w", closeErr)
		}

		for _, model := range response.Data {
			if model.ID == "" {
				continue
			}
			if _, exists := seenModels[model.ID]; exists {
				continue
			}
			seenModels[model.ID] = struct{}{}
			imageSupport := InputSupportUnknown
			pdfSupport := InputSupportUnknown
			if model.Modalities.Input != nil {
				imageSupport = modalityListSupport(model.Modalities.Input, true)
				pdfSupport = modalityListSupport(model.Modalities.Input, false)
			} else if model.Architecture.InputModalities != nil {
				imageSupport = modalityListSupport(model.Architecture.InputModalities, true)
				if modalityListSupport(model.Architecture.InputModalities, false) == InputSupportSupported {
					pdfSupport = InputSupportSupported
				}
			}
			if model.Capabilities.ImageInput.Supported != nil {
				imageSupport = boolSupport(*model.Capabilities.ImageInput.Supported)
			}
			if model.Capabilities.DocumentInput.Supported != nil {
				pdfSupport = boolSupport(*model.Capabilities.DocumentInput.Supported)
			} else if model.Capabilities.FileInput.Supported != nil {
				pdfSupport = boolSupport(*model.Capabilities.FileInput.Supported)
			}
			contextWindow := firstPositiveInt(
				model.ContextWindow, model.ContextLength, model.MaxContextLength,
				model.MaxModelLen, model.ContextSize,
			)
			models = append(models, ModelInfo{
				ID: model.ID, ImageSupport: imageSupport, PDFSupport: pdfSupport,
				ContextWindow: contextWindow,
			})
		}

		if c.configuredEndpoint != EndpointMessages || !response.HasMore {
			return models, nil
		}
		cursor := strings.TrimSpace(response.LastID)
		if cursor == "" {
			return nil, errors.New("llm: models response has more pages but no last_id")
		}
		if _, exists := seenCursors[cursor]; exists {
			return nil, fmt.Errorf("llm: models response repeated cursor %q", cursor)
		}
		seenCursors[cursor] = struct{}{}
		query := modelsURL.Query()
		query.Set("after_id", cursor)
		modelsURL.RawQuery = query.Encode()
	}
}

func boolSupport(value bool) InputSupport {
	if value {
		return InputSupportSupported
	}
	return InputSupportUnsupported
}

func modalityListSupport(modalities []string, image bool) InputSupport {
	for _, modality := range modalities {
		modality = strings.ToLower(strings.TrimSpace(modality))
		if image {
			if modality == "image" || strings.HasPrefix(modality, "image/") {
				return InputSupportSupported
			}
			continue
		}
		switch modality {
		case "application/pdf", "pdf", "file", "document":
			return InputSupportSupported
		}
	}
	return InputSupportUnsupported
}

func (c *Client) postJSON(ctx context.Context, endpoint endpointCandidate, payload any, target any) error {
	if c.streamText != nil {
		defer c.streamText("")
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("llm: encode request: %w", err)
	}
	for attempt := 0; ; attempt++ {
		err := c.postAttempt(ctx, endpoint, encoded, target)
		delay, ok := retryDelay(err, attempt)
		if !ok || ctx.Err() != nil {
			return err
		}
		if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) <= delay {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
	}
}

func (c *Client) postAttempt(ctx context.Context, endpoint endpointCandidate, encoded []byte, target any) error {
	resp, err := c.post(ctx, endpoint, encoded)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if c.streamText != nil && strings.HasPrefix(strings.ToLower(resp.Header.Get("Content-Type")), "text/event-stream") {
		return c.decodeStream(resp.Body, endpoint.typeName, target)
	}
	if err := decodeJSONBody(resp.Body, c.maxResponseBodySize, target); err != nil {
		return fmt.Errorf("llm: decode response: %w", err)
	}
	return nil
}

func (c *Client) post(ctx context.Context, endpoint endpointCandidate, payload []byte) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint.url, bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("llm: create request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.apiKey)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if c.streamText != nil {
		req.Header.Set("Accept", "text/event-stream, application/json")
	}
	if endpoint.typeName == EndpointMessages {
		req.Header.Set("X-Api-Key", c.apiKey)
		req.Header.Set("Anthropic-Version", "2023-06-01")
	}
	c.applyProviderHeaders(req)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("llm: send request: %w", err)
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		defer resp.Body.Close()
		return nil, endpointError(resp)
	}
	return resp, nil
}

func configureEndpoints(parsedEndpoint *url.URL, configuredURL string) ([]endpointCandidate, EndpointType, string) {
	path := strings.TrimRight(parsedEndpoint.Path, "/")
	configuredType := EndpointChatCompletions
	basePath := path
	recognized := false

	aliases := []struct {
		typeName EndpointType
		suffix   string
	}{
		{typeName: EndpointChatCompletions, suffix: "/chat/completions"},
		{typeName: EndpointMessages, suffix: "/chat/messages"},
		{typeName: EndpointResponses, suffix: "/responses"},
		{typeName: EndpointMessages, suffix: "/messages"},
	}
	for _, alias := range aliases {
		if strings.HasSuffix(path, alias.suffix) {
			configuredType = alias.typeName
			basePath = strings.TrimSuffix(path, alias.suffix)
			recognized = true
			break
		}
	}

	modelsURL := *parsedEndpoint
	if recognized {
		if openCodeURL, ok := openCodeModelsEndpoint(parsedEndpoint, basePath); ok {
			modelsURL = openCodeURL
		} else {
			modelsURL.Path = strings.TrimRight(basePath, "/") + "/models"
		}
	} else {
		modelsURL.Path = strings.TrimRight(path, "/") + "/models"
	}
	modelsURL.RawPath = ""

	if !recognized {
		return []endpointCandidate{{typeName: configuredType, url: configuredURL}}, configuredType, modelsURL.String()
	}

	endpoints := make([]endpointCandidate, 0, len(endpointDefinitions))
	for _, definition := range endpointDefinitions {
		endpointURL := *parsedEndpoint
		endpointURL.Path = strings.TrimRight(basePath, "/") + definition.suffix
		endpointURL.RawPath = ""
		value := endpointURL.String()
		if definition.typeName == configuredType {
			value = configuredURL
		}
		candidate := endpointCandidate{typeName: definition.typeName, url: value}
		if definition.typeName == EndpointMessages {
			alternateURL, err := alternateMessagesURL(value)
			if err == nil {
				candidate.alternateURL = alternateURL
			}
		}
		endpoints = append(endpoints, candidate)
	}
	return endpoints, configuredType, modelsURL.String()
}

func openCodeModelsEndpoint(parsedEndpoint *url.URL, basePath string) (url.URL, bool) {
	host := strings.ToLower(parsedEndpoint.Hostname())
	if host != "opencode.ai" && !strings.HasSuffix(host, ".opencode.ai") {
		return url.URL{}, false
	}
	path := strings.TrimRight(basePath, "/")
	var modelsPath string
	switch {
	case strings.HasPrefix(path, "/inference/go/"):
		modelsPath = "/inference/go/v1/models"
	case strings.HasPrefix(path, "/inference/"):
		modelsPath = "/inference/v1/models"
	default:
		return url.URL{}, false
	}
	modelsURL := *parsedEndpoint
	modelsURL.Path = modelsPath
	modelsURL.RawPath = ""
	return modelsURL, true
}

func alternateMessagesURL(endpoint string) (string, error) {
	parsed, err := url.Parse(endpoint)
	if err != nil {
		return "", err
	}
	path := strings.TrimRight(parsed.Path, "/")
	switch {
	case strings.HasSuffix(path, "/chat/messages"):
		parsed.Path = strings.TrimSuffix(path, "/chat/messages") + "/messages"
	case strings.HasSuffix(path, "/messages"):
		parsed.Path = strings.TrimSuffix(path, "/messages") + "/chat/messages"
	default:
		return "", nil
	}
	parsed.RawPath = ""
	return parsed.String(), nil
}

func validEndpointType(endpointType EndpointType) bool {
	switch endpointType {
	case EndpointResponses, EndpointMessages, EndpointChatCompletions:
		return true
	default:
		return false
	}
}

func (c *Client) orderedEndpoints() []endpointCandidate {
	c.endpointMu.RLock()
	start := c.selectedEndpoint
	selectedURL := c.selectedURL
	preferred := c.preferredEndpoint
	c.endpointMu.RUnlock()
	if start == "" {
		start = preferred
	}
	if !c.hasEndpoint(start) {
		start = c.configuredEndpoint
	}

	startIndex := 0
	for index, definition := range endpointDefinitions {
		if definition.typeName == start {
			startIndex = index
			break
		}
	}
	ordered := make([]endpointCandidate, 0, len(c.endpoints))
	for offset := range endpointDefinitions {
		typeName := endpointDefinitions[(startIndex+offset)%len(endpointDefinitions)].typeName
		for _, endpoint := range c.endpoints {
			if endpoint.typeName == typeName {
				candidate := endpoint
				if typeName == start && selectedURL != "" && selectedURL == candidate.alternateURL {
					candidate.url, candidate.alternateURL = candidate.alternateURL, candidate.url
				}
				ordered = append(ordered, candidate)
				break
			}
		}
	}
	return ordered
}

func (c *Client) hasEndpoint(endpointType EndpointType) bool {
	for _, endpoint := range c.endpoints {
		if endpoint.typeName == endpointType {
			return true
		}
	}
	return false
}

func (c *Client) rememberEndpoint(endpoint endpointCandidate) {
	c.endpointMu.Lock()
	c.selectedEndpoint = endpoint.typeName
	c.selectedURL = endpoint.url
	changed := c.preferredEndpoint != endpoint.typeName
	if changed {
		c.preferredEndpoint = endpoint.typeName
	}
	callback := c.endpointSelected
	c.endpointMu.Unlock()
	if changed && callback != nil {
		callback(endpoint.typeName)
	}
}

func isHTTP500(err error) bool {
	var apiError *APIError
	return errors.As(err, &apiError) && apiError.StatusCode == http.StatusInternalServerError
}

func isHTTP404Or405(err error) bool {
	var apiError *APIError
	return errors.As(err, &apiError) && (apiError.StatusCode == http.StatusNotFound || apiError.StatusCode == http.StatusMethodNotAllowed)
}

func canFallback(err error) bool {
	if isHTTP500(err) {
		return true
	}
	var apiError *APIError
	if !errors.As(err, &apiError) {
		return false
	}
	return apiError.StatusCode == http.StatusBadRequest && isUnsupportedProtocolError(apiError.Body)
}

func isUnsupportedProtocolError(body string) bool {
	var envelope map[string]json.RawMessage
	if json.Unmarshal([]byte(body), &envelope) != nil || envelope == nil {
		return false
	}
	fields := []map[string]json.RawMessage{envelope}
	if rawError, ok := envelope["error"]; ok {
		var errorEnvelope map[string]json.RawMessage
		if json.Unmarshal(rawError, &errorEnvelope) == nil && errorEnvelope != nil {
			fields = append(fields, errorEnvelope)
		}
	}
	for _, object := range fields {
		for _, key := range []string{"code", "type", "name"} {
			var identifier string
			if json.Unmarshal(object[key], &identifier) == nil && isUnsupportedProtocolIdentifier(identifier) {
				return true
			}
		}
	}
	return false
}

func isUnsupportedProtocolIdentifier(identifier string) bool {
	normalized := strings.NewReplacer("_", "", "-", "").Replace(strings.ToLower(strings.TrimSpace(identifier)))
	switch normalized {
	case "modelprotocolunsupported", "unsupportedprotocol", "protocolnotsupported":
		return true
	default:
		return false
	}
}

var sharedProviderHTTPClient = defaultHTTPClient()

func defaultHTTPClient() *http.Client {
	return &http.Client{Transport: &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   providerConnectTimeout,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          100,
		MaxIdleConnsPerHost:   10,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: time.Second,
	}}
}

func decodeJSONBody(body io.Reader, limit int64, target any) error {
	limited := &io.LimitedReader{R: body, N: limit}
	data, err := io.ReadAll(limited)
	if err != nil {
		return err
	}
	if limited.N == 0 {
		extra, err := io.ReadAll(io.LimitReader(body, 1))
		if err != nil {
			return err
		}
		if len(extra) != 0 {
			return fmt.Errorf("response exceeds %d bytes", limit)
		}
	}
	return json.Unmarshal(data, target)
}

func endpointError(resp *http.Response) error {
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodySize))
	if err != nil {
		return fmt.Errorf("llm: read error response: %w", err)
	}

	message := ""
	var errorResponse struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &errorResponse) == nil && errorResponse.Error.Message != "" {
		message = errorResponse.Error.Message
	}
	if message == "" {
		message = http.StatusText(resp.StatusCode)
	}

	return &APIError{
		RetryAfter: resp.Header.Get("Retry-After"),
		StatusCode: resp.StatusCode,
		Message:    message,
		Body:       string(body),
	}
}

func (c *Client) applyUsage(message *Message, usage Usage) {
	if usage.InputTokens != 0 {
		input := usage.InputTokens
		message.InputTokens = &input
	}
	if usage.OutputTokens != 0 {
		output := usage.OutputTokens
		message.OutputTokens = &output
	}
	if usage.CachedInputTokens != 0 {
		cached := usage.CachedInputTokens
		message.CachedInputTokens = &cached
	}
	if usage.CacheWriteTokens != 0 {
		write := usage.CacheWriteTokens
		message.CacheWriteTokens = &write
	}
	if usage.ReasoningTokens != 0 {
		reasoning := usage.ReasoningTokens
		message.ReasoningTokens = &reasoning
	}
	totalTokens := usage.TotalTokens
	if totalTokens == 0 {
		totalTokens = usage.InputTokens + usage.OutputTokens
	}
	if totalTokens != 0 {
		message.TotalTokens = &totalTokens
	}
	if usage.OpenCode.ListCost != nil && (c.openCodeGo || isGoBillingSource(usage.OpenCode.BillingSource)) {
		cost := *usage.OpenCode.ListCost
		message.Cost = &cost
		message.CostEstimated = false
		return
	}
	if usage.Cost != nil {
		cost := *usage.Cost
		message.Cost = &cost
		message.CostEstimated = false
		return
	}
	if c.estimateCost != nil {
		if cost, ok := c.estimateCost(usage); ok {
			message.Cost = &cost
			message.CostEstimated = true
		}
	}
}

func isGoBillingSource(source string) bool {
	switch strings.ToLower(strings.TrimSpace(source)) {
	case "go", "go-plus":
		return true
	default:
		return false
	}
}

// completionModel returns the model the user requested. Providers often
// rewrite aliases to canonical IDs or local file paths in their responses;
// the visible label should stay the model the user selected.
func (c *Client) completionModel(string) string {
	return c.model
}

func cloneRawMessages(messages []json.RawMessage) []json.RawMessage {
	cloned := make([]json.RawMessage, len(messages))
	for index, message := range messages {
		cloned[index] = append(json.RawMessage(nil), message...)
	}
	return cloned
}
