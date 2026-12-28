package llm

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	"sync"

	"seesharpsi/kritui/tools"
)

const (
	// DefaultMaxToolCallRounds limits consecutive tool-call rounds when no
	// explicit limit is configured.
	DefaultMaxToolCallRounds = 16
	toolErrorPrefix          = "Tool error: "
	// UnknownToolOutcome is saved only when recovery cannot establish whether
	// an interrupted invocation had external effects.
	UnknownToolOutcome = toolErrorPrefix + "Interrupted with unknown outcome. Verify external state before repeating this operation."
)

// MaxToolRoundsError reports that consecutive tool-call rounds reached the
// configured limit.
type MaxToolRoundsError struct {
	Limit int
}

func (e *MaxToolRoundsError) Error() string {
	return fmt.Sprintf("llm: reached maximum of %d consecutive tool-call rounds", e.Limit)
}

// ConversationBoundary describes messages generated since the previous
// boundary callback and whether the conversation can continue with another
// provider request. Generated is nil at the initial boundary.
type ConversationBoundary struct {
	Generated         []Message
	NeedsContinuation bool
}

// ConversationInput supplies user messages and an optional refreshed prompt
// context at a conversation boundary.
type ConversationInput struct {
	Messages      []Message
	PromptContext *PromptContext
}

// Conversation retains message history and executes tool calls requested by
// the model. A Conversation must not be used concurrently.
type Conversation struct {
	client            *Client
	stableSystem      string
	registry          *tools.Registry
	maxToolRounds     int
	toolCallLogger    *log.Logger
	toolCallObserver  func(ToolCall, bool, string)
	toolProgress      func(context.Context, Message, []Message, int) error
	parallel          bool
	roundBoundary     func(context.Context, ConversationBoundary) (ConversationInput, error)
	messages          []Message
	toolResultElision ToolResultElisionConfig
	elisionObserver   func(context.Context, []ToolResultElision) error
	summarizer        *Client
	summaryPrompt     string
	summaryCache      map[int]string
	summaryByInput    map[[32]byte]string
	requestShaper     func(context.Context, []Message, []tools.Definition) ([]Message, error)
	overflowHandler   func(context.Context) error
}

// SetToolProgress records the completed prefix before starting each call and
// once after the last call. A storage error must stop further execution.
func (c *Conversation) SetToolProgress(save func(context.Context, Message, []Message) error) {
	c.parallel = false
	c.toolProgress = nil
	if save != nil {
		c.toolProgress = func(ctx context.Context, m Message, results []Message, _ int) error { return save(ctx, m, results) }
	}
}

// SetBatchProgress enables parallel reads with durable in-flight tracking.
func (c *Conversation) SetBatchProgress(save func(context.Context, Message, []Message, int) error) {
	c.parallel = save != nil
	c.toolProgress = save
}

// SetToolCallLogger configures logging for tool names, arguments, and results.
// Passing nil disables tool-call logging.
func (c *Conversation) SetToolCallLogger(logger *log.Logger) {
	if c != nil {
		c.toolCallLogger = logger
	}
}

// SetToolCallObserver configures a callback invoked when a tool call starts
// and finishes. Result is empty while running and populated when finished.
func (c *Conversation) SetToolCallObserver(observer func(ToolCall, bool, string)) {
	if c != nil {
		c.toolCallObserver = observer
	}
}

// SetRoundBoundary configures a callback invoked before the first provider
// request and after each completed assistant response, including all of its
// tool results, before the next provider request or final return. Returned
// user messages are appended to history and continue the conversation.
func (c *Conversation) SetRoundBoundary(boundary func(context.Context, ConversationBoundary) (ConversationInput, error)) {
	if c != nil {
		c.roundBoundary = boundary
	}
}

// ToolErrorMessage returns error text from a tool result, or an empty string
// when the result does not represent an error.
func ToolErrorMessage(result string) string {
	if !strings.HasPrefix(result, toolErrorPrefix) {
		return ""
	}
	return strings.TrimSpace(strings.TrimPrefix(result, toolErrorPrefix))
}

// NewConversation creates a conversation with optional existing history. A
// nil registry disables tools.
func NewConversation(client *Client, registry *tools.Registry, promptContext PromptContext, messages ...Message) (*Conversation, error) {
	if client == nil {
		return nil, errors.New("llm: conversation client is required")
	}
	if promptContext.CurrentTime.IsZero() {
		return nil, errors.New("llm: prompt current time is required")
	}

	return &Conversation{
		client:        client,
		stableSystem:  systemPromptBase(promptContext) + "\n\n" + invariantPDFInstructions,
		registry:      registry,
		maxToolRounds: DefaultMaxToolCallRounds,
		messages: append(
			[]Message{{Role: "system", Content: systemPromptWithContext(promptContext)}},
			cloneMessages(messages)...,
		),
	}, nil
}

// SetMaxToolRounds limits consecutive tool-call rounds executed before a final
// response. Values at or below zero keep the default limit.
func (c *Conversation) SetMaxToolRounds(rounds int) {
	if c != nil && rounds > 0 {
		c.maxToolRounds = rounds
	}
}

// SetToolResultElision configures request-only tool-result shaping. The
// conversation's canonical message history is never modified by elision.
func (c *Conversation) SetToolResultElision(config ToolResultElisionConfig, summarizer *Client) error {
	if c == nil {
		return errors.New("llm: conversation is required")
	}
	if err := config.Validate(); err != nil {
		return err
	}
	if config.Mode == "" {
		config.Mode = ToolResultElisionNone
	}
	config.SummaryModel = strings.TrimSpace(config.SummaryModel)
	if config.Mode == ToolResultElisionSummarize && summarizer == nil {
		return errors.New("llm: tool-result summarizer client is required")
	}
	c.toolResultElision = config
	c.summarizer = summarizer
	c.summaryCache = nil
	c.summaryByInput = nil
	return nil
}

// SetToolResultElisionObserver configures a callback invoked after request
// shaping succeeds and before each main provider request. State reports the
// current elision status of every completed tool result, including false when
// nothing was reduced. Observer errors abort the completion before the provider
// request. Passing nil disables the callback.
func (c *Conversation) SetToolResultElisionObserver(observer func(context.Context, []ToolResultElision) error) {
	if c != nil {
		c.elisionObserver = observer
	}
}

// SetRequestShaper transforms messages for provider requests only. Canonical
// conversation history and checkpoint digests remain unchanged.
func (c *Conversation) SetRequestShaper(shaper func(context.Context, []Message, []tools.Definition) ([]Message, error)) {
	if c != nil {
		c.requestShaper = shaper
	}
}

// SetOverflowHandler permits one smaller retry per provider round.
func (c *Conversation) SetOverflowHandler(handler func(context.Context) error) {
	if c != nil {
		c.overflowHandler = handler
	}
}

// SetToolResultSummaryPrompt configures the system instruction sent with each
// tool-result summarization request. Blank text keeps the built-in default.
// Changing the prompt discards summaries cached under the previous prompt.
func (c *Conversation) SetToolResultSummaryPrompt(prompt string) {
	if c != nil && c.summaryPrompt != prompt {
		c.summaryPrompt = prompt
		c.summaryCache = nil
		c.summaryByInput = nil
	}
}

// Messages returns a copy of the conversation history.
func (c *Conversation) Messages() []Message {
	if c == nil {
		return nil
	}
	return cloneMessages(c.messages)
}

// Send adds a user message and completes the conversation, including any tool
// calls needed to produce the final assistant response. The final history is
// retrievable through Messages.
func (c *Conversation) Send(ctx context.Context, content string) error {
	if c == nil || c.client == nil {
		return errors.New("llm: conversation client is required")
	}

	c.messages = append(c.messages, Message{Role: "user", Content: content})
	return c.Complete(ctx)
}

// Complete continues from current history until the model returns a response
// without tool calls. It is useful for initial histories and for retrying a
// failed completion without adding another user message. The appended history
// is retrievable through Messages.
func (c *Conversation) Complete(ctx context.Context) error {
	if c == nil || c.client == nil {
		return errors.New("llm: conversation client is required")
	}

	var definitions []tools.Definition
	if c.registry != nil {
		definitions = c.registry.Definitions()
		slices.SortFunc(definitions, func(a, b tools.Definition) int { return strings.Compare(a.Name, b.Name) })
	}

	toolRounds := 0
	var rejectedSize int
	var lastFailure [sha256.Size]byte
	repeats := 0
	uncertain := unresolvedCalls(c.messages)
	boundaryCursor := 0
	if c.roundBoundary != nil {
		injected, err := c.invokeRoundBoundary(ctx, ConversationBoundary{NeedsContinuation: true})
		if err != nil {
			return err
		}
		if injected {
			toolRounds = 0
		}
		boundaryCursor = len(c.messages)
	}

	for {
		requestMessages, err := c.shapeToolResults(ctx)
		if err != nil {
			return err
		}
		if c.elisionObserver != nil {
			if err := c.elisionObserver(ctx, toolResultElisionState(c.messages, requestMessages)); err != nil {
				return err
			}
		}
		if c.requestShaper != nil {
			shaped, shapeErr := c.requestShaper(ctx, requestMessages, definitions)
			if shapeErr != nil {
				return shapeErr
			}
			if len(shaped) == 0 {
				return errors.New("llm: request shaper returned no messages")
			}
			requestMessages = shaped
		}
		requestMessages = c.cacheableMessages(requestMessages)
		if rejectedSize > 0 && requestSize(requestMessages) >= rejectedSize {
			return ErrOverflowUnchanged
		}
		completion, err := c.client.complete(ctx, requestMessages, definitions)
		if err != nil {
			if rejectedSize == 0 && c.overflowHandler != nil && IsContextOverflowError(err) {
				rejectedSize = requestSize(requestMessages)
				if handlerErr := c.overflowHandler(ctx); handlerErr != nil {
					return fmt.Errorf("llm: context overflow recovery: %w", handlerErr)
				}
				continue
			}
			return err
		}
		rejectedSize = 0
		if err := validateAssistantMessage(completion); err != nil {
			return err
		}

		calls := completion.ToolCalls
		if len(calls) == 0 {
			c.messages = append(c.messages, cloneMessage(completion))
			if c.roundBoundary == nil {
				return nil
			}
			injected, err := c.invokeRoundBoundary(ctx, ConversationBoundary{
				Generated:         cloneMessages(c.messages[boundaryCursor:]),
				NeedsContinuation: false,
			})
			if err != nil {
				return err
			}
			boundaryCursor = len(c.messages)
			if !injected {
				return nil
			}
			toolRounds = 0
			repeats = 0
			continue
		}
		if toolRounds >= c.maxToolRounds {
			return &MaxToolRoundsError{Limit: c.maxToolRounds}
		}
		c.messages = append(c.messages, cloneMessage(completion))

		resultStart := len(c.messages)
		for i := 0; i < len(calls); {
			if err := ctx.Err(); err != nil {
				return err
			}
			end := i + 1
			if c.parallel && len(uncertain) == 0 && c.parallelRead(calls[i]) {
				for end < len(calls) && end-i < 3 && c.parallelRead(calls[end]) {
					end++
				}
			}
			if c.toolProgress != nil {
				if err := c.toolProgress(ctx, completion, c.messages[resultStart:], end); err != nil {
					return err
				}
			}
			if end-i > 1 {
				results, err := c.readWave(ctx, calls[i:end])
				if err != nil {
					return err
				}
				c.messages = append(c.messages, results...)
				i = end
				continue
			}
			call := calls[i]
			i = end
			result := UnknownToolOutcome
			if len(uncertain) == 0 || !uncertain[callKey(call.Function)] {
				result, err = c.executeToolCall(ctx, call)
				if err != nil {
					return err
				}
			}
			c.messages = append(c.messages, Message{
				Role:       "tool",
				Content:    result,
				ToolCallID: call.ID,
			})
		}

		results := c.messages[resultStart:]
		if c.toolProgress != nil {
			if err := c.toolProgress(ctx, completion, results, len(calls)); err != nil {
				return err
			}
		}
		if fingerprint, failed := failedRound(calls, results); failed {
			if fingerprint != lastFailure {
				repeats = 0
			}
			lastFailure = fingerprint
			repeats++
		} else {
			repeats = 0
		}
		toolRounds++
		if c.roundBoundary == nil {
			if repeats >= 3 {
				return ErrRepeatedToolFailure
			}
			continue
		}
		injected, err := c.invokeRoundBoundary(ctx, ConversationBoundary{
			Generated:         cloneMessages(c.messages[boundaryCursor:]),
			NeedsContinuation: true,
		})
		if err != nil {
			return err
		}
		if injected {
			toolRounds = 0
			repeats = 0
		} else if repeats >= 3 {
			return ErrRepeatedToolFailure
		}
		boundaryCursor = len(c.messages)
	}
}

// A new provider call ID does not make a replay safe. Hold identical requests
// for the current user turn even if the model ignores the recovery message.
func unresolvedCalls(history []Message) map[string]bool {
	var blocked map[string]bool
	for i := len(history) - 1; i >= 0 && history[i].Role != "user"; i-- {
		m := history[i]
		if m.Role != "tool" || m.Content != UnknownToolOutcome {
			continue
		}
		for j := i - 1; j >= 0; j-- {
			if history[j].Role == "tool" {
				continue
			}
			for _, call := range history[j].ToolCalls {
				if call.ID == m.ToolCallID {
					if blocked == nil {
						blocked = make(map[string]bool)
					}
					blocked[callKey(call.Function)] = true
				}
			}
			break
		}
	}
	return blocked
}

func callKey(fn FunctionCall) string {
	var args any
	decoder := json.NewDecoder(strings.NewReader(fn.Arguments))
	decoder.UseNumber()
	if json.Valid([]byte(fn.Arguments)) && decoder.Decode(&args) == nil {
		if normalized, err := json.Marshal(args); err == nil {
			fn.Arguments = string(normalized)
		}
	}
	return fn.Name + "\x00" + fn.Arguments
}

// Ignore provider call IDs. A successful call, changed arguments, or a
// different error indicates progress, including intentional polling.
func failedRound(calls []ToolCall, results []Message) ([sha256.Size]byte, bool) {
	var sum [sha256.Size]byte
	h := sha256.New()
	enc := json.NewEncoder(h)
	for i, result := range results {
		if ToolErrorMessage(result.Content) == "" {
			return sum, false
		}
		_ = enc.Encode([2]string{callKey(calls[i].Function), result.Content})
	}
	copy(sum[:], h.Sum(nil))
	return sum, true
}

// Compare outbound history only on overflow. Tools are fixed for the round.
// Bytes are a progress check, not a prediction of provider token counts.
func requestSize(messages []Message) int {
	size := 0
	for _, m := range messages {
		size += len(m.Role) + len(m.Content) + len(m.ToolCallID)
		for _, a := range m.Attachments {
			size += len(a.Data)
		}
		for _, call := range m.ToolCalls {
			size += len(call.ID) + len(call.Function.Name) + len(call.Function.Arguments)
		}
		for _, output := range m.ProviderMetadata.responsesOutput {
			size += len(output)
		}
	}
	return size
}

func (c *Conversation) invokeRoundBoundary(ctx context.Context, boundary ConversationBoundary) (bool, error) {
	input, err := c.roundBoundary(ctx, boundary)
	if err != nil {
		return false, err
	}
	return c.applyRoundBoundaryInput(input)
}

func (c *Conversation) applyRoundBoundaryInput(input ConversationInput) (bool, error) {
	messages := cloneMessages(input.Messages)
	for index, message := range messages {
		if message.Role != "user" {
			return false, fmt.Errorf("llm: boundary message %d role must be user, got %q", index, message.Role)
		}
		if strings.TrimSpace(message.Content) == "" && len(message.Attachments) == 0 {
			return false, fmt.Errorf("llm: boundary message %d must contain content or attachments", index)
		}
		for _, attachment := range message.Attachments {
			if err := validateAttachment(attachment); err != nil {
				return false, fmt.Errorf("llm: boundary message %d: %w", index, err)
			}
		}
	}
	if input.PromptContext != nil {
		c.stableSystem = systemPromptBase(*input.PromptContext) + "\n\n" + invariantPDFInstructions
		c.messages[0] = Message{Role: "system", Content: systemPromptWithContext(*input.PromptContext)}
	}
	c.messages = append(c.messages, messages...)
	return len(messages) > 0, nil
}

// Keep the current clock and attachment inventory near the active request.
// Canonical history, including snapshotted prompts, remains untouched.
func (c *Conversation) cacheableMessages(messages []Message) []Message {
	if c.client.cacheKey == "" && !c.client.cacheMessages && !c.client.openCodeGo {
		return messages
	}
	if len(messages) == 0 || messages[0].Role != "system" || c.stableSystem == "" {
		return messages
	}
	tail, ok := strings.CutPrefix(messages[0].Content, c.stableSystem)
	if !ok || tail == "" {
		return messages
	}
	for i := len(messages) - 1; i > 0; i-- {
		if messages[i].Role != "user" || strings.HasPrefix(messages[i].Content, "<conversation-checkpoint>") {
			continue
		}
		out := slices.Clone(messages)
		out[0].Content = c.stableSystem
		out[i].Content += tail
		return out
	}
	return messages
}

func (c *Conversation) parallelRead(call ToolCall) bool {
	if c.registry == nil {
		return false
	}
	tool, _ := c.registry.Lookup(call.Function.Name)
	read, ok := tool.(tools.ParallelTool)
	return ok && read.ParallelSafe()
}

func (c *Conversation) readWave(ctx context.Context, calls []ToolCall) ([]Message, error) {
	results := make([]Message, len(calls))
	errs := make([]error, len(calls))
	var wg sync.WaitGroup
	for i, call := range calls {
		if c.toolCallObserver != nil {
			c.toolCallObserver(call, true, "")
		}
		wg.Go(func() {
			defer func() {
				if recover() != nil {
					errs[i] = errors.New("llm: read tool panicked")
				}
			}()
			result, err := c.runTool(ctx, call)
			results[i] = Message{Role: "tool", ToolCallID: call.ID, Content: result}
			errs[i] = err
		})
	}
	wg.Wait()
	for i, call := range calls {
		if c.toolCallObserver != nil {
			c.toolCallObserver(call, false, results[i].Content)
		}
	}
	return results, errors.Join(errs...)
}

func (c *Conversation) executeToolCall(ctx context.Context, call ToolCall) (result string, err error) {
	if c.toolCallObserver != nil {
		c.toolCallObserver(call, true, "")
		defer func() {
			c.toolCallObserver(call, false, result)
		}()
	}
	return c.runTool(ctx, call)
}

func (c *Conversation) runTool(ctx context.Context, call ToolCall) (result string, err error) {
	defer func() {
		if c.toolCallLogger == nil {
			return
		}
		if err != nil {
			c.toolCallLogger.Printf("tool call: name=%q arguments=%q error=%q", call.Function.Name, call.Function.Arguments, err.Error())
			return
		}
		c.toolCallLogger.Printf("tool call: name=%q arguments=%q response=%q", call.Function.Name, call.Function.Arguments, result)
	}()

	if c.registry == nil {
		return fmt.Sprintf("%sno tools are available; cannot execute %q", toolErrorPrefix, call.Function.Name), nil
	}

	result, err = c.registry.Execute(tools.WithToolCallID(ctx, call.ID), call.Function.Name, json.RawMessage(call.Function.Arguments))
	if err == nil {
		return result, nil
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return "", ctxErr
	}
	return toolErrorPrefix + err.Error(), nil
}

func validateToolCall(call ToolCall) error {
	if strings.TrimSpace(call.ID) == "" {
		return errors.New("llm: tool call ID is required")
	}
	if call.Type != "function" {
		return fmt.Errorf("llm: unsupported tool call type %q", call.Type)
	}
	if strings.TrimSpace(call.Function.Name) == "" {
		return fmt.Errorf("llm: tool call %q has no function name", call.ID)
	}
	return nil
}

func validateAssistantMessage(message Message) error {
	if message.Role != "assistant" {
		return fmt.Errorf("llm: completion message role must be assistant, got %q", message.Role)
	}
	if strings.TrimSpace(message.Content) == "" && len(message.ToolCalls) == 0 {
		return ErrEmptyResponse
	}

	seenIDs := make(map[string]struct{}, len(message.ToolCalls))
	for _, call := range message.ToolCalls {
		if err := validateToolCall(call); err != nil {
			return err
		}
		id := strings.TrimSpace(call.ID)
		if _, exists := seenIDs[id]; exists {
			return fmt.Errorf("llm: duplicate tool call ID %q", id)
		}
		seenIDs[id] = struct{}{}
	}
	return nil
}

func cloneMessages(messages []Message) []Message {
	cloned := make([]Message, len(messages))
	for index, message := range messages {
		cloned[index] = cloneMessage(message)
	}
	return cloned
}

func cloneMessage(message Message) Message {
	message.Attachments = append([]UserAttachment(nil), message.Attachments...)
	for i := range message.Attachments {
		message.Attachments[i].Data = append([]byte(nil), message.Attachments[i].Data...)
	}
	message.ToolCalls = append([]ToolCall(nil), message.ToolCalls...)
	message.PromptAppendTexts = append([]string(nil), message.PromptAppendTexts...)
	message.ProviderMetadata = message.ProviderMetadata.clone()
	return message
}
