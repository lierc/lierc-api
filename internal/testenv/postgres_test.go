package testenv

import (
	"context"
	"testing"
)

// The template database is built by the migrations.
func TestTemplateIsMigrated(t *testing.T) {
	d := Postgres(t)
	ctx := context.Background()
	var versions []int
	rows, err := d.Pool.Query(ctx, "SELECT version FROM schema_migrations ORDER BY version")
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var v int
		if err := rows.Scan(&v); err != nil {
			t.Fatal(err)
		}
		versions = append(versions, v)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if len(versions) == 0 || versions[0] != 1 {
		t.Errorf("schema_migrations versions = %v, want them to start at 1", versions)
	}
}
