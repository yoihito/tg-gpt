package database

import (
	"path/filepath"
	"testing"
)

// TestMigratePendingUserInputsToDialogEvents runs Migrate against a DB that still has
// the old chat-only queue, as an existing deployment does on its first start after the
// upgrade.
func TestMigratePendingUserInputsToDialogEvents(t *testing.T) {
	db, err := NewDB(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.Migrate(); err != nil {
		t.Fatal(err)
	}

	for _, stmt := range []string{
		`CREATE TABLE pending_user_inputs (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			user_id INTEGER NOT NULL,
			dialog_id INTEGER NOT NULL,
			tg_message_id INTEGER NOT NULL,
			payload TEXT NOT NULL,
			status TEXT NOT NULL DEFAULT 'pending' CHECK (status IN ('pending','attached','discarded')),
			attached_trace_id INTEGER,
			created_at INTEGER NOT NULL DEFAULT (strftime('%s', 'now')),
			updated_at INTEGER NOT NULL DEFAULT (strftime('%s', 'now')),
			FOREIGN KEY (user_id) REFERENCES users(id),
			FOREIGN KEY (attached_trace_id) REFERENCES trace_events(id),
			UNIQUE(user_id, dialog_id, tg_message_id)
		)`,
		`INSERT INTO users (id, first_name, chat_id, last_interaction, current_model) VALUES (42, 'Test', 1, 0, 'm')`,
		`INSERT INTO trace_events (id, user_id, dialog_id, turn_index, event_type, payload) VALUES (500, 42, 7, 1, 'user_msg', '{}')`,
		`INSERT INTO pending_user_inputs (user_id, dialog_id, tg_message_id, payload, status, attached_trace_id)
		 VALUES (42, 7, 10, '{"role":"user","content":"answered"}', 'attached', 500)`,
		`INSERT INTO pending_user_inputs (user_id, dialog_id, tg_message_id, payload, status)
		 VALUES (42, 7, 11, '{"role":"user","content":"waiting"}', 'pending')`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}

	if err := db.Migrate(); err != nil {
		t.Fatal(err)
	}

	if has, err := tableExists(db.DB, "pending_user_inputs"); err != nil || has {
		t.Fatalf("expected pending_user_inputs dropped, has=%v err=%v", has, err)
	}

	rows, err := db.Query(`SELECT kind, tg_message_id, status, payload FROM dialog_events ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	type row struct {
		kind, status, payload string
		tg                    int64
	}
	var got []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.kind, &r.tg, &r.status, &r.payload); err != nil {
			t.Fatal(err)
		}
		got = append(got, r)
	}
	rows.Close()
	if len(got) != 2 {
		t.Fatalf("expected 2 migrated rows, got %#v", got)
	}
	if got[0].kind != "message" || got[0].tg != 10 || got[0].status != "attached" {
		t.Fatalf("unexpected attached row: %#v", got[0])
	}
	if got[1].kind != "message" || got[1].tg != 11 || got[1].status != "pending" || got[1].payload != `{"role":"user","content":"waiting"}` {
		t.Fatalf("unexpected pending row: %#v", got[1])
	}

	// /retry deletes the trace event an old queued message was attached to; once the old
	// table (and its foreign key) is gone, nothing blocks that.
	if _, err := db.Exec(`DELETE FROM trace_events WHERE id = 500`); err != nil {
		t.Fatalf("expected deleting the trace event to succeed, got %v", err)
	}

	// The migrated message keeps its at-most-once guarantee.
	if _, err := db.Exec(`INSERT INTO dialog_events (user_id, dialog_id, kind, payload, tg_message_id)
		VALUES (42, 7, 'message', '{}', 10) ON CONFLICT DO NOTHING`); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := db.QueryRow(`SELECT count(*) FROM dialog_events WHERE tg_message_id = 10`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("expected a re-delivered migrated message to be ignored, got %d rows", count)
	}
}

// TestMigrationSurvivesARollbackAndRedeploy covers rolling back to a build that
// recreates pending_user_inputs, then deploying the new build again: the old table can
// then hold a message dialog_events already has, and startup must not fail on it.
func TestMigrationSurvivesARollbackAndRedeploy(t *testing.T) {
	db, err := NewDB(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.Migrate(); err != nil {
		t.Fatal(err)
	}

	for _, stmt := range []string{
		`INSERT INTO users (id, first_name, chat_id, last_interaction, current_model) VALUES (42, 'Test', 1, 0, 'm')`,
		// Already migrated (or queued by the new build) before the rollback.
		`INSERT INTO dialog_events (user_id, dialog_id, kind, payload, tg_message_id, status)
		 VALUES (42, 7, 'message', '{"role":"user","content":"before rollback"}', 10, 'attached')`,
		// What the rolled-back build left behind.
		`CREATE TABLE pending_user_inputs (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			user_id INTEGER NOT NULL,
			dialog_id INTEGER NOT NULL,
			tg_message_id INTEGER NOT NULL,
			payload TEXT NOT NULL,
			status TEXT NOT NULL DEFAULT 'pending',
			attached_trace_id INTEGER,
			created_at INTEGER NOT NULL DEFAULT (strftime('%s', 'now')),
			updated_at INTEGER NOT NULL DEFAULT (strftime('%s', 'now'))
		)`,
		`INSERT INTO pending_user_inputs (user_id, dialog_id, tg_message_id, payload)
		 VALUES (42, 7, 10, '{"role":"user","content":"before rollback"}')`,
		`INSERT INTO pending_user_inputs (user_id, dialog_id, tg_message_id, payload)
		 VALUES (42, 7, 11, '{"role":"user","content":"during rollback"}')`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}

	if err := db.Migrate(); err != nil {
		t.Fatalf("expected the redeploy to start despite the overlap, got %v", err)
	}

	var count int
	if err := db.QueryRow(`SELECT count(*) FROM dialog_events WHERE tg_message_id IN (10, 11)`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 2 {
		t.Fatalf("expected the overlapping row kept once and the new one copied, got %d rows", count)
	}
	if has, err := tableExists(db.DB, "pending_user_inputs"); err != nil || has {
		t.Fatalf("expected pending_user_inputs dropped, has=%v err=%v", has, err)
	}
}
