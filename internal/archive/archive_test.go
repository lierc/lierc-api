package archive

import (
	"context"
	"fmt"
	"reflect"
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
	return Options{Keep: 3, Block: 2}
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

// Candidates lists the status windows with more than Keep messages, of
// the connections asked for; never other channels, however many they have.
func TestCandidatesConnections(t *testing.T) {
	d := newDB(t)
	id := 1
	for _, conn := range []string{"c1", "c2"} {
		for _, ch := range []string{"#a", "status", "*status"} {
			for i := 0; i < 5; i++ {
				d.insert(id, conn, ch, old.Add(time.Duration(id)*time.Minute))
				id++
			}
		}
	}
	o := opts()
	o.Connections = []string{"c1"}
	cs, err := Candidates(context.Background(), d.store, o)
	if err != nil {
		t.Fatal(err)
	}
	want := []Channel{{Connection: "c1", Channel: "*status"}, {Connection: "c1", Channel: "status"}}
	if !reflect.DeepEqual(cs, want) {
		t.Fatalf("candidates %+v, want %+v", cs, want)
	}

	o.Connections = []string{"nope"}
	cs, err = Candidates(context.Background(), d.store, o)
	if err != nil {
		t.Fatal(err)
	}
	if len(cs) != 0 {
		t.Fatalf("unknown connection lists %+v", cs)
	}

	o.Connections = nil
	cs, err = Candidates(context.Background(), d.store, o)
	if err != nil {
		t.Fatal(err)
	}
	if len(cs) != 4 {
		t.Fatalf("all connections list %+v", cs)
	}
}

func TestDropStatus(t *testing.T) {
	d := newDB(t)
	for i := 1; i <= 10; i++ {
		d.insert(i, "c1", "status", old.Add(time.Duration(i)*time.Minute))
	}
	o := opts()
	cs, err := Candidates(context.Background(), d.store, o)
	if err != nil {
		t.Fatal(err)
	}
	st := Channel{Connection: "c1", Channel: "status"}
	if !reflect.DeepEqual(cs, []Channel{st}) {
		t.Fatalf("candidates %+v", cs)
	}

	if _, _, err := DropStatus(context.Background(), d.store, Channel{Connection: "c1", Channel: "#chan"}, o); err == nil {
		t.Fatal("DropStatus on #chan succeeded")
	}

	var got []Block
	for i := 0; i < 10; i++ {
		b, ok, err := DropStatus(context.Background(), d.store, st, o)
		if err != nil {
			t.Fatal(err)
		}
		if !ok {
			break
		}
		got = append(got, b)
	}
	want := []Block{
		{"c1", "status", 1, 2, 2},
		{"c1", "status", 3, 4, 2},
		{"c1", "status", 5, 6, 2},
		{"c1", "status", 7, 7, 1},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("dropped %+v, want %+v", got, want)
	}
	if ids := d.logIDs("c1", "status"); !reflect.DeepEqual(ids, []int{8, 9, 10}) {
		t.Fatalf("log ids %v", ids)
	}
}

func TestCandidates(t *testing.T) {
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
		d.insert(id, "c1", "status", old.Add(time.Duration(id)*time.Minute))
		id++
	}
	// one with one more, all recent: age doesn't count
	for i := 0; i < o.Keep+1; i++ {
		d.insert(id, "c2", "status", fresh.Add(time.Duration(id)*time.Minute))
		id++
	}
	cs, err := Candidates(context.Background(), d.store, o)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(cs, []Channel{{Connection: "c2", Channel: "status"}}) {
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
	cs, err := Candidates(context.Background(), d.store, o)
	if err != nil {
		t.Fatal(err)
	}
	if len(cs) != 2 {
		t.Fatalf("candidates %+v, want both", cs)
	}
	for _, c := range cs {
		for {
			_, ok, err := DropStatus(context.Background(), d.store, c, o)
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
