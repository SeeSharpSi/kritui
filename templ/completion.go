package templates

import (
	kritui_db "seesharpsi/kritui/db"
	"seesharpsi/kritui/llm"
)

// CompletionView separates the unfinished trailing tool chain from archived
// transcript messages. Stored conversation history is never changed.
type CompletionView struct {
	Messages   []llm.Message
	ToolCalls  []llm.ToolCall
	ToolErrors map[string]string
}

// ActiveCompletionView keeps trailing assistant/tool batches in the live tool
// list. A later user, final answer, or compaction archives preceding batches.
func ActiveCompletionView(messages []llm.Message, compaction *kritui_db.ChatCompaction) CompletionView {
	var compactedThrough int64
	if compaction != nil {
		compactedThrough = compaction.LastMessageID
	}
	start := len(messages)
	for start > 0 {
		message := messages[start-1]
		if compactedThrough > 0 && message.ID == compactedThrough {
			break
		}
		if message.Role != "tool" && (message.Role != "assistant" || len(message.ToolCalls) == 0) {
			break
		}
		start--
	}
	view := CompletionView{Messages: messages[:start]}
	for _, group := range messagesForView(messages[start:]) {
		view.ToolCalls = append(view.ToolCalls, group.ToolCalls...)
		if len(group.ToolErrors) > 0 {
			if view.ToolErrors == nil {
				view.ToolErrors = make(map[string]string)
			}
			for id, message := range group.ToolErrors {
				view.ToolErrors[id] = message
			}
		}
	}
	return view
}
