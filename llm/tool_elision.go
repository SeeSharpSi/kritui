package llm

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// ToolResultElisionMode selects how tool-result content is shaped for provider
// requests. Canonical conversation history remains unchanged.
type ToolResultElisionMode string

const (
	ToolResultElisionNone          ToolResultElisionMode = "none"
	ToolResultElisionCurrentTurn   ToolResultElisionMode = "current_turn"
	ToolResultElisionLastUserTurns ToolResultElisionMode = "last_user_turns"
	ToolResultElisionBudget        ToolResultElisionMode = "tool_result_budget"
	ToolResultElisionSummarize     ToolResultElisionMode = "summarize"
	MaxElisionUserTurns                                  = 1000
	MaxElisionTokenBudget                                = 10000000
)

const (
	elidedToolResultMarker     = "[Tool result elided]"
	summarizedToolResultMarker = "[Tool result summarized]\n"
	minToolResultSummaryBytes  = 64
	maxToolResultSummaryBytes  = 32_000
)

// ToolResultElisionConfig controls request-only reduction of tool-result
// bodies. TokenBudget uses an approximate ceil(UTF-8 bytes / 4) count; marker
// costs and the preserved trailing fresh-result batch form an irreducible
// floor.
type ToolResultElisionConfig struct {
	Mode         ToolResultElisionMode
	UserTurns    int
	TokenBudget  int
	SummaryModel string
}

// ToolResultElision reports the request-only state of one completed tool
// result. MessageIndex indexes Conversation.Messages(), including its prepended
// system message. ToolCallIndex indexes that assistant message's ToolCalls.
type ToolResultElision struct {
	MessageIndex  int
	ToolCallIndex int
	Elided        bool
}

// Validate checks only parameters used by the selected mode. Empty Mode is
// equivalent to ToolResultElisionNone.
func (config ToolResultElisionConfig) Validate() error {
	switch config.Mode {
	case "", ToolResultElisionNone, ToolResultElisionCurrentTurn:
		return nil
	case ToolResultElisionLastUserTurns:
		if config.UserTurns < 1 || config.UserTurns > MaxElisionUserTurns {
			return fmt.Errorf("llm: tool-result elision user turns must be between 1 and %d", MaxElisionUserTurns)
		}
	case ToolResultElisionBudget:
		if config.TokenBudget < 1 || config.TokenBudget > MaxElisionTokenBudget {
			return fmt.Errorf("llm: tool-result token budget must be between 1 and %d", MaxElisionTokenBudget)
		}
	case ToolResultElisionSummarize:
		model := strings.TrimSpace(config.SummaryModel)
		if model == "" {
			return errors.New("llm: tool-result summary model is required")
		}
		if len(model) > 512 {
			return errors.New("llm: tool-result summary model must be at most 512 bytes")
		}
	default:
		return fmt.Errorf("llm: unsupported tool-result elision mode %q", config.Mode)
	}
	return nil
}

func (c *Conversation) shapeToolResults(ctx context.Context) ([]Message, error) {
	canonical := c.messages
	config := c.toolResultElision
	switch config.Mode {
	case "", ToolResultElisionNone:
		return canonical, nil
	}
	// Only Content is replaced. Attachment and tool payloads are immutable.
	shaped := slices.Clone(canonical)
	freshStart := trailingToolBatchStart(canonical)
	eligible := eligibleToolResults(canonical, freshStart, config)

	switch config.Mode {
	case ToolResultElisionCurrentTurn, ToolResultElisionLastUserTurns:
		for _, index := range eligible {
			shaped[index].Content = elidedToolResultMarker
		}
	case ToolResultElisionBudget:
		applyToolResultBudget(canonical, shaped, eligible, config.TokenBudget)
	case ToolResultElisionSummarize:
		if c.summaryCache == nil {
			c.summaryCache = make(map[int]string)
			c.summaryByInput = make(map[[32]byte]string)
		}
		for _, index := range eligible {
			if len(canonical[index].Content) <= minToolResultSummaryBytes {
				continue
			}
			summary, ok := c.summaryCache[index]
			if !ok {
				name, args := toolCallContext(canonical, index)
				h := sha256.New()
				fmt.Fprintf(h, "%q:%q:", name, args)
				h.Write([]byte(canonical[index].Content))
				var key [32]byte
				copy(key[:], h.Sum(nil))
				if cached, exists := c.summaryByInput[key]; exists {
					c.summaryCache[index] = cached
					if len(cached) < len(canonical[index].Content) {
						shaped[index].Content = cached
					}
					continue
				}
				var err error
				summary, err = c.summarizeToolResult(ctx, canonical, index)
				if err != nil {
					if ctxErr := ctx.Err(); ctxErr != nil {
						return nil, ctxErr
					}
					// Summaries are an optional context reduction. A failed
					// auxiliary provider must not abort the main completion.
					// Cache the original result so later rounds do not retry it.
					c.summaryCache[index] = canonical[index].Content
					continue
				}
				c.summaryCache[index] = summary
				c.summaryByInput[key] = summary
			}
			if len(summary) <= len(canonical[index].Content) {
				shaped[index].Content = summary
			}
		}
	default:
		return nil, fmt.Errorf("llm: unsupported tool-result elision mode %q", config.Mode)
	}
	return shaped, nil
}

// toolResultElisionState reports actual reductions by comparing shaped request
// messages with canonical history. Each tool result is associated with the
// closest preceding assistant message that declares its call ID, so repeated
// IDs in later rounds map to the correct round.
func toolResultElisionState(canonical, shaped []Message) []ToolResultElision {
	states := make([]ToolResultElision, 0)
	if len(shaped) != len(canonical) {
		return states
	}
	for index, message := range canonical {
		if message.Role != "tool" || message.ToolCallID == "" {
			continue
		}
		for previous := index - 1; previous >= 0; previous-- {
			if canonical[previous].Role != "assistant" {
				continue
			}
			matched := false
			for callIndex, call := range canonical[previous].ToolCalls {
				if call.ID != message.ToolCallID {
					continue
				}
				states = append(states, ToolResultElision{
					MessageIndex:  previous,
					ToolCallIndex: callIndex,
					Elided:        shaped[index].Content != message.Content,
				})
				matched = true
				break
			}
			if matched {
				break
			}
		}
	}
	return states
}

func trailingToolBatchStart(messages []Message) int {
	index := len(messages)
	for index > 0 && messages[index-1].Role == "tool" {
		index--
	}
	return index
}

func eligibleToolResults(messages []Message, freshStart int, config ToolResultElisionConfig) []int {
	cutoff := -1
	switch config.Mode {
	case ToolResultElisionCurrentTurn:
		cutoff = latestUserMessage(messages)
	case ToolResultElisionLastUserTurns:
		users := userMessageIndexes(messages)
		if len(users) < config.UserTurns {
			return nil
		}
		cutoff = users[len(users)-config.UserTurns]
	case ToolResultElisionSummarize:
		cutoff = latestUserMessage(messages)
	case ToolResultElisionBudget:
		cutoff = len(messages)
	default:
		return nil
	}
	if cutoff < 0 {
		return nil
	}

	indexes := make([]int, 0)
	for index := 0; index < len(messages) && index < freshStart; index++ {
		if messages[index].Role == "tool" && index < cutoff {
			indexes = append(indexes, index)
		}
	}
	return indexes
}

func latestUserMessage(messages []Message) int {
	for index := len(messages) - 1; index >= 0; index-- {
		if messages[index].Role == "user" {
			return index
		}
	}
	return -1
}

func userMessageIndexes(messages []Message) []int {
	indexes := make([]int, 0)
	for index, message := range messages {
		if message.Role == "user" {
			indexes = append(indexes, index)
		}
	}
	return indexes
}

func applyToolResultBudget(canonical, shaped []Message, eligible []int, budget int) {
	total := int64(0)
	for _, message := range canonical {
		if message.Role == "tool" {
			total += estimateToolResultTokens(message.Content)
		}
	}
	markerCost := estimateToolResultTokens(elidedToolResultMarker)
	for _, index := range eligible {
		if total <= int64(budget) {
			return
		}
		originalCost := estimateToolResultTokens(canonical[index].Content)
		if markerCost >= originalCost {
			continue
		}
		shaped[index].Content = elidedToolResultMarker
		total += markerCost - originalCost
	}
}

// estimateToolResultTokens uses ceil(UTF-8 byte length / 4). The marker and
// preserved fresh-result batch cannot be reduced, so either can keep total
// above the configured budget.
func estimateToolResultTokens(content string) int64 {
	bytes := int64(len(content))
	tokens := bytes / 4
	if bytes%4 != 0 {
		tokens++
	}
	return tokens
}

func (c *Conversation) summarizeToolResult(ctx context.Context, messages []Message, index int) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if c.summarizer == nil {
		return "", errors.New("llm: tool-result summarizer client is required")
	}
	functionName, arguments := toolCallContext(messages, index)
	var prompt strings.Builder
	if functionName != "" {
		fmt.Fprintf(&prompt, "Tool function: %s\n", functionName)
	}
	if arguments != "" {
		fmt.Fprintf(&prompt, "Tool arguments: %s\n", arguments)
	}
	prompt.WriteString("Tool result:\n")
	prompt.WriteString(clipToolResultForSummary(messages[index].Content))

	summaryPrompt := c.summaryPrompt
	if strings.TrimSpace(summaryPrompt) == "" {
		summaryPrompt = toolResultSummaryPrompt(functionName)
	}
	completion, err := c.summarizer.complete(ctx, []Message{
		{Role: "system", Content: summaryPrompt},
		{Role: "user", Content: prompt.String()},
	}, nil)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return "", ctxErr
		}
		return "", err
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if completion.Role != "assistant" || strings.TrimSpace(completion.Content) == "" || len(completion.ToolCalls) != 0 {
		return "", errors.New("llm: tool-result summarizer must return nonempty assistant text without tool calls")
	}
	return summarizedToolResultMarker + strings.TrimSpace(completion.Content), nil
}

func toolResultSummaryPrompt(functionName string) string {
	switch {
	case functionName == "webfetch":
		return "Summarize the fetched page. Preserve the URL, title, dates, names, numbers, and key claims. Do not invent information. Return summary text only."
	case functionName == "websearch":
		return "Summarize the search results. Preserve result titles, URLs, dates, and the facts they establish. Do not invent information. Return summary text only."
	case strings.HasPrefix(functionName, "git_"):
		return "Summarize the Git output. Preserve repository names, refs, commit IDs, paths, filenames, errors, and relevant diff hunks. Do not invent information. Return summary text only."
	default:
		return DefaultCompactionPrompt()
	}
}

func clipToolResultForSummary(value string) string {
	runes := []rune(value)
	if len(runes) <= maxToolResultSummaryBytes {
		return value
	}
	half := maxToolResultSummaryBytes / 2
	omitted := len(runes) - maxToolResultSummaryBytes
	return string(runes[:half]) + fmt.Sprintf("\n[... %d characters omitted for summarization ...]\n", omitted) + string(runes[len(runes)-half:])
}

func toolCallContext(messages []Message, toolIndex int) (string, string) {
	toolCallID := messages[toolIndex].ToolCallID
	for index := toolIndex - 1; index >= 0; index-- {
		if messages[index].Role != "assistant" {
			continue
		}
		for _, call := range messages[index].ToolCalls {
			if call.ID == toolCallID {
				return call.Function.Name, call.Function.Arguments
			}
		}
	}
	return "", ""
}
