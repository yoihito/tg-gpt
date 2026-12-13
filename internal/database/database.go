package database

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"

	_ "modernc.org/sqlite"
)

type DB struct {
	*sql.DB
}

func NewDB(dbPath string) (*DB, error) {
	err := os.MkdirAll(filepath.Dir(dbPath), 0755)
	if err != nil {
		return nil, fmt.Errorf("failed to create database directory: %w", err)
	}

	// Pragmas are passed via the DSN (rather than a one-off db.Exec after opening) so
	// the driver applies them to every pooled connection it opens, not just whichever
	// connection happens to run the first Exec. Without this, concurrent writers from
	// different dialogs could hit SQLITE_BUSY on a fresh connection that never got
	// busy_timeout set, instead of waiting on it as intended.
	//
	// _txlock=immediate makes every transaction take the write lock at BEGIN instead
	// of on its first write statement. With the default "deferred" locking, two
	// concurrent transactions that each start with a read (as WithTx callers commonly
	// do) can each establish a read snapshot and then have one of them rejected with
	// SQLITE_BUSY_SNAPSHOT on its first write — a WAL-mode "upgrade" conflict that
	// busy_timeout's retry-on-lock-wait does not cover, since the connection isn't
	// waiting on a lock, its snapshot is simply stale.
	dsn := dbPath + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(ON)&_txlock=immediate"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("failed to open database: %w", err)
	}

	if err = db.Ping(); err != nil {
		return nil, fmt.Errorf("failed to ping database: %w", err)
	}

	return &DB{db}, nil
}

func (db *DB) WithTx(ctx context.Context, fn func(tx *sql.Tx) error) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

func (db *DB) Migrate() error {
	slog.Info("Running database migrations")

	schemaMigrations := []string{
		createUsersTable,
		createTraceEventsTable,
		createDialogJobsTable,
		createPreferenceMemoryTable,
		createFactMemoryTable,
		createFactMemoryFTS,
		createFactMemoryFTSTriggers,
		createEpisodicMemoryTable,
		createEpisodicMemoryFTS,
		createEpisodicMemoryFTSTriggers,
		createRemindersTable,
		createDialogCompactionTable,
	}

	for i, migration := range schemaMigrations {
		if _, err := db.Exec(migration); err != nil {
			return fmt.Errorf("failed to run schema migration %d: %w", i+1, err)
		}
	}

	if err := db.migrateLegacyTables(); err != nil {
		return fmt.Errorf("failed to migrate legacy tables: %w", err)
	}

	if err := db.dropRemindersTimezoneIfExists(); err != nil {
		return fmt.Errorf("failed to drop reminders.timezone column: %w", err)
	}

	if err := db.addReminderActionColumnsIfMissing(); err != nil {
		return fmt.Errorf("failed to add reminder action columns: %w", err)
	}

	if err := db.dropUsersCurrentDialogIdIfExists(); err != nil {
		return fmt.Errorf("failed to drop users.current_dialog_id column: %w", err)
	}

	if err := db.addReminderDialogIDAndHourlyRecurrenceIfMissing(); err != nil {
		return fmt.Errorf("failed to add reminders.dialog_id and hourly recurrence: %w", err)
	}

	if err := db.migrateDialogEventsToDialogJobs(); err != nil {
		return fmt.Errorf("failed to migrate dialog_events: %w", err)
	}

	if err := db.migratePendingUserInputsToDialogJobs(); err != nil {
		return fmt.Errorf("failed to migrate pending_user_inputs: %w", err)
	}

	slog.Info("Database migrations completed successfully")
	return nil
}

// addReminderDialogIDAndHourlyRecurrenceIfMissing adds reminders.dialog_id (so
// scheduled sends can target the thread that created them) and widens the
// recurrence_type CHECK constraint to allow 'hourly'. Both require a table rebuild —
// dialog_id can't just be ADD COLUMN'd with the rest of its history since it needs a
// NOT NULL default, and SQLite has no ALTER TABLE for CHECK constraints — so they're
// bundled into one rebuild, gated on dialog_id's absence like the other additive
// reminders migrations above.
func (db *DB) addReminderDialogIDAndHourlyRecurrenceIfMissing() error {
	has, err := columnExists(db.DB, "reminders", "dialog_id")
	if err != nil {
		return err
	}
	if has {
		return nil
	}
	slog.Info("Rebuilding reminders table: adding dialog_id, widening recurrence_type to allow 'hourly'")

	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	for _, stmt := range []string{
		`CREATE TABLE reminders_new (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			user_id INTEGER NOT NULL,
			dialog_id INTEGER NOT NULL DEFAULT 0,
			message TEXT NOT NULL,
			remind_at INTEGER NOT NULL,
			created_at INTEGER DEFAULT (strftime('%s', 'now')),
			updated_at INTEGER DEFAULT (strftime('%s', 'now')),
			is_fired BOOLEAN DEFAULT false,
			is_cancelled BOOLEAN DEFAULT false,
			is_processing BOOLEAN DEFAULT false,
			is_recurring BOOLEAN DEFAULT false,
			recurrence_type TEXT CHECK (recurrence_type IN ('hourly', 'daily', 'weekly', 'monthly', NULL)),
			recurrence_interval INTEGER DEFAULT 1,
			recurrence_end_at INTEGER,
			last_fired_at INTEGER,
			processing_started_at INTEGER,
			action_type TEXT NOT NULL DEFAULT 'notify',
			action_prompt TEXT,
			FOREIGN KEY (user_id) REFERENCES users(id)
		)`,
		`INSERT INTO reminders_new (
			id, user_id, dialog_id, message, remind_at, created_at, updated_at,
			is_fired, is_cancelled, is_processing, is_recurring,
			recurrence_type, recurrence_interval, recurrence_end_at,
			last_fired_at, processing_started_at, action_type, action_prompt
		)
		SELECT
			id, user_id, 0, message, remind_at, created_at, updated_at,
			is_fired, is_cancelled, is_processing, is_recurring,
			recurrence_type, recurrence_interval, recurrence_end_at,
			last_fired_at, processing_started_at, action_type, action_prompt
		FROM reminders`,
		`DROP TABLE reminders`,
		`ALTER TABLE reminders_new RENAME TO reminders`,
		`CREATE INDEX IF NOT EXISTS idx_reminders_active ON reminders(remind_at, is_fired, is_cancelled)
		 WHERE is_fired = false AND is_cancelled = false`,
		`CREATE INDEX IF NOT EXISTS idx_reminders_user ON reminders(user_id, is_cancelled)`,
	} {
		if _, err := tx.Exec(stmt); err != nil {
			return fmt.Errorf("rebuild reminders table: %w", err)
		}
	}
	return tx.Commit()
}

func (db *DB) addReminderActionColumnsIfMissing() error {
	columns := []struct {
		name string
		sql  string
	}{
		{"is_processing", `ALTER TABLE reminders ADD COLUMN is_processing BOOLEAN DEFAULT false`},
		{"processing_started_at", `ALTER TABLE reminders ADD COLUMN processing_started_at INTEGER`},
		{"action_type", `ALTER TABLE reminders ADD COLUMN action_type TEXT NOT NULL DEFAULT 'notify'`},
		{"action_prompt", `ALTER TABLE reminders ADD COLUMN action_prompt TEXT`},
	}
	for _, column := range columns {
		has, err := columnExists(db.DB, "reminders", column.name)
		if err != nil {
			return err
		}
		if has {
			continue
		}
		slog.Info("Adding reminders column", "column", column.name)
		if _, err := db.Exec(column.sql); err != nil {
			return err
		}
	}
	return nil
}

func (db *DB) dropRemindersTimezoneIfExists() error {
	has, err := columnExists(db.DB, "reminders", "timezone")
	if err != nil {
		return err
	}
	if !has {
		return nil
	}
	slog.Info("Dropping reminders.timezone column (moved to preferences)")
	_, err = db.Exec(`ALTER TABLE reminders DROP COLUMN timezone`)
	return err
}

func (db *DB) dropUsersCurrentDialogIdIfExists() error {
	has, err := columnExists(db.DB, "users", "current_dialog_id")
	if err != nil {
		return err
	}
	if !has {
		return nil
	}
	slog.Info("Dropping users.current_dialog_id column (dialog identity now comes from Telegram message threads)")
	_, err = db.Exec(`ALTER TABLE users DROP COLUMN current_dialog_id`)
	return err
}

func columnExists(db *sql.DB, table, column string) (bool, error) {
	rows, err := db.Query(`PRAGMA table_info(` + table + `)`)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var cid int
		var name, ctype string
		var notNull, pk int
		var dfltValue sql.NullString
		if err := rows.Scan(&cid, &name, &ctype, &notNull, &dfltValue, &pk); err != nil {
			return false, err
		}
		if name == column {
			return true, nil
		}
	}
	return false, rows.Err()
}

func (db *DB) migrateLegacyTables() error {
	if exists, err := tableExists(db.DB, "interactions"); err != nil {
		return err
	} else if exists {
		slog.Info("Migrating legacy interactions/messages → trace_events")
		if err := db.migrateInteractionsToTraceEvents(); err != nil {
			return err
		}
	}

	if exists, err := tableExists(db.DB, "memories"); err != nil {
		return err
	} else if exists {
		slog.Info("Migrating legacy memories → preference_memory")
		if err := db.migrateMemoriesToPreferences(); err != nil {
			return err
		}
	}

	return nil
}

func (db *DB) migrateInteractionsToTraceEvents() error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	// Each interaction becomes two trace events: user_msg then model_msg.
	// turn_index is monotonic per (user_id, dialog_id), ordered by original created_at.
	migrateSQL := `
		INSERT INTO trace_events (user_id, dialog_id, turn_index, event_type, payload, tg_message_id, created_at)
		SELECT
			i.author_id,
			i.dialog_id,
			(ROW_NUMBER() OVER (PARTITION BY i.author_id, i.dialog_id ORDER BY i.created_at, i.id) - 1) * 2 + offset_role.idx,
			offset_role.role,
			json_object(
				'content', COALESCE(m.content, ''),
				'multi_content', CASE WHEN m.multi_content IS NULL THEN NULL ELSE json(m.multi_content) END
			),
			CASE offset_role.role
				WHEN 'user_msg'  THEN i.tg_user_message_id
				WHEN 'model_msg' THEN i.tg_assistant_message_id
			END,
			i.created_at
		FROM interactions i
		JOIN messages m ON m.interaction_id = i.id
		JOIN (
			SELECT 'user' AS db_role, 'user_msg' AS role, 0 AS idx
			UNION ALL
			SELECT 'assistant', 'model_msg', 1
		) offset_role ON offset_role.db_role = m.role
	`
	if _, err := tx.Exec(migrateSQL); err != nil {
		return fmt.Errorf("copy interactions: %w", err)
	}

	for _, q := range []string{
		"DROP TABLE messages",
		"DROP TABLE interactions",
	} {
		if _, err := tx.Exec(q); err != nil {
			return fmt.Errorf("%s: %w", q, err)
		}
	}

	return tx.Commit()
}

func (db *DB) migrateMemoriesToPreferences() error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if _, err := tx.Exec(`
		INSERT INTO preference_memory (user_id, pref_key, pref_value, source, created_at, updated_at)
		SELECT user_id, memory_key, memory_value, 'explicit', created_at, updated_at FROM memories
	`); err != nil {
		return fmt.Errorf("copy memories: %w", err)
	}

	if _, err := tx.Exec("DROP TABLE memories"); err != nil {
		return fmt.Errorf("drop memories: %w", err)
	}

	return tx.Commit()
}

func tableExists(db *sql.DB, name string) (bool, error) {
	var count int
	err := db.QueryRow(
		"SELECT count(*) FROM sqlite_master WHERE type='table' AND name=?",
		name,
	).Scan(&count)
	if err != nil {
		return false, err
	}
	return count > 0, nil
}

const createUsersTable = `
CREATE TABLE IF NOT EXISTS users (
	id INTEGER PRIMARY KEY,
	first_name TEXT NOT NULL,
	last_name TEXT,
	username TEXT,
	chat_id INTEGER NOT NULL,
	transcribed_seconds INTEGER DEFAULT 0,
	number_of_input_tokens INTEGER DEFAULT 0,
	number_of_output_tokens INTEGER DEFAULT 0,
	last_interaction INTEGER NOT NULL,
	active BOOLEAN DEFAULT true,
	current_model TEXT NOT NULL,
	created_at INTEGER DEFAULT (strftime('%s', 'now')),
	updated_at INTEGER DEFAULT (strftime('%s', 'now'))
);`

const createTraceEventsTable = `
CREATE TABLE IF NOT EXISTS trace_events (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	user_id INTEGER NOT NULL,
	dialog_id INTEGER NOT NULL,
	turn_index INTEGER NOT NULL,
	event_type TEXT NOT NULL CHECK (event_type IN ('user_msg','model_msg','tool_call','tool_result')),
	payload TEXT NOT NULL,
	tg_message_id INTEGER,
	model TEXT,
	created_at INTEGER NOT NULL DEFAULT (strftime('%s', 'now')),
	FOREIGN KEY (user_id) REFERENCES users(id)
);
CREATE INDEX IF NOT EXISTS idx_trace_user_dialog ON trace_events(user_id, dialog_id, turn_index);
CREATE INDEX IF NOT EXISTS idx_trace_user_created ON trace_events(user_id, created_at);
CREATE UNIQUE INDEX IF NOT EXISTS idx_trace_turn_unique ON trace_events(user_id, dialog_id, turn_index);
`

// dialog_jobs is each dialog's work queue: chat messages, reminder firings and
// /retry requests, processed in order by the dialog's worker (see DialogQueue).
// A Telegram message (or /retry command) is queued at most once, so an update Telegram
// delivers twice isn't handled twice. Reminder events have no message ID; a duplicate
// reminder event is harmless, because the firer skips an occurrence that is no longer
// claimed and due. Rows don't reference trace_events: /retry and failed scheduled runs delete trace
// events, and a foreign key from here would block that.
const createDialogJobsTable = `
CREATE TABLE IF NOT EXISTS dialog_jobs (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	user_id INTEGER NOT NULL,
	dialog_id INTEGER NOT NULL,
	kind TEXT NOT NULL CHECK (kind IN ('message','reminder','retry')),
	payload TEXT NOT NULL,
	tg_message_id INTEGER,
	status TEXT NOT NULL DEFAULT 'pending' CHECK (status IN ('pending','claimed','discarded')),
	created_at INTEGER NOT NULL DEFAULT (strftime('%s', 'now')),
	updated_at INTEGER NOT NULL DEFAULT (strftime('%s', 'now')),
	FOREIGN KEY (user_id) REFERENCES users(id)
);
CREATE INDEX IF NOT EXISTS idx_dialog_jobs_pending
	ON dialog_jobs(user_id, dialog_id, status, id);
CREATE UNIQUE INDEX IF NOT EXISTS idx_dialog_jobs_tg_message
	ON dialog_jobs(user_id, dialog_id, tg_message_id);
`

// claimedStatusSQL maps the queue status the previous tables used for a taken row
// ('attached') to the one dialog_jobs uses.
const claimedStatusSQL = `CASE status WHEN 'attached' THEN 'claimed' ELSE status END`

// migrateDialogEventsToDialogJobs moves the queue from its previous table, dialog_events,
// into dialog_jobs and drops the old table (and with it its indexes). It copies rather
// than renames because the status value changes ('attached' becomes 'claimed') and
// SQLite can't alter a CHECK constraint. The same copy handles a rollback to a build
// that recreated dialog_events followed by a redeploy: rows keep their original order,
// and Telegram messages already in dialog_jobs are skipped. Row ids aren't kept; nothing
// refers to them.
func (db *DB) migrateDialogEventsToDialogJobs() error {
	has, err := tableExists(db.DB, "dialog_events")
	if err != nil || !has {
		return err
	}
	slog.Info("Migrating dialog_events into dialog_jobs")

	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if _, err := tx.Exec(`
		INSERT OR IGNORE INTO dialog_jobs (user_id, dialog_id, kind, payload, tg_message_id, status, created_at, updated_at)
		SELECT user_id, dialog_id, kind, payload, tg_message_id, ` + claimedStatusSQL + `, created_at, updated_at
		FROM dialog_events
		ORDER BY id`); err != nil {
		return fmt.Errorf("copy dialog_events: %w", err)
	}
	if _, err := tx.Exec(`DROP TABLE dialog_events`); err != nil {
		return fmt.Errorf("drop dialog_events: %w", err)
	}
	return tx.Commit()
}

// migratePendingUserInputsToDialogJobs moves rows from the old chat-only queue into
// dialog_jobs as message events and drops the old table. Rows already in
// dialog_jobs are skipped: after a rollback to a build that still uses the old table
// and a redeploy, both tables can hold the same Telegram message.
func (db *DB) migratePendingUserInputsToDialogJobs() error {
	has, err := tableExists(db.DB, "pending_user_inputs")
	if err != nil {
		return err
	}
	if !has {
		return nil
	}
	slog.Info("Migrating pending_user_inputs into dialog_jobs")

	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if _, err := tx.Exec(`
		INSERT OR IGNORE INTO dialog_jobs (user_id, dialog_id, kind, payload, tg_message_id, status, created_at, updated_at)
		SELECT user_id, dialog_id, 'message', payload, tg_message_id, ` + claimedStatusSQL + `, created_at, updated_at
		FROM pending_user_inputs
		ORDER BY id`); err != nil {
		return fmt.Errorf("copy pending_user_inputs: %w", err)
	}
	if _, err := tx.Exec(`DROP TABLE pending_user_inputs`); err != nil {
		return fmt.Errorf("drop pending_user_inputs: %w", err)
	}
	return tx.Commit()
}

const createPreferenceMemoryTable = `
CREATE TABLE IF NOT EXISTS preference_memory (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	user_id INTEGER NOT NULL,
	pref_key TEXT NOT NULL,
	pref_value TEXT NOT NULL,
	source TEXT NOT NULL DEFAULT 'explicit' CHECK (source IN ('explicit','inferred')),
	source_trace_id INTEGER,
	created_at INTEGER NOT NULL DEFAULT (strftime('%s', 'now')),
	updated_at INTEGER NOT NULL DEFAULT (strftime('%s', 'now')),
	UNIQUE(user_id, pref_key),
	FOREIGN KEY (user_id) REFERENCES users(id),
	FOREIGN KEY (source_trace_id) REFERENCES trace_events(id) ON DELETE SET NULL
);`

const createFactMemoryTable = `
CREATE TABLE IF NOT EXISTS fact_memory (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	user_id INTEGER NOT NULL,
	subject TEXT NOT NULL,
	content TEXT NOT NULL,
	content_hash TEXT NOT NULL,
	confidence REAL NOT NULL,
	status TEXT NOT NULL CHECK (status IN ('active','superseded','revoked')),
	supersedes_id INTEGER,
	source_trace_id INTEGER NOT NULL,
	embedding BLOB NOT NULL,
	embedding_model TEXT NOT NULL,
	created_at INTEGER NOT NULL DEFAULT (strftime('%s', 'now')),
	UNIQUE(user_id, content_hash),
	FOREIGN KEY (user_id) REFERENCES users(id),
	FOREIGN KEY (supersedes_id) REFERENCES fact_memory(id),
	FOREIGN KEY (source_trace_id) REFERENCES trace_events(id)
);
CREATE INDEX IF NOT EXISTS idx_fact_user_status ON fact_memory(user_id, status);
CREATE INDEX IF NOT EXISTS idx_fact_user_subject ON fact_memory(user_id, subject);
`

const createFactMemoryFTS = `
CREATE VIRTUAL TABLE IF NOT EXISTS fact_memory_fts USING fts5(
	content,
	subject,
	content='fact_memory',
	content_rowid='id'
);`

const createFactMemoryFTSTriggers = `
CREATE TRIGGER IF NOT EXISTS fact_memory_ai AFTER INSERT ON fact_memory BEGIN
	INSERT INTO fact_memory_fts(rowid, content, subject) VALUES (new.id, new.content, new.subject);
END;
CREATE TRIGGER IF NOT EXISTS fact_memory_ad AFTER DELETE ON fact_memory BEGIN
	INSERT INTO fact_memory_fts(fact_memory_fts, rowid, content, subject) VALUES('delete', old.id, old.content, old.subject);
END;
CREATE TRIGGER IF NOT EXISTS fact_memory_au AFTER UPDATE ON fact_memory BEGIN
	INSERT INTO fact_memory_fts(fact_memory_fts, rowid, content, subject) VALUES('delete', old.id, old.content, old.subject);
	INSERT INTO fact_memory_fts(rowid, content, subject) VALUES (new.id, new.content, new.subject);
END;
`

const createEpisodicMemoryTable = `
CREATE TABLE IF NOT EXISTS episodic_memory (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	user_id INTEGER NOT NULL,
	dialog_id INTEGER NOT NULL,
	summary TEXT NOT NULL,
	started_at INTEGER NOT NULL,
	ended_at INTEGER NOT NULL,
	turn_count INTEGER NOT NULL,
	embedding BLOB NOT NULL,
	embedding_model TEXT NOT NULL,
	created_at INTEGER NOT NULL DEFAULT (strftime('%s', 'now')),
	UNIQUE(user_id, dialog_id),
	FOREIGN KEY (user_id) REFERENCES users(id)
);
CREATE INDEX IF NOT EXISTS idx_episode_user ON episodic_memory(user_id);
`

const createEpisodicMemoryFTS = `
CREATE VIRTUAL TABLE IF NOT EXISTS episodic_memory_fts USING fts5(
	summary,
	content='episodic_memory',
	content_rowid='id'
);`

const createEpisodicMemoryFTSTriggers = `
CREATE TRIGGER IF NOT EXISTS episodic_memory_ai AFTER INSERT ON episodic_memory BEGIN
	INSERT INTO episodic_memory_fts(rowid, summary) VALUES (new.id, new.summary);
END;
CREATE TRIGGER IF NOT EXISTS episodic_memory_ad AFTER DELETE ON episodic_memory BEGIN
	INSERT INTO episodic_memory_fts(episodic_memory_fts, rowid, summary) VALUES('delete', old.id, old.summary);
END;
CREATE TRIGGER IF NOT EXISTS episodic_memory_au AFTER UPDATE ON episodic_memory BEGIN
	INSERT INTO episodic_memory_fts(episodic_memory_fts, rowid, summary) VALUES('delete', old.id, old.summary);
	INSERT INTO episodic_memory_fts(rowid, summary) VALUES (new.id, new.summary);
END;
`

const createRemindersTable = `
CREATE TABLE IF NOT EXISTS reminders (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	user_id INTEGER NOT NULL,
	dialog_id INTEGER NOT NULL DEFAULT 0,
	message TEXT NOT NULL,
	remind_at INTEGER NOT NULL,
	created_at INTEGER DEFAULT (strftime('%s', 'now')),
	updated_at INTEGER DEFAULT (strftime('%s', 'now')),
	is_fired BOOLEAN DEFAULT false,
	is_cancelled BOOLEAN DEFAULT false,
	is_processing BOOLEAN DEFAULT false,
	is_recurring BOOLEAN DEFAULT false,
	recurrence_type TEXT CHECK (recurrence_type IN ('hourly', 'daily', 'weekly', 'monthly', NULL)),
	recurrence_interval INTEGER DEFAULT 1,
	recurrence_end_at INTEGER,
	last_fired_at INTEGER,
	processing_started_at INTEGER,
	action_type TEXT NOT NULL DEFAULT 'notify',
	action_prompt TEXT,
	FOREIGN KEY (user_id) REFERENCES users(id)
);

CREATE INDEX IF NOT EXISTS idx_reminders_active ON reminders(remind_at, is_fired, is_cancelled)
WHERE is_fired = false AND is_cancelled = false;

CREATE INDEX IF NOT EXISTS idx_reminders_user ON reminders(user_id, is_cancelled);
`

const createDialogCompactionTable = `
CREATE TABLE IF NOT EXISTS dialog_compaction (
	user_id INTEGER NOT NULL,
	dialog_id INTEGER NOT NULL,
	window_start_turn_index INTEGER NOT NULL DEFAULT 0,
	rolling_summary TEXT NOT NULL DEFAULT '',
	updated_at INTEGER DEFAULT (strftime('%s', 'now')),
	PRIMARY KEY (user_id, dialog_id)
);
`
