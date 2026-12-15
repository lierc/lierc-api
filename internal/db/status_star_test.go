package db_test

import (
	"testing"

	"github.com/lierc/lierc-api/internal/db"
	"github.com/lierc/lierc-api/internal/testenv"
)

// 0014 renames every status window from "status" to "*", keeping its id
// (and so its messages and seen marker); other conversations are left alone.
func TestMigration14StatusIsStar(t *testing.T) {
	d := testenv.EmptyPostgres(t)
	if err := d.Migrate(ctx, db.MigrateOptions{FS: migrationsUpTo(t, 13)}); err != nil {
		t.Fatal(err)
	}
	testenv.EnsureConnection(t, d, "c1", "u1")
	testenv.EnsureConnection(t, d, "c2", "u1")
	exec(t, d, `INSERT INTO channels (connection_id, channel) VALUES ('c1', 'status'), ('c2', 'status'), ('c1', '#a'), ('c1', '*status')`)
	before := one[int](t, d, `SELECT id FROM channels WHERE connection_id = 'c1' AND channel = 'status'`)

	if err := d.Migrate(ctx, db.MigrateOptions{}); err != nil {
		t.Fatal(err)
	}
	if n := one[int](t, d, `SELECT count(*) FROM channels WHERE channel = 'status'`); n != 0 {
		t.Errorf("%d status rows left", n)
	}
	if n := one[int](t, d, `SELECT count(*) FROM channels WHERE channel = '*'`); n != 2 {
		t.Errorf("%d * rows, want 2", n)
	}
	if id := one[int](t, d, `SELECT id FROM channels WHERE connection_id = 'c1' AND channel = '*'`); id != before {
		t.Errorf("c1's status window is row %d, was %d", id, before)
	}
	if n := one[int](t, d, `SELECT count(*) FROM channels WHERE channel IN ('#a', '*status')`); n != 2 {
		t.Errorf("other conversations changed: %d", n)
	}
}
