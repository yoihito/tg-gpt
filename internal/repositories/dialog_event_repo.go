package repositories

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"time"

	"vadimgribanov.com/tg-gpt/internal/database"
	"vadimgribanov.com/tg-gpt/internal/llm"
)

// Kinds of work a dialog's actor processes. Messages coalesce into one chat turn;
// every other kind is processed on its own.
const (
	DialogEventKindMessage  = "message"
	DialogEventKindReminder = "reminder"
	DialogEventKindRetry    = "retry"
)

const (
	DialogEventStatusPending   = "pending"
	DialogEventStatusAttached  = "attached"
	DialogEventStatusDiscarded = "discarded"
)

// DialogEventRepo is the per-dialog work queue: chat messages, reminder firings and
// /retry requests waiting for (or already taken by) the dialog's actor.
type DialogEventRepo struct {
	db *database.DB
}

func NewDialogEventRepo(db *database.DB) *DialogEventRepo {
	return &DialogEventRepo{db: db}
}

type DialogEvent struct {
	ID          int64
	UserID      int64
	DialogID    int64
	Kind        string
	Payload     json.RawMessage
	TgMessageID *int64
}

// Message decodes the payload of a message event.
func (e DialogEvent) Message() (llm.Message, error) {
	var msg llm.Message
	if err := json.Unmarshal(e.Payload, &msg); err != nil {
		return llm.Message{}, fmt.Errorf("parse message event %d: %w", e.ID, err)
	}
	return msg, nil
}

type NewDialogEvent struct {
	UserID      int64
	DialogID    int64
	Kind        string
	Payload     any
	TgMessageID int64 // 0 means none
}

type DialogRef struct {
	UserID   int64
	DialogID int64
}

// Insert queues an event. inserted is false (with no error) when the same Telegram
// message was queued before (e.g. an update Telegram delivered twice).
func (r *DialogEventRepo) Insert(ctx context.Context, in NewDialogEvent) (inserted bool, err error) {
	payload, err := json.Marshal(in.Payload)
	if err != nil {
		return false, fmt.Errorf("marshal dialog event payload: %w", err)
	}
	var tgMsgID any
	if in.TgMessageID != 0 {
		tgMsgID = in.TgMessageID
	}
	res, err := r.db.ExecContext(
		ctx,
		`INSERT INTO dialog_events (user_id, dialog_id, kind, payload, tg_message_id)
		 VALUES (?, ?, ?, ?, ?)
		 ON CONFLICT DO NOTHING`,
		in.UserID, in.DialogID, in.Kind, string(payload), tgMsgID,
	)
	if err != nil {
		return false, fmt.Errorf("insert dialog event: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("insert dialog event: %w", err)
	}
	return affected > 0, nil
}

const dialogEventColumns = `id, user_id, dialog_id, kind, payload, tg_message_id`

// OldestPendingTx returns the dialog's oldest pending event, or nil if there is none.
func (r *DialogEventRepo) OldestPendingTx(tx *sql.Tx, userID, dialogID int64) (*DialogEvent, error) {
	rows, err := tx.Query(
		`SELECT `+dialogEventColumns+`
		 FROM dialog_events
		 WHERE user_id = ? AND dialog_id = ? AND status = ?
		 ORDER BY id ASC
		 LIMIT 1`,
		userID, dialogID, DialogEventStatusPending,
	)
	if err != nil {
		return nil, fmt.Errorf("oldest pending dialog event: %w", err)
	}
	defer rows.Close()
	events, err := scanDialogEvents(rows)
	if err != nil || len(events) == 0 {
		return nil, err
	}
	return &events[0], nil
}

// ListPendingMessagesTx returns the dialog's pending messages that were queued before
// any other pending event, in the order the user sent them. Messages queued after a
// pending retry or reminder wait for it, so units run in strict queue order. This is by
// design: such a message is not drained into a running chat turn either, even though it
// then waits for the reminder to finish.
func (r *DialogEventRepo) ListPendingMessagesTx(tx *sql.Tx, userID, dialogID int64, limit int) ([]DialogEvent, error) {
	if limit <= 0 {
		limit = 100
	}
	rows, err := tx.Query(
		`SELECT `+dialogEventColumns+`
		 FROM dialog_events
		 WHERE user_id = ? AND dialog_id = ? AND status = ? AND kind = ?
		   AND id < COALESCE((
		     SELECT MIN(id) FROM dialog_events
		     WHERE user_id = ? AND dialog_id = ? AND status = ? AND kind != ?
		   ), 9223372036854775807)
		 ORDER BY tg_message_id ASC, id ASC
		 LIMIT ?`,
		userID, dialogID, DialogEventStatusPending, DialogEventKindMessage,
		userID, dialogID, DialogEventStatusPending, DialogEventKindMessage,
		limit,
	)
	if err != nil {
		return nil, fmt.Errorf("list pending messages: %w", err)
	}
	defer rows.Close()
	return scanDialogEvents(rows)
}

// MarkAttachedTx marks a pending event as taken by the actor.
func (r *DialogEventRepo) MarkAttachedTx(tx *sql.Tx, id int64) error {
	return setStatusTx(tx, id, DialogEventStatusAttached)
}

// MarkDiscardedTx discards one pending event (e.g. one whose payload can't be read).
func (r *DialogEventRepo) MarkDiscardedTx(tx *sql.Tx, id int64) error {
	return setStatusTx(tx, id, DialogEventStatusDiscarded)
}

func setStatusTx(tx *sql.Tx, id int64, status string) error {
	_, err := tx.Exec(
		`UPDATE dialog_events
		 SET status = ?, updated_at = strftime('%s', 'now')
		 WHERE id = ? AND status = ?`,
		status, id, DialogEventStatusPending,
	)
	if err != nil {
		return fmt.Errorf("set dialog event status: %w", err)
	}
	return nil
}

// DiscardPendingUserRequests discards the dialog's pending messages and retries (what
// /cancel cancels); reminders are kept.
func (r *DialogEventRepo) DiscardPendingUserRequests(ctx context.Context, userID, dialogID int64) error {
	_, err := r.db.ExecContext(
		ctx,
		`UPDATE dialog_events
		 SET status = ?, updated_at = strftime('%s', 'now')
		 WHERE user_id = ? AND dialog_id = ? AND status = ? AND kind IN (?, ?)`,
		DialogEventStatusDiscarded, userID, dialogID, DialogEventStatusPending,
		DialogEventKindMessage, DialogEventKindRetry,
	)
	if err != nil {
		return fmt.Errorf("discard pending dialog events: %w", err)
	}
	return nil
}

// DiscardStaleUserEvents discards pending messages and retries created before cutoff:
// after a long outage they would be answered out of the blue.
func (r *DialogEventRepo) DiscardStaleUserEvents(ctx context.Context, cutoff time.Time) (int64, error) {
	res, err := r.db.ExecContext(
		ctx,
		`UPDATE dialog_events
		 SET status = ?, updated_at = strftime('%s', 'now')
		 WHERE status = ? AND kind IN (?, ?) AND created_at < ?`,
		DialogEventStatusDiscarded, DialogEventStatusPending,
		DialogEventKindMessage, DialogEventKindRetry, cutoff.Unix(),
	)
	if err != nil {
		return 0, fmt.Errorf("discard stale dialog events: %w", err)
	}
	return res.RowsAffected()
}

// ListDialogsWithPending returns every dialog that has at least one pending event.
func (r *DialogEventRepo) ListDialogsWithPending(ctx context.Context) ([]DialogRef, error) {
	rows, err := r.db.QueryContext(
		ctx,
		`SELECT DISTINCT user_id, dialog_id FROM dialog_events WHERE status = ?`,
		DialogEventStatusPending,
	)
	if err != nil {
		return nil, fmt.Errorf("list dialogs with pending events: %w", err)
	}
	defer rows.Close()
	var out []DialogRef
	for rows.Next() {
		var ref DialogRef
		if err := rows.Scan(&ref.UserID, &ref.DialogID); err != nil {
			return nil, fmt.Errorf("scan dialog ref: %w", err)
		}
		out = append(out, ref)
	}
	return out, rows.Err()
}

func scanDialogEvents(rows *sql.Rows) ([]DialogEvent, error) {
	var out []DialogEvent
	for rows.Next() {
		var e DialogEvent
		var payload string
		var tgMsgID sql.NullInt64
		if err := rows.Scan(&e.ID, &e.UserID, &e.DialogID, &e.Kind, &payload, &tgMsgID); err != nil {
			return nil, fmt.Errorf("scan dialog event: %w", err)
		}
		e.Payload = json.RawMessage(payload)
		if tgMsgID.Valid {
			v := tgMsgID.Int64
			e.TgMessageID = &v
		}
		out = append(out, e)
	}
	return out, rows.Err()
}
