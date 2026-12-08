package db_test

import (
	"context"
	"reflect"
	"sort"
	"testing"
	"time"

	"github.com/lierc/lierc-api/internal/db"
	"github.com/lierc/lierc-api/internal/testenv"
)

func TestStatusCandidatesAndPruneStatusBatch(t *testing.T) {
	d := testenv.Postgres(t)
	ctx := context.Background()
	a := testenv.AddUser(t, d, "alice")
	testenv.AddConnection(t, d, "c1", a, "{}")
	for i := int64(1); i <= 6; i++ {
		msgRow(t, d, i, "c1", a, "#a", "x", false, false, "2020-01-01")
	}
	for i := int64(7); i <= 9; i++ {
		msgRow(t, d, i, "c1", a, "status", "x", false, false, "2020-01-01")
	}

	got, err := d.StatusCandidates(ctx, 2, nil)
	if err != nil {
		t.Fatal(err)
	}
	if want := []db.StatusWindow{{Connection: "c1", Channel: "status"}}; !reflect.DeepEqual(got, want) {
		t.Errorf("StatusCandidates = %v, want %v", got, want)
	}
	if got, err = d.StatusCandidates(ctx, 2, []string{"nope"}); err != nil || len(got) != 0 {
		t.Errorf("StatusCandidates(nope) = %v, %v", got, err)
	}

	b, ok, err := d.PruneStatusBatch(ctx, "c1", "status", 1, 5)
	if err != nil || !ok || b.FirstID != 7 || b.LastID != 8 || b.Count != 2 {
		t.Errorf("PruneStatusBatch = %+v, %v, %v", b, ok, err)
	}
	if _, ok, err = d.PruneStatusBatch(ctx, "c1", "status", 1, 5); err != nil || ok {
		t.Errorf("PruneStatusBatch again = %v, %v, want false", ok, err)
	}
}

// StatusCandidates only ever names status windows (status, and names
// starting with *), however many old messages another channel has.
func TestStatusCandidatesOnlyStatusWindows(t *testing.T) {
	d := testenv.Postgres(t)
	ctx := context.Background()
	a := testenv.AddUser(t, d, "alice")
	testenv.AddConnection(t, d, "c1", a, "{}")
	testenv.AddConnection(t, d, "c2", a, "{}")
	id := int64(1)
	for _, w := range []struct{ conn, channel string }{
		{"c1", "#a"}, {"c1", "bob"}, {"c1", "status"}, {"c1", "*status"}, {"c1", "*.example.net"},
		{"c1", "statuses"}, {"c1", "#*status"}, {"c1", "_status"}, {"c1", "status_"}, {"c1", "%status"},
		{"c2", "#a"}, {"c2", "status"},
	} {
		for range 5 {
			msgRow(t, d, id, w.conn, a, w.channel, "x", false, false, "2020-01-01")
			id++
		}
	}
	got, err := d.StatusCandidates(ctx, 2, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := []db.StatusWindow{
		{Connection: "c1", Channel: "*.example.net"}, {Connection: "c1", Channel: "*status"},
		{Connection: "c1", Channel: "status"}, {Connection: "c2", Channel: "status"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("StatusCandidates = %v, want %v", got, want)
	}
	if got, err = d.StatusCandidates(ctx, 2, []string{"c2"}); err != nil || !reflect.DeepEqual(got, want[3:]) {
		t.Errorf("StatusCandidates(c2) = %v, %v, want %v", got, err, want[3:])
	}
}

func TestReviveCandidates(t *testing.T) {
	d := testenv.Postgres(t)
	ctx := context.Background()
	a, b := testenv.AddUser(t, d, "alice"), testenv.AddUser(t, d, "bob")
	testenv.AddConnection(t, d, "c1", a, `{"x":1}`)
	testenv.AddConnection(t, d, "c2", a, "{}")
	testenv.AddConnection(t, d, "c3", b, "{}")
	exec(t, d, `UPDATE connections SET liercd = 'next' WHERE id = 'c2'`)
	exec(t, d, `UPDATE users SET last_login = now() WHERE id = $1`, a)
	exec(t, d, `UPDATE users SET last_login = now() - interval '10 days' WHERE id = $1`, b)

	ids := func(instance string) []string {
		cs, err := d.ReviveCandidates(ctx, 48*time.Hour, instance)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, c := range cs {
			out = append(out, c.ID)
		}
		sort.Strings(out)
		return out
	}
	if got := ids(""); !reflect.DeepEqual(got, []string{"c1", "c2"}) {
		t.Errorf("all = %v", got)
	}
	if got := ids("main"); !reflect.DeepEqual(got, []string{"c1"}) {
		t.Errorf("main = %v", got)
	}
	if got := ids("next"); !reflect.DeepEqual(got, []string{"c2"}) {
		t.Errorf("next = %v", got)
	}
	cs, _ := d.ReviveCandidates(ctx, 48*time.Hour, "main")
	if len(cs) != 1 || !testenv.SameJSON(cs[0].Config, `{"x":1}`) {
		t.Errorf("config = %+v", cs)
	}
}

// StatusCandidates' boundaries (keep 2): the newest keep messages stay,
// however old the rest is (age doesn't count): a window with one message
// older than them is a candidate, one with exactly keep isn't.
func TestStatusCandidatesBoundaries(t *testing.T) {
	d := testenv.Postgres(t)
	ctx := context.Background()
	a := testenv.AddUser(t, d, "alice")
	testenv.AddConnection(t, d, "c1", a, "{}")
	old, fresh := "2020-01-01", "2099-01-01"
	for i := int64(21); i <= 23; i++ { // one past keep
		msgRow(t, d, i, "c1", a, "status", "x", false, false, old)
	}
	for i := int64(31); i <= 32; i++ { // exactly keep
		msgRow(t, d, i, "c1", a, "*exact", "x", false, false, old)
	}
	for i := int64(41); i <= 45; i++ { // two old, then three from the future: all but keep count
		when := old
		if i > 42 {
			when = fresh
		}
		msgRow(t, d, i, "c1", a, "*fresh", "x", false, false, when)
	}
	for i := int64(51); i <= 60; i++ { // many below keep
		msgRow(t, d, i, "c1", a, "*many", "x", false, false, old)
	}
	got, err := d.StatusCandidates(ctx, 2, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := []db.StatusWindow{{Connection: "c1", Channel: "*fresh"}, {Connection: "c1", Channel: "*many"}, {Connection: "c1", Channel: "status"}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("StatusCandidates = %v, want %v", got, want)
	}
}
