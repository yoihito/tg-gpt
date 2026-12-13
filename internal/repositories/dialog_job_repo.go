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

// Kinds of job a dialog's worker runs. Messages coalesce into one chat turn;
// every other kind is processed on its own.
const (
	JobKindMessage  = "message"
	JobKindReminder = "reminder"
	JobKindRetry    = "retry"
)

const (
	JobStatusPending   = "pending"
	JobStatusClaimed   = "claimed"
	JobStatusDiscarded = "discarded"
)

// DialogJobRepo is the per-dialog work queue: chat messages, reminder firings and
// /retry requests waiting for (or already claimed by) the dialog's worker.
type DialogJobRepo struct {
	db *database.DB
}

func NewDialogJobRepo(db *database.DB) *DialogJobRepo {
	return &DialogJobRepo{db: db}
}

type DialogJob struct {
	ID          int64
	UserID      int64
	DialogID    int64
	Kind        string
	Payload     json.RawMessage
	TgMessageID *int64
}

// Message decodes the payload of a message event.
func (e DialogJob) Message() (llm.Message, error) {
	var msg llm.Message
	if err := json.Unmarshal(e.Payload, &msg); err != nil {
		return llm.Message{}, fmt.Errorf("parse message event %d: %w", e.ID, err)
	}
	return msg, nil
}

type NewDialogJob struct {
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
func (r *DialogJobRepo) Insert(ctx context.Context, in NewDialogJob) (inserted bool, err error) {
	payload, err := json.Marshal(in.Payload)
	if err != nil {
		return false, fmt.Errorf("marshal dialog job payload: %w", err)
	}
	var tgMsgID any
	if in.TgMessageID != 0 {
		tgMsgID = in.TgMessageID
	}
	res, err := r.db.ExecContext(
		ctx,
		`INSERT INTO dialog_jobs (user_id, dialog_id, kind, payload, tg_message_id)
		 VALUES (?, ?, ?, ?, ?)
		 ON CONFLICT DO NOTHING`,
		in.UserID, in.DialogID, in.Kind, string(payload), tgMsgID,
	)
	if err != nil {
		return false, fmt.Errorf("insert dialog job: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("insert dialog job: %w", err)
	}
	return affected > 0, nil
}

const dialogJobColumns = `id, user_id, dialog_id, kind, payload, tg_message_id`

// OldestPendingTx returns the dialog's oldest pending job, or nil if there is none.
func (r *DialogJobRepo) OldestPendingTx(tx *sql.Tx, userID, dialogID int64) (*DialogJob, error) {
	rows, err := tx.Query(
		`SELECT `+dialogJobColumns+`
		 FROM dialog_jobs
		 WHERE user_id = ? AND dialog_id = ? AND status = ?
		 ORDER BY id ASC
		 LIMIT 1`,
		userID, dialogID, JobStatusPending,
	)
	if err != nil {
		return nil, fmt.Errorf("oldest pending dialog job: %w", err)
	}
	defer rows.Close()
	events, err := scanDialogJobs(rows)
	if err != nil || len(events) == 0 {
		return nil, err
	}
	return &events[0], nil
}

// ListPendingMessagesTx returns the dialog's pending messages that were queued before
// any other pending job, in the order the user sent them. Messages queued after a
// pending retry or reminder wait for it, so jobs run in strict queue order. This is by
// design: such a message is not drained into a running chat turn either, even though it
// then waits for the reminder to finish.
func (r *DialogJobRepo) ListPendingMessagesTx(tx *sql.Tx, userID, dialogID int64, limit int) ([]DialogJob, error) {
	if limit <= 0 {
		limit = 100
	}
	rows, err := tx.Query(
		`SELECT `+dialogJobColumns+`
		 FROM dialog_jobs
		 WHERE user_id = ? AND dialog_id = ? AND status = ? AND kind = ?
		   AND id < COALESCE((
		     SELECT MIN(id) FROM dialog_jobs
		     WHERE user_id = ? AND dialog_id = ? AND status = ? AND kind != ?
		   ), 9223372036854775807)
		 ORDER BY tg_message_id ASC, id ASC
		 LIMIT ?`,
		userID, dialogID, JobStatusPending, JobKindMessage,
		userID, dialogID, JobStatusPending, JobKindMessage,
		limit,
	)
	if err != nil {
		return nil, fmt.Errorf("list pending messages: %w", err)
	}
	defer rows.Close()
	return scanDialogJobs(rows)
}

// MarkClaimedTx marks a pending job as claimed by the dialog worker.
func (r *DialogJobRepo) MarkClaimedTx(tx *sql.Tx, id int64) error {
	return setStatusTx(tx, id, JobStatusClaimed)
}

// MarkDiscardedTx discards one pending job (e.g. one whose payload can't be read).
func (r *DialogJobRepo) MarkDiscardedTx(tx *sql.Tx, id int64) error {
	return setStatusTx(tx, id, JobStatusDiscarded)
}

func setStatusTx(tx *sql.Tx, id int64, status string) error {
	_, err := tx.Exec(
		`UPDATE dialog_jobs
		 SET status = ?, updated_at = strftime('%s', 'now')
		 WHERE id = ? AND status = ?`,
		status, id, JobStatusPending,
	)
	if err != nil {
		return fmt.Errorf("set dialog job status: %w", err)
	}
	return nil
}

// DiscardPendingUserJobs discards the dialog's pending messages and retries (what
// /cancel cancels); reminders are kept.
func (r *DialogJobRepo) DiscardPendingUserJobs(ctx context.Context, userID, dialogID int64) error {
	_, err := r.db.ExecContext(
		ctx,
		`UPDATE dialog_jobs
		 SET status = ?, updated_at = strftime('%s', 'now')
		 WHERE user_id = ? AND dialog_id = ? AND status = ? AND kind IN (?, ?)`,
		JobStatusDiscarded, userID, dialogID, JobStatusPending,
		JobKindMessage, JobKindRetry,
	)
	if err != nil {
		return fmt.Errorf("discard pending dialog jobs: %w", err)
	}
	return nil
}

// DiscardStaleUserJobs discards pending messages and retries created before cutoff:
// after a long outage they would be answered out of the blue.
func (r *DialogJobRepo) DiscardStaleUserJobs(ctx context.Context, cutoff time.Time) (int64, error) {
	res, err := r.db.ExecContext(
		ctx,
		`UPDATE dialog_jobs
		 SET status = ?, updated_at = strftime('%s', 'now')
		 WHERE status = ? AND kind IN (?, ?) AND created_at < ?`,
		JobStatusDiscarded, JobStatusPending,
		JobKindMessage, JobKindRetry, cutoff.Unix(),
	)
	if err != nil {
		return 0, fmt.Errorf("discard stale dialog jobs: %w", err)
	}
	return res.RowsAffected()
}

// ListDialogsWithPending returns every dialog that has at least one pending job.
func (r *DialogJobRepo) ListDialogsWithPending(ctx context.Context) ([]DialogRef, error) {
	rows, err := r.db.QueryContext(
		ctx,
		`SELECT DISTINCT user_id, dialog_id FROM dialog_jobs WHERE status = ?`,
		JobStatusPending,
	)
	if err != nil {
		return nil, fmt.Errorf("list dialogs with pending jobs: %w", err)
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

func scanDialogJobs(rows *sql.Rows) ([]DialogJob, error) {
	var out []DialogJob
	for rows.Next() {
		var e DialogJob
		var payload string
		var tgMsgID sql.NullInt64
		if err := rows.Scan(&e.ID, &e.UserID, &e.DialogID, &e.Kind, &payload, &tgMsgID); err != nil {
			return nil, fmt.Errorf("scan dialog job: %w", err)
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
