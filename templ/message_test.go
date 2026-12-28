package templates

import (
	"bytes"
	"context"
	"encoding/json"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/net/html"

	kritui_db "seesharpsi/kritui/db"
	"seesharpsi/kritui/llm"
	"seesharpsi/kritui/themes"
)

func usagePointer[T int | float64](value T) *T {
	return &value
}

func TestMessageEditPreservesMultilineText(t *testing.T) {
	const content = "First line\n\n</textarea> & <more>\nLast line"
	var output bytes.Buffer
	if err := UserMessage("7", llm.Message{ID: 1, Role: "user", Content: content}).Render(t.Context(), &output); err != nil {
		t.Fatal(err)
	}
	doc, err := html.Parse(&output)
	if err != nil {
		t.Fatal(err)
	}
	edit := htmlNodeByClass(doc, "message-edit-input")
	if edit == nil || edit.Data != "textarea" || htmlAttributeValue(edit, "name") != "message" || htmlNodeText(edit) != content {
		t.Fatalf("editor did not preserve multiline content: %+v", edit)
	}
}

func TestHomeThinkingUsesSelectedProviderForEachPicker(t *testing.T) {
	home := HomeData{
		ChatID: "42", Theme: themes.Default(),
		Models:        []string{"1/shared", "2/shared", "3/shared"},
		SelectedModel: "shared", SelectedModelValue: "1/shared", SelectedReasoningEffort: "high",
		DefaultModel: "shared", DefaultModelValue: "2/shared", DefaultReasoningEffort: "low",
		TitleGenerationModel: "shared", TitleGenerationModelValue: "3/shared", TitleReasoningEffort: "medium",
		ModelDetails: map[string]ModelDetail{
			"1/shared": {ReasoningEfforts: []string{"high"}},
			"2/shared": {ReasoningEfforts: []string{"low"}},
			"3/shared": {ReasoningEfforts: []string{"medium"}},
		},
	}
	var output bytes.Buffer
	if err := Home(home).Render(t.Context(), &output); err != nil {
		t.Fatal(err)
	}
	if err := SettingsPage(SettingsPanelData{
		Models: home.Models, ModelDetails: home.ModelDetails,
		SelectedModel: home.DefaultModel, SelectedModelValue: home.DefaultModelValue, ReasoningEffort: home.DefaultReasoningEffort,
		TitleGenerationModel: home.TitleGenerationModel, TitleGenerationModelValue: home.TitleGenerationModelValue, TitleReasoningEffort: home.TitleReasoningEffort,
	}).Render(t.Context(), &output); err != nil {
		t.Fatal(err)
	}
	doc, err := html.Parse(&output)
	if err != nil {
		t.Fatal(err)
	}
	for scope, want := range map[string]string{"chat": "high", "default": "low", "title": "medium"} {
		picker := findHTMLNode(doc, func(n *html.Node) bool { return htmlAttributeValue(n, "id") == scope+"-thinking" })
		if picker == nil {
			t.Fatalf("missing %s picker", scope)
		}
		checked := findHTMLNode(picker, func(n *html.Node) bool { return n.Data == "input" && htmlNodeHasAttribute(n, "checked") })
		if checked == nil || htmlAttributeValue(checked, "value") != want {
			t.Errorf("%s picker: expected %s, got %+v", scope, want, checked)
		}
	}
}

func TestToolCallElisionPresentation(t *testing.T) {
	const elisionTitle = `title="Tool result elided from model context"`
	render := func(t *testing.T, calls []llm.ToolCall, errors map[string]string) string {
		t.Helper()
		var output bytes.Buffer
		if err := ToolCalls(calls, "", errors).Render(context.Background(), &output); err != nil {
			t.Fatal(err)
		}
		return output.String()
	}

	t.Run("elided success keeps arguments and mutes the name class", func(t *testing.T) {
		call := llm.ToolCall{
			ID: "call-ok", Type: "function", ResultElided: true,
			Function: llm.FunctionCall{Name: "lookup", Arguments: `{"key":"value"}`},
		}
		markup := render(t, []llm.ToolCall{call}, nil)
		for _, want := range []string{`class="tool-call tool-elided"`, elisionTitle, `class="tool-call-toggle"`, "</button>"} {
			if !strings.Contains(markup, want) {
				t.Fatalf("elided success markup missing %q: %s", want, markup)
			}
		}
		if strings.Count(markup, "tool-elided") != 1 {
			t.Fatalf("elision class leaked outside the name: %s", markup)
		}
		if strings.Count(markup, "<code") != 1 || strings.Contains(markup, `<code class=`) {
			t.Fatalf("argument body should remain unclassified: %s", markup)
		}
	})

	t.Run("elided error keeps the original error body", func(t *testing.T) {
		call := llm.ToolCall{
			ID: "call-error", Type: "function", ResultElided: true,
			Function: llm.FunctionCall{Name: "lookup", Arguments: `{"key":"value"}`},
		}
		markup := render(t, []llm.ToolCall{call}, map[string]string{"call-error": "provider rejected input"})
		for _, want := range []string{`class="tool-call tool-error tool-elided"`, elisionTitle, `class="tool-call-error" role="alert"`, "provider rejected input"} {
			if !strings.Contains(markup, want) {
				t.Fatalf("elided error markup missing %q: %s", want, markup)
			}
		}
		if strings.Count(markup, "tool-elided") != 1 {
			t.Fatalf("elision class leaked into the error body: %s", markup)
		}
	})

	t.Run("elided no-argument call marks the strong name", func(t *testing.T) {
		call := llm.ToolCall{
			ID: "call-bare", Type: "function", ResultElided: true,
			Function: llm.FunctionCall{Name: "lookup", Arguments: "{}"},
		}
		markup := render(t, []llm.ToolCall{call}, nil)
		for _, want := range []string{`class="tool-call tool-elided"`, `<strong ` + elisionTitle + `>lookup</strong>`} {
			if !strings.Contains(markup, want) {
				t.Fatalf("elided no-argument markup missing %q: %s", want, markup)
			}
		}
	})

	t.Run("full results keep the normal name presentation", func(t *testing.T) {
		calls := []llm.ToolCall{
			{ID: "call-full", Type: "function", Function: llm.FunctionCall{Name: "lookup", Arguments: `{"key":"value"}`}},
			{ID: "call-bare", Type: "function", Function: llm.FunctionCall{Name: "lookup", Arguments: "{}"}},
		}
		markup := render(t, calls, nil)
		if strings.Contains(markup, "tool-elided") || strings.Contains(markup, elisionTitle) {
			t.Fatalf("full results gained elision presentation: %s", markup)
		}
		if !strings.Contains(markup, `<strong title="">lookup</strong>`) {
			t.Fatalf("full no-argument name lost its normal presentation: %s", markup)
		}
	})
}

func TestFormatMessageCost(t *testing.T) {
	tests := []struct {
		name      string
		cost      float64
		estimated bool
		want      string
	}{
		{name: "provider", cost: 0.25, want: "$0.2500"},
		{name: "estimated", cost: 0.0025, estimated: true, want: "~$0.0025"},
		{name: "tiny positive", cost: 0.000001, estimated: true, want: "~<$0.0001"},
		{name: "zero", cost: 0, want: "$0.0000"},
		{name: "negative", cost: -0.25, want: "$-0.2500"},
		{name: "large", cost: 123456789.98765, want: "$123456789.9877"},
		{name: "rounding boundary", cost: 0.00005, want: "$0.0001"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := formatMessageCost(test.cost, test.estimated); got != test.want {
				t.Errorf("formatMessageCost(%v, %v) = %q, want %q", test.cost, test.estimated, got, test.want)
			}
		})
	}
}

func TestRollingNumberValueMarkupAndKeys(t *testing.T) {
	tokens := int(^uint(0) >> 1)
	cost := 123456789.98765
	message := llm.Message{ID: 23, Role: "assistant", Model: "model", TotalTokens: &tokens, Cost: &cost}
	var output bytes.Buffer
	if err := Messages("42", message).Render(context.Background(), &output); err != nil {
		t.Fatal(err)
	}
	markup := output.String()
	for _, want := range []string{
		`data-rolling-number="` + strconv.Itoa(tokens) + `" data-rolling-digits="0" data-rolling-key="message-42-23-tokens">` + strconv.Itoa(tokens),
		`data-rolling-number="123456789.9877" data-rolling-digits="4" data-rolling-key="message-42-23-cost">123456789.9877`,
	} {
		if !strings.Contains(markup, want) {
			t.Errorf("markup missing %q: %s", want, markup)
		}
	}

	output.Reset()
	if err := Messages("", llm.Message{Role: "assistant", Model: "model", TotalTokens: &tokens, Cost: &cost}).Render(context.Background(), &output); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(output.String(), "data-rolling-key=") {
		t.Errorf("anonymous message has stable rolling keys: %s", output.String())
	}

	tinyCost := 0.000001
	output.Reset()
	if err := Messages("42", llm.Message{ID: 24, Role: "assistant", Model: "model", Cost: &tinyCost, CostEstimated: true}).Render(context.Background(), &output); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output.String(), `~&lt;$<span class="rolling-number" data-rolling-number="0.0001" data-rolling-digits="4" data-rolling-key="message-42-24-cost">0.0001</span>`) {
		t.Errorf("estimated tiny cost prefix or numeric fallback changed: %s", output.String())
	}
	if got := messageMetaText(t, output.String()); !reflect.DeepEqual(got, []string{"~<$0.0001"}) {
		t.Errorf("estimated tiny visible cost = %v, want [~<$0.0001]", got)
	}
}

func TestMessagesResponseUsage(t *testing.T) {
	toolRound := func(tokens *int, cost *float64) llm.Message {
		return llm.Message{
			Role: "assistant", TotalTokens: tokens, Cost: cost,
			ToolCalls: []llm.ToolCall{{ID: "call-1", Type: "function", Function: llm.FunctionCall{Name: "search", Arguments: `{}`}}},
		}
	}
	answer := func(tokens *int, cost *float64) llm.Message {
		return llm.Message{Role: "assistant", Model: "test-model", Content: "Answer", TotalTokens: tokens, Cost: cost}
	}
	user := llm.Message{Role: "user", Content: "Question"}
	result := llm.Message{Role: "tool", ToolCallID: "call-1", Content: "Result"}
	tests := []struct {
		name     string
		messages []llm.Message
		wantMeta []string
	}{
		{
			name: "multiple tool rounds",
			messages: []llm.Message{
				user, toolRound(usagePointer(5), usagePointer(0.05)), result,
				toolRound(usagePointer(7), usagePointer(0.07)), result,
				answer(usagePointer(18), usagePointer(0.25)),
			},
			wantMeta: []string{"18 tokens · $0.3700"},
		},
		{
			name: "separate answers reset totals",
			messages: []llm.Message{
				user, toolRound(usagePointer(5), usagePointer(0.05)), result,
				answer(usagePointer(18), usagePointer(0.25)),
				user, toolRound(usagePointer(2), usagePointer(0.02)), result,
				answer(usagePointer(3), usagePointer(0.03)),
			},
			wantMeta: []string{"18 tokens · $0.3000", "3 tokens · $0.0500"},
		},
		{
			name: "steering retains preceding round usage",
			messages: []llm.Message{
				user, toolRound(usagePointer(5), usagePointer(0.05)), result,
				user, toolRound(usagePointer(7), usagePointer(0.07)), result,
				answer(usagePointer(11), usagePointer(0.11)),
			},
			wantMeta: []string{"11 tokens · $0.2300"},
		},
		{
			name: "final round has no usage",
			messages: []llm.Message{
				user, toolRound(usagePointer(5), usagePointer(0.05)), result, answer(nil, nil),
			},
			wantMeta: []string{"$0.0500"},
		},
		{
			name: "token and cost availability are independent",
			messages: []llm.Message{
				user, toolRound(usagePointer(5), nil), result, answer(nil, usagePointer(0.25)),
			},
			wantMeta: []string{"$0.2500"},
		},
		{
			name:     "tokens without cost",
			messages: []llm.Message{user, toolRound(usagePointer(5), nil), result, answer(usagePointer(18), nil)},
			wantMeta: []string{"18 tokens"},
		},
		{
			name:     "cost without tokens",
			messages: []llm.Message{user, toolRound(nil, usagePointer(0.05)), result, answer(nil, usagePointer(0.25))},
			wantMeta: []string{"$0.3000"},
		},
		{
			name:     "explicit zero usage remains visible",
			messages: []llm.Message{user, toolRound(nil, nil), result, answer(usagePointer(0), usagePointer(0.0))},
			wantMeta: []string{"0 tokens · $0.0000"},
		},
		{
			name: "missing usage does not inherit previous answer",
			messages: []llm.Message{
				user, answer(usagePointer(5), usagePointer(0.05)),
				user, toolRound(nil, nil), result, answer(nil, nil),
			},
			wantMeta: []string{"5 tokens · $0.0500"},
		},
		{
			name:     "all usage absent",
			messages: []llm.Message{user, toolRound(nil, nil), result, answer(nil, nil)},
		},
		{
			name: "non-assistant usage is ignored",
			messages: []llm.Message{
				{Role: "system", TotalTokens: usagePointer(100), Cost: usagePointer(1.0)},
				{Role: "user", Content: "Question", TotalTokens: usagePointer(100), Cost: usagePointer(1.0)},
				toolRound(usagePointer(5), usagePointer(0.05)),
				{Role: "tool", ToolCallID: "call-1", Content: "Result", TotalTokens: usagePointer(100), Cost: usagePointer(1.0)},
				answer(usagePointer(18), usagePointer(0.25)),
			},
			wantMeta: []string{"18 tokens · $0.3000"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			original := append([]llm.Message(nil), tt.messages...)
			tokens := make([]int, len(original))
			costs := make([]float64, len(original))
			for i, message := range original {
				if message.TotalTokens != nil {
					tokens[i] = *message.TotalTokens
				}
				if message.Cost != nil {
					costs[i] = *message.Cost
				}
			}
			for render := 0; render < 2; render++ {
				var output bytes.Buffer
				if err := Messages("", tt.messages...).Render(context.Background(), &output); err != nil {
					t.Fatal(err)
				}
				gotMeta := messageMetaText(t, output.String())
				if !reflect.DeepEqual(gotMeta, tt.wantMeta) {
					t.Fatalf("render %d metadata = %v, want %v; HTML: %s", render, gotMeta, tt.wantMeta, output.String())
				}
				for i, message := range tt.messages {
					if message.TotalTokens != original[i].TotalTokens || message.Cost != original[i].Cost {
						t.Fatalf("render %d replaced stored usage pointers for message %d", render, i)
					}
					if message.TotalTokens != nil && *message.TotalTokens != tokens[i] {
						t.Fatalf("render %d mutated stored tokens for message %d", render, i)
					}
					if message.Cost != nil && *message.Cost != costs[i] {
						t.Fatalf("render %d mutated stored cost for message %d", render, i)
					}
				}
			}
		})
	}
}

func messageMetaText(t *testing.T, markup string) []string {
	t.Helper()
	document, err := html.Parse(strings.NewReader(markup))
	if err != nil {
		t.Fatal(err)
	}
	var result []string
	var walk func(*html.Node)
	walk = func(node *html.Node) {
		if node.Type == html.ElementNode && node.Data == "span" {
			for _, attribute := range node.Attr {
				if attribute.Key == "class" && strings.Contains(" "+attribute.Val+" ", " message-meta ") {
					text := strings.Join(strings.Fields(htmlNodeText(node)), " ")
					result = append(result, strings.TrimPrefix(text, "· "))
					return
				}
			}
		}
		for child := node.FirstChild; child != nil; child = child.NextSibling {
			walk(child)
		}
	}
	walk(document)
	return result
}

func htmlNodeText(node *html.Node) string {
	if node.Type == html.TextNode {
		return node.Data
	}
	var text strings.Builder
	for child := node.FirstChild; child != nil; child = child.NextSibling {
		text.WriteString(htmlNodeText(child))
	}
	return text.String()
}

func TestFormatCompletionDuration(t *testing.T) {
	cases := []struct {
		ms   int64
		want string
	}{
		{0, "<1s"},
		{999, "<1s"},
		{1000, "1s"},
		{59000, "59s"},
		{61000, "1m 01s"},
		{3661000, "1h 01m"},
	}
	for _, test := range cases {
		if got := formatCompletionDuration(test.ms); got != test.want {
			t.Errorf("formatCompletionDuration(%d) = %q, want %q", test.ms, got, test.want)
		}
	}
}

func TestMessagesPlaceCompactionAfterLastMessage(t *testing.T) {
	call := func(id, name string) llm.ToolCall {
		return llm.ToolCall{ID: id, Type: "function", Function: llm.FunctionCall{Name: name, Arguments: `{}`}}
	}
	messages := []llm.Message{
		{ID: 1, Role: "user", Content: "question"},
		{ID: 2, Role: "assistant", ToolCalls: []llm.ToolCall{call("call-old", "old-search")}},
		{ID: 3, Role: "tool", ToolCallID: "call-old", Content: "old result"},
		{ID: 4, Role: "assistant", ToolCalls: []llm.ToolCall{call("call-kept", "kept-search")}},
		{ID: 5, Role: "tool", ToolCallID: "call-kept", Content: "kept result"},
		{ID: 6, Role: "assistant", Model: "model", Content: "answer"},
	}
	compaction := kritui_db.ChatCompaction{KeepMessageID: 4, LastMessageID: 5, Summary: "## Objective\nkeep"}
	if compaction.LastMessageID == compaction.KeepMessageID {
		t.Fatal("test requires a last message boundary distinct from the kept message")
	}
	var output bytes.Buffer
	if err := MessagesWithCompaction("42", &compaction, messages...).Render(context.Background(), &output); err != nil {
		t.Fatal(err)
	}
	markup := output.String()
	oldIndex := strings.Index(markup, "call-old")
	keptIndex := strings.Index(markup, "call-kept")
	compactionIndex := strings.Index(markup, `class="compaction-event"`)
	answerIndex := strings.Index(markup, "answer")
	if oldIndex < 0 || keptIndex < 0 || compactionIndex < 0 || answerIndex < 0 {
		t.Fatalf("markup missing old call, kept call, compaction event, or answer: %s", markup)
	}
	if !(oldIndex < keptIndex && keptIndex < compactionIndex && compactionIndex < answerIndex) {
		t.Fatalf("compaction event position = %d, want after kept call %d and before answer %d (old call %d)", compactionIndex, keptIndex, answerIndex, oldIndex)
	}
	if strings.Count(markup, `class="compaction-event"`) != 1 {
		t.Fatalf("compaction event rendered %d times: %s", strings.Count(markup, `class="compaction-event"`), markup)
	}
}

func TestChatStateSnapshotPlacesCompactionAfterLastMessageInActiveCompletion(t *testing.T) {
	call := func(id, name string) llm.ToolCall {
		return llm.ToolCall{ID: id, Type: "function", Function: llm.FunctionCall{Name: name, Arguments: `{}`}}
	}
	messages := []llm.Message{
		{ID: 1, Role: "user", Content: "question"},
		{ID: 2, Role: "assistant", ToolCalls: []llm.ToolCall{call("call-old", "old-search")}},
		{ID: 3, Role: "tool", ToolCallID: "call-old", Content: "old result"},
		{ID: 4, Role: "assistant", ToolCalls: []llm.ToolCall{call("call-kept", "kept-search")}},
		{ID: 5, Role: "tool", ToolCallID: "call-kept", Content: "kept result"},
		{ID: 6, Role: "assistant", ToolCalls: []llm.ToolCall{call("call-live", "live-search")}},
		{ID: 7, Role: "tool", ToolCallID: "call-live", Content: "live result"},
	}
	compaction := kritui_db.ChatCompaction{KeepMessageID: 4, LastMessageID: 5, Summary: "## Objective\nkeep"}
	var output bytes.Buffer
	if err := ChatStateSnapshot("42", messages, nil, &compaction, "request-1", "model", []string{"search"}, true, false).Render(context.Background(), &output); err != nil {
		t.Fatal(err)
	}
	markup := output.String()
	historyIndex := strings.Index(markup, `id="message-history"`)
	questionIndex := strings.Index(markup, "question")
	oldIndex := strings.Index(markup, "old-search")
	keptIndex := strings.Index(markup, "kept-search")
	compactionIndex := strings.Index(markup, `class="compaction-event"`)
	liveListIndex := strings.Index(markup, `id="completion-tools-request-1"`)
	liveIndex := strings.Index(markup, "live-search")
	if historyIndex < 0 || questionIndex < 0 || oldIndex < 0 || keptIndex < 0 || compactionIndex < 0 || liveListIndex < 0 || liveIndex < 0 {
		t.Fatalf("markup missing history, question, archived calls, compaction event, live list, or live call: %s", markup)
	}
	if !(historyIndex < questionIndex && questionIndex < oldIndex && oldIndex < keptIndex && keptIndex < compactionIndex && compactionIndex < liveListIndex && liveListIndex < liveIndex) {
		t.Fatalf("active snapshot order = history %d, question %d, old %d, kept %d, divider %d, live list %d, live %d; want archived tools through LastMessageID before divider and later tools in the live list after it", historyIndex, questionIndex, oldIndex, keptIndex, compactionIndex, liveListIndex, liveIndex)
	}
	for _, name := range []string{"old-search", "kept-search", "live-search"} {
		if count := strings.Count(markup, name); count != 1 {
			t.Fatalf("tool %q rendered %d times, want exactly once: %s", name, count, markup)
		}
	}
	if strings.Count(markup, `class="compaction-event"`) != 1 {
		t.Fatalf("compaction event rendered %d times: %s", strings.Count(markup, `class="compaction-event"`), markup)
	}
}

func TestMessagesWithoutLastMessageBoundaryAvoidTopCompactionDivider(t *testing.T) {
	messages := []llm.Message{
		{ID: 1, Role: "user", Content: "question"},
		{ID: 2, Role: "assistant", Model: "model", Content: "answer"},
	}
	compaction := kritui_db.ChatCompaction{KeepMessageID: 2, Summary: "## Objective\nkeep"}
	var output bytes.Buffer
	if err := MessagesWithCompaction("42", &compaction, messages...).Render(context.Background(), &output); err != nil {
		t.Fatal(err)
	}
	markup := output.String()
	questionIndex := strings.Index(markup, "question")
	if questionIndex < 0 {
		t.Fatalf("markup missing retained question: %s", markup)
	}
	if compactionIndex := strings.Index(markup, `class="compaction-event"`); compactionIndex >= 0 && compactionIndex < questionIndex {
		t.Fatalf("compaction event placed before retained history without LastMessageID: %s", markup)
	}
}

func TestMessagesHideDurationOnlyMetaWhenDisabled(t *testing.T) {
	duration := int64(61000)
	message := llm.Message{Role: "assistant", Model: "model", DurationMS: &duration}
	var output bytes.Buffer
	if err := Messages("42", message).Render(context.Background(), &output); err != nil {
		t.Fatal(err)
	}
	markup := output.String()
	requireMarkupContains(t, markup, `class="message-meta duration-only"`, `<span class="message-duration">1m 01s</span>`)
}

func TestMessagesRenderCompletionDuration(t *testing.T) {
	tokens := 12
	duration := int64(61000)
	message := llm.Message{Role: "assistant", Model: "model", TotalTokens: &tokens, DurationMS: &duration}
	var output bytes.Buffer
	if err := Messages("42", message).Render(context.Background(), &output); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output.String(), `<span class="message-duration"> · 1m 01s</span>`) {
		t.Errorf("duration markup missing: %s", output.String())
	}
	durationIndex := strings.Index(output.String(), `<span class="message-duration">`)
	if durationIndex < 0 || strings.HasSuffix(strings.TrimSpace(output.String()[:durationIndex]), "·") {
		t.Errorf("duration separator leaked outside hidden span: %s", output.String())
	}
	if got := messageMetaText(t, output.String()); !reflect.DeepEqual(got, []string{"12 tokens · 1m 01s"}) {
		t.Errorf("visible meta = %v, want [12 tokens · 1m 01s]", got)
	}
}

func htmlAttributeValue(node *html.Node, key string) string {
	for _, attribute := range node.Attr {
		if attribute.Key == key {
			return attribute.Val
		}
	}
	return ""
}

func htmlNodeHasAttribute(node *html.Node, key string) bool {
	for _, attribute := range node.Attr {
		if attribute.Key == key {
			return true
		}
	}
	return false
}

func findHTMLNode(node *html.Node, match func(*html.Node) bool) *html.Node {
	if match(node) {
		return node
	}
	for child := node.FirstChild; child != nil; child = child.NextSibling {
		if found := findHTMLNode(child, match); found != nil {
			return found
		}
	}
	return nil
}

func htmlNodeByClass(node *html.Node, class string) *html.Node {
	return findHTMLNode(node, func(node *html.Node) bool {
		return node.Type == html.ElementNode && strings.Contains(" "+htmlAttributeValue(node, "class")+" ", " "+class+" ")
	})
}

func nextHTMLElementSibling(node *html.Node) *html.Node {
	for sibling := node.NextSibling; sibling != nil; sibling = sibling.NextSibling {
		if sibling.Type == html.ElementNode {
			return sibling
		}
	}
	return nil
}

func TestActiveCompletionTimerReplacesThinkingIndicator(t *testing.T) {
	const model = "active-model"
	var output bytes.Buffer
	if err := ActiveCompletion("42", "request-1", model, nil).Render(context.Background(), &output); err != nil {
		t.Fatal(err)
	}
	markup := output.String()
	for _, unwanted := range []string{"thinking-indicator", "braille-spinner"} {
		if strings.Contains(markup, unwanted) {
			t.Fatalf("active completion still renders %q: %s", unwanted, markup)
		}
	}

	document, err := html.Parse(strings.NewReader(markup))
	if err != nil {
		t.Fatal(err)
	}
	byClass := func(class string) func(*html.Node) bool {
		return func(node *html.Node) bool {
			return node.Type == html.ElementNode && strings.Contains(" "+htmlAttributeValue(node, "class")+" ", " "+class+" ")
		}
	}
	timer := findHTMLNode(document, byClass("completion-timer"))
	if timer == nil {
		t.Fatalf("active completion missing completion timer: %s", markup)
	}
	if htmlNodeHasAttribute(timer, "tabindex") {
		t.Errorf("timer should not be focusable; the switch button handles focus: %s", markup)
	}
	if got := htmlAttributeValue(timer, "aria-live"); got != "off" {
		t.Errorf("timer aria-live = %q, want off", got)
	}
	if label := htmlAttributeValue(timer, "aria-label"); !strings.Contains(label, model) {
		t.Errorf("timer label %q does not name model %q", label, model)
	}
	if findHTMLNode(timer, byClass("braille-spinner")) != nil {
		t.Errorf("timer still contains a braille spinner: %s", markup)
	}

	track := findHTMLNode(timer, byClass("completion-timer-track"))
	if track == nil {
		t.Fatalf("timer missing clipped switch track: %s", markup)
	}
	switchButton := findHTMLNode(timer, byClass("completion-timer-switch"))
	if switchButton == nil {
		t.Fatalf("timer missing model switch button: %s", markup)
	}
	if switchButton.Data != "button" {
		t.Errorf("switch element = %q, want button", switchButton.Data)
	}
	if got := htmlAttributeValue(switchButton, "type"); got != "button" {
		t.Errorf("switch type = %q, want button", got)
	}
	if got := htmlAttributeValue(switchButton, "aria-pressed"); got != "false" {
		t.Errorf("switch aria-pressed = %q, want false", got)
	}
	if label := htmlAttributeValue(switchButton, "aria-label"); !strings.Contains(label, model) {
		t.Errorf("switch label %q does not name model %q", label, model)
	}
	if got := htmlAttributeValue(switchButton, "data-show-model"); got != "false" {
		t.Errorf("switch data-show-model = %q, want false", got)
	}

	elapsedRow := findHTMLNode(track, byClass("completion-timer-elapsed"))
	if elapsedRow == nil {
		t.Fatalf("timer missing elapsed row: %s", markup)
	}
	if findHTMLNode(elapsedRow, byClass("completion-timer-number")) == nil {
		t.Errorf("elapsed row missing numeric host wrapper: %s", markup)
	}
	modelRow := findHTMLNode(track, byClass("completion-timer-model"))
	if modelRow == nil {
		t.Fatalf("timer missing model row: %s", markup)
	}
	if got := strings.TrimSpace(htmlNodeText(modelRow)); got != model {
		t.Errorf("model row text = %q, want %q", got, model)
	}

	unit := findHTMLNode(timer, func(node *html.Node) bool {
		return node.Type == html.ElementNode && htmlNodeHasAttribute(node, "data-elapsed-unit")
	})
	if unit == nil {
		t.Fatalf("timer missing data-elapsed-unit: %s", markup)
	}
	if got := strings.TrimSpace(htmlNodeText(unit)); got != "ms" {
		t.Errorf("initial elapsed unit = %q, want ms", got)
	}

	for _, key := range []string{"data-elapsed-hours", "data-elapsed-minutes"} {
		field := findHTMLNode(timer, func(node *html.Node) bool {
			return node.Type == html.ElementNode && htmlNodeHasAttribute(node, key)
		})
		if field == nil {
			t.Fatalf("timer missing %s field: %s", key, markup)
		}
		if !htmlNodeHasAttribute(field, "hidden") {
			t.Errorf("%s field is initially visible", key)
		}
	}
}

func TestActiveCompletionStopButton(t *testing.T) {
	const (
		chatID    = "42"
		requestID = "0123456789abcdef0123456789abcdef"
	)
	var output bytes.Buffer
	if err := ActiveCompletion(chatID, requestID, "model", nil).Render(context.Background(), &output); err != nil {
		t.Fatal(err)
	}
	document, err := html.Parse(strings.NewReader(output.String()))
	if err != nil {
		t.Fatal(err)
	}
	timer := htmlNodeByClass(document, "completion-timer")
	stop := htmlNodeByClass(document, "completion-stop")
	status := htmlNodeByClass(document, "completion-status")
	if timer == nil || stop == nil || status == nil {
		t.Fatalf("active completion missing timer, status, or stop button: %s", output.String())
	}
	if timer.Parent != status || stop.Parent != status {
		t.Fatalf("stop button is not grouped immediately beside the timer: %s", output.String())
	}
	if nextHTMLElementSibling(stop) != timer {
		t.Fatalf("stop button is not immediately before the timer: %s", output.String())
	}
	for ancestor := stop.Parent; ancestor != nil; ancestor = ancestor.Parent {
		if ancestor.Type != html.ElementNode {
			continue
		}
		if ancestor.Data == "form" || ancestor.Data == "button" {
			t.Fatalf("stop button is nested in <%s>: %s", ancestor.Data, output.String())
		}
	}

	if stop.Data != "button" {
		t.Errorf("stop element = %q, want button", stop.Data)
	}
	for key, want := range map[string]string{
		"type":       "button",
		"hx-post":    "/chats/" + chatID + "/completion/stop",
		"hx-swap":    "none",
		"hx-disable": "this",
		"aria-label": "Stop response",
		"title":      "Stop response",
	} {
		if got := htmlAttributeValue(stop, key); got != want {
			t.Errorf("stop %s = %q, want %q", key, got, want)
		}
	}
	if findHTMLNode(stop, func(node *html.Node) bool {
		return node.Type == html.ElementNode && node.Data == "svg"
	}) == nil {
		t.Errorf("stop button is missing its icon: %s", output.String())
	}
	var values map[string]string
	if err := json.Unmarshal([]byte(htmlAttributeValue(stop, "hx-vals")), &values); err != nil {
		t.Fatalf("stop hx-vals is not JSON: %v; %s", err, output.String())
	}
	if values["request"] != requestID {
		t.Errorf("stop request = %q, want %q", values["request"], requestID)
	}
}

func TestCompletionStoppedMarker(t *testing.T) {
	var output bytes.Buffer
	if err := CompletionStopped().Render(context.Background(), &output); err != nil {
		t.Fatal(err)
	}
	document, err := html.Parse(strings.NewReader(output.String()))
	if err != nil {
		t.Fatal(err)
	}
	marker := htmlNodeByClass(document, "completion-stopped")
	if marker == nil {
		t.Fatalf("stopped marker missing: %s", output.String())
	}
	if got := strings.TrimSpace(htmlNodeText(marker)); got != "Response stopped." {
		t.Errorf("stopped marker text = %q, want %q", got, "Response stopped.")
	}
}

func TestChatStateSnapshotStoppedReplacesInterruptedFallback(t *testing.T) {
	messages := []llm.Message{{ID: 1, Role: "user", Content: "question"}}
	var output bytes.Buffer
	if err := ChatStateSnapshotStarted("42", messages, nil, nil, "request-1", "model", nil, 0, false, true, true).Render(context.Background(), &output); err != nil {
		t.Fatal(err)
	}
	markup := output.String()
	if !strings.Contains(markup, `class="completion-stopped"`) || !strings.Contains(markup, "Response stopped.") {
		t.Fatalf("stopped snapshot missing the stopped marker: %s", markup)
	}
	if strings.Contains(markup, "Completion was interrupted") || strings.Contains(markup, `class="completion-error"`) {
		t.Fatalf("stopped snapshot rendered the interrupted fallback: %s", markup)
	}
}

func TestHomeCompletionStoppedSuppressesInterruptedFallback(t *testing.T) {
	home := HomeData{
		ChatID:                "42",
		Messages:              []llm.Message{{ID: 1, Role: "user", Content: "question"}},
		CompletionInterrupted: true,
		CompletionStopped:     true,
		Theme:                 themes.Default(),
	}
	var output bytes.Buffer
	if err := Home(home).Render(context.Background(), &output); err != nil {
		t.Fatal(err)
	}
	markup := output.String()
	if !strings.Contains(markup, `class="completion-stopped"`) || !strings.Contains(markup, "Response stopped.") {
		t.Fatalf("home stopped state missing the stopped marker: %s", markup)
	}
	if strings.Contains(markup, "Completion was interrupted") || strings.Contains(markup, `class="completion-error"`) {
		t.Fatalf("home stopped state rendered the interrupted fallback: %s", markup)
	}
}

func TestActiveCompletionStartedAtMarkup(t *testing.T) {
	const startedAt int64 = 1760000000123
	var output bytes.Buffer
	if err := ActiveCompletionStarted("42", "request-1", "model", nil, startedAt).Render(context.Background(), &output); err != nil {
		t.Fatal(err)
	}
	document, err := html.Parse(strings.NewReader(output.String()))
	if err != nil {
		t.Fatal(err)
	}
	article := findHTMLNode(document, func(node *html.Node) bool {
		return node.Type == html.ElementNode && node.Data == "article"
	})
	if article == nil {
		t.Fatalf("active completion missing article: %s", output.String())
	}
	if got := htmlAttributeValue(article, "data-completion-started-at"); got != strconv.FormatInt(startedAt, 10) {
		t.Errorf("data-completion-started-at = %q, want %q", got, strconv.FormatInt(startedAt, 10))
	}
}

func TestCompletionTimestampOmittedWithoutTracker(t *testing.T) {
	var output bytes.Buffer
	if err := ActiveCompletion("42", "request-1", "model", nil).Render(context.Background(), &output); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(output.String(), "data-completion-started-at") {
		t.Errorf("active completion without tracker timestamp rendered the attribute: %s", output.String())
	}
}

func TestChatStateSnapshotStartedPropagatesTimestamp(t *testing.T) {
	const startedAt int64 = 1760000000456
	messages := []llm.Message{{ID: 1, Role: "user", Content: "question"}}
	var output bytes.Buffer
	if err := ChatStateSnapshotStarted("42", messages, nil, nil, "request-1", "model", nil, startedAt, true, false).Render(context.Background(), &output); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output.String(), `data-completion-started-at="`+strconv.FormatInt(startedAt, 10)+`"`) {
		t.Errorf("state snapshot did not propagate completion start: %s", output.String())
	}
}

func TestCompletedMessageKeepsModelLabelUnchanged(t *testing.T) {
	message := llm.Message{ID: 7, Role: "assistant", Model: "finished-model", Content: "Finished"}
	var output bytes.Buffer
	if err := Messages("42", message).Render(context.Background(), &output); err != nil {
		t.Fatal(err)
	}
	markup := output.String()
	if !strings.Contains(markup, "<strong>finished-model</strong>") {
		t.Errorf("finished model label changed: %s", markup)
	}
	if strings.Contains(markup, "completion-timer") || strings.Contains(markup, "braille-spinner") {
		t.Errorf("finished message gained active timer or spinner markup: %s", markup)
	}
}
