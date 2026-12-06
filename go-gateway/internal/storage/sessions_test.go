package storage

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/nightgopher/easygateway/internal/archive"
)

func newSessionTestStore(t *testing.T) *SQLiteStore {
	t.Helper()
	store, err := NewSQLiteStore(filepath.Join(t.TempDir(), "test.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	return store
}

func sessionArchive(at time.Time, sessionID, conversationID, model, status string, input, output int) archive.Archive {
	a := archive.NewArchive()
	a.Timestamp, a.SessionID, a.ConversationID = at, sessionID, conversationID
	a.Protocol, a.Model, a.Provider = archive.ProtocolChatCompletions, model, "glm"
	a.Status = archive.Status(status)
	a.InputTokens, a.OutputTokens = input, output
	a.RequestBody, a.ResponseBody = `{"messages":[]}`, `{"choices":[]}`
	return a
}

func saveSessionArchive(t *testing.T, store *SQLiteStore, a archive.Archive) {
	t.Helper()
	if err := store.SaveArchive(a); err != nil {
		t.Fatal(err)
	}
}

func TestSaveArchiveIndexesSessions(t *testing.T) {
	store := newSessionTestStore(t)
	base := time.Now().UTC().Add(-time.Minute).Truncate(time.Second)
	saveSessionArchive(t, store, sessionArchive(base, "s1", "", "glm-5.3", "completed", 100, 20))
	saveSessionArchive(t, store, sessionArchive(base.Add(time.Second), "", "", "glm-5.3", "completed", 1, 1))
	saveSessionArchive(t, store, sessionArchive(base.Add(2*time.Second), "", "c1", "gpt-6.1-sol", "completed", 10, 5))
	saveSessionArchive(t, store, sessionArchive(base.Add(3*time.Second), "s1", "", "glm-5.3-flash", "error", 200, 30))
	// 72 小时前的会话：按天数过滤时不应出现。
	saveSessionArchive(t, store, sessionArchive(time.Now().UTC().Add(-72*time.Hour), "old", "", "glm-5.3", "completed", 1, 1))

	sessions, total, err := store.ListSessions(50, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if total != 3 || len(sessions) != 3 {
		t.Fatalf("total = %d, sessions = %+v", total, sessions)
	}
	// 最近活动的排最前面；没有会话标识的请求不进列表。
	s1 := sessions[0]
	if s1.Key != "session:s1" || s1.Kind != SessionKindSession {
		t.Fatalf("first session = %+v", s1)
	}
	if s1.Requests != 2 || s1.InputTokens != 300 || s1.OutputTokens != 50 || s1.ErrorRequests != 1 {
		t.Fatalf("aggregates = %+v", s1)
	}
	if len(s1.Models) != 2 || s1.Models[0] != "glm-5.3" || s1.Models[1] != "glm-5.3-flash" || len(s1.Providers) != 1 {
		t.Fatalf("models/providers = %v / %v", s1.Models, s1.Providers)
	}
	if s1.LastStatus != "error" || !s1.LastSeen.After(s1.FirstSeen) {
		t.Fatalf("status or ordering fields = %+v", s1)
	}
	if sessions[1].Key != "conversation:c1" || sessions[1].Kind != SessionKindConversation {
		t.Fatalf("second session = %+v", sessions[1])
	}

	requests, err := store.SessionRequests("session:s1", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(requests) != 2 || !requests[0].Timestamp.Before(requests[1].Timestamp) || requests[1].StatusCode != 0 || requests[1].Status != "error" {
		t.Fatalf("requests = %+v", requests)
	}
	if requests[0].Model != "glm-5.3" || requests[1].Model != "glm-5.3-flash" || requests[0].InputTokens != 100 {
		t.Fatalf("request rows = %+v", requests)
	}

	if _, recent, err := store.ListSessions(50, 0, 1); err != nil || recent != 2 {
		t.Fatalf("sessions within 1 day = %d, %v", recent, err)
	}
	if page, _, err := store.ListSessions(1, 1, 1); err != nil || len(page) != 1 || page[0].Key != "conversation:c1" {
		t.Fatalf("paged listing = %+v, %v", page, err)
	}
}

// 回填把历史归档补进会话索引：按 archive_id 去重，重放不会重复累计；分批时游标
// 从上一批停下的地方继续。
func TestBackfillSessionsIsIdempotentAndResumable(t *testing.T) {
	store := newSessionTestStore(t)
	insert := func(sessionID, conversationID, model string) int64 {
		t.Helper()
		result, err := store.db.Exec(`
			INSERT INTO conversation_archives
				(timestamp, request_id, protocol, model, provider, is_stream, status, status_code,
				 input_tokens, output_tokens, request_body, response_body, error_reason, source,
				 conversation_id, session_id, request_bytes, response_bytes, truncated, schema_version)
			VALUES (?, '', 'chat_completions', ?, 'glm', 0, 'completed', 200, 7, 3, '{}', '{}', '', '',
					?, ?, 2, 2, 0, 2)`, time.Now().UTC(), model, conversationID, sessionID)
		if err != nil {
			t.Fatal(err)
		}
		id, err := result.LastInsertId()
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	first := insert("s9", "", "glm-5.3")
	second := insert("", "", "glm-5.3")
	third := insert("s9", "", "glm-5.3-flash")
	fourth := insert("", "c9", "gpt-6.1-sol")

	// 小批量：扫满一批时 done 仍为 false，游标落在这一批最后一条上。
	scanned, indexed, next, done, err := store.BackfillSessions(0, 2)
	if err != nil || scanned != 2 || indexed != 1 || done || next != second {
		t.Fatalf("first batch: scanned=%d indexed=%d next=%d done=%v err=%v", scanned, indexed, next, done, err)
	}
	scanned, indexed, next, done, err = store.BackfillSessions(next, 2)
	if err != nil || scanned != 2 || indexed != 2 || done || next != fourth || next <= third {
		t.Fatalf("second batch: scanned=%d indexed=%d next=%d done=%v err=%v", scanned, indexed, next, done, err)
	}
	if next == first {
		t.Fatal("cursor did not advance")
	}
	// 再往后已经没有数据：扫到 0 条才算扫完。
	if scanned, _, next, done, err = store.BackfillSessions(next, 2); err != nil || scanned != 0 || !done || next != fourth {
		t.Fatalf("final batch: scanned=%d next=%d done=%v err=%v", scanned, next, done, err)
	}
	sessions, total, err := store.ListSessions(50, 0, 0)
	if err != nil || total != 2 {
		t.Fatalf("total = %d, %v", total, err)
	}
	for _, s := range sessions {
		if s.Key == "session:s9" && (s.Requests != 2 || s.InputTokens != 14 || len(s.Models) != 2) {
			t.Fatalf("session after backfill = %+v", s)
		}
	}

	// 重放同一批：请求条数不变。
	if _, _, _, _, err := store.BackfillSessions(0, 10); err != nil {
		t.Fatal(err)
	}
	sessions, _, err = store.ListSessions(50, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range sessions {
		if s.Key == "session:s9" && s.Requests != 2 {
			t.Fatalf("replay double counted: %+v", s)
		}
	}
}

func TestCleanupArchivesRemovesSessionIndex(t *testing.T) {
	store := newSessionTestStore(t)
	saveSessionArchive(t, store, sessionArchive(time.Now().UTC().AddDate(0, 0, -40), "old", "", "glm-5.3", "completed", 1, 1))
	saveSessionArchive(t, store, sessionArchive(time.Now().UTC(), "fresh", "", "glm-5.3", "completed", 1, 1))
	if err := store.CleanupArchives(30); err != nil {
		t.Fatal(err)
	}
	sessions, total, err := store.ListSessions(50, 0, 0)
	if err != nil || total != 1 || sessions[0].Key != "session:fresh" {
		t.Fatalf("sessions after cleanup = %+v, %v", sessions, err)
	}
	var orphaned int
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM conversation_requests WHERE session_key = 'session:old'`).Scan(&orphaned); err != nil || orphaned != 0 {
		t.Fatalf("orphaned request rows = %d, %v", orphaned, err)
	}
}

func TestSessionKey(t *testing.T) {
	cases := map[[2]string]string{
		{"s", "c"}: "session:s",
		{"", "c"}:  "conversation:c",
		{"", ""}:   "",
	}
	for input, want := range cases {
		if got := SessionKey(input[0], input[1]); got != want {
			t.Fatalf("SessionKey(%q, %q) = %q, want %q", input[0], input[1], got, want)
		}
	}
}

func TestAppendDistinctCapsTheList(t *testing.T) {
	var list []string
	for _, value := range []string{"a", "a", "", "b", "c"} {
		list = appendDistinct(list, value)
	}
	if len(list) != 3 {
		t.Fatalf("list = %v", list)
	}
	for i := 0; i < 20; i++ {
		list = appendDistinct(list, string(rune('d'+i)))
	}
	if len(list) != sessionListCap {
		t.Fatalf("list grew past the cap: %d", len(list))
	}
}
