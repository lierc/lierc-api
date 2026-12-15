package prune

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lierc/lierc-api/internal/db"
	"github.com/lierc/lierc-api/internal/testenv"
)

var (
	now   = time.Date(2026, 11, 7, 12, 0, 0, 0, time.UTC)
	old   = now.Add(-60 * 24 * time.Hour)
	fresh = now.Add(-24 * time.Hour)
)

func opts() Options {
	return Options{Keep: 3, Batch: 2}
}

type tdb struct {
	t     *testing.T
	pool  *pgxpool.Pool
	store db.Store
	db    *db.DB
}

func newDB(t *testing.T) *tdb {
	d := testenv.Postgres(t)
	return &tdb{t: t, pool: d.Pool.Pool, store: d, db: d}
}

func (d *tdb) exec(sql string, args ...any) {
	d.t.Helper()
	if _, err := d.pool.Exec(context.Background(), sql, args...); err != nil {
		d.t.Fatalf("%s: %v", sql, err)
	}
}

func (d *tdb) count(sql string, args ...any) int {
	d.t.Helper()
	var n int
	if err := d.pool.QueryRow(context.Background(), sql, args...).Scan(&n); err != nil {
		d.t.Fatalf("%s: %v", sql, err)
	}
	return n
}

// insert adds a PRIVMSG with an explicit id and time.
func (d *tdb) insert(id int, conn, channel string, at time.Time) {
	d.t.Helper()
	msg := fmt.Sprintf(`{"Command":"PRIVMSG","Params":[%q,"message %d"],"Prefix":{"Name":"nick"}}`, channel, id)
	testenv.EnsureConnection(d.t, d.db, conn, "u-"+conn)
	d.exec(`INSERT INTO logs (channel_id, id, command, highlight, time, message)
		VALUES (test_channel_id($2, $3), $1, 'PRIVMSG', $4, $5::timestamp, $6)`,
		id, conn, channel, id%3 == 0, at.Format("2006-01-02 15:04:05.999999"), msg)
}

func (d *tdb) logIDs(conn, channel string) []int {
	d.t.Helper()
	rows, err := d.pool.Query(context.Background(),
		`SELECT id FROM logs_v WHERE connection_id = $1 AND channel = $2 ORDER BY id`, conn, channel)
	if err != nil {
		d.t.Fatal(err)
	}
	defer rows.Close()
	var ids []int
	for rows.Next() {
		var id int
		if err := rows.Scan(&id); err != nil {
			d.t.Fatal(err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		d.t.Fatal(err)
	}
	return ids
}

// Windows lists the status windows with more than Keep messages, of
// the connections asked for; never other channels, however many they have.
func TestWindowsConnections(t *testing.T) {
	d := newDB(t)
	id := 1
	for _, conn := range []string{"c1", "c2"} {
		for _, ch := range []string{"#a", "*", "*status"} {
			for i := 0; i < 5; i++ {
				d.insert(id, conn, ch, old.Add(time.Duration(id)*time.Minute))
				id++
			}
		}
	}
	o := opts()
	o.Connections = []string{"c1"}
	cs, err := Windows(context.Background(), d.store, o)
	if err != nil {
		t.Fatal(err)
	}
	want := []Window{{Connection: "c1", Channel: "*"}, {Connection: "c1", Channel: "*status"}}
	if !reflect.DeepEqual(cs, want) {
		t.Fatalf("candidates %+v, want %+v", cs, want)
	}

	o.Connections = []string{"nope"}
	cs, err = Windows(context.Background(), d.store, o)
	if err != nil {
		t.Fatal(err)
	}
	if len(cs) != 0 {
		t.Fatalf("unknown connection lists %+v", cs)
	}

	o.Connections = nil
	cs, err = Windows(context.Background(), d.store, o)
	if err != nil {
		t.Fatal(err)
	}
	if len(cs) != 4 {
		t.Fatalf("all connections list %+v", cs)
	}
}

func TestPrune(t *testing.T) {
	d := newDB(t)
	for i := 1; i <= 10; i++ {
		d.insert(i, "c1", "*", old.Add(time.Duration(i)*time.Minute))
	}
	o := opts()
	cs, err := Windows(context.Background(), d.store, o)
	if err != nil {
		t.Fatal(err)
	}
	st := Window{Connection: "c1", Channel: "*"}
	if !reflect.DeepEqual(cs, []Window{st}) {
		t.Fatalf("candidates %+v", cs)
	}

	if _, _, err := Prune(context.Background(), d.store, Window{Connection: "c1", Channel: "#chan"}, o); err == nil {
		t.Fatal("Prune on #chan succeeded")
	}

	var got []Batch
	for i := 0; i < 10; i++ {
		b, ok, err := Prune(context.Background(), d.store, st, o)
		if err != nil {
			t.Fatal(err)
		}
		if !ok {
			break
		}
		got = append(got, b)
	}
	want := []Batch{
		{"c1", "*", 1, 2, 2},
		{"c1", "*", 3, 4, 2},
		{"c1", "*", 5, 6, 2},
		{"c1", "*", 7, 7, 1},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("dropped %+v, want %+v", got, want)
	}
	if ids := d.logIDs("c1", "*"); !reflect.DeepEqual(ids, []int{8, 9, 10}) {
		t.Fatalf("log ids %v", ids)
	}
}

// Prune refuses a non-status window and non-positive options, and its
// errors say prune.
func TestPruneRefuses(t *testing.T) {
	d := newDB(t)
	_, _, err := Prune(context.Background(), d.store, Window{Connection: "c1", Channel: "#chan"}, opts())
	if err == nil || err.Error() != "prune: #chan is not a status window" {
		t.Errorf("non-status window: %v", err)
	}
	for _, o := range []Options{{Keep: 0, Batch: 2}, {Keep: 3, Batch: 0}} {
		st := Window{Connection: "c1", Channel: "*"}
		if _, _, err := Prune(context.Background(), d.store, st, o); err == nil || !strings.HasPrefix(err.Error(), "prune: keep (") {
			t.Errorf("%+v: %v", o, err)
		}
		if _, err := Windows(context.Background(), d.store, o); err == nil || !strings.HasPrefix(err.Error(), "prune: keep (") {
			t.Errorf("Windows %+v: %v", o, err)
		}
	}
}

func TestWindows(t *testing.T) {
	d := newDB(t)
	o := opts()
	id := 1
	// a channel with many old messages: never a candidate
	for i := 0; i < 10; i++ {
		d.insert(id, "c1", "#full", old.Add(time.Duration(id)*time.Minute))
		id++
	}
	// a status window with no more than Keep messages
	for i := 0; i < o.Keep; i++ {
		d.insert(id, "c1", "*", old.Add(time.Duration(id)*time.Minute))
		id++
	}
	// one with one more, all recent: age doesn't count
	for i := 0; i < o.Keep+1; i++ {
		d.insert(id, "c2", "*", fresh.Add(time.Duration(id)*time.Minute))
		id++
	}
	cs, err := Windows(context.Background(), d.store, o)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(cs, []Window{{Connection: "c2", Channel: "*"}}) {
		t.Fatalf("candidates %+v", cs)
	}
}

// Names starting with * (ZNC's *status and other modules, server notices
// like *.freenode.net) are never people: no nick can start with *. They're
// handled like the status window: deleted below the newest Keep.
func TestStarNamesAreStatus(t *testing.T) {
	d := newDB(t)
	id := 1
	for _, ch := range []string{"*status", "*.freenode.net"} {
		for i := 0; i < 10; i++ {
			d.insert(id, "c1", ch, old.Add(time.Duration(id)*time.Minute))
			id++
		}
	}
	o := opts()
	cs, err := Windows(context.Background(), d.store, o)
	if err != nil {
		t.Fatal(err)
	}
	if len(cs) != 2 {
		t.Fatalf("candidates %+v, want both", cs)
	}
	for _, c := range cs {
		for {
			_, ok, err := Prune(context.Background(), d.store, c, o)
			if err != nil {
				t.Fatal(err)
			}
			if !ok {
				break
			}
		}
	}
	if n := d.count(`SELECT count(*) FROM logs`); n != 6 {
		t.Fatalf("%d log rows left, want 3 per name", n)
	}
}

// The status window is "*"; a nick named status is a conversation like any
// other, never pruned.
func TestStatusIsStar(t *testing.T) {
	for ch, want := range map[string]bool{"*": true, "*status": true, "*.example.net": true, "status": false, "#status": false, "bob": false} {
		if got := IsStatus(ch); got != want {
			t.Errorf("IsStatus(%q) = %v, want %v", ch, got, want)
		}
	}
}
