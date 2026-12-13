package app

import (
	"context"
	"database/sql"
	"fmt"
	"net/http/httptest"
	"path/filepath"
	kritui_db "seesharpsi/kritui/db"
	"seesharpsi/kritui/llm"
	"strings"
	"testing"
)

func seedLongHistory(t testing.TB, db *sql.DB, n int) {
	t.Helper()
	if _, err := db.Exec(`INSERT INTO chats(id) VALUES(1);
	WITH RECURSIVE seq(x) AS (VALUES(1) UNION ALL SELECT x+1 FROM seq WHERE x<?)
	INSERT INTO messages(id,chat_id,position,role,content)
	SELECT x,1,x,'user',printf('question %06d',x) FROM seq`, n); err != nil {
		t.Fatal(err)
	}
}

func TestEarlierMessagesCursor(t *testing.T) {
	db := openTestDatabase(t)
	seedLongHistory(t, db, 210)
	r := httptest.NewRequest("GET", "/chats/1/earlier?before=111", nil)
	r.SetPathValue("chat", "1")
	w := httptest.NewRecorder()
	earlierMessagesHandler(db)(w, r)
	body := w.Body.String()
	if w.Code != 200 || !strings.Contains(body, "before=11") || !strings.Contains(body, "question 000110") || strings.Contains(body, "question 000111") || strings.Contains(body, "question 000010") {
		t.Fatal("incorrect message page")
	}
	w = httptest.NewRecorder()
	earlierMessagesHandler(db)(w, r.WithContext(kritui_db.WithUser(r.Context(), 2)))
	if w.Code != 404 {
		t.Fatal("foreign chat exposed")
	}
}

func BenchmarkHistoryReads(b *testing.B) {
	for _, mode := range []string{"DELETE", "WAL"} {
		db, err := openDatabase(filepath.Join(b.TempDir(), "bench.db"))
		if err != nil {
			b.Fatal(err)
		}
		b.Cleanup(func() { db.Close() })
		if _, err = db.Exec(schema); err != nil {
			b.Fatal(err)
		}
		seedLongHistory(b, db, 2000)
		if mode == "WAL" {
			if _, err = db.Exec("PRAGMA journal_mode=WAL"); err != nil {
				b.Fatal(err)
			}
		}
		for name, read := range map[string]func(context.Context, *sql.DB, int64) ([]llm.Message, error){"snapshot": kritui_db.GetMessages, "display": kritui_db.DisplayMessages} {
			b.Run(fmt.Sprintf("%s/%s/2000", mode, name), func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					m, err := read(b.Context(), db, 1)
					want := 2000
					if name == "display" {
						want = 100
					}
					if err != nil || len(m) != want {
						b.Fatalf("messages %d: %v", len(m), err)
					}
				}
			})
		}
	}
}
