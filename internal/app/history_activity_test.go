package app

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestHistoryShowsActiveCompletionBackground(t *testing.T) {
	database := openTestDatabase(t)
	busyChat := seedChat(t, database, "Busy chat", nil, nil)
	idleChat := seedChat(t, database, "Idle chat", nil, nil)
	insertAcceptedUser(t, database, busyChat, "Busy prompt")
	insertAcceptedUser(t, database, idleChat, "Idle prompt")
	store := newToolCallStore()
	requestID, err := store.createForUser(1, busyChat, "test-model", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.createForUser(2, busyChat, "other-model", nil); err != nil {
		t.Fatal(err)
	}

	response := httptest.NewRecorder()
	historyHandler(database, store)(response, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/history?chat=%d", busyChat), nil))
	if response.Code != http.StatusOK {
		t.Fatalf("history status = %d; %s", response.Code, response.Body.String())
	}
	body := response.Body.String()
	requireContains(t, body,
		fmt.Sprintf(`data-chat-id="%d"`, busyChat),
		fmt.Sprintf(`id="history-activity-%d"`, busyChat),
		`data-active="true"`,
		`aria-label="Processing prompt"`,
		`class="history-activity-dither"`,
		fmt.Sprintf(`id="history-activity-%d"`, idleChat),
		`data-active="false"`,
	)
	if count := strings.Count(body, `data-active="true"`); count != 1 {
		t.Errorf("active indicator count = %d, want 1", count)
	}
	if count := strings.Count(body, `class="history-activity-dither"`); count != 1 {
		t.Errorf("active background count = %d, want 1", count)
	}

	store.finish(requestID, "")
	poll := httptest.NewRecorder()
	historyActivityHandler(store)(poll, httptest.NewRequest(http.MethodGet,
		fmt.Sprintf("/history/activity?ids=%d,%d,%d", busyChat, idleChat, busyChat), nil))
	if poll.Code != http.StatusOK {
		t.Fatalf("activity status = %d; %s", poll.Code, poll.Body.String())
	}
	if cacheControl := poll.Header().Get("Cache-Control"); cacheControl != "no-store" {
		t.Errorf("activity Cache-Control = %q, want no-store", cacheControl)
	}
	pollBody := poll.Body.String()
	requireContains(t, pollBody,
		fmt.Sprintf(`id="history-activity-%d"`, busyChat),
		`data-active="false"`,
		`hx-swap-oob="outerHTML"`,
	)
	requireNotContains(t, pollBody, `Processing prompt`, `history-activity-dither`)
	if count := strings.Count(pollBody, `id="history-activity-`); count != 2 {
		t.Errorf("activity update count = %d, want 2 unique chats", count)
	}
}

func TestHistoryActivityIgnoresOtherOwners(t *testing.T) {
	database := openTestDatabase(t)
	chatID := seedChat(t, database, "Owned chat", nil, nil)
	insertAcceptedUser(t, database, chatID, "Owned prompt")
	store := newToolCallStore()
	if _, err := store.createForUser(2, chatID, "other-model", nil); err != nil {
		t.Fatal(err)
	}

	response := httptest.NewRecorder()
	historyHandler(database, store)(response, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/history?chat=%d", chatID), nil))
	if response.Code != http.StatusOK {
		t.Fatalf("history status = %d; %s", response.Code, response.Body.String())
	}
	requireNotContains(t, response.Body.String(),
		`Processing prompt`,
		`data-active="true"`,
	)

	poll := httptest.NewRecorder()
	historyActivityHandler(store)(poll, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/history/activity?ids=%d", chatID), nil))
	requireContains(t, poll.Body.String(), `data-active="false"`)
}

func TestHistoryActivityIDs(t *testing.T) {
	ids, err := historyActivityIDs("3, 3,4")
	if err != nil {
		t.Fatal(err)
	}
	if len(ids) != 2 || ids[0] != 3 || ids[1] != 4 {
		t.Fatalf("history activity IDs = %v, want [3 4]", ids)
	}
	if ids, err := historyActivityIDs(""); err != nil || ids != nil {
		t.Fatalf("empty IDs = %v, %v; want nil, nil", ids, err)
	}
	for _, raw := range []string{"0", "-1", "abc", "1,,2", "1,2,"} {
		if _, err := historyActivityIDs(raw); err == nil {
			t.Errorf("historyActivityIDs(%q) returned no error", raw)
		}
	}
	tooMany := make([]string, maxHistoryActivityIDs+1)
	for index := range tooMany {
		tooMany[index] = "1"
	}
	if _, err := historyActivityIDs(strings.Join(tooMany, ",")); err == nil {
		t.Error("historyActivityIDs accepted too many IDs")
	}
}

func TestHistoryActivityRejectsInvalidIDs(t *testing.T) {
	response := httptest.NewRecorder()
	historyActivityHandler(newToolCallStore())(response, httptest.NewRequest(http.MethodGet, "/history/activity?ids=bad", nil))
	if response.Code != http.StatusBadRequest {
		t.Fatalf("invalid activity status = %d, want 400", response.Code)
	}
}
