package db_test

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/lierc/lierc-api/internal/db"
	"github.com/lierc/lierc-api/internal/testenv"
)

// logRows is every logs row of the database in every column but its
// time's fraction, as text, by id.
func logRows(t *testing.T, d *db.DB) []string {
	t.Helper()
	rows, err := d.Pool.Query(context.Background(),
		`SELECT id, floor(extract(epoch from time)), message::text, self, highlight, command, channel_id FROM logs ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id, channelID int32
		var secs float64
		var message, command string
		var self, highlight bool
		if err := rows.Scan(&id, &secs, &message, &self, &highlight, &command, &channelID); err != nil {
			t.Fatal(err)
		}
		out = append(out, fmt.Sprint(id, " ", secs, " ", message, " ", self, " ", highlight, " ", command, " ", channelID))
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// logAt logs message (a JSON object) under its own Command at unix second
// when, through InsertLog as the logger does, and returns its id.
func logAt(t *testing.T, d *db.DB, conn, channel string, when int64, message string, self, highlight bool) int64 {
	t.Helper()
	var m struct{ Command string }
	if err := json.Unmarshal([]byte(message), &m); err != nil {
		t.Fatal(err)
	}
	id, err := d.InsertLog(context.Background(), db.LogEntry{Connection: conn, Command: m.Command,
		Message: []byte(message), Time: float64(when), Self: self}, []string{channel}, highlight)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// Archiving a block and unarchiving it leaves logs as it was, in every
// column, whatever the messages are.
func TestUnarchiveBlockRoundTrip(t *testing.T) {
	d := testenv.Postgres(t)
	ctx := context.Background()
	a := testenv.AddUser(t, d, "alice")
	testenv.AddConnection(t, d, "c1", a, "{}")
	const base = 1700000000
	logAt(t, d, "c1", "#a", base, `{"Command":"PRIVMSG","Params":["#a","hello"],"Prefix":{"Name":"alice","Self":true},"Tags":{"msgid":"m1"}}`, true, false)
	logAt(t, d, "c1", "#a", base+1, `{"Command":"NOTICE","Params":["#a","ping alice"],"Prefix":{"Name":"bob"}}`, false, true)
	logAt(t, d, "c1", "#a", base+2, `{"Command":"JOIN","Params":["#a"],"Prefix":{"Name":"carol"}}`, false, false)
	logAt(t, d, "c1", "#a", base+3, `{"Command":"PRIVMSG","Params":["#a"],"Prefix":{"Name":"dave","Self":false}}`, false, false)
	logAt(t, d, "c1", "#a", base+4, `{"Command":"PRIVMSG","Params":["#a","kept"],"Prefix":{"Name":"bob"}}`, false, false)

	want := logRows(t, d)
	if len(want) != 5 {
		t.Fatalf("%d rows, want 5", len(want))
	}
	if _, ok, err := d.ArchiveBlock(ctx, "c1", "#a", 1, 4); !ok || err != nil {
		t.Fatalf("ArchiveBlock: %v %v", ok, err)
	}
	if n := len(logRows(t, d)); n != 1 {
		t.Fatalf("%d rows after archiving, want 1", n)
	}

	b, ok, err := d.UnarchiveBlock(ctx, "c1", "#a")
	if err != nil || !ok || b.FirstID != 1 || b.LastID != 4 || b.Count != 4 {
		t.Fatalf("UnarchiveBlock = %+v, %v, %v", b, ok, err)
	}
	if got := logRows(t, d); !reflect.DeepEqual(got, want) {
		t.Errorf("logs after the round trip:\n%v\nwant\n%v", got, want)
	}
	if n := count(t, d, "log_archives"); n != 0 {
		t.Errorf("%d archive blocks left, want 0", n)
	}
}

// One UnarchiveBlock moves the channel's block with the highest last_id,
// until none are left; other channels' blocks stay.
func TestUnarchiveBlockNewestFirst(t *testing.T) {
	d := testenv.Postgres(t)
	ctx := context.Background()
	a := testenv.AddUser(t, d, "alice")
	testenv.AddConnection(t, d, "c1", a, "{}")
	for i := int64(1); i <= 7; i++ {
		msgRow(t, d, i, "c1", a, "#a", "x", false, false, "2020-01-01")
	}
	msgRow(t, d, 8, "c1", a, "#b", "x", false, false, "2020-01-01")
	msgRow(t, d, 9, "c1", a, "#b", "x", false, false, "2020-01-01")
	for n := 0; n < 3; n++ {
		if _, ok, err := d.ArchiveBlock(ctx, "c1", "#a", 1, 2); !ok || err != nil {
			t.Fatalf("ArchiveBlock: %v %v", ok, err)
		}
	}
	if _, ok, err := d.ArchiveBlock(ctx, "c1", "#b", 1, 1); !ok || err != nil {
		t.Fatalf("ArchiveBlock #b: %v %v", ok, err)
	}

	for _, want := range []blockWant{{5, 6, 2}, {3, 4, 2}, {1, 2, 2}} {
		b, ok, err := d.UnarchiveBlock(ctx, "c1", "#a")
		if err != nil || !ok || b.FirstID != want.first || b.LastID != want.last || b.Count != want.count {
			t.Fatalf("UnarchiveBlock = %+v, %v, %v; want %+v", b, ok, err, want)
		}
	}
	if b, ok, err := d.UnarchiveBlock(ctx, "c1", "#a"); ok || err != nil {
		t.Errorf("UnarchiveBlock with none left = %+v, %v, %v; want false", b, ok, err)
	}
	if n := count(t, d, "logs"); n != 8 {
		t.Errorf("%d rows in logs, want 8 (#b's block is still archived)", n)
	}
	if b, ok, err := d.UnarchiveBlock(ctx, "c1", "#nowhere"); ok || err != nil {
		t.Errorf("UnarchiveBlock of an unknown channel = %+v, %v, %v; want false", b, ok, err)
	}
}

type blockWant struct{ first, last, count int }

func TestUnarchiveCandidates(t *testing.T) {
	d := testenv.Postgres(t)
	ctx := context.Background()
	a := testenv.AddUser(t, d, "alice")
	testenv.AddConnection(t, d, "c1", a, "{}")
	testenv.AddConnection(t, d, "c2", a, "{}")
	for i := int64(1); i <= 5; i++ {
		msgRow(t, d, i, "c1", a, "#b", "x", false, false, "2020-01-01")
		msgRow(t, d, 10+i, "c1", a, "#a", "x", false, false, "2020-01-01")
		msgRow(t, d, 20+i, "c2", a, "#a", "x", false, false, "2020-01-01")
	}
	msgRow(t, d, 30, "c2", a, "#c", "x", false, false, "2020-01-01")
	archive := func(conn, channel string, blocks int) {
		for n := 0; n < blocks; n++ {
			if _, ok, err := d.ArchiveBlock(ctx, conn, channel, 1, 2); !ok || err != nil {
				t.Fatalf("ArchiveBlock %s %s: %v %v", conn, channel, ok, err)
			}
		}
	}
	archive("c2", "#a", 1)
	archive("c1", "#b", 2)
	archive("c1", "#a", 1)

	for _, c := range []struct {
		conns []string
		want  []string
	}{
		{nil, []string{"c1 #a 1", "c1 #b 2", "c2 #a 1"}},
		{[]string{"c2"}, []string{"c2 #a 1"}},
		{[]string{"c2", "c1"}, []string{"c1 #a 1", "c1 #b 2", "c2 #a 1"}},
		{[]string{"nope"}, nil},
	} {
		got, err := d.UnarchiveCandidates(ctx, c.conns)
		if err != nil {
			t.Fatal(err)
		}
		var have []string
		for _, g := range got {
			have = append(have, fmt.Sprint(g.Connection, " ", g.Channel, " ", g.Movable))
		}
		if !reflect.DeepEqual(have, c.want) {
			t.Errorf("UnarchiveCandidates(%v) = %v, want %v", c.conns, have, c.want)
		}
	}
}

// channelReads is what the history reads return for #a of c1 over a
// fixture's messages: ids are their ids, days their UTC dates.
func channelReads(t *testing.T, d *db.DB, ids []int64, days []string) map[string]string {
	t.Helper()
	ctx := context.Background()
	out := map[string]string{}
	add := func(name string, v any, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		out[name] = fmt.Sprintf("%+v", v)
	}
	for _, limit := range []int{3, 20} {
		ms, err := d.ChannelLogs(ctx, "c1", "#a", limit)
		add(fmt.Sprint("ChannelLogs ", limit), asStrings(ms), err)
		// above every message, at each of them, and below the oldest
		befores := append([]int64{ids[len(ids)-1] + 10}, ids...)
		for _, before := range befores {
			ms, err := d.ChannelLogsBefore(ctx, "c1", "#a", int32(before), limit)
			add(fmt.Sprint("ChannelLogsBefore ", before, " ", limit), asStrings(ms), err)
		}
	}
	for i := range days {
		for j := i; j < len(days); j++ {
			ms, err := d.ChannelDate(ctx, "c1", "#a", days[i], days[j], "UTC", nil, nil, 100)
			add(fmt.Sprint("ChannelDate ", days[i], " ", days[j]), asStrings(ms), err)
		}
	}
	for i := range ids {
		m, ok, err := d.MessageByMsgid(ctx, "c1", fmt.Sprint("m", i+1))
		add(fmt.Sprint("MessageByMsgid m", i+1), append(asStrings([]db.Message{m}), fmt.Sprint(ok)), err)
	}
	return out
}

func asStrings(ms []db.Message) []string {
	out := []string{}
	for _, m := range ms {
		out = append(out, fmt.Sprint(m.MessageId, " ", string(m.Message), " ", m.ConnectionId, " ", m.Highlight))
	}
	return out
}

// With a channel's blocks moving back newest first, the history reads
// return what they did before anything moved, at every step: an archived
// id is always below every id in logs.
func TestUnarchiveBlockReadsMidMove(t *testing.T) {
	d := testenv.Postgres(t)
	ctx := context.Background()
	a := testenv.AddUser(t, d, "alice")
	testenv.AddConnection(t, d, "c1", a, "{}")
	// nine messages, twelve hours apart, over five days
	start := time.Date(2026, 1, 1, 6, 0, 0, 0, time.UTC)
	var ids []int64
	var days []string
	for i := range 9 {
		when := start.Add(time.Duration(i) * 12 * time.Hour)
		if len(days) == 0 || days[len(days)-1] != when.Format("2006-01-02") {
			days = append(days, when.Format("2006-01-02"))
		}
		msg := fmt.Sprintf(`{"Command":"PRIVMSG","Params":["#a","text %d"],"Prefix":{"Name":"bob"},"Tags":{"msgid":"m%d"}}`, i+1, i+1)
		ids = append(ids, logAt(t, d, "c1", "#a", when.Unix(), msg, false, i%4 == 0))
	}

	before := channelReads(t, d, ids, days)
	if ms, _ := d.ChannelLogs(ctx, "c1", "#a", 20); len(ms) != 9 {
		t.Fatalf("ChannelLogs = %d messages, want 9", len(ms))
	}
	for n := 0; n < 3; n++ {
		if _, ok, err := d.ArchiveBlock(ctx, "c1", "#a", 3, 2); !ok || err != nil {
			t.Fatalf("ArchiveBlock: %v %v", ok, err)
		}
	}
	if got := channelReads(t, d, ids, days); !reflect.DeepEqual(got, before) {
		t.Fatalf("reads differ with all three blocks archived: %v", diffReads(got, before))
	}

	for n := 1; n <= 3; n++ {
		if _, ok, err := d.UnarchiveBlock(ctx, "c1", "#a"); !ok || err != nil {
			t.Fatalf("UnarchiveBlock %d: %v %v", n, ok, err)
		}
		if got := channelReads(t, d, ids, days); !reflect.DeepEqual(got, before) {
			t.Errorf("reads differ with %d block(s) unarchived: %v", n, diffReads(got, before))
		}
		if n == 1 {
			// the newest block, the fifth and sixth messages
			wantFound(t, d, "c1", "m6", ids[5])
			if n := count(t, d, "log_archives"); n != 2 {
				t.Errorf("%d blocks left, want 2", n)
			}
		}
	}
}

// diffReads names the reads of got that differ from want.
func diffReads(got, want map[string]string) []string {
	var out []string
	for k, w := range want {
		if got[k] != w {
			out = append(out, fmt.Sprintf("%s: %s, want %s", k, got[k], w))
		}
	}
	return out
}
