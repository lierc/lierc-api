package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/lierc/lierc-api/internal/db"
	"github.com/lierc/lierc-api/internal/testenv"
)

// dateResult is a date search's response body.
type dateResult struct {
	Messages []struct {
		MessageId    int64
		Message      json.RawMessage
		ConnectionId string
		Highlight    *bool
	} `json:"messages"`
	Truncated *bool `json:"truncated"`
}

// search GETs a date search that should succeed, returning its body.
func (e *env) search(path, user string) dateResult {
	e.t.Helper()
	c, b := e.getJSON(path, user)
	if c != 200 {
		e.t.Fatalf("GET %s: %d %s", path, c, b)
	}
	var r dateResult
	if err := json.Unmarshal([]byte(b), &r); err != nil || r.Messages == nil || r.Truncated == nil {
		e.t.Fatalf("GET %s: body %s: %v", path, b, err)
	}
	return r
}

func searchSetup(t *testing.T) (*env, string) {
	e := setup(t)
	a := testenv.AddUser(t, e.db, "alice")
	testenv.AddConnection(t, e.db, "c1", a, "{}")
	for i, text := range []string{"running late again", "something else", "more things"} {
		sender := "alice"
		if i == 1 {
			sender = "bob"
		}
		e.exec(`INSERT INTO logs (channel_id, id, command, time, message) VALUES (test_channel_id('c1', '#a'), $1,'PRIVMSG','2026-01-02 10:00',
			jsonb_build_object('Command','PRIVMSG','Params',jsonb_build_array('#a',$2::text),'Prefix',jsonb_build_object('Name',$3::text)))`, i+1, text, sender)
	}
	return e, a
}

const datePath = "/connection/c1/channel/%23a/date/2026-01-01/2026-01-03"

func resultIDs(t *testing.T, r dateResult) []int64 {
	t.Helper()
	out := []int64{}
	for _, m := range r.Messages {
		if m.ConnectionId != "c1" || m.Highlight == nil || len(m.Message) == 0 {
			t.Errorf("message %+v", m)
		}
		out = append(out, m.MessageId)
	}
	return out
}

func TestDateSearch(t *testing.T) {
	e, a := searchSetup(t)
	for path, want := range map[string]string{
		datePath:                        "[1 2 3]",
		datePath + "?text=late%20again": "[1]",
		datePath + "?sender=bob":        "[2]",
		datePath + "?text=":             "[1 2 3]",
	} {
		r := e.search(path, a)
		if got := resultIDs(t, r); fmt.Sprint(got) != want || *r.Truncated {
			t.Errorf("%s: %v (truncated %v), want %s", path, got, *r.Truncated, want)
		}
	}
}

func TestDateSearchErrors(t *testing.T) {
	e, a := searchSetup(t)
	base := "/connection/c1/channel/%23a/date/"
	for path, want := range map[string]string{
		base + "2026-02-30/2026-03-01": `{"status":"error","error":"Dates must be YYYY-MM-DD"}`,
		base + "20260101/2026-01-02":   `{"status":"error","error":"Dates must be YYYY-MM-DD"}`,
	} {
		e.want(path, a, 400, want)
	}
	if r := e.search(base+"2026-01-03/2026-01-01", a); len(r.Messages) != 0 {
		t.Errorf("backwards: %v", resultIDs(t, r))
	}
}

// A range may be any length: 400 days here.
func TestDateSearchAnyRange(t *testing.T) {
	e, a := searchSetup(t)
	r := e.search("/connection/c1/channel/%23a/date/2025-01-01/2026-02-04", a)
	if got := resultIDs(t, r); fmt.Sprint(got) != "[1 2 3]" || *r.Truncated {
		t.Errorf("400 days: %v (truncated %v), want [1 2 3]", got, *r.Truncated)
	}
}

// tz names the time zone the dates are days in; without it they're UTC's.
// The fixture's messages are at 10:00 UTC on 2 January: the 3rd in
// Kiritimati (UTC+14).
func TestDateSearchTimeZone(t *testing.T) {
	e, a := searchSetup(t)
	base := "/connection/c1/channel/%23a/date/"
	for path, want := range map[string]int{
		base + "2026-01-02/2026-01-02":                         3,
		base + "2026-01-02/2026-01-02?tz=UTC":                  3,
		base + "2026-01-02/2026-01-02?tz=Pacific%2FKiritimati": 0,
		base + "2026-01-03/2026-01-03?tz=Pacific%2FKiritimati": 3,
		base + "2026-01-02/2026-01-02?tz=America%2FNew_York":   3,
	} {
		if r := e.search(path, a); len(r.Messages) != want {
			t.Errorf("%s: %d messages, want %d", path, len(r.Messages), want)
		}
	}
	e.want(base+"2026-01-02/2026-01-02?tz=Mars%2FOlympus", a, 400, `{"status":"error","error":"Unknown time zone 'Mars/Olympus'"}`)
}

// Past the limit, the oldest dateLimit messages are sent, marked truncated.
func TestDateSearchTruncated(t *testing.T) {
	e, a := searchSetup(t)
	old := dateLimit
	dateLimit = 2
	t.Cleanup(func() { dateLimit = old })
	r := e.search(datePath, a)
	if got := resultIDs(t, r); fmt.Sprint(got) != "[1 2]" || !*r.Truncated {
		t.Errorf("%v (truncated %v), want [1 2], truncated", got, *r.Truncated)
	}
	dateLimit = 3
	if r := e.search(datePath, a); len(r.Messages) != 3 || *r.Truncated {
		t.Errorf("exactly the limit: %v (truncated %v)", resultIDs(t, r), *r.Truncated)
	}
}

// swapDate replaces the date search's query for one test.
func swapDate(t *testing.T, f func(s db.Store, ctx context.Context, conn, channel, from, to, tz string, text, sender *string, limit int) ([]db.Message, error)) {
	old := channelDate
	channelDate = f
	t.Cleanup(func() { channelDate = old })
}

func TestDateSearchFails(t *testing.T) {
	e, a := searchSetup(t)
	swapDate(t, func(db.Store, context.Context, string, string, string, string, string, *string, *string, int) ([]db.Message, error) {
		return nil, errors.New("boom")
	})
	e.want(datePath, a, 500, `{"status":"error","error":"internal error"}`)
}

// A browser that leaves cancels the query.
func TestDateSearchCancels(t *testing.T) {
	e, a := searchSetup(t)
	swapDate(t, func(_ db.Store, ctx context.Context, _, _, _, _, _ string, _, _ *string, _ int) ([]db.Message, error) {
		_, err := e.db.Pool.Exec(ctx, `SELECT pg_sleep(5) /* date-search-test */`)
		return nil, err
	})
	cookie := testenv.Login(t, e.db, a)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		req, _ := http.NewRequestWithContext(ctx, "GET", e.srv.URL+datePath, nil)
		req.AddCookie(&http.Cookie{Name: "chats", Value: cookie})
		if res, err := e.srv.Client().Do(req); err == nil {
			res.Body.Close()
		}
	}()
	active := func() int {
		var n int
		e.db.Pool.QueryRow(context.Background(), `SELECT count(*) FROM pg_stat_activity WHERE state = 'active' AND query LIKE '%date-search-test%' AND query NOT LIKE '%pg_stat_activity%'`).Scan(&n)
		return n
	}
	deadline := time.Now().Add(3 * time.Second)
	for active() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the query never started")
		}
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	<-done
	deadline = time.Now().Add(2 * time.Second)
	for active() > 0 {
		if time.Now().After(deadline) {
			t.Fatal("the query is still running after the browser left")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// lockLogs holds an exclusive lock on logs until the test ends, so the
// date search's query waits.
func (e *env) lockLogs() {
	e.t.Helper()
	tx, err := e.db.Pool.Begin(context.Background())
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { tx.Rollback(context.Background()) })
	if _, err := tx.Exec(context.Background(), `LOCK TABLE logs IN ACCESS EXCLUSIVE MODE`); err != nil {
		e.t.Fatal(err)
	}
}

// A search that takes too long is stopped, and the page shows why.
func TestDateSearchTimeout(t *testing.T) {
	e, a := searchSetup(t)
	old := db.ChannelDateTimeout
	db.ChannelDateTimeout = 100 * time.Millisecond
	t.Cleanup(func() { db.ChannelDateTimeout = old })
	e.lockLogs()
	for _, q := range []string{"", "?text=late", "?sender=bob", "?text=late&sender=bob"} {
		e.want(datePath+q, a, 400, `{"status":"error","error":"This search took too long; try a narrower date range or more specific words"}`)
	}
}

// A browser that leaves while the real query waits cancels it, and that
// isn't the search taking too long.
func TestDateSearchCancelsQuery(t *testing.T) {
	e, a := searchSetup(t)
	e.lockLogs()
	cookie := testenv.Login(t, e.db, a)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan int, 1)
	go func() {
		req, _ := http.NewRequestWithContext(ctx, "GET", e.srv.URL+datePath+"?text=late", nil)
		req.AddCookie(&http.Cookie{Name: "chats", Value: cookie})
		res, err := e.srv.Client().Do(req)
		if err != nil {
			done <- 0
			return
		}
		res.Body.Close()
		done <- res.StatusCode
	}()
	waiting := func() int {
		var n int
		e.db.Pool.QueryRow(context.Background(), `SELECT count(*) FROM pg_stat_activity
			WHERE wait_event_type = 'Lock' AND query LIKE '%websearch_to_tsquery%' AND query NOT LIKE '%pg_stat_activity%'`).Scan(&n)
		return n
	}
	deadline := time.Now().Add(3 * time.Second)
	for waiting() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the query never started")
		}
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	if code := <-done; code != 0 {
		t.Errorf("the browser that left got a %d", code)
	}
	deadline = time.Now().Add(2 * time.Second)
	for waiting() > 0 {
		if time.Now().After(deadline) {
			t.Fatal("the query is still waiting after the browser left")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestDateSearchOwner(t *testing.T) {
	e, _ := searchSetup(t)
	b := testenv.AddUser(t, e.db, "bob")
	e.want(datePath, b, 401, `{"status":"error","error":"Invalid connection id 'c1'"}`)
}

// A client that stops reading (a frozen tab) mustn't hold the response
// open: the write has a deadline.
func TestDateSearchStalledClient(t *testing.T) {
	e, a := searchSetup(t)
	old := dateWriteTimeout
	dateWriteTimeout = 200 * time.Millisecond
	t.Cleanup(func() { dateWriteTimeout = old })
	big := json.RawMessage(`{"Params":["#a","` + strings.Repeat("x", 64<<10) + `"]}`)
	written := make(chan struct{})
	swapDate(t, func(db.Store, context.Context, string, string, string, string, string, *string, *string, int) ([]db.Message, error) {
		ms := make([]db.Message, 200) // ~13 MB
		for i := range ms {
			ms[i] = db.Message{MessageId: int64(i + 1), Message: big, ConnectionId: "c1"}
		}
		return ms, nil
	})
	dateWritten = func() { close(written) }
	t.Cleanup(func() { dateWritten = func() {} })
	conn, err := net.Dial("tcp", strings.TrimPrefix(e.srv.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.(*net.TCPConn).SetReadBuffer(4096)
	fmt.Fprintf(conn, "GET %s HTTP/1.1\r\nHost: x\r\nCookie: chats=%s\r\n\r\n", datePath, testenv.Login(e.t, e.db, a))
	// never read
	select {
	case <-written:
	case <-time.After(5 * time.Second):
		t.Fatal("the search is still writing to a client that stopped reading")
	}
}

// dateFixture is a search fixture in logs: c1 #a (searched) from just
// before to just after 2–3 January in New York (05:00Z on the 2nd to
// 05:00Z on the 4th), ids out of time order at 7, and matching messages
// in c1 #b and c2 #a, which a search of c1 #a mustn't return.
func dateFixture(t *testing.T) (*env, string) {
	e := setup(t)
	a := testenv.AddUser(t, e.db, "alice")
	testenv.AddConnection(t, e.db, "c1", a, "{}")
	testenv.AddConnection(t, e.db, "c2", a, "{}")
	for _, m := range []struct {
		id                       int
		conn, channel, time, cmd string
		sender                   string
		text                     *string
		highlight                bool
	}{
		{1, "c1", "#a", "2026-01-02 04:59:59Z", "PRIVMSG", "alice", ptr("cats running before the range"), false},
		{2, "c1", "#a", "2026-01-02 05:00:00Z", "PRIVMSG", "alice", ptr("the cats are running"), false},
		{3, "c1", "#a", "2026-01-02 12:00:00Z", "PRIVMSG", "bob", ptr("dogs and cats"), true},
		{4, "c1", "#a", "2026-01-02 13:00:00Z", "JOIN", "carol", nil, false},
		{5, "c1", "#a", "2026-01-03 01:00:00Z", "PRIVMSG", "Bob", ptr("cats and dogs"), false},
		{6, "c1", "#a", "2026-01-03 20:00:00Z", "NOTICE", "bob", ptr("a dog barked"), false},
		{7, "c1", "#a", "2026-01-02 06:00:00Z", "PRIVMSG", "alice", ptr("running late"), false},
		{8, "c1", "#b", "2026-01-02 12:00:00Z", "PRIVMSG", "bob", ptr("cats and dogs"), false},
		{9, "c1", "#a", "2026-01-04 04:59:59.999Z", "PRIVMSG", "alice", ptr("the"), false},
		{10, "c1", "#a", "2026-01-04 05:00:00Z", "PRIVMSG", "bob", ptr("cats"), false},
		{11, "c1", "#a", "2025-12-31 23:00:00Z", "PRIVMSG", "bob", ptr("cats"), false},
		{12, "c2", "#a", "2026-01-02 12:00:00Z", "PRIVMSG", "bob", ptr("dogs and cats"), false},
	} {
		params := []any{m.channel}
		if m.text != nil {
			params = append(params, *m.text)
		}
		msg, _ := json.Marshal(map[string]any{"Command": m.cmd, "Params": params, "Prefix": map[string]any{"Name": m.sender}})
		e.exec(`INSERT INTO logs (channel_id, id, command, time, message, highlight)
			VALUES (test_channel_id($1, $2), $3, $4, $5, $6, $7)`, m.conn, m.channel, m.id, m.cmd, m.time, string(msg), m.highlight)
	}
	return e, a
}

func ptr(s string) *string { return &s }

// The date search's results for a fixture of messages on the range's
// edges, in a time zone other than UTC, for each form of text (words,
// "phrase", or, -word, only -word, a stopword), sender (exact, case
// included), both, and the limit.
func TestDateSearchResults(t *testing.T) {
	e, a := dateFixture(t)
	search := func(from, to string, q url.Values) string {
		t.Helper()
		path := "/connection/c1/channel/%23a/date/" + from + "/" + to + "?" + q.Encode()
		r := e.search(path, a)
		return fmt.Sprintf("%v %v", resultIDs(t, r), *r.Truncated)
	}
	ny := func(kv ...string) url.Values {
		q := url.Values{"tz": {"America/New_York"}}
		for i := 0; i+1 < len(kv); i += 2 {
			q.Set(kv[i], kv[i+1])
		}
		return q
	}
	for _, c := range []struct {
		name string
		q    url.Values
		want string
	}{
		{"everything", ny(), "[2 3 4 5 6 7 9] false"},
		{"a word", ny("text", "cats"), "[2 3 5] false"},
		{"words", ny("text", "cat run"), "[2] false"},
		{"a phrase", ny("text", `"dogs and cats"`), "[3] false"},
		{"or", ny("text", "cats or dog"), "[2 3 5 6] false"},
		{"negation", ny("text", "cats -dogs"), "[2] false"},
		{"only negation", ny("text", "-dogs"), "[2 7 9] false"},
		{"a stopword", ny("text", "the"), "[] false"},
		{"sender", ny("sender", "bob"), "[3 6] false"},
		{"sender's case", ny("sender", "Bob"), "[5] false"},
		{"sender in another case", ny("sender", "BOB"), "[] false"},
		{"sender of a join", ny("sender", "carol"), "[4] false"},
		{"text and sender", ny("text", "dogs", "sender", "bob"), "[3 6] false"},
		{"text and sender's case", ny("text", "cats", "sender", "bob"), "[3] false"},
		{"UTC", url.Values{}, "[1 2 3 4 5 6 7] false"},
	} {
		if got := search("2026-01-02", "2026-01-03", c.q); got != c.want {
			t.Errorf("%s (%s): %s, want %s", c.name, c.q.Encode(), got, c.want)
		}
	}
	if got := search("2026-01-03", "2026-01-03", url.Values{"tz": {"Pacific/Kiritimati"}}); got != "[3 4 5] false" {
		t.Errorf("Kiritimati 3 January: %s", got)
	}
	r := e.search("/connection/c1/channel/%23a/date/2026-01-02/2026-01-03?tz=America%2FNew_York", a)
	for _, m := range r.Messages {
		if *m.Highlight != (m.MessageId == 3) {
			t.Errorf("message %d highlight %v", m.MessageId, *m.Highlight)
		}
	}
	if r := e.search("/connection/c1/channel/%23zzz/date/2026-01-02/2026-01-03", a); len(r.Messages) != 0 {
		t.Errorf("unknown channel: %v", resultIDs(t, r))
	}
	e.want("/connection/c1/channel/%23a/date/2026-01-02/2026-01-03?tz=Mars%2FOlympus&text=cats&sender=bob", a, 400,
		`{"status":"error","error":"Unknown time zone 'Mars/Olympus'"}`)

	old := dateLimit
	t.Cleanup(func() { dateLimit = old })
	dateLimit = 2
	for q, want := range map[string]string{
		"":             "[2 3] true",
		"text=cats":    "[2 3] true",
		"sender=bob":   "[3 6] false",
		"text=the":     "[] false",
		"sender=alice": "[2 7] true",
	} {
		v, _ := url.ParseQuery(q)
		v.Set("tz", "America/New_York")
		if got := search("2026-01-02", "2026-01-03", v); got != want {
			t.Errorf("limit 2, %q: %s, want %s", q, got, want)
		}
	}
	dateLimit = 3
	if got := search("2026-01-02", "2026-01-03", ny("text", "cats")); got != "[2 3 5] false" {
		t.Errorf("limit 3, exactly 3 matches: %s", got)
	}
}
