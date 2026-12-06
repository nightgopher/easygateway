package storage

import (
	"database/sql"
	"strings"
	"time"

	"github.com/nightgopher/easygateway/internal/archive"
)

// sessionTimeFormat 是会话表时间列的统一格式：固定 9 位小数的 RFC3339，字典序与
// 时间序一致，按时间过滤可以直接比较字符串。
const sessionTimeFormat = "2006-01-02T15:04:05.000000000Z07:00"

// listSeparator 连接去重后的模型 / provider 列表。模型名里可能出现逗号，所以不用
// 逗号分隔。
const listSeparator = "\x1f"

// 会话标识的种类：来自哪个请求头。
const (
	SessionKindSession      = "session"
	SessionKindConversation = "conversation"
)

// sessionListCap 限制一个会话里最多记住多少个不同的模型 / provider 名。
const sessionListCap = 8

// SessionKey 把归档里的会话标识归一成一个键；两个标识都没有时返回空串。
func SessionKey(sessionID, conversationID string) string {
	switch {
	case sessionID != "":
		return SessionKindSession + ":" + sessionID
	case conversationID != "":
		return SessionKindConversation + ":" + conversationID
	}
	return ""
}

// SessionRow 是一个会话的聚合视图：请求次数、token、涉及的模型与 provider。
type SessionRow struct {
	Key           string    `json:"key"`
	Kind          string    `json:"kind"`
	Source        string    `json:"source,omitempty"`
	FirstSeen     time.Time `json:"first_seen"`
	LastSeen      time.Time `json:"last_seen"`
	Requests      int       `json:"requests"`
	InputTokens   int       `json:"input_tokens"`
	OutputTokens  int       `json:"output_tokens"`
	ErrorRequests int       `json:"error_requests"`
	Models        []string  `json:"models"`
	Providers     []string  `json:"providers"`
	LastStatus    string    `json:"last_status,omitempty"`
}

// SessionRequestRow 是会话里一次请求的轻量元数据，不含请求与响应正文。
type SessionRequestRow struct {
	ArchiveID     int64     `json:"archive_id"`
	Timestamp     time.Time `json:"timestamp"`
	Protocol      string    `json:"protocol"`
	Model         string    `json:"model"`
	Provider      string    `json:"provider"`
	IsStream      bool      `json:"is_stream"`
	Status        string    `json:"status"`
	StatusCode    int       `json:"status_code"`
	InputTokens   int       `json:"input_tokens"`
	OutputTokens  int       `json:"output_tokens"`
	RequestBytes  int       `json:"request_bytes,omitempty"`
	ResponseBytes int       `json:"response_bytes,omitempty"`
}

// initSessionSchema 创建会话索引表。conversation_archives 每行带着完整正文，按
// session_id 直接聚合它要遍历所有溢出页；这里在归档落库时顺手维护一份只有元数据
// 的索引，会话视图的查询因此不碰正文，也不需要在大表上建索引。
func initSessionSchema(db *sql.DB) error {
	schema := `
	CREATE TABLE IF NOT EXISTS conversation_sessions (
		session_key TEXT PRIMARY KEY,
		source TEXT DEFAULT '',
		protocol TEXT DEFAULT '',
		first_seen TEXT NOT NULL,
		last_seen TEXT NOT NULL,
		requests INTEGER NOT NULL DEFAULT 0,
		input_tokens INTEGER NOT NULL DEFAULT 0,
		output_tokens INTEGER NOT NULL DEFAULT 0,
		error_requests INTEGER NOT NULL DEFAULT 0,
		models TEXT DEFAULT '',
		providers TEXT DEFAULT '',
		last_status TEXT DEFAULT ''
	);
	CREATE INDEX IF NOT EXISTS idx_sessions_last_seen ON conversation_sessions(last_seen);

	CREATE TABLE IF NOT EXISTS conversation_requests (
		archive_id INTEGER PRIMARY KEY,
		session_key TEXT NOT NULL,
		timestamp TEXT NOT NULL,
		protocol TEXT DEFAULT '',
		model TEXT DEFAULT '',
		provider TEXT DEFAULT '',
		is_stream BOOLEAN DEFAULT 0,
		status TEXT DEFAULT '',
		status_code INTEGER DEFAULT 0,
		input_tokens INTEGER DEFAULT 0,
		output_tokens INTEGER DEFAULT 0,
		request_bytes INTEGER DEFAULT 0,
		response_bytes INTEGER DEFAULT 0
	);
	CREATE INDEX IF NOT EXISTS idx_requests_session ON conversation_requests(session_key, timestamp);
	`
	if _, err := db.Exec(schema); err != nil {
		return err
	}
	return nil
}

// indexSession 把一条归档记入会话索引。以 archive_id 为主键去重：同一条归档被
// 重放（回填重试）时不会重复累计。
func (s *SQLiteStore) indexSession(archiveID int64, key string, a archive.Archive) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	ts := a.Timestamp.UTC().Format(sessionTimeFormat)
	result, err := tx.Exec(`
		INSERT OR IGNORE INTO conversation_requests
			(archive_id, session_key, timestamp, protocol, model, provider, is_stream,
			 status, status_code, input_tokens, output_tokens, request_bytes, response_bytes)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		archiveID, key, ts, string(a.Protocol), a.Model, a.Provider, a.IsStream,
		string(a.Status), a.StatusCode, a.InputTokens, a.OutputTokens, a.RequestBytes, a.ResponseBytes)
	if err != nil {
		return err
	}
	inserted, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if inserted == 0 {
		return nil
	}
	failed := 0
	if a.Status != archive.StatusCompleted {
		failed = 1
	}
	_, err = tx.Exec(`
		INSERT INTO conversation_sessions
			(session_key, source, protocol, first_seen, last_seen, requests,
			 input_tokens, output_tokens, error_requests, models, providers, last_status)
		VALUES (?, ?, ?, ?, ?, 1, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(session_key) DO UPDATE SET
			first_seen = MIN(conversation_sessions.first_seen, excluded.first_seen),
			last_seen = MAX(conversation_sessions.last_seen, excluded.last_seen),
			requests = conversation_sessions.requests + 1,
			input_tokens = conversation_sessions.input_tokens + excluded.input_tokens,
			output_tokens = conversation_sessions.output_tokens + excluded.output_tokens,
			error_requests = conversation_sessions.error_requests + excluded.error_requests,
			last_status = excluded.last_status,
			source = CASE WHEN conversation_sessions.source = '' THEN excluded.source ELSE conversation_sessions.source END`,
		key, a.Source, string(a.Protocol), ts, ts, a.InputTokens, a.OutputTokens, failed,
		a.Model, a.Provider, string(a.Status))
	if err != nil {
		return err
	}
	var models, providers string
	if err := tx.QueryRow(`SELECT models, providers FROM conversation_sessions WHERE session_key = ?`, key).Scan(&models, &providers); err != nil {
		return err
	}
	nextModels := strings.Join(appendDistinct(splitList(models), a.Model), listSeparator)
	nextProviders := strings.Join(appendDistinct(splitList(providers), a.Provider), listSeparator)
	if _, err := tx.Exec(`UPDATE conversation_sessions SET models = ?, providers = ? WHERE session_key = ?`, nextModels, nextProviders, key); err != nil {
		return err
	}
	return tx.Commit()
}

func splitList(joined string) []string {
	if joined == "" {
		return nil
	}
	return strings.Split(joined, listSeparator)
}

// appendDistinct 往列表里追加一个值（已存在或为空则原样返回），最多保留
// sessionListCap 项，避免超长会话把列表无限撑大。
func appendDistinct(list []string, value string) []string {
	if value == "" {
		return list
	}
	for _, item := range list {
		if item == value {
			return list
		}
	}
	if len(list) >= sessionListCap {
		return list
	}
	return append(list, value)
}

// BackfillSessions 从 afterArchiveID 之后扫描至多 limit 条历史归档，把带会话标识
// 的记入索引。按游标分批推进：读一批、关掉游标、再写，全程只占一条连接的很短
// 时间；返回下一批的起点，scanned 小于 limit 时说明已经扫完。
func (s *SQLiteStore) BackfillSessions(afterArchiveID int64, limit int) (scanned, indexed, next int64, done bool, err error) {
	if limit <= 0 || limit > 2000 {
		limit = 500
	}
	rows, err := s.db.Query(`
		SELECT id, timestamp, protocol, source, conversation_id, session_id, model, provider,
		       is_stream, status, status_code, input_tokens, output_tokens,
		       request_bytes, response_bytes
		FROM conversation_archives
		WHERE id > ?
		ORDER BY id
		LIMIT ?`, afterArchiveID, limit)
	if err != nil {
		return 0, 0, afterArchiveID, false, err
	}
	var batch []archive.Archive
	for rows.Next() {
		var a archive.Archive
		var ts, protocol, status string
		if err := rows.Scan(&a.ID, &ts, &protocol, &a.Source, &a.ConversationID, &a.SessionID, &a.Model, &a.Provider,
			&a.IsStream, &status, &a.StatusCode, &a.InputTokens, &a.OutputTokens, &a.RequestBytes, &a.ResponseBytes); err != nil {
			rows.Close()
			return 0, 0, afterArchiveID, false, err
		}
		a.Timestamp, _ = time.Parse(time.RFC3339Nano, ts)
		if a.Timestamp.IsZero() {
			a.Timestamp, _ = time.Parse("2006-01-02 15:04:05", ts)
		}
		a.Protocol, a.Status = archive.Protocol(protocol), archive.Status(status)
		batch = append(batch, a)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, 0, afterArchiveID, false, err
	}
	rows.Close()

	next = afterArchiveID
	for _, a := range batch {
		if key := SessionKey(a.SessionID, a.ConversationID); key != "" {
			if err := s.indexSession(a.ID, key, a); err != nil {
				return scanned, indexed, next, false, err
			}
			indexed++
		}
		next = a.ID
		scanned++
	}
	return scanned, indexed, next, len(batch) < limit, nil
}

// ListSessions 按最近活动倒序返回会话，以及总数。days 大于 0 时只看最近这些天。
func (s *SQLiteStore) ListSessions(limit, offset, days int) ([]SessionRow, int, error) {
	if limit <= 0 || limit > 500 {
		limit = 50
	}
	if offset < 0 {
		offset = 0
	}
	where, args := "", []any{}
	if days > 0 {
		where = " WHERE last_seen >= ?"
		args = append(args, time.Now().AddDate(0, 0, -days).UTC().Format(sessionTimeFormat))
	}
	var total int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM conversation_sessions`+where, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	queryArgs := append(append([]any{}, args...), limit, offset)
	rows, err := s.db.Query(`
		SELECT session_key, source, first_seen, last_seen, requests, input_tokens, output_tokens,
		       error_requests, models, providers, last_status
		FROM conversation_sessions`+where+`
		ORDER BY last_seen DESC
		LIMIT ? OFFSET ?`, queryArgs...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	sessions := []SessionRow{}
	for rows.Next() {
		var row SessionRow
		var firstSeen, lastSeen, models, providers string
		var lastStatus sql.NullString
		if err := rows.Scan(&row.Key, &row.Source, &firstSeen, &lastSeen, &row.Requests, &row.InputTokens,
			&row.OutputTokens, &row.ErrorRequests, &models, &providers, &lastStatus); err != nil {
			return nil, 0, err
		}
		row.Kind = SessionKindSession
		if strings.HasPrefix(row.Key, SessionKindConversation+":") {
			row.Kind = SessionKindConversation
		}
		row.FirstSeen, _ = time.Parse(sessionTimeFormat, firstSeen)
		row.LastSeen, _ = time.Parse(sessionTimeFormat, lastSeen)
		row.Models = splitList(models)
		row.Providers = splitList(providers)
		if row.Models == nil {
			row.Models = []string{}
		}
		if row.Providers == nil {
			row.Providers = []string{}
		}
		row.LastStatus = lastStatus.String
		sessions = append(sessions, row)
	}
	return sessions, total, rows.Err()
}

// SessionRequests 按时间顺序返回一个会话里的请求元数据。
func (s *SQLiteStore) SessionRequests(key string, limit int) ([]SessionRequestRow, error) {
	if limit <= 0 || limit > 1000 {
		limit = 200
	}
	rows, err := s.db.Query(`
		SELECT archive_id, timestamp, protocol, model, provider, is_stream, status, status_code,
		       input_tokens, output_tokens, request_bytes, response_bytes
		FROM conversation_requests
		WHERE session_key = ?
		ORDER BY timestamp, archive_id
		LIMIT ?`, key, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	requests := []SessionRequestRow{}
	for rows.Next() {
		var row SessionRequestRow
		var ts, status string
		if err := rows.Scan(&row.ArchiveID, &ts, &row.Protocol, &row.Model, &row.Provider, &row.IsStream, &status,
			&row.StatusCode, &row.InputTokens, &row.OutputTokens, &row.RequestBytes, &row.ResponseBytes); err != nil {
			return nil, err
		}
		row.Timestamp, _ = time.Parse(sessionTimeFormat, ts)
		row.Status = status
		requests = append(requests, row)
	}
	return requests, rows.Err()
}

// deleteSessionsBefore 清掉保留期之外的会话索引，与归档本体的清理同步。
func (s *SQLiteStore) deleteSessionsBefore(cutoff time.Time) error {
	cutoffText := cutoff.UTC().Format(sessionTimeFormat)
	if _, err := s.db.Exec(`DELETE FROM conversation_requests WHERE timestamp < ?`, cutoffText); err != nil {
		return err
	}
	_, err := s.db.Exec(`DELETE FROM conversation_sessions WHERE last_seen < ?`, cutoffText)
	return err
}
