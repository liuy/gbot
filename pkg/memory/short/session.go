package short

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"time"
	"uuid"
)

// CreateSession creates a new session with a generated UUID bound to the
// "main" engine. Equivalent to CreateSessionWithEngine(projectDir, model, "main").
//
// Retained for backward compatibility with the ~80 existing callers.
// New multi-engine code should call CreateSessionWithEngine with an explicit
// engine ID.
func (s *Store) CreateSession(projectDir, model string) (*Session, error) {
	return s.CreateSessionWithEngine(projectDir, model, "main")
}

// CreateSessionWithEngine creates a new session bound to a specific engine ID.
// engineID="" is normalized to "main".
func (s *Store) CreateSessionWithEngine(projectDir, model, engineID string) (*Session, error) {
	if engineID == "" {
		engineID = "main"
	}

	sessionID := uuid.New().String()
	now := time.Now()

	settingsJSON := "{}"

	query := `
		INSERT INTO sessions (
			session_id, project_dir, model, title,
			parent_session_id, fork_point_seq, agent_type, mode, settings,
			context_tokens, engine_id,
			created_at, updated_at
		) VALUES (?, ?, ?, '', '', 0, '', '', ?, 0, ?, ?, ?)
	`
	_, err := s.db.Exec(query, sessionID, projectDir, model, settingsJSON, engineID, now, now)
	if err != nil {
		return nil, fmt.Errorf("insert session: %w", err)
	}

	return &Session{
		SessionID:  sessionID,
		ProjectDir: projectDir,
		Model:      model,
		Title:      "",
		EngineID:   engineID,
		CreatedAt:  now,
		UpdatedAt:  now,
		Settings:   map[string]string{},
	}, nil
}

// GetSession retrieves a session by ID.
func (s *Store) GetSession(sessionID string) (*Session, error) {

	var ses Session
	var settingsJSON string
	var parentSessionID, agentType, mode, engineID sql.NullString
	var forkPointSeq sql.NullInt64

	query := `
		SELECT session_id, project_dir, model, title,
		       parent_session_id, fork_point_seq, agent_type, mode, settings,
		       context_tokens, engine_id,
		       created_at, updated_at
		FROM sessions WHERE session_id = ?
	`
	err := s.readDB.QueryRow(query, sessionID).Scan(
		&ses.SessionID, &ses.ProjectDir, &ses.Model, &ses.Title,
		&parentSessionID, &forkPointSeq, &agentType, &mode, &settingsJSON, &ses.ContextTokens, &engineID,
		&ses.CreatedAt, &ses.UpdatedAt,
	)
	if err == sql.ErrNoRows {
		return nil, fmt.Errorf("session not found: %s", sessionID)
	}
	if err != nil {
		return nil, fmt.Errorf("query session: %w", err)
	}

	if parentSessionID.Valid {
		ses.ParentSessionID = parentSessionID.String
	}
	if forkPointSeq.Valid {
		ses.ForkPointSeq = int(forkPointSeq.Int64)
	}
	if agentType.Valid {
		ses.AgentType = agentType.String
	}
	if mode.Valid {
		ses.Mode = mode.String
	}
	if engineID.Valid {
		ses.EngineID = engineID.String
	}
	if settingsJSON != "" {
		if err := json.Unmarshal([]byte(settingsJSON), &ses.Settings); err != nil {
			return nil, fmt.Errorf("unmarshal settings: %w", err)
		}
	} else {
		ses.Settings = map[string]string{}
	}

	return &ses, nil
}

// SessionExists reports whether a session row exists for sessionID.
// (false, nil) = no row; (false, err) = query failure — callers must treat
// that as "uncertain" and must not delete based on it.
func (s *Store) SessionExists(sessionID string) (bool, error) {
	var one int
	err := s.readDB.QueryRow(`SELECT 1 FROM sessions WHERE session_id = ?`, sessionID).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("query session exists: %w", err)
	}
	return true, nil
}

// ListSessions returns sessions for a project directory, sorted by updated_at DESC.
// TS aligned: fetchLogs() → getSessionFilesLite() → enrichLogs()
//
// Returns sessions for ALL engines. Use ListSessionsByEngine to filter.
func (s *Store) ListSessions(projectDir string, limit int) ([]*Session, error) {
	return s.listSessionsFiltered(projectDir, "", limit)
}

// ListSessionsByEngine returns sessions for a project directory filtered by
// engine ID, sorted by updated_at DESC. engineID="" matches legacy sessions
// whose engine_id is the default "main".
func (s *Store) ListSessionsByEngine(projectDir, engineID string, limit int) ([]*Session, error) {
	if engineID == "" {
		engineID = "main"
	}
	return s.listSessionsFiltered(projectDir, engineID, limit)
}

// listSessionsFiltered is the shared body for ListSessions / ListSessionsByEngine.
// engineFilter="" returns sessions for all engines.
func (s *Store) listSessionsFiltered(projectDir, engineFilter string, limit int) ([]*Session, error) {
	query := `
		SELECT session_id, project_dir, model, title,
		       parent_session_id, fork_point_seq, agent_type, mode, settings,
		       context_tokens, engine_id,
		       created_at, updated_at
		FROM sessions
		WHERE project_dir = ?`
	args := []any{projectDir}
	if engineFilter != "" {
		query += ` AND engine_id = ?`
		args = append(args, engineFilter)
	}
	query += `
		ORDER BY updated_at DESC
	`

	var rows *sql.Rows
	var err error
	if limit > 0 {
		rows, err = s.readDB.Query(query+" LIMIT ?", append(args, limit)...)
	} else {
		rows, err = s.readDB.Query(query, args...)
	}
	if err != nil {
		return nil, fmt.Errorf("query sessions: %w", err)
	}
	defer rows.Close()

	var sessions []*Session
	for rows.Next() {
		var ses Session
		var settingsJSON string
		var parentSessionID, agentType, mode, engineID sql.NullString
		var forkPointSeq sql.NullInt64

		err := rows.Scan(
			&ses.SessionID, &ses.ProjectDir, &ses.Model, &ses.Title,
			&parentSessionID, &forkPointSeq, &agentType, &mode, &settingsJSON, &ses.ContextTokens, &engineID,
			&ses.CreatedAt, &ses.UpdatedAt,
		)
		if err != nil {
			return nil, fmt.Errorf("scan session: %w", err)
		}

		if parentSessionID.Valid {
			ses.ParentSessionID = parentSessionID.String
		}
		if forkPointSeq.Valid {
			ses.ForkPointSeq = int(forkPointSeq.Int64)
		}
		if agentType.Valid {
			ses.AgentType = agentType.String
		}
		if mode.Valid {
			ses.Mode = mode.String
		}
		if engineID.Valid {
			ses.EngineID = engineID.String
		}
		if settingsJSON != "" {
			if err := json.Unmarshal([]byte(settingsJSON), &ses.Settings); err != nil {
				return nil, fmt.Errorf("unmarshal settings: %w", err)
			}
		} else {
			ses.Settings = map[string]string{}
		}

		sessions = append(sessions, &ses)
	}

	return sessions, nil
}

// UpdateSessionTitle updates the title of a session.
// TS aligned: saveCustomTitle() — first user prompt auto-extracted
func (s *Store) UpdateSessionTitle(sessionID, title string) error {

	query := `UPDATE sessions SET title = ?, updated_at = ? WHERE session_id = ?`
	result, err := s.db.Exec(query, title, time.Now(), sessionID)
	if err != nil {
		return fmt.Errorf("update title: %w", err)
	}
	rows, _ := result.RowsAffected()
	if rows == 0 {
		return fmt.Errorf("session not found: %s", sessionID)
	}
	return nil
}

// UpdateSessionTimestamp updates the updated_at timestamp to now.
func (s *Store) UpdateSessionTimestamp(sessionID string) error {

	query := `UPDATE sessions SET updated_at = ? WHERE session_id = ?`
	result, err := s.db.Exec(query, time.Now(), sessionID)
	if err != nil {
		return fmt.Errorf("update timestamp: %w", err)
	}
	rows, _ := result.RowsAffected()
	if rows == 0 {
		return fmt.Errorf("session not found: %s", sessionID)
	}
	return nil
}

// SessionsTouchedSince returns session IDs with updated_at > since for a project.
// Used by dream consolidation to count new sessions since last run.
// Excludes excludeSID (the current session).
// Note: updated_at is stored as canonical UTC strings (driver _time_format=sqlite&_timezone=UTC); bound time.Time parameters serialize identically so SQL string comparison is chronologically correct.
func (s *Store) SessionsTouchedSince(projectDir string, since time.Time, excludeSID string) ([]string, error) {
	rows, err := s.readDB.Query(
		"SELECT session_id FROM sessions WHERE project_dir = ? AND updated_at > ? AND session_id != ?",
		projectDir, since, excludeSID,
	)
	if err != nil {
		return nil, fmt.Errorf("query sessions touched since: %w", err)
	}
	defer rows.Close()

	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan session id: %w", err)
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// PruneEmptySessions deletes sessions that have no messages and no title,
// scoped to a project directory. These are orphans left by /clear when the
// user never sends a follow-up query. Returns the pruned session IDs.
func (s *Store) PruneEmptySessions(projectDir string) ([]string, error) {
	rows, err := s.db.Query(
		`SELECT s.session_id FROM sessions s
		 WHERE s.project_dir = ? AND s.title = ''
		   AND NOT EXISTS (SELECT 1 FROM messages m WHERE m.session_id = s.session_id)`,
		projectDir,
	)
	if err != nil {
		return nil, fmt.Errorf("query empty sessions: %w", err)
	}
	defer rows.Close()

	var pruned []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan session id: %w", err)
		}
		pruned = append(pruned, id)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	for _, id := range pruned {
		if _, err := s.db.Exec(`DELETE FROM sessions WHERE session_id = ?`, id); err != nil {
			return nil, fmt.Errorf("delete session %s: %w", id, err)
		}
	}
	return pruned, nil
}

// DeleteSession deletes a session and all its messages (cascade).
func (s *Store) DeleteSession(sessionID string) error {

	query := `DELETE FROM sessions WHERE session_id = ?`
	result, err := s.db.Exec(query, sessionID)
	if err != nil {
		return fmt.Errorf("delete session: %w", err)
	}
	rows, _ := result.RowsAffected()
	if rows == 0 {
		return fmt.Errorf("session not found: %s", sessionID)
	}
	return nil
}

// UpdateContextTokens persists the current context token count for a session.
func (s *Store) UpdateContextTokens(sessionID string, tokens int) error {
	_, err := s.db.Exec(
		`UPDATE sessions SET context_tokens = ?, updated_at = ? WHERE session_id = ?`,
		tokens, time.Now(), sessionID)
	return err
}

// ExtractFirstPrompt extracts the first meaningful user prompt from message content JSON.
// TS aligned: extractFirstPromptFromHead() (sessionStoragePortable.ts:135-201)
//
// The contentJSON parameter should be the full message JSON, e.g.:
//
//	{"type":"user","message":{"content":[...]}}
//
// Skips tool_result, isMeta, isCompactSummary, slash commands.
// Truncates to 200 chars. Bash input gets "!" prefix.
func ExtractFirstPrompt(contentJSON string) string {
	var msg map[string]any
	if err := json.Unmarshal([]byte(contentJSON), &msg); err != nil {
		return ""
	}

	msgObj, ok := msg["message"].(map[string]any)
	if !ok {
		return ""
	}
	content, ok := msgObj["content"]
	if !ok {
		return ""
	}

	texts := extractTextBlocks(content)

	// Patterns to skip
	var commandFallback string
	skipPattern := regexp.MustCompile(`^(?:\s*<[a-z][\w-]*[\s>]|\[Request interrupted by user[\]]*\])`)
	commandNameRe := regexp.MustCompile(`<command-name>(.*?)</command-name>`)
	bashInputRe := regexp.MustCompile(`<bash-input>([\s\S]*?)</bash-input>`)

	for _, raw := range texts {
		result := strings.ReplaceAll(raw, "\n", " ")
		result = strings.TrimSpace(result)
		if result == "" {
			continue
		}

		// Check for slash command but remember as fallback
		if cmdMatch := commandNameRe.FindStringSubmatch(result); cmdMatch != nil {
			if commandFallback == "" {
				commandFallback = cmdMatch[1]
			}
			continue
		}

		// Format bash input with "!" prefix
		if bashMatch := bashInputRe.FindStringSubmatch(result); bashMatch != nil {
			return "! " + strings.TrimSpace(bashMatch[1])
		}

		// Skip auto-generated patterns
		if skipPattern.MatchString(result) {
			continue
		}

		// Truncate to 200 chars
		if len(result) > 200 {
			result = strings.TrimSpace(result[:200]) + "…"
		}
		return result
	}

	if commandFallback != "" {
		return commandFallback
	}
	return ""
}

func extractTextBlocks(content any) []string {
	var texts []string

	v, ok := content.([]any)
	if !ok {
		return nil
	}
	for _, item := range v {
		block, ok := item.(map[string]any)
		if !ok {
			continue
		}
		blockType, _ := block["type"].(string)
		if blockType != "text" {
			continue
		}
		text, _ := block["text"].(string)
		if text != "" {
			texts = append(texts, text)
		}
	}

	return texts
}

// getSession loads a session without acquiring the lock (caller must hold lock).
// Stays on the write conn: its only callers (ForkSession, MergeForkBack) are
// read-then-write compounds that must run entirely on the single write conn.
func (s *Store) getSession(sessionID string) (*Session, error) {
	var ses Session
	var settingsJSON string
	var parentSessionID, agentType, mode, engineID sql.NullString
	var forkPointSeq sql.NullInt64

	query := `
		SELECT session_id, project_dir, model, title,
		       parent_session_id, fork_point_seq, agent_type, mode, settings,
		       context_tokens, engine_id,
		       created_at, updated_at
		FROM sessions WHERE session_id = ?
	`
	err := s.db.QueryRow(query, sessionID).Scan(
		&ses.SessionID, &ses.ProjectDir, &ses.Model, &ses.Title,
		&parentSessionID, &forkPointSeq, &agentType, &mode, &settingsJSON, &ses.ContextTokens, &engineID,
		&ses.CreatedAt, &ses.UpdatedAt,
	)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("query session: %w", err)
	}

	if parentSessionID.Valid {
		ses.ParentSessionID = parentSessionID.String
	}
	if forkPointSeq.Valid {
		ses.ForkPointSeq = int(forkPointSeq.Int64)
	}
	if agentType.Valid {
		ses.AgentType = agentType.String
	}
	if mode.Valid {
		ses.Mode = mode.String
	}
	if engineID.Valid {
		ses.EngineID = engineID.String
	}
	if settingsJSON != "" {
		if err := json.Unmarshal([]byte(settingsJSON), &ses.Settings); err != nil {
			slog.Warn("session: failed to parse settings", "error", err)
		}
	}
	if ses.Settings == nil {
		ses.Settings = map[string]string{}
	}

	return &ses, nil
}

// insertSession inserts a session without acquiring the lock (caller must hold lock).
func (s *Store) insertSession(sess *Session) error {
	settingsJSON, _ := json.Marshal(sess.Settings)
	engineID := sess.EngineID
	if engineID == "" {
		engineID = "main"
	}

	query := `
		INSERT INTO sessions (
			session_id, project_dir, model, title,
			parent_session_id, fork_point_seq, agent_type, mode, settings,
			context_tokens, engine_id,
			created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`
	_, err := s.db.Exec(query,
		sess.SessionID, sess.ProjectDir, sess.Model, sess.Title,
		sess.ParentSessionID, sess.ForkPointSeq, sess.AgentType, sess.Mode, string(settingsJSON),
		sess.ContextTokens, engineID,
		sess.CreatedAt, sess.UpdatedAt,
	)
	return err
}
