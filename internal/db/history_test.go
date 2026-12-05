package db_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lierc/lierc-api/internal/db"
	"github.com/lierc/lierc-api/internal/testenv"
)

// msgRow inserts log row id on conn (owned by user) in channel.
func msgRow(t *testing.T, d *db.DB, id int64, conn, user, channel, text string, self, highlight bool, when string) {
	t.Helper()
	msg := fmt.Sprintf(`{"Command":"PRIVMSG","Params":[%q,%q],"Prefix":{"Name":"bob"}}`, channel, text)
	exec(t, d, `INSERT INTO logs (channel_id, id, command, self, highlight, time, message) VALUES (test_channel_id($2, $3), $1,'PRIVMSG',$4,$5,$6::timestamp,$7)`,
		id, conn, channel, self, highlight, when, msg)
}

// oldMsgRow is msgRow on a database from before 0010 (no channel_id).
func oldMsgRow(t *testing.T, d *db.DB, id int64, conn, user, channel, text string, self, highlight bool, when string) {
	t.Helper()
	msg := fmt.Sprintf(`{"Command":"PRIVMSG","Params":[%q,%q],"Prefix":{"Name":"bob"}}`, channel, text)
	exec(t, d, `INSERT INTO logs (id, connection_id, user_id, channel, command, self, highlight, time, message) VALUES ($1,$2,$3,$4,'PRIVMSG',$5,$6,$7::timestamp,$8)`,
		id, conn, user, channel, self, highlight, when, msg)
}

func ids[T any](ms []T, id func(T) int64) []int64 {
	out := []int64{}
	for _, m := range ms {
		out = append(out, id(m))
	}
	return out
}

func uid(m db.UserMessage) int64 { return m.MessageId }
func mid(m db.Message) int64     { return m.MessageId }

func eq(a, b []int64) bool { return fmt.Sprint(a) == fmt.Sprint(b) }

func TestLogSince(t *testing.T) {
	d := testenv.Postgres(t)
	ctx := context.Background()
	a, b := testenv.AddUser(t, d, "alice"), testenv.AddUser(t, d, "bob")
	testenv.AddConnection(t, d, "c1", a, "{}")
	testenv.AddConnection(t, d, "bc", b, "{}")
	for i := int64(1); i <= 5; i++ {
		msgRow(t, d, i, "c1", a, "#a", fmt.Sprint("m", i), i == 4, i == 5, "2026-01-01")
	}
	msgRow(t, d, 6, "bc", b, "#a", "bob's", false, false, "2026-01-01")
	got, err := d.LogSince(ctx, a, 2)
	if err != nil || !eq(ids(got, uid), []int64{3, 4, 5}) {
		t.Fatalf("LogSince = %v, %v", ids(got, uid), err)
	}
	if !got[1].Self || got[1].Highlight || !got[2].Highlight || got[0].ConnectionId != "c1" {
		t.Errorf("flags = %+v", got)
	}
	var m struct{ Params []string }
	if json.Unmarshal(got[0].Message, &m) != nil || m.Params[1] != "m3" {
		t.Errorf("message = %s", got[0].Message)
	}
	for i := int64(10); i < 310; i++ {
		msgRow(t, d, i, "c1", a, "#a", "x", false, false, "2026-01-01")
	}
	got, err = d.LogSince(ctx, a, 9)
	if err != nil || len(got) != 251 || got[0].MessageId != 59 {
		t.Errorf("300 newer: %d rows, first %v, %v", len(got), ids(got, uid)[:1], err)
	}
	if got, _ := d.LogSince(ctx, b, 0); len(got) != 1 {
		t.Errorf("bob sees %v", ids(got, uid))
	}
}

func TestHighlights(t *testing.T) {
	d := testenv.Postgres(t)
	ctx := context.Background()
	a := testenv.AddUser(t, d, "alice")
	testenv.AddConnection(t, d, "c1", a, "{}")
	for i := int64(1); i <= 6; i++ {
		if i%2 == 0 {
			hlRow(t, d, i, "c1", a, "#a", "x")
		} else {
			msgRow(t, d, i, "c1", a, "#a", "x", false, false, "2026-01-01")
		}
	}
	got, err := d.Highlights(ctx, a, nil, 2)
	if err != nil || !eq(ids(got, uid), []int64{6, 4}) {
		t.Errorf("Highlights = %v, %v", ids(got, uid), err)
	}
	before := int32(6)
	got, err = d.Highlights(ctx, a, &before, 50)
	if err != nil || !eq(ids(got, uid), []int64{4, 2}) {
		t.Errorf("before 6 = %v, %v", ids(got, uid), err)
	}
}

func TestChannelLogsAndBefore(t *testing.T) {
	d := testenv.Postgres(t)
	ctx := context.Background()
	a := testenv.AddUser(t, d, "alice")
	testenv.AddConnection(t, d, "c1", a, "{}")
	for i := int64(1); i <= 6; i++ {
		msgRow(t, d, i, "c1", a, "#a", fmt.Sprint("m", i), false, false, "2020-01-01")
	}
	got, err := d.ChannelLogs(ctx, "c1", "#a", 5)
	if err != nil || !eq(ids(got, mid), []int64{6, 5, 4, 3, 2}) {
		t.Errorf("ChannelLogs = %v, %v", ids(got, mid), err)
	}
	got, err = d.ChannelLogsBefore(ctx, "c1", "#a", 3, 10)
	if err != nil || !eq(ids(got, mid), []int64{2, 1}) {
		t.Errorf("before 3 = %v, %v", ids(got, mid), err)
	}
	var m struct{ Params []string }
	if json.Unmarshal(got[0].Message, &m) != nil || m.Params[1] != "m2" {
		t.Errorf("message = %s", got[0].Message)
	}
}

func TestChannelLast(t *testing.T) {
	d := testenv.Postgres(t)
	ctx := context.Background()
	a := testenv.AddUser(t, d, "alice")
	testenv.AddConnection(t, d, "c1", a, "{}")
	exec(t, d, `INSERT INTO logs (channel_id, command, time, message) VALUES (test_channel_id('c1', '#a'),'PRIVMSG',now(),'{"Params":["#a","foo and bar"]}')`)
	if got, err := d.ChannelLast(ctx, "c1", "#a", nil, 5); err != nil || got == nil || len(got) != 0 {
		t.Errorf("nil query = %v, %v", got, err)
	}
	q := "foo bar"
	if got, err := d.ChannelLast(ctx, "c1", "#a", &q, 5); err != nil || len(got) != 1 {
		t.Errorf("foo bar = %v, %v", got, err)
	}
}

// ChannelDate's days are the time zone's: 03:00 UTC on 2 January is the
// evening of the 1st in New York, and the morning of the 3rd in Kiritimati
// (UTC+14) is 10:00 UTC on the 2nd.
func TestChannelDateTimeZone(t *testing.T) {
	d := testenv.Postgres(t)
	ctx := context.Background()
	a := testenv.AddUser(t, d, "alice")
	testenv.AddConnection(t, d, "c1", a, "{}")
	msgRow(t, d, 1, "c1", a, "#a", "x", false, false, "2026-01-02 03:00+00")
	msgRow(t, d, 2, "c1", a, "#a", "x", false, false, "2026-01-02 10:00+00")
	for _, c := range []struct {
		tz, day string
		want    []int64
	}{
		{"UTC", "2026-01-02", []int64{1, 2}},
		{"America/New_York", "2026-01-01", []int64{1}},
		{"America/New_York", "2026-01-02", []int64{2}},
		{"Pacific/Kiritimati", "2026-01-02", []int64{1}},
		{"Pacific/Kiritimati", "2026-01-03", []int64{2}},
	} {
		got, err := d.ChannelDate(ctx, "c1", "#a", c.day, c.day, c.tz, nil, nil, 10)
		if err != nil || !eq(ids(got, mid), c.want) {
			t.Errorf("%s in %s = %v, %v; want %v", c.day, c.tz, ids(got, mid), err, c.want)
		}
	}
	if _, err := d.ChannelDate(ctx, "c1", "#a", "2026-01-02", "2026-01-02", "Mars/Olympus", nil, nil, 10); !errors.Is(err, db.ErrUnknownTimeZone) {
		t.Errorf("unknown zone: err = %v, want ErrUnknownTimeZone", err)
	}
}

// ChannelDate returns at most limit messages, the oldest.
func TestChannelDateLimit(t *testing.T) {
	d := testenv.Postgres(t)
	ctx := context.Background()
	a := testenv.AddUser(t, d, "alice")
	testenv.AddConnection(t, d, "c1", a, "{}")
	for i := int64(1); i <= 3; i++ {
		msgRow(t, d, i, "c1", a, "#a", "x", false, false, "2026-01-02 10:00")
	}
	got, err := d.ChannelDate(ctx, "c1", "#a", "2026-01-01", "2026-01-03", "UTC", nil, nil, 10)
	if err != nil || !eq(ids(got, mid), []int64{1, 2, 3}) {
		t.Errorf("limit 10 = %v, %v", ids(got, mid), err)
	}
	got, err = d.ChannelDate(ctx, "c1", "#a", "2026-01-01", "2026-01-03", "UTC", nil, nil, 2)
	if err != nil || !eq(ids(got, mid), []int64{1, 2}) {
		t.Errorf("limit 2 = %v, %v", ids(got, mid), err)
	}
}

// lockLogs holds an exclusive lock on logs until the test ends, so a
// query reading logs waits.
func lockLogs(t *testing.T, d *db.DB) {
	t.Helper()
	tx, err := d.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { tx.Rollback(context.Background()) })
	if _, err := tx.Exec(ctx, `LOCK TABLE logs IN ACCESS EXCLUSIVE MODE`); err != nil {
		t.Fatal(err)
	}
}

// A date search that runs past ChannelDateTimeout is canceled with
// ErrChannelDateTimeout, whatever its filters; one whose caller goes away
// ends with the caller's error, not that one.
func TestChannelDateTimeout(t *testing.T) {
	d := testenv.Postgres(t)
	a := testenv.AddUser(t, d, "alice")
	testenv.AddConnection(t, d, "c1", a, "{}")
	msgRow(t, d, 1, "c1", a, "#a", "x", false, false, "2026-01-02 10:00")
	old := db.ChannelDateTimeout
	t.Cleanup(func() { db.ChannelDateTimeout = old })
	db.ChannelDateTimeout = 100 * time.Millisecond
	lockLogs(t, d)
	text, sender := "x", "bob"
	for _, f := range []struct{ text, sender *string }{{nil, nil}, {&text, nil}, {nil, &sender}, {&text, &sender}} {
		start := time.Now()
		_, err := d.ChannelDate(ctx, "c1", "#a", "2026-01-01", "2026-01-03", "UTC", f.text, f.sender, 10)
		if !errors.Is(err, db.ErrChannelDateTimeout) {
			t.Errorf("text %v sender %v: err = %v, want ErrChannelDateTimeout", f.text != nil, f.sender != nil, err)
		}
		if took := time.Since(start); took > 5*time.Second {
			t.Errorf("took %v", took)
		}
	}

	db.ChannelDateTimeout = time.Minute
	c, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancel()
	_, err := d.ChannelDate(c, "c1", "#a", "2026-01-01", "2026-01-03", "UTC", nil, nil, 10)
	if err == nil || errors.Is(err, db.ErrChannelDateTimeout) {
		t.Errorf("caller gone: err = %v, want the caller's error", err)
	}
}

// ChannelDateTimeout is 25 s: Fastly's first_byte_timeout is 30 s, so a
// 30 s limit would always show as Fastly's 503, not the API's message.
func TestChannelDateTimeoutDefault(t *testing.T) {
	if db.ChannelDateTimeout != 25*time.Second {
		t.Errorf("ChannelDateTimeout = %v, want 25s", db.ChannelDateTimeout)
	}
}

// The date search's query keeps the shape its measured performance depends
// on: with text, ORDER BY id + 0 (ordered by plain id, Postgres may walk
// the channel's id index parsing every row's text: 2.8-16 s on the busiest
// channel, against under a second through the text index); without,
// ORDER BY id; only the filters that are set, never "$n IS NULL OR ...".
// Arguments are the five fixed ones, then text, then sender, then the
// limit last.
func TestChannelDateQueryShape(t *testing.T) {
	text, sender := "word", "bob"
	for _, c := range []struct {
		name         string
		text, sender *string
		order        string
		textPh       string
		senderPh     string
		limitPh      string
		args         []any
	}{
		{"neither", nil, nil, "ORDER BY id\n", "", "", "$6", []any{"c1", "#a", "2026-01-01", "2026-01-03", "UTC", 10}},
		{"text", &text, nil, "ORDER BY id + 0\n", "$6", "", "$7", []any{"c1", "#a", "2026-01-01", "2026-01-03", "UTC", "word", 10}},
		{"sender", nil, &sender, "ORDER BY id\n", "", "$6", "$7", []any{"c1", "#a", "2026-01-01", "2026-01-03", "UTC", "bob", 10}},
		{"both", &text, &sender, "ORDER BY id + 0\n", "$6", "$7", "$8", []any{"c1", "#a", "2026-01-01", "2026-01-03", "UTC", "word", "bob", 10}},
	} {
		t.Run(c.name, func(t *testing.T) {
			sql, args := db.ChannelDateQuery("c1", "#a", "2026-01-01", "2026-01-03", "UTC", c.text, c.sender, 10)
			if strings.Count(sql, "ORDER BY") != 1 || !strings.Contains(sql, c.order) {
				t.Errorf("order: want %q in\n%s", c.order, sql)
			}
			if strings.Contains(strings.ToUpper(sql), "IS NULL") {
				t.Errorf("IS NULL in\n%s", sql)
			}
			for _, w := range []struct{ ph, clause string }{
				{c.textPh, "@@ websearch_to_tsquery(%s::text)"},
				{c.senderPh, "->>'Name' = %s::text"},
				{c.limitPh, "LIMIT %s::int"},
			} {
				if w.ph == "" {
					if strings.Contains(sql, w.clause[:strings.Index(w.clause, "%s")]) {
						t.Errorf("filter %q present though unset in\n%s", w.clause, sql)
					}
					continue
				}
				if want := fmt.Sprintf(w.clause, w.ph); !strings.Contains(sql, want) {
					t.Errorf("want %q in\n%s", want, sql)
				}
			}
			if fmt.Sprint(args) != fmt.Sprint(c.args) {
				t.Errorf("args = %v, want %v", args, c.args)
			}
		})
	}
}

// planCacheModeTracer records plan_cache_mode as the session has it when
// the date search's query starts.
type planCacheModeTracer struct {
	seen []string
	err  error
}

func (tr *planCacheModeTracer) TraceQueryStart(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if strings.HasPrefix(data.SQL, "SELECT id, message::text") {
		var mode string
		if err := conn.QueryRow(ctx, `SELECT current_setting('plan_cache_mode')`).Scan(&mode); err != nil {
			tr.err = err
		}
		tr.seen = append(tr.seen, mode)
	}
	return ctx
}

func (tr *planCacheModeTracer) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// The date search runs with plan_cache_mode force_custom_plan, for its
// transaction only: pgx prepares and caches statements, and a generic plan
// doesn't see the dates or the text, which could undo the measured plans.
func TestChannelDateForcesCustomPlan(t *testing.T) {
	d := testenv.Postgres(t)
	a := testenv.AddUser(t, d, "alice")
	testenv.AddConnection(t, d, "c1", a, "{}")
	msgRow(t, d, 1, "c1", a, "#a", "x", false, false, "2026-01-02 10:00")
	cfg := d.Pool.Config()
	tr := &planCacheModeTracer{}
	cfg.ConnConfig.Tracer = tr
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	traced := &db.DB{Pool: &db.Pool{Pool: pool}}

	text := "x"
	if _, err := traced.ChannelDate(ctx, "c1", "#a", "2026-01-01", "2026-01-03", "UTC", &text, nil, 10); err != nil {
		t.Fatal(err)
	}
	if tr.err != nil || len(tr.seen) != 1 || tr.seen[0] != "force_custom_plan" {
		t.Errorf("plan_cache_mode during the query = %v (error %v), want [force_custom_plan]", tr.seen, tr.err)
	}
	// SET LOCAL: the connection goes back to the default
	var after string
	if err := pool.QueryRow(ctx, `SELECT current_setting('plan_cache_mode')`).Scan(&after); err != nil || after != "auto" {
		t.Errorf("plan_cache_mode after = %q (%v), want auto", after, err)
	}
}

// msgidRow inserts log row id on conn in channel: command with IRC msgid.
// backfill runs migration 0008's SQL, which maps the logs rows that have no
// message_ids row (logged before 0007); it may run again, as here. It
// reads logs' connection_id and channel, gone since 0011, so logs is read
// through the test view logs_v that gives them back.
func backfill(t *testing.T, d *db.DB) {
	t.Helper()
	sql, err := fs.ReadFile(db.Migrations(), "migrations/0008_message_ids_from_logs.sql")
	if err != nil {
		t.Fatal(err)
	}
	exec(t, d, regexp.MustCompile(`\bFROM logs\b`).ReplaceAllString(string(sql), "FROM logs_v"))
}

// msgidRow inserts a logs row as before message_ids (0007): not mapped
// until backfill.
func msgidRow(t *testing.T, d *db.DB, id int64, conn, user, channel, command, msgid string) {
	t.Helper()
	msg := fmt.Sprintf(`{"Command":%q,"Params":[%q,"text %d"],"Prefix":{"Name":"bob"},"Tags":{"msgid":%q}}`, command, channel, id, msgid)
	exec(t, d, `INSERT INTO logs (channel_id, id, command, time, message) VALUES (test_channel_id($2, $3), $1,$4,now(),$5)`,
		id, conn, channel, command, msg)
}

// A reply's original is found by its connection and IRC msgid: the
// earliest PRIVMSG or NOTICE, never a NICK or QUIT logged per channel
// with the same msgid, and never another connection's.
func TestMessageByMsgid(t *testing.T) {
	d := testenv.Postgres(t)
	ctx := context.Background()
	a := testenv.AddUser(t, d, "alice")
	b := testenv.AddUser(t, d, "bob")
	testenv.AddConnection(t, d, "c1", a, "{}")
	testenv.AddConnection(t, d, "c2", b, "{}")
	msgidRow(t, d, 1, "c1", a, "#a", "PRIVMSG", "m1")
	msgidRow(t, d, 2, "c1", a, "#a", "NICK", "n1")
	msgidRow(t, d, 3, "c1", a, "#b", "NICK", "n1")
	msgidRow(t, d, 4, "c1", a, "#a", "NOTICE", "m4")
	msgidRow(t, d, 5, "c2", b, "#a", "PRIVMSG", "m5")
	msgidRow(t, d, 6, "c1", a, "#b", "PRIVMSG", "m1")
	backfill(t, d)
	for _, tc := range []struct {
		conn, msgid string
		id          int64
		ok          bool
	}{
		{"c1", "m1", 1, true},
		{"c1", "m4", 4, true},
		{"c1", "n1", 0, false},
		{"c1", "m5", 0, false},
		{"c1", "nope", 0, false},
		{"c2", "m5", 5, true},
	} {
		m, ok, err := d.MessageByMsgid(ctx, tc.conn, tc.msgid)
		if err != nil || ok != tc.ok || (ok && m.MessageId != tc.id) {
			t.Errorf("%s %s: %d %v %v, want %d %v", tc.conn, tc.msgid, m.MessageId, ok, err, tc.id, tc.ok)
		}
	}
	m, _, _ := d.MessageByMsgid(ctx, "c1", "m1")
	var got struct{ Tags struct{ Msgid string } }
	if json.Unmarshal(m.Message, &got) != nil || got.Tags.Msgid != "m1" || m.ConnectionId != "c1" {
		t.Errorf("message = %s on %s", m.Message, m.ConnectionId)
	}
}

// logged logs a PRIVMSG with msgid on conn in channel through InsertLog,
// so message_ids is filled as in production, and returns its id.
func logged(t *testing.T, d *db.DB, conn, channel, msgid string) int64 {
	t.Helper()
	id, err := d.InsertLog(context.Background(), db.LogEntry{Connection: conn, Command: "PRIVMSG",
		Message: []byte(fmt.Sprintf(`{"Command":"PRIVMSG","Params":[%q,"text %s"],"Prefix":{"Name":"bob"},"Tags":{"msgid":%q}}`, channel, msgid, msgid)),
		Time:    1700000000}, []string{channel}, false)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func wantFound(t *testing.T, d *db.DB, conn, msgid string, id int64) {
	t.Helper()
	m, ok, err := d.MessageByMsgid(context.Background(), conn, msgid)
	var got struct{ Tags struct{ Msgid string } }
	if err != nil || !ok || m.MessageId != id || json.Unmarshal(m.Message, &got) != nil || got.Tags.Msgid != msgid || m.ConnectionId != conn {
		t.Errorf("%s %s: %d %v %v %s, want id %d", conn, msgid, m.MessageId, ok, err, m.Message, id)
	}
}

// Two connections (two lierc users) log the same msgid: each gets its own.
func TestMessageByMsgidOwnConnection(t *testing.T) {
	d := testenv.Postgres(t)
	a, b := testenv.AddUser(t, d, "alice"), testenv.AddUser(t, d, "bob")
	testenv.AddConnection(t, d, "c1", a, "{}")
	testenv.AddConnection(t, d, "c2", b, "{}")
	i1, i2 := logged(t, d, "c1", "#a", "x"), logged(t, d, "c2", "#a", "x")
	wantFound(t, d, "c1", "x", i1)
	wantFound(t, d, "c2", "x", i2)
}

// There's no fallback to logs: a row logged before message_ids (0007) is
// found only once 0008 has mapped it.
func TestMessageByMsgidNoFallback(t *testing.T) {
	d := testenv.Postgres(t)
	a := testenv.AddUser(t, d, "alice")
	testenv.AddConnection(t, d, "c1", a, "{}")
	msgidRow(t, d, 1, "c1", a, "#a", "PRIVMSG", "old")
	if _, ok, err := d.MessageByMsgid(context.Background(), "c1", "old"); ok || err != nil {
		t.Errorf("unmapped: %v %v, want not found", ok, err)
	}
	backfill(t, d)
	wantFound(t, d, "c1", "old", 1)
}

// Migration 0008 maps the PRIVMSG and NOTICE rows in logs that have a
// msgid and no message_ids row, under their own connection's channel;
// it skips other commands, maps nothing twice, and drops the logs msgid
// index.
func TestBackfillMessageIDs(t *testing.T) {
	d := testenv.Postgres(t)
	ctx := context.Background()
	a, b := testenv.AddUser(t, d, "alice"), testenv.AddUser(t, d, "bob")
	testenv.AddConnection(t, d, "c1", a, "{}")
	testenv.AddConnection(t, d, "c2", b, "{}")
	msgidRow(t, d, 1001, "c1", a, "#a", "PRIVMSG", "p1")
	msgidRow(t, d, 1002, "c1", a, "#a", "NICK", "k1")
	msgidRow(t, d, 1003, "c1", a, "#b", "NOTICE", "n1")
	msgidRow(t, d, 1004, "c2", b, "#a", "PRIVMSG", "p1") // bob's copy
	exec(t, d, `INSERT INTO logs (channel_id, id, command, time, message) VALUES (test_channel_id('c1', '#a'), 1005, 'PRIVMSG', now(), '{"Command":"PRIVMSG","Params":["#a","no tags"]}')`)
	id6 := logged(t, d, "c1", "#a", "p6") // logged after 0007: mapped already
	backfill(t, d)
	backfill(t, d) // again: nothing twice
	// ordered by log_id: the logger's (from the sequence) before the explicit ids
	want := []string{fmt.Sprintf("c1 #a p6 %d", id6), "c1 #a p1 1001", "c1 #b n1 1003", "c2 #a p1 1004"}
	if got := msgidRows(t, d); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("message_ids:\n%v\nwant:\n%v", got, want)
	}
	var n int
	d.Pool.QueryRow(ctx, `SELECT count(*) FROM pg_indexes WHERE indexname = 'logs_connection_id_msgid_idx'`).Scan(&n)
	if n != 0 {
		t.Error("logs_connection_id_msgid_idx is still there")
	}
}

// The lookups use their indexes.
func TestMessageByMsgidIndexes(t *testing.T) {
	d := testenv.Postgres(t)
	ctx := context.Background()
	a := testenv.AddUser(t, d, "alice")
	testenv.AddConnection(t, d, "c1", a, "{}")
	for i := 0; i < 50; i++ {
		logged(t, d, "c1", "#a", fmt.Sprint("f", i))
	}
	exec(t, d, `INSERT INTO message_ids (channel_id, msgid, log_id) SELECT (SELECT id FROM channels LIMIT 1), 'g' || g, g + 100000 FROM generate_series(1, 3000) g`)
	exec(t, d, `ANALYZE message_ids`)
	plan := func(sql string, args ...any) string {
		rows, err := d.Pool.Query(ctx, "EXPLAIN "+sql, args...)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var p string
		for rows.Next() {
			var line string
			if err := rows.Scan(&line); err != nil {
				t.Fatal(err)
			}
			p += line + "\n"
		}
		return p
	}
	lookup, largs, err := db.MessageIDsLookupSQL("c1", "f3")
	if err != nil {
		t.Fatal(err)
	}
	if p := plan(lookup, largs...); !strings.Contains(p, "message_ids_msgid_idx") {
		t.Errorf("message_ids lookup doesn't use message_ids_msgid_idx:\n%s", p)
	}
}

// Backlog pages match a brute-force answer — every id of the channel
// below before, newest first, the first limit — for every before and
// limit, with two channels' ids interleaved. A characterization of
// channel_logs(_before) before they moved to Go.
func TestChannelLogsPaging(t *testing.T) {
	d := testenv.Postgres(t)
	ctx := context.Background()
	a := testenv.AddUser(t, d, "alice")
	testenv.AddConnection(t, d, "c1", a, "{}")
	var all []int64 // #a's ids, oldest first
	for i := 0; i < 37; i++ {
		for _, ch := range []string{"#a", "#b"} {
			id := logged(t, d, "c1", ch, fmt.Sprintf("%s-%d", ch[1:], i))
			if ch == "#a" {
				all = append(all, id)
			}
		}
	}
	want := func(before int64, limit int) []int64 {
		out := []int64{}
		for i := len(all) - 1; i >= 0 && len(out) < limit; i-- {
			if all[i] < before {
				out = append(out, all[i])
			}
		}
		return out
	}
	check := func(what string, got []db.Message, err error, w []int64) {
		t.Helper()
		if err != nil || !eq(ids(got, mid), w) {
			t.Errorf("%s: %v %v, want %v", what, ids(got, mid), err, w)
			return
		}
		for _, m := range got {
			var msg struct{ Params []string }
			if json.Unmarshal(m.Message, &msg) != nil || len(msg.Params) < 1 || msg.Params[0] != "#a" || m.ConnectionId != "c1" {
				t.Errorf("%s: message %d is %s on %s", what, m.MessageId, m.Message, m.ConnectionId)
			}
		}
	}
	for _, limit := range []int{1, 2, 3, 4, 5, 6, 9, 10, 11, 37, 40} {
		got, err := d.ChannelLogs(ctx, "c1", "#a", limit)
		check(fmt.Sprintf("newest %d", limit), got, err, want(1<<30, limit))
		for before := all[0] - 1; before <= all[len(all)-1]+2; before++ {
			got, err := d.ChannelLogsBefore(ctx, "c1", "#a", int32(before), limit)
			check(fmt.Sprintf("before %d, %d", before, limit), got, err, want(before, limit))
		}
	}
}
