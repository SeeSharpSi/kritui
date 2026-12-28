package templates

import (
	"bytes"
	"context"
	"strings"
	"testing"

	kritui_db "seesharpsi/kritui/db"
)

func TestHistoryEntryActivityIndicator(t *testing.T) {
	chat := kritui_db.Chat{ID: 7, Title: "Busy chat", UpdatedAt: "2026-12-08T12:00:00.000Z"}
	render := func(t *testing.T, active bool) string {
		t.Helper()
		var output bytes.Buffer
		if err := HistoryEntry("7", chat, active).Render(context.Background(), &output); err != nil {
			t.Fatal(err)
		}
		return output.String()
	}

	active := render(t, true)
	requireMarkupContains(t, active,
		`data-chat-id="7"`,
		`id="history-activity-7"`,
		`class="history-activity"`,
		`data-active="true"`,
		`role="status"`,
		`aria-label="Processing prompt"`,
	)
	activeActivity := activitySection(t, active)
	requireMarkupContains(t, activeActivity, `<canvas class="history-activity-dither"`, `aria-hidden="true"`)
	requireMarkupNotContains(t, activeActivity, `class="braille-spinner"`)
	if activity, meta := strings.Index(active, `id="history-activity-7"`), strings.Index(active, `class="history-meta"`); activity < 0 || meta < 0 || activity > meta {
		t.Errorf("activity indicator must render before the chat metadata")
	}

	idle := render(t, false)
	requireMarkupContains(t, idle,
		`id="history-activity-7"`,
		`data-active="false"`,
	)
	idleActivity := activitySection(t, idle)
	requireMarkupNotContains(t, idleActivity,
		`Processing prompt`,
		`class="braille-spinner"`,
		`history-activity-dither`,
	)
}

func activitySection(t *testing.T, markup string) string {
	t.Helper()
	start := strings.Index(markup, `id="history-activity-7"`)
	if start < 0 {
		t.Fatal("history activity span is missing")
	}
	end := strings.Index(markup[start:], `class="history-meta"`)
	if end < 0 {
		t.Fatal("history metadata is missing")
	}
	return markup[start : start+end]
}

func TestHistoryPagePollsCompletionActivity(t *testing.T) {
	var output bytes.Buffer
	if err := HistoryPage("7").Render(context.Background(), &output); err != nil {
		t.Fatal(err)
	}
	markup := output.String()
	sectionStart := strings.Index(markup, "<section")
	sectionEnd := strings.Index(markup, ">")
	if sectionStart < 0 || sectionEnd < sectionStart {
		t.Fatalf("history page section is missing: %s", markup)
	}
	requireMarkupContains(t, markup[sectionStart:sectionEnd],
		`id="history-page"`,
		`hx-get="/history?chat=7"`,
		`hx-trigger="history-open"`,
		`hx-indicator="this"`,
	)
	requireMarkupContains(t, markup,
		`class="history-activity-poll"`,
		`data-activity-url="/history/activity"`,
	)
}

func TestHistoryActivityUpdateUsesOutOfBandSwap(t *testing.T) {
	var output bytes.Buffer
	if err := HistoryActivity(7, true, true).Render(context.Background(), &output); err != nil {
		t.Fatal(err)
	}
	requireMarkupContains(t, output.String(),
		`id="history-activity-7"`,
		`data-active="true"`,
		`hx-swap-oob="outerHTML"`,
		`aria-label="Processing prompt"`,
	)
}

func requireMarkupContains(t *testing.T, content string, values ...string) {
	t.Helper()
	for _, value := range values {
		if !strings.Contains(content, value) {
			t.Errorf("content does not contain %q", value)
		}
	}
}

func requireMarkupNotContains(t *testing.T, content string, values ...string) {
	t.Helper()
	for _, value := range values {
		if strings.Contains(content, value) {
			t.Errorf("content unexpectedly contains %q", value)
		}
	}
}
