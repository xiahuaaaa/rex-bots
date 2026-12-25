package store

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unicode"
)

// TranscriptSource identifies a whitelisted transcript.jsonl file to index.
// Callers MUST only supply files located under chief-home or managed dispatch
// directories — never ~/.gemini/ or arbitrary host paths.
type TranscriptSource struct {
	FilePath   string
	SourceKind string // "chief" | "dispatch"
	SpaceID    string
	DispatchID string
}

// TranscriptTurn represents one indexed turn in transcript_turns.
type TranscriptTurn struct {
	ID         int64  `json:"id"`
	FilePath   string `json:"file_path"`
	SourceKind string `json:"source_kind"`
	SpaceID    string `json:"space_id,omitempty"`
	DispatchID string `json:"dispatch_id,omitempty"`
	SessionID  string `json:"session_id,omitempty"`
	TurnIndex  int    `json:"turn_index"`
	Role       string `json:"role"`
	Content    string `json:"content"`
	OccurredAt string `json:"occurred_at,omitempty"`
}

// TranscriptSearchHit is a BM25-ranked hit accompanied by ±2 neighboring turns.
type TranscriptSearchHit struct {
	Score   float64          `json:"score"`
	Match   TranscriptTurn   `json:"match"`
	Context []TranscriptTurn `json:"context"` // turn_index-2 .. turn_index+2
}

// TranscriptIndexStats reports incremental indexing results for one file.
type TranscriptIndexStats struct {
	FilePath      string
	AddedTurns    int
	Skipped       bool
	NewByteOffset int64
}

// IsWhitelistedTranscriptPath enforces strict path scoping so transcript
// indexing NEVER reads ~/.gemini/ or any host path outside allowedRoots.
func IsWhitelistedTranscriptPath(filePath string, allowedRoots []string) bool {
	fp := strings.TrimSpace(filePath)
	if fp == "" || len(allowedRoots) == 0 {
		return false
	}
	absFile, err := filepath.Abs(fp)
	if err != nil {
		return false
	}
	// Resolve symlinks on existing paths (or parent dir) to defeat symlink escapes.
	evalFile := absFile
	if resolved, rErr := filepath.EvalSymlinks(absFile); rErr == nil {
		evalFile = resolved
	} else if parentRes, pErr := filepath.EvalSymlinks(filepath.Dir(absFile)); pErr == nil {
		evalFile = filepath.Join(parentRes, filepath.Base(absFile))
	}
	evalFile = filepath.Clean(evalFile)

	if filepath.Base(evalFile) != "transcript.jsonl" {
		return false
	}

	for _, root := range allowedRoots {
		root = strings.TrimSpace(root)
		if root == "" {
			continue
		}
		absRoot, rErr := filepath.Abs(root)
		if rErr != nil {
			continue
		}
		evalRoot := absRoot
		if resolved, sErr := filepath.EvalSymlinks(absRoot); sErr == nil {
			evalRoot = resolved
		}
		evalRoot = filepath.Clean(evalRoot)
		if strings.HasPrefix(evalFile, evalRoot+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

// IndexTranscriptFile incrementally indexes new JSONL lines appended to src.FilePath
// (tracking byte_offset, file_size, and mtime_ns in transcript_files).
// Only paths strictly under allowedRoots with basename "transcript.jsonl" are accepted.
func (s *Store) IndexTranscriptFile(ctx context.Context, src TranscriptSource, allowedRoots []string) (TranscriptIndexStats, error) {
	if !IsWhitelistedTranscriptPath(src.FilePath, allowedRoots) {
		return TranscriptIndexStats{}, fmt.Errorf("%w: transcript path %q is outside whitelisted roots", ErrInvalidInput, src.FilePath)
	}
	cleanPath, err := filepath.Abs(strings.TrimSpace(src.FilePath))
	if err != nil {
		return TranscriptIndexStats{}, err
	}
	cleanPath = filepath.Clean(cleanPath)

	info, err := os.Stat(cleanPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return TranscriptIndexStats{FilePath: cleanPath, Skipped: true}, nil
		}
		return TranscriptIndexStats{}, fmt.Errorf("store: stat transcript %s: %w", cleanPath, err)
	}
	if info.IsDir() {
		return TranscriptIndexStats{FilePath: cleanPath, Skipped: true}, nil
	}

	fileSize := info.Size()
	mtimeNS := info.ModTime().UTC().UnixNano()

	var (
		prevOffset int64
		prevSize   int64
		prevMtime  int64
		prevTurn   int
	)
	hasCursor := true
	err = s.db.QueryRowContext(ctx, `
		SELECT byte_offset, file_size, mtime_ns, last_turn
		FROM transcript_files WHERE file_path = ?`, cleanPath).Scan(&prevOffset, &prevSize, &prevMtime, &prevTurn)
	if errors.Is(err, sql.ErrNoRows) {
		hasCursor = false
	} else if err != nil {
		return TranscriptIndexStats{}, fmt.Errorf("store: load transcript cursor: %w", err)
	}

	// Fast path: unchanged file size & mtime.
	if hasCursor && prevOffset == fileSize && prevSize == fileSize && prevMtime == mtimeNS {
		return TranscriptIndexStats{
			FilePath:      cleanPath,
			Skipped:       true,
			NewByteOffset: prevOffset,
		}, nil
	}

	// Handle file truncation/rotation by resetting cursor and re-indexing cleanly.
	resetFile := hasCursor && fileSize < prevOffset
	startOffset := prevOffset
	nextTurn := prevTurn
	if resetFile || !hasCursor {
		startOffset = 0
		nextTurn = 0
	}

	f, err := os.Open(cleanPath)
	if err != nil {
		return TranscriptIndexStats{}, fmt.Errorf("store: open transcript %s: %w", cleanPath, err)
	}
	defer func() { _ = f.Close() }()

	if startOffset > 0 {
		if _, err := f.Seek(startOffset, io.SeekStart); err != nil {
			return TranscriptIndexStats{}, fmt.Errorf("store: seek transcript %s: %w", cleanPath, err)
		}
	}

	type parsedLine struct {
		turnIndex  int
		role       string
		content    string
		sessionID  string
		occurredAt string
	}

	var parsed []parsedLine
	reader := bufio.NewReaderSize(f, 64*1024)
	curOffset := startOffset

	for {
		lineBytes, rErr := reader.ReadBytes('\n')
		if len(lineBytes) > 0 {
			// If we hit EOF without trailing newline on a partial write, stop before advancing cursor past partial line
			// unless the JSON parses cleanly.
			endsWithNL := lineBytes[len(lineBytes)-1] == '\n'
			trimmed := strings.TrimSpace(string(lineBytes))
			if !endsWithNL && rErr == io.EOF && trimmed != "" && !json.Valid([]byte(trimmed)) {
				break
			}
			curOffset += int64(len(lineBytes))
			if trimmed != "" {
				role, content, sessID, occurred := extractTranscriptLine(trimmed)
				if content != "" {
					nextTurn++
					parsed = append(parsed, parsedLine{
						turnIndex:  nextTurn,
						role:       role,
						content:    content,
						sessionID:  sessID,
						occurredAt: occurred,
					})
				}
			}
		}
		if rErr != nil {
			if errors.Is(rErr, io.EOF) {
				break
			}
			return TranscriptIndexStats{}, fmt.Errorf("store: read transcript %s: %w", cleanPath, rErr)
		}
	}

	sourceKind := strings.TrimSpace(src.SourceKind)
	if sourceKind == "" {
		sourceKind = "chief"
	}
	nowStr := formatTime(nowUTC())

	err = s.withWriteTx(ctx, func(tx *sql.Tx) error {
		if resetFile {
			if _, err := tx.ExecContext(ctx, `DELETE FROM transcript_fts WHERE file_path = ?`, cleanPath); err != nil {
				return fmt.Errorf("store: reset transcript_fts: %w", err)
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM transcript_turns WHERE file_path = ?`, cleanPath); err != nil {
				return fmt.Errorf("store: reset transcript_turns: %w", err)
			}
		}
		for _, pl := range parsed {
			res, iErr := tx.ExecContext(ctx, `
				INSERT OR IGNORE INTO transcript_turns (
					file_path, source_kind, space_id, dispatch_id, session_id,
					turn_index, role, content, occurred_at, created_at
				) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				cleanPath, sourceKind, strings.TrimSpace(src.SpaceID), strings.TrimSpace(src.DispatchID),
				pl.sessionID, pl.turnIndex, pl.role, pl.content, pl.occurredAt, nowStr,
			)
			if iErr != nil {
				return fmt.Errorf("store: insert transcript_turn: %w", iErr)
			}
			n, _ := res.RowsAffected()
			if n > 0 {
				turnID, _ := res.LastInsertId()
				if _, fErr := tx.ExecContext(ctx, `
					INSERT INTO transcript_fts (rowid, content, file_path, space_id, dispatch_id, turn_index, role)
					VALUES (?, ?, ?, ?, ?, ?, ?)`,
					turnID, pl.content, cleanPath, strings.TrimSpace(src.SpaceID),
					strings.TrimSpace(src.DispatchID), pl.turnIndex, pl.role,
				); fErr != nil {
					return fmt.Errorf("store: insert transcript_fts: %w", fErr)
				}
			}
		}

		_, uErr := tx.ExecContext(ctx, `
			INSERT INTO transcript_files (
				file_path, source_kind, space_id, dispatch_id, byte_offset, file_size, mtime_ns, last_turn, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(file_path) DO UPDATE SET
				source_kind = excluded.source_kind,
				space_id = excluded.space_id,
				dispatch_id = excluded.dispatch_id,
				byte_offset = excluded.byte_offset,
				file_size = excluded.file_size,
				mtime_ns = excluded.mtime_ns,
				last_turn = excluded.last_turn,
				updated_at = excluded.updated_at`,
			cleanPath, sourceKind, strings.TrimSpace(src.SpaceID), strings.TrimSpace(src.DispatchID),
			curOffset, fileSize, mtimeNS, nextTurn, nowStr,
		)
		if uErr != nil {
			return fmt.Errorf("store: upsert transcript_files cursor: %w", uErr)
		}
		return nil
	})
	if err != nil {
		return TranscriptIndexStats{}, err
	}
	return TranscriptIndexStats{
		FilePath:      cleanPath,
		AddedTurns:    len(parsed),
		NewByteOffset: curOffset,
	}, nil
}

// SearchTranscript executes a SQLite FTS5 BM25 query over indexed transcripts,
// filtered optionally by spaceID, returning each match together with ±2
// neighboring turns (turn_index-2 .. turn_index+2).
// If FTS5 token syntax yields zero hits for CJK substrings without spaces, it
// transparently falls back to a LIKE substring match scored deterministically.
func (s *Store) SearchTranscript(ctx context.Context, query, spaceID string, limit int) ([]TranscriptSearchHit, error) {
	query = strings.TrimSpace(query)
	if query == "" {
		return nil, fmt.Errorf("%w: search query is required", ErrInvalidInput)
	}
	if limit <= 0 {
		limit = 10
	}
	if limit > 50 {
		limit = 50
	}
	spaceID = strings.TrimSpace(spaceID)

	ftsExpr := buildFTS5Query(query)
	type scoredMatch struct {
		turn  TranscriptTurn
		score float64
	}
	var matches []scoredMatch

	if ftsExpr != "" {
		sqlQuery := `
			SELECT t.id, t.file_path, t.source_kind, t.space_id, t.dispatch_id, t.session_id,
			       t.turn_index, t.role, t.content, t.occurred_at, bm25(transcript_fts) AS rank
			FROM transcript_fts
			JOIN transcript_turns t ON t.id = transcript_fts.rowid
			WHERE transcript_fts MATCH ?`
		args := []any{ftsExpr}
		if spaceID != "" {
			sqlQuery += ` AND t.space_id = ?`
			args = append(args, spaceID)
		}
		sqlQuery += ` ORDER BY rank ASC, t.id DESC LIMIT ?`
		args = append(args, limit)

		rows, err := s.db.QueryContext(ctx, sqlQuery, args...)
		if err == nil {
			for rows.Next() {
				var sm scoredMatch
				if sErr := rows.Scan(
					&sm.turn.ID, &sm.turn.FilePath, &sm.turn.SourceKind, &sm.turn.SpaceID,
					&sm.turn.DispatchID, &sm.turn.SessionID, &sm.turn.TurnIndex, &sm.turn.Role,
					&sm.turn.Content, &sm.turn.OccurredAt, &sm.score,
				); sErr != nil {
					_ = rows.Close()
					return nil, fmt.Errorf("store: scan fts hit: %w", sErr)
				}
				// SQLite bm25() returns smaller (more negative) values for better matches;
				// expose positive relevance score (-rank) while preserving BM25 ordering.
				sm.score = -sm.score
				matches = append(matches, sm)
			}
			_ = rows.Close()
		}
	}

	// Substring fallback for unsegmented CJK phrases or punctuation-heavy literals.
	if len(matches) == 0 {
		sqlQuery := `
			SELECT id, file_path, source_kind, space_id, dispatch_id, session_id,
			       turn_index, role, content, occurred_at
			FROM transcript_turns
			WHERE LOWER(content) LIKE ?`
		args := []any{"%" + strings.ToLower(query) + "%"}
		if spaceID != "" {
			sqlQuery += ` AND space_id = ?`
			args = append(args, spaceID)
		}
		sqlQuery += ` ORDER BY id DESC LIMIT ?`
		args = append(args, limit)

		rows, err := s.db.QueryContext(ctx, sqlQuery, args...)
		if err != nil {
			return nil, fmt.Errorf("store: fallback search transcript: %w", err)
		}
		for rows.Next() {
			var sm scoredMatch
			if sErr := rows.Scan(
				&sm.turn.ID, &sm.turn.FilePath, &sm.turn.SourceKind, &sm.turn.SpaceID,
				&sm.turn.DispatchID, &sm.turn.SessionID, &sm.turn.TurnIndex, &sm.turn.Role,
				&sm.turn.Content, &sm.turn.OccurredAt,
			); sErr != nil {
				_ = rows.Close()
				return nil, fmt.Errorf("store: scan fallback hit: %w", sErr)
			}
			sm.score = float64(strings.Count(strings.ToLower(sm.turn.Content), strings.ToLower(query)))
			matches = append(matches, sm)
		}
		_ = rows.Close()
	}

	hits := make([]TranscriptSearchHit, 0, len(matches))
	for _, m := range matches {
		ctxTurns, err := s.loadTranscriptWindow(ctx, m.turn.FilePath, m.turn.TurnIndex-2, m.turn.TurnIndex+2)
		if err != nil {
			return nil, err
		}
		hits = append(hits, TranscriptSearchHit{
			Score:   m.score,
			Match:   m.turn,
			Context: ctxTurns,
		})
	}
	return hits, nil
}

func (s *Store) loadTranscriptWindow(ctx context.Context, filePath string, minTurn, maxTurn int) ([]TranscriptTurn, error) {
	if minTurn < 1 {
		minTurn = 1
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, file_path, source_kind, space_id, dispatch_id, session_id,
		       turn_index, role, content, occurred_at
		FROM transcript_turns
		WHERE file_path = ? AND turn_index >= ? AND turn_index <= ?
		ORDER BY turn_index ASC`, filePath, minTurn, maxTurn)
	if err != nil {
		return nil, fmt.Errorf("store: load transcript context window: %w", err)
	}
	defer rows.Close()

	var out []TranscriptTurn
	for rows.Next() {
		var t TranscriptTurn
		if err := rows.Scan(
			&t.ID, &t.FilePath, &t.SourceKind, &t.SpaceID, &t.DispatchID, &t.SessionID,
			&t.TurnIndex, &t.Role, &t.Content, &t.OccurredAt,
		); err != nil {
			return nil, fmt.Errorf("store: scan transcript window: %w", err)
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

func buildFTS5Query(raw string) string {
	tokens := strings.FieldsFunc(raw, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsNumber(r) && r != '_' && r != '-'
	})
	if len(tokens) == 0 {
		return ""
	}
	quoted := make([]string, 0, len(tokens))
	for _, tok := range tokens {
		tok = strings.TrimSpace(tok)
		if tok == "" {
			continue
		}
		// Quote each token so FTS5 operators (OR/AND/NOT/:/-) never cause syntax errors.
		esc := strings.ReplaceAll(tok, `"`, `""`)
		quoted = append(quoted, `"`+esc+`"`)
	}
	return strings.Join(quoted, " ")
}

// extractTranscriptLine flexibly parses JSONL turn formats produced by agy CLI /
// rex-bots sessions (supports role/content, type/text, message.content, parts[]).
func extractTranscriptLine(raw string) (role, content, sessionID, occurredAt string) {
	var obj map[string]any
	if err := json.Unmarshal([]byte(raw), &obj); err != nil {
		return "", "", "", ""
	}
	role = firstString(obj, "role", "author", "sender", "type")
	sessionID = firstString(obj, "session_id", "sessionId", "conversation_id", "conversationId")
	occurredAt = firstString(obj, "timestamp", "occurred_at", "created_at", "ts")

	content = extractTextValue(obj["content"])
	if content == "" {
		content = extractTextValue(obj["text"])
	}
	if content == "" {
		if msg, ok := obj["message"]; ok {
			if mMap, ok := msg.(map[string]any); ok {
				if role == "" {
					role = firstString(mMap, "role", "author")
				}
				content = extractTextValue(mMap["content"])
				if content == "" {
					content = extractTextValue(mMap["text"])
				}
			} else {
				content = extractTextValue(msg)
			}
		}
	}
	if content == "" {
		content = extractTextValue(obj["parts"])
	}
	content = strings.TrimSpace(content)
	if role == "" && content != "" {
		role = "turn"
	}
	return role, content, sessionID, occurredAt
}

func firstString(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := m[k]; ok {
			if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
				return strings.TrimSpace(s)
			}
		}
	}
	return ""
}

func extractTextValue(v any) string {
	switch tv := v.(type) {
	case string:
		return tv
	case []any:
		var parts []string
		for _, item := range tv {
			if s := strings.TrimSpace(extractTextValue(item)); s != "" {
				parts = append(parts, s)
			}
		}
		return strings.Join(parts, "\n")
	case map[string]any:
		for _, k := range []string{"text", "content", "value", "summary"} {
			if s := strings.TrimSpace(extractTextValue(tv[k])); s != "" {
				return s
			}
		}
	}
	return ""
}
