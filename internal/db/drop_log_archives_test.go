package db_test

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/lierc/lierc-api/internal/db"
	"github.com/lierc/lierc-api/internal/testenv"
)

// 0013 refuses while log_archives has a row (lctl unarchive hasn't moved
// everything back), changing nothing; once it's empty, it drops
// log_archives and the global text index (the channel text index of 0012
// replaces it).
func TestMigration13DropsLogArchives(t *testing.T) {
	d := testenv.EmptyPostgres(t)
	if err := d.Migrate(ctx, db.MigrateOptions{FS: migrationsUpTo(t, 12)}); err != nil {
		t.Fatal(err)
	}
	testenv.EnsureConnection(t, d, "c1", "u1")
	exec(t, d, `INSERT INTO channels (connection_id, channel) VALUES ('c1', '#a')`)
	exec(t, d, `INSERT INTO log_archives (channel_id, first_id, last_id, min_time, max_time, count, messages)
		VALUES ((SELECT id FROM channels WHERE channel = '#a'), 1, 1, now(), now(), 1, '[]')`)
	before := recorded(t, d)

	err := d.Migrate(ctx, db.MigrateOptions{})
	if err == nil || !strings.Contains(err.Error(), "log_archives is not empty: run lctl unarchive --move first") {
		t.Fatalf("migrating with an archive block: %v, want the not-empty error", err)
	}
	if !tableExists(t, d, "log_archives") || one[int](t, d, `SELECT count(*) FROM log_archives`) != 1 {
		t.Error("log_archives or its row is gone after the refusal")
	}
	if !indexExists(t, d, "logs_message_text") {
		t.Error("logs_message_text is gone after the refusal")
	}
	if got := recorded(t, d); !sameApplied(got, before...) {
		t.Errorf("recorded %v after the refusal, want %v", got, before)
	}

	exec(t, d, `DELETE FROM log_archives`)
	if err := d.Migrate(ctx, db.MigrateOptions{}); err != nil {
		t.Fatal(err)
	}
	if tableExists(t, d, "log_archives") {
		t.Error("log_archives is still there")
	}
	if indexExists(t, d, "logs_message_text") {
		t.Error("logs_message_text is still there")
	}
	for _, idx := range []string{"logs_channel_id_id_idx", "logs_channel_id_time_idx", "logs_channel_id_sender_id_idx", "logs_channel_id_text_idx"} {
		if !indexExists(t, d, idx) {
			t.Errorf("index %s is gone", idx)
		}
	}
}

// 0013 takes its lock on log_archives before it checks the table is empty,
// so an insert committing between the check and the DROP can't be dropped
// unseen. Seen from outside: with the table holding a row, a session that
// only reads it (ACCESS SHARE, which doesn't block the check but does
// block the lock) makes the migration wait for the lock and time out;
// without the lock up front it would have reached the check at once and
// refused with the not-empty error.
func TestMigration13LocksBeforeTheCheck(t *testing.T) {
	d := testenv.EmptyPostgres(t)
	if err := d.Migrate(ctx, db.MigrateOptions{FS: migrationsUpTo(t, 12)}); err != nil {
		t.Fatal(err)
	}
	testenv.EnsureConnection(t, d, "c1", "u1")
	exec(t, d, `INSERT INTO channels (connection_id, channel) VALUES ('c1', '#a')`)
	exec(t, d, `INSERT INTO log_archives (channel_id, first_id, last_id, min_time, max_time, count, messages)
		VALUES ((SELECT id FROM channels WHERE channel = '#a'), 1, 1, now(), now(), 1, '[]')`)

	c, err := pgx.ConnectConfig(ctx, d.Pool.Config().ConnConfig)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close(ctx)
	tx, err := c.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `SELECT count(*) FROM log_archives`); err != nil {
		t.Fatal(err)
	}

	err = d.Migrate(ctx, db.MigrateOptions{LockTimeout: 100 * time.Millisecond, Wait: 500 * time.Millisecond})
	var pgErr *pgconn.PgError
	if err == nil || !errors.As(err, &pgErr) || pgErr.Code != "55P03" {
		t.Fatalf("migrating while log_archives is read-locked: %v, want a lock timeout", err)
	}
}
