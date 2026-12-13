package repositories

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"vadimgribanov.com/tg-gpt/internal/database"
	"vadimgribanov.com/tg-gpt/internal/models"
)

type TraceRepo struct {
	db *database.DB
}

func NewTraceRepo(db *database.DB) *TraceRepo {
	return &TraceRepo{db: db}
}

type AppendEventInput struct {
	UserID      int64
	DialogID    int64
	EventType   string
	Payload     any
	TgMessageID *int64
	Model       string
}

// Append inserts a single trace event with a monotonic turn_index for (user_id, dialog_id).
// Returns the new event's id.
func (r *TraceRepo) Append(in AppendEventInput) (int64, error) {
	payloadBytes, err := json.Marshal(in.Payload)
	if err != nil {
		return 0, fmt.Errorf("marshal payload: %w", err)
	}

	tx, err := r.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()

	var nextIdx int64
	err = tx.QueryRow(
		`SELECT COALESCE(MAX(turn_index), -1) + 1 FROM trace_events WHERE user_id = ? AND dialog_id = ?`,
		in.UserID, in.DialogID,
	).Scan(&nextIdx)
	if err != nil {
		return 0, fmt.Errorf("compute turn_index: %w", err)
	}

	var tgMsgID sql.NullInt64
	if in.TgMessageID != nil {
		tgMsgID = sql.NullInt64{Int64: *in.TgMessageID, Valid: true}
	}
	var model sql.NullString
	if in.Model != "" {
		model = sql.NullString{String: in.Model, Valid: true}
	}

	res, err := tx.Exec(
		`INSERT INTO trace_events (user_id, dialog_id, turn_index, event_type, payload, tg_message_id, model)
		 VALUES (?, ?, ?, ?, ?, ?, ?)`,
		in.UserID, in.DialogID, nextIdx, in.EventType, string(payloadBytes), tgMsgID, model,
	)
	if err != nil {
		return 0, fmt.Errorf("insert trace_event: %w", err)
	}

	id, err := res.LastInsertId()
	if err != nil {
		return 0, err
	}

	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return id, nil
}

func (r *TraceRepo) AppendBatchTx(tx *sql.Tx, userID, dialogID int64, events []AppendEventInput) ([]int64, error) {
	if len(events) == 0 {
		return nil, nil
	}

	var nextIdx int64
	err := tx.QueryRow(
		`SELECT COALESCE(MAX(turn_index), -1) + 1 FROM trace_events WHERE user_id = ? AND dialog_id = ?`,
		userID, dialogID,
	).Scan(&nextIdx)
	if err != nil {
		return nil, fmt.Errorf("compute turn_index: %w", err)
	}

	ids := make([]int64, 0, len(events))
	for i, event := range events {
		event.UserID = userID
		event.DialogID = dialogID
		id, err := appendTraceEventTx(tx, event, nextIdx+int64(i))
		if err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, nil
}

func appendTraceEventTx(tx *sql.Tx, in AppendEventInput, turnIndex int64) (int64, error) {
	payloadBytes, err := json.Marshal(in.Payload)
	if err != nil {
		return 0, fmt.Errorf("marshal payload: %w", err)
	}

	var tgMsgID sql.NullInt64
	if in.TgMessageID != nil {
		tgMsgID = sql.NullInt64{Int64: *in.TgMessageID, Valid: true}
	}
	var model sql.NullString
	if in.Model != "" {
		model = sql.NullString{String: in.Model, Valid: true}
	}

	res, err := tx.Exec(
		`INSERT INTO trace_events (user_id, dialog_id, turn_index, event_type, payload, tg_message_id, model)
		 VALUES (?, ?, ?, ?, ?, ?, ?)`,
		in.UserID, in.DialogID, turnIndex, in.EventType, string(payloadBytes), tgMsgID, model,
	)
	if err != nil {
		return 0, fmt.Errorf("insert trace_event: %w", err)
	}

	id, err := res.LastInsertId()
	if err != nil {
		return 0, err
	}
	return id, nil
}

// GetAllForDialog returns every event for (user_id, dialog_id) in turn order.
// Used by CloseDialog summarization.
func (r *TraceRepo) GetAllForDialog(userID, dialogID int64) ([]models.TraceEvent, error) {
	rows, err := r.db.Query(
		`SELECT id, user_id, dialog_id, turn_index, event_type, payload, tg_message_id, model, created_at
		 FROM trace_events
		 WHERE user_id = ? AND dialog_id = ?
		 ORDER BY turn_index ASC`,
		userID, dialogID,
	)
	if err != nil {
		return nil, fmt.Errorf("query dialog trace: %w", err)
	}
	defer rows.Close()
	return scanTraceEvents(rows)
}

// GetEventsFrom returns every event for (user_id, dialog_id) with turn_index >=
// fromTurnIndex, oldest first. Passing 0 (the default for a dialog with no compaction
// state yet) returns the whole dialog, since turn_index starts at 0.
func (r *TraceRepo) GetEventsFrom(userID, dialogID, fromTurnIndex int64) ([]models.TraceEvent, error) {
	rows, err := r.db.Query(
		`SELECT id, user_id, dialog_id, turn_index, event_type, payload, tg_message_id, model, created_at
		 FROM trace_events WHERE user_id = ? AND dialog_id = ? AND turn_index >= ?
		 ORDER BY turn_index ASC`,
		userID, dialogID, fromTurnIndex,
	)
	if err != nil {
		return nil, fmt.Errorf("query events from: %w", err)
	}
	defer rows.Close()
	return scanTraceEvents(rows)
}

// finalAnswerSQL matches a trace event that is a final answer: a model message that
// asks for no tools. tool_calls is omitted from the payload when empty.
const finalAnswerSQL = `(event_type = 'model_msg' AND COALESCE(json_array_length(payload, '$.tool_calls'), 0) = 0)`

// EndsWithAnswer reports whether the dialog's latest trace event is a final answer.
func (r *TraceRepo) EndsWithAnswer(userID, dialogID int64) (bool, error) {
	var final bool
	err := r.db.QueryRow(
		`SELECT `+finalAnswerSQL+` FROM trace_events
		 WHERE user_id = ? AND dialog_id = ?
		 ORDER BY turn_index DESC LIMIT 1`,
		userID, dialogID,
	).Scan(&final)
	if err == sql.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("check latest event: %w", err)
	}
	return final, nil
}

// DeleteTrailingAnswers deletes the final answers at the end of the dialog: every
// event after the last one that isn't a final answer.
func (r *TraceRepo) DeleteTrailingAnswers(userID, dialogID int64) error {
	_, err := r.db.Exec(
		`DELETE FROM trace_events
		 WHERE user_id = ? AND dialog_id = ? AND turn_index > (
		   SELECT COALESCE(MAX(turn_index), -1) FROM trace_events
		   WHERE user_id = ? AND dialog_id = ? AND NOT `+finalAnswerSQL+`
		 )`,
		userID, dialogID, userID, dialogID,
	)
	if err != nil {
		return fmt.Errorf("delete trailing answers: %w", err)
	}
	return nil
}

// CountUserTurns counts user_msg events (each one starts a turn) at or after
// fromTurnIndex — i.e. how many turns are currently in the live window.
func (r *TraceRepo) CountUserTurns(userID, dialogID, fromTurnIndex int64) (int64, error) {
	var count int64
	err := r.db.QueryRow(
		`SELECT COUNT(*) FROM trace_events
		 WHERE user_id = ? AND dialog_id = ? AND event_type = ? AND turn_index >= ?`,
		userID, dialogID, models.EventTypeUserMsg, fromTurnIndex,
	).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("count user turns: %w", err)
	}
	return count, nil
}

// GetCompactionState returns the live window's start turn_index and the rolling summary
// of whatever was compacted before it, for (user_id, dialog_id). A dialog with no
// compaction row yet (never crossed the high-water mark) returns (0, "", nil) — the
// same as "replay from the beginning".
func (r *TraceRepo) GetCompactionState(userID, dialogID int64) (int64, string, error) {
	var windowStart int64
	var summary string
	err := r.db.QueryRow(
		`SELECT window_start_turn_index, rolling_summary FROM dialog_compaction WHERE user_id = ? AND dialog_id = ?`,
		userID, dialogID,
	).Scan(&windowStart, &summary)
	if err == sql.ErrNoRows {
		return 0, "", nil
	}
	if err != nil {
		return 0, "", fmt.Errorf("get compaction state: %w", err)
	}
	return windowStart, summary, nil
}

// AdvanceCompaction records that everything before newWindowStart has been folded into
// newSummary, so future replays start there instead of from the beginning. The write is
// conditional on the window still starting at expectedWindowStart (the value the caller
// read via GetCompactionState): compaction is a slow summarizer round-trip, and if
// another compaction for the same dialog advanced the window meanwhile, this one's
// summary was built from a stale base and is discarded. applied reports whether the
// write happened.
func (r *TraceRepo) AdvanceCompaction(userID, dialogID, expectedWindowStart, newWindowStart int64, newSummary string) (applied bool, err error) {
	res, err := r.db.Exec(
		`INSERT INTO dialog_compaction (user_id, dialog_id, window_start_turn_index, rolling_summary, updated_at)
		 VALUES (?, ?, ?, ?, strftime('%s', 'now'))
		 ON CONFLICT (user_id, dialog_id) DO UPDATE SET
		   window_start_turn_index = excluded.window_start_turn_index,
		   rolling_summary = excluded.rolling_summary,
		   updated_at = excluded.updated_at
		 WHERE dialog_compaction.window_start_turn_index = ?`,
		userID, dialogID, newWindowStart, newSummary, expectedWindowStart,
	)
	if err != nil {
		return false, fmt.Errorf("advance compaction: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("advance compaction rows affected: %w", err)
	}
	return n > 0, nil
}

// ErrNoUserMessage means the dialog has no user message to retry.
var ErrNoUserMessage = errors.New("no user message to retry")

// LatestUserMsg returns the dialog's most recent user_msg event. Returns
// ErrNoUserMessage if there is none.
func (r *TraceRepo) LatestUserMsg(userID, dialogID int64) (models.TraceEvent, error) {
	var userMsg models.TraceEvent
	var tgMsgID sql.NullInt64
	var model sql.NullString
	var payload string
	err := r.db.QueryRow(
		`SELECT id, user_id, dialog_id, turn_index, event_type, payload, tg_message_id, model, created_at
		 FROM trace_events
		 WHERE user_id = ? AND dialog_id = ? AND event_type = ?
		 ORDER BY turn_index DESC
		 LIMIT 1`,
		userID, dialogID, models.EventTypeUserMsg,
	).Scan(
		&userMsg.ID, &userMsg.UserID, &userMsg.DialogID, &userMsg.TurnIndex,
		&userMsg.EventType, &payload, &tgMsgID, &model, &userMsg.CreatedAt,
	)
	if err != nil {
		if err == sql.ErrNoRows {
			return models.TraceEvent{}, ErrNoUserMessage
		}
		return models.TraceEvent{}, fmt.Errorf("find latest user_msg: %w", err)
	}
	userMsg.Payload = json.RawMessage(payload)
	if tgMsgID.Valid {
		v := tgMsgID.Int64
		userMsg.TgMessageID = &v
	}
	if model.Valid {
		userMsg.Model = model.String
	}
	return userMsg, nil
}

// DeleteFromEvent deletes the event with id fromEventID and every later event in the
// same dialog (turn_index >= its turn_index). A missing id deletes nothing.
func (r *TraceRepo) DeleteFromEvent(userID, dialogID, fromEventID int64) error {
	_, err := r.db.Exec(
		`DELETE FROM trace_events
		 WHERE user_id = ? AND dialog_id = ? AND turn_index >= (
		   SELECT turn_index FROM trace_events WHERE id = ? AND user_id = ? AND dialog_id = ?
		 )`,
		userID, dialogID, fromEventID, userID, dialogID,
	)
	if err != nil {
		return fmt.Errorf("delete from event: %w", err)
	}
	return nil
}

func (r *TraceRepo) DeleteAllForUser(userID int64) error {
	_, err := r.db.Exec(`DELETE FROM trace_events WHERE user_id = ?`, userID)
	return err
}

func scanTraceEvents(rows *sql.Rows) ([]models.TraceEvent, error) {
	var out []models.TraceEvent
	for rows.Next() {
		var e models.TraceEvent
		var tgMsgID sql.NullInt64
		var model sql.NullString
		var payload string
		if err := rows.Scan(
			&e.ID, &e.UserID, &e.DialogID, &e.TurnIndex,
			&e.EventType, &payload, &tgMsgID, &model, &e.CreatedAt,
		); err != nil {
			return nil, fmt.Errorf("scan trace_event: %w", err)
		}
		e.Payload = json.RawMessage(payload)
		if tgMsgID.Valid {
			v := tgMsgID.Int64
			e.TgMessageID = &v
		}
		if model.Valid {
			e.Model = model.String
		}
		out = append(out, e)
	}
	return out, rows.Err()
}
