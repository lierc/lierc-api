package db_test

import (
	"testing"

	"github.com/lierc/lierc-api/internal/testenv"
)

// 0012 adds the indexes channel searches over any date range use once the
// archive is back in logs, and btree_gin for the text one. The definitions
// are as Postgres prints them (pg_indexes.indexdef).
func TestLogsSearchIndexes(t *testing.T) {
	d := testenv.Postgres(t)
	for name, want := range map[string]string{
		"logs_channel_id_time_idx":      `CREATE INDEX logs_channel_id_time_idx ON public.logs USING btree (channel_id, "time")`,
		"logs_channel_id_sender_id_idx": `CREATE INDEX logs_channel_id_sender_id_idx ON public.logs USING btree (channel_id, (((message -> 'Prefix'::text) ->> 'Name'::text)), id)`,
		"logs_channel_id_text_idx":      `CREATE INDEX logs_channel_id_text_idx ON public.logs USING gin (channel_id, to_tsvector('english'::regconfig, ((message -> 'Params'::text) -> 1)))`,
	} {
		got := one[string](t, d, `SELECT indexdef FROM pg_indexes WHERE schemaname = 'public' AND tablename = 'logs' AND indexname = $1`, name)
		if got != want {
			t.Errorf("%s:\n got  %s\n want %s", name, got, want)
		}
	}
	if n := one[int](t, d, `SELECT count(*) FROM pg_extension WHERE extname = 'btree_gin'`); n != 1 {
		t.Error("btree_gin isn't created")
	}
}
