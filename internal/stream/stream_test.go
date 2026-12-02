package stream

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/lierc/lierc-api/internal/auth"
	"github.com/lierc/lierc-api/internal/config"
	"github.com/lierc/lierc-api/internal/db"
	"github.com/lierc/lierc-api/internal/liercd"
	"github.com/lierc/lierc-api/internal/testenv"
)

func TestMain(m *testing.M) {
	log.SetOutput(io.Discard) // stream close / nsq logging
	testenv.Main(m)
}

const (
	testSecret = "testsecret"
	waitFor    = 10 * time.Second
)

type env struct {
	t      *testing.T
	db     *db.DB
	fake   *testenv.LiercdServer
	s      *Server
	srv    *httptest.Server
	admin  *httptest.Server // s.Admin()
	replay chan struct{}    // one value per finished replay
}

func noKeepAlive() *http.Client {
	return &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
}

// setup serves a Server talking to a fake liercd.
func setup(t *testing.T) *env {
	t.Helper()
	d := testenv.Postgres(t)
	fake := testenv.FakeLiercd(t)
	return setupWith(t, d, fake, fake.URL)
}

func setupWith(t *testing.T, d *db.DB, fake *testenv.LiercdServer, liercdURL string) *env {
	t.Helper()
	lc := &liercd.Client{BaseURL: liercdURL, HTTP: noKeepAlive()}
	s := New(config.Config{AccountTokenSecret: testSecret}, d, lc)
	s.PingInterval = time.Hour
	s.WriteTimeout = 5 * time.Second
	e := &env{t: t, db: d, fake: fake, s: s, replay: make(chan struct{}, 100)}
	s.replayed = func() { e.replay <- struct{}{} }
	mux := http.NewServeMux()
	s.Routes(mux, auth.Users{DB: d})
	e.srv = httptest.NewServer(mux)
	t.Cleanup(e.srv.Close)
	e.admin = httptest.NewServer(s.Admin())
	t.Cleanup(e.admin.Close)
	return e
}

func (e *env) addUser(name string) string {
	e.t.Helper()
	return testenv.AddUser(e.t, e.db, name)
}

func (e *env) addConn(id, user, cfg string) {
	e.t.Helper()
	testenv.AddConnection(e.t, e.db, id, user, cfg)
}

// liveConn registers a connection whose liercd status is an unregistered,
// disconnected client (one CREATE event on replay).
func (e *env) liveConn(id, user string) {
	e.addConn(id, user, `{"Host":"irc.example"}`)
	e.fake.Respond("GET", "/"+id+"/status", 200,
		fmt.Sprintf(`{"Id":%q,"Nick":"n","Config":{"Host":"irc.example"},"Status":{"Connected":false},"Registered":false}`, id))
}

// owned is body with its connection's owner added as UserId, as the
// logger sends it; unchanged when the connection has no owner, or body has
// no string ConnectionId.
func (e *env) owned(body []byte) []byte {
	var m struct{ ConnectionId string }
	if json.Unmarshal(body, &m) != nil || m.ConnectionId == "" || len(body) < 2 || body[0] != '{' {
		return body
	}
	owner, ok, err := e.db.LookupOwner(context.Background(), m.ConnectionId)
	if err != nil {
		e.t.Errorf("owner of %s: %v", m.ConnectionId, err)
		return body
	}
	if !ok {
		return body
	}
	return append([]byte(fmt.Sprintf(`{"UserId":%q,`, owner)), body[1:]...)
}

// notifyLogged runs a ListenStream into e's Deliver, as lierc-api does,
// and returns a publish for awaitSubscribed and the tests: it sends a
// "logged" payload as a NOTIFY, with its owner added (owned), as the
// logger does.
func (e *env) notifyLogged() func(channel string, body []byte) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		e.db.ListenStream(ctx, 10*time.Millisecond, e.s.Deliver, func(error) {})
	}()
	e.t.Cleanup(func() { cancel(); <-done })
	return func(channel string, body []byte) {
		if channel != "logged" {
			e.t.Fatalf("notifyLogged's publish sends only logged, not %s", channel)
		}
		if err := e.db.NotifyLogged(context.Background(), e.owned(body)); err != nil {
			e.t.Errorf("NotifyLogged: %v", err)
		}
	}
}

type event struct {
	typ, data, id string
	hasID         bool
}

type client struct {
	t      *testing.T
	id     string // from the stream's stream event
	resp   *http.Response
	events chan event
	errc   chan error
}

func (e *env) get(path, user string, hdr ...string) *http.Response {
	e.t.Helper()
	req, _ := http.NewRequest("GET", e.srv.URL+path, nil)
	if user != "" {
		req.AddCookie(&http.Cookie{Name: "chats", Value: testenv.Login(e.t, e.db, user)})
	}
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	res, err := noKeepAlive().Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	return res
}

// adminGet fetches path from the admin listener.
func (e *env) adminGet(path string) *http.Response {
	e.t.Helper()
	res, err := noKeepAlive().Get(e.admin.URL + path)
	if err != nil {
		e.t.Fatal(err)
	}
	return res
}

// post sends an empty POST to path, logged in as user unless user is "".
func (e *env) post(path, user string) *http.Response {
	e.t.Helper()
	req, _ := http.NewRequest("POST", e.srv.URL+path, nil)
	if user != "" {
		req.AddCookie(&http.Cookie{Name: "chats", Value: testenv.Login(e.t, e.db, user)})
	}
	res, err := noKeepAlive().Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	res.Body.Close()
	return res
}

// open starts a stream, checks the padding, and parses events in the
// background. Every event must be well-formed or the client records an error.
func (e *env) open(user string) *client {
	e.t.Helper()
	return e.openRes(e.get("/events", user, "User-Agent", "test-agent"))
}

// openToken is open, logged in with a login token.
func (e *env) openToken(token string) *client {
	e.t.Helper()
	req, _ := http.NewRequest("GET", e.srv.URL+"/events", nil)
	req.AddCookie(&http.Cookie{Name: "chats", Value: token})
	res, err := noKeepAlive().Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	return e.openRes(res)
}

func (e *env) openRes(res *http.Response) *client {
	e.t.Helper()
	if res.StatusCode != 200 {
		b, _ := io.ReadAll(res.Body)
		e.t.Fatalf("stream status %d: %s", res.StatusCode, b)
	}
	c := &client{t: e.t, resp: res, events: make(chan event, 10000), errc: make(chan error, 1)}
	e.t.Cleanup(c.close)
	br := bufio.NewReader(res.Body)
	pad := make([]byte, len(padding))
	if _, err := io.ReadFull(br, pad); err != nil || string(pad) != padding {
		e.t.Fatalf("padding = %q, %v", pad, err)
	}
	go c.parse(br)
	ev := c.next()
	var hello struct {
		Id string `json:"id"`
	}
	if ev.typ != "stream" || json.Unmarshal([]byte(ev.data), &hello) != nil || hello.Id == "" {
		e.t.Fatalf("first event %+v, want stream with an id", ev)
	}
	c.id = hello.Id
	return c
}

// lastID is the last_id of a ping event.
func lastID(t *testing.T, ev event) int64 {
	t.Helper()
	var p struct {
		LastID *int64 `json:"last_id"`
	}
	if ev.typ != "ping" || json.Unmarshal([]byte(ev.data), &p) != nil || p.LastID == nil {
		t.Fatalf("event %+v, want ping with last_id", ev)
	}
	return *p.LastID
}

func (c *client) close() { c.resp.Body.Close() }

var fieldRE = regexp.MustCompile(`^(event|data|id): (.*)$`)

func (c *client) parse(br *bufio.Reader) {
	defer close(c.events)
	line := func() (string, error) {
		l, err := br.ReadString('\n')
		if err != nil {
			return "", err
		}
		return strings.TrimSuffix(l, "\n"), nil
	}
	fail := func(f string, a ...any) {
		select {
		case c.errc <- fmt.Errorf(f, a...):
		default:
		}
	}
	for {
		l, err := line()
		if err != nil {
			return
		}
		m := fieldRE.FindStringSubmatch(l)
		if m == nil || m[1] != "event" {
			fail("expected event line, got %q", l)
			return
		}
		ev := event{typ: m[2]}
		l, err = line()
		if err != nil {
			fail("truncated event %q", ev.typ)
			return
		}
		m = fieldRE.FindStringSubmatch(l)
		if m == nil || m[1] != "data" {
			fail("expected data line, got %q", l)
			return
		}
		ev.data = m[2]
		l, err = line()
		if err != nil {
			fail("truncated event %q", ev.typ)
			return
		}
		if m = fieldRE.FindStringSubmatch(l); m != nil && m[1] == "id" {
			ev.id, ev.hasID = m[2], true
			if l, err = line(); err != nil {
				fail("truncated event %q", ev.typ)
				return
			}
		}
		if l != "" {
			fail("expected blank line, got %q", l)
			return
		}
		c.events <- ev
	}
}

func (c *client) checkErr() {
	c.t.Helper()
	select {
	case err := <-c.errc:
		c.t.Fatal(err)
	default:
	}
}

func (c *client) next() event {
	c.t.Helper()
	select {
	case ev, ok := <-c.events:
		if !ok {
			c.checkErr()
			c.t.Fatal("stream closed")
		}
		return ev
	case <-time.After(waitFor):
		c.t.Fatal("timed out waiting for event")
	}
	return event{}
}

// nextIRC skips pings and NSQ readiness probes.
func (c *client) nextIRC() event {
	c.t.Helper()
	for {
		ev := c.next()
		if ev.typ == "irc" && !strings.Contains(ev.data, `"probe"`) {
			return ev
		}
	}
}

func (e *env) waitReplay() {
	e.t.Helper()
	select {
	case <-e.replay:
	case <-time.After(waitFor):
		e.t.Fatal("replay did not finish")
	}
}

// replayEvents waits for the stream's replay to finish, then pings all
// streams and returns the events before that ping.
func (e *env) replayEvents(c *client) []event {
	e.t.Helper()
	if ev := c.next(); ev.typ != "ping" {
		e.t.Fatalf("first event %q, want ping", ev.typ)
	}
	e.waitReplay()
	e.s.pingAll()
	var evs []event
	for {
		ev := c.next()
		if ev.typ == "ping" {
			return evs
		}
		evs = append(evs, ev)
	}
}

// openReplayed opens a stream and consumes its replay, so later events are live.
func (e *env) openReplayed(user string) *client {
	e.t.Helper()
	c := e.open(user)
	e.replayEvents(c)
	return c
}

func poll(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(waitFor)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (s *Server) count(user string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.streams[user])
}

func TestStats(t *testing.T) {
	e := setup(t)
	a, b := e.addUser("alice"), e.addUser("bob")
	e.open(a)
	e.open(a)
	e.open(b)

	readJSON := func(res *http.Response) string {
		t.Helper()
		defer res.Body.Close()
		if ct := res.Header.Get("Content-Type"); ct != "application/javascript;charset=utf-8" {
			t.Errorf("Content-Type = %q", ct)
		}
		body, _ := io.ReadAll(res.Body)
		return string(body)
	}

	res := e.adminGet("/stats")
	if body := readJSON(res); res.StatusCode != 200 {
		t.Fatalf("stats %d %s", res.StatusCode, body)
	} else {
		var got map[string]int
		json.Unmarshal([]byte(body), &got)
		if len(got) != 2 || got[a] != 2 || got[b] != 1 {
			t.Errorf("stats = %s", body)
		}
	}

	res = e.adminGet("/stats?user=" + a)
	body := readJSON(res)
	var details []map[string]any
	if err := json.Unmarshal([]byte(body), &details); err != nil || len(details) != 2 {
		t.Fatalf("user stats = %s", body)
	}
	for _, d := range details {
		created, ok := d["created"].(float64)
		if d["remote"] != "127.0.0.1" || d["agent"] != "test-agent" || !ok ||
			created != float64(int64(created)) || time.Since(time.Unix(int64(created), 0)) > time.Minute {
			t.Errorf("detail = %v", d)
		}
	}

	res = e.adminGet("/stats?user=nobody")
	if body := readJSON(res); body != "[]" {
		t.Errorf("unknown user stats = %s", body)
	}

	// Routes has no /stats: it is on the admin listener.
	res = e.get("/stats", "")
	res.Body.Close()
	if res.StatusCode != 404 {
		t.Errorf("public /stats: %d, want 404", res.StatusCode)
	}
	// The admin listener serves nothing else.
	for _, path := range []string{"/", "/stats/x"} {
		res := e.adminGet(path)
		res.Body.Close()
		if res.StatusCode != 404 {
			t.Errorf("admin %s: %d, want 404", path, res.StatusCode)
		}
	}
}

func TestUnauthorized(t *testing.T) {
	e := setup(t)
	// no cookie, and a token no login has
	for user, hdr := range map[string][]string{"": nil, "unknown token": {"Cookie", "chats=" + strings.Repeat("A", 43)}} {
		res := e.get("/events", "", hdr...)
		body, _ := io.ReadAll(res.Body)
		res.Body.Close()
		if res.StatusCode != 401 || string(body) != `{"status":"error","error":"unauthorized"}` ||
			res.Header.Get("Content-Type") != "application/javascript;charset=utf-8" {
			t.Errorf("user %q: %d %q %s", user, res.StatusCode, res.Header.Get("Content-Type"), body)
		}
	}
}

// Signups use relaychat before confirming their email: unconfirmed,
// confirmed and grandfathered (NULL) users all get a stream.
func TestUnverifiedAllowed(t *testing.T) {
	e := setup(t)
	u := e.addUser("newbie")
	setVerified := func(v any) {
		if _, err := e.db.Pool.Exec(context.Background(), `UPDATE users SET verified=$2 WHERE id=$1`, u, v); err != nil {
			t.Fatal(err)
		}
	}
	for _, v := range []any{false, true, nil} {
		setVerified(v)
		res := e.get("/events", u)
		res.Body.Close() // a stream: don't read it
		if res.StatusCode != 200 {
			t.Errorf("verified %v: %d, want 200", v, res.StatusCode)
		}
	}
}

func TestHandshake(t *testing.T) {
	e := setup(t)
	u := e.addUser("alice")
	res := e.get("/events", u)
	defer res.Body.Close()
	if res.StatusCode != 200 {
		t.Fatalf("status %d", res.StatusCode)
	}
	if ct := res.Header.Get("Content-Type"); ct != "text/event-stream;charset=utf-8" {
		t.Errorf("Content-Type = %q", ct)
	}
	br := bufio.NewReader(res.Body)
	pad := make([]byte, len(padding))
	if _, err := io.ReadFull(br, pad); err != nil || string(pad) != padding {
		t.Fatalf("padding = %q %v", pad, err)
	}
	readEvent := func() []byte {
		ev := make([]byte, 0, 64)
		for !strings.HasSuffix(string(ev), "\n\n") {
			b, err := br.ReadByte()
			if err != nil {
				t.Fatal(err)
			}
			ev = append(ev, b)
		}
		return ev
	}
	if ev := readEvent(); !regexp.MustCompile(`^event: stream\ndata: \{"id":"[^"]+"\}\n\n$`).Match(ev) {
		t.Errorf("stream event = %q", ev)
	}
	if ping := readEvent(); !regexp.MustCompile(`^event: ping\ndata: \{"time":\d{10}(\.\d+)?,"last_id":0\}\n\n$`).Match(ping) {
		t.Errorf("ping = %q", ping)
	}
}

func statusJSON(id, nick string, registered, connected bool, extra string) string {
	return fmt.Sprintf(`{"Id":%q,"Nick":%q,"Registered":%t,"Status":{"Connected":%t}%s}`,
		id, nick, registered, connected, extra)
}

func nicks(n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("nick%03d", i)
	}
	return out
}

type irc struct {
	ConnectionId json.RawMessage
	Message      struct {
		Command string
		Prefix  struct{ Name json.RawMessage }
		Params  []json.RawMessage
		Time    json.RawMessage
	}
}

// line renders an irc event as "conn prefix COMMAND [params]" with raw JSON.
func decodeIRC(t *testing.T, ev event) (irc, string) {
	t.Helper()
	if ev.typ != "irc" || ev.hasID {
		t.Fatalf("unexpected event %+v", ev)
	}
	var m irc
	if err := json.Unmarshal([]byte(ev.data), &m); err != nil {
		t.Fatalf("decode %q: %v", ev.data, err)
	}
	var tm float64
	if err := json.Unmarshal(m.Message.Time, &tm); err != nil || time.Since(time.Unix(int64(tm), 0)) > time.Minute {
		t.Errorf("Time = %s", m.Message.Time)
	}
	var ps []string
	for _, p := range m.Message.Params {
		ps = append(ps, string(p))
	}
	return m, fmt.Sprintf("%s %s %s [%s]", m.ConnectionId, m.Message.Prefix.Name, m.Message.Command, strings.Join(ps, ","))
}

var stepOf = map[string]int{
	"001": 1, "005": 1, "CAP": 1,
	"JOIN": 2,
	"332":  3, "333": 3,
	"353": 4, "366": 4,
	"352": 5,
	"324": 6,
	"761": 7,
}

func TestReplayOrder(t *testing.T) {
	e := setup(t)
	u := e.addUser("alice")
	n := nicks(120)
	nj, _ := json.Marshal(n)
	e.addConn("c1", u, `{"Host":"irc.one"}`)
	e.fake.Respond("GET", "/c1/status", 200, statusJSON("c1", "me1", true, true, `,
		"Config":{"Alias":"Net1","Host":"irc.one","Port":6697},
		"Isupport":["A=1","B=2","C","D=4","E","F","G","H","I","J","K","L","M","N=a=b"],"CapsAcked":["sasl","multi-prefix"],
		"Channels":[
			{"Name":"#a","Mode":"+nt","Topic":{"Topic":"hello","User":"bob!b@h","Time":1700000000},"Nicks":`+string(nj)+`},
			{"Name":"#b","Mode":"","Topic":{"Topic":"","User":"","Time":0},"Nicks":["x","y","z"]}]`))
	e.addConn("c2", u, `{"Host":"irc.two"}`)
	e.fake.Respond("GET", "/c2/status", 200, statusJSON("c2", "me2", true, false, `,
		"Config":{"Alias":"","Host":"irc.two","Port":6667},"Isupport":[],
		"Channels":[{"Name":"#c","Mode":"+s","Topic":{"Topic":"t2","User":"carol","Time":1700000001}}]`))
	e.addConn("c3", u, `{"Host":"irc.three"}`)
	e.fake.Respond("GET", "/c3/status", 200, statusJSON("c3", "me3", false, true, `,
		"Config":{"Host":"irc.three"},"Isupport":["X=1"],
		"Channels":[{"Name":"#d","Mode":"+n","Topic":{"Topic":"t3","User":"dan","Time":1},"Nicks":["q"]}]`))

	c := e.open(u)
	evs := e.replayEvents(c)
	checkSnapshot(t, evs[0], map[string]string{
		// the server (Host, Port) comes along, for the UI's share links;
		// a status without a port leaves Port out
		// a registered connection's channels come too, so the UI drops
		// ones left while it was away; an unregistered one (c3) has none
		"c1": `{"Id":"c1","Name":"Net1","Nick":"me1","Connected":true,"Host":"irc.one","Port":6697,"Channels":["#a","#b"]}`,
		"c2": `{"Id":"c2","Name":"irc.two","Nick":"me2","Connected":false,"Host":"irc.two","Port":6667,"Channels":["#c"]}`,
		"c3": `{"Id":"c3","Name":"irc.three","Nick":"me3","Connected":true,"Host":"irc.three"}`,
	})
	evs = evs[1:]

	perConn := map[string][]string{}
	last := 0
	for _, ev := range evs {
		m, line := decodeIRC(t, ev)
		step, ok := stepOf[m.Message.Command]
		if !ok || step < last {
			t.Errorf("event out of step order: %s", line)
		}
		last = step
		perConn[string(m.ConnectionId)] = append(perConn[string(m.ConnectionId)], line)
	}

	q := func(s string) string { b, _ := json.Marshal(s); return string(b) }
	names := func(from, to int) string { return q(strings.Join(n[from:to], " ")) }
	want := map[string][]string{
		`"c1"`: {
			`"c1" "liercd" 001 ["me1","Welcome to the Internet Relay Network me1"]`,
			// a token per param, 13 to a line, then the trailing text
			`"c1" "liercd" 005 ["me1","A=1","B=2","C","D=4","E","F","G","H","I","J","K","L","M","are supported by this server"]`,
			`"c1" "liercd" 005 ["me1","N=a=b","are supported by this server"]`,
			`"c1" "liercd" CAP ["me1","ACK","sasl multi-prefix"]`,
			`"c1" "me1" JOIN ["#a"]`,
			`"c1" "me1" JOIN ["#b"]`,
			`"c1" "liercd" 332 ["me1","#a","hello"]`,
			`"c1" "liercd" 333 ["me1","#a","bob!b@h","1700000000"]`,
			`"c1" "liercd" 353 ["me1","=","#a",` + names(0, 50) + `]`,
			`"c1" "liercd" 353 ["me1","=","#a",` + names(50, 100) + `]`,
			`"c1" "liercd" 353 ["me1","=","#a",` + names(100, 120) + `]`,
			`"c1" "liercd" 366 ["me1","#a","End of /NAMES list."]`,
			`"c1" "liercd" 353 ["me1","=","#b","x y z"]`,
			`"c1" "liercd" 366 ["me1","#b","End of /NAMES list."]`,
			`"c1" "liercd" 324 ["me1","#a","+nt"]`,
		},
		`"c2"`: {
			`"c2" "liercd" 001 ["me2","Welcome to the Internet Relay Network me2"]`,
			`"c2" "me2" JOIN ["#c"]`,
			`"c2" "liercd" 332 ["me2","#c","t2"]`,
			`"c2" "liercd" 333 ["me2","#c","carol","1700000001"]`,
			`"c2" "liercd" 324 ["me2","#c","+s"]`,
		},
	}
	for id, w := range want {
		got := perConn[id]
		if strings.Join(got, "\n") != strings.Join(w, "\n") {
			t.Errorf("%s events:\n%s\nwant:\n%s", id, strings.Join(got, "\n"), strings.Join(w, "\n"))
		}
	}
	if len(perConn) != len(want) {
		t.Errorf("connections in replay: %v", perConn)
	}
	c.checkErr()
}

// checkSnapshot checks ev is the replay's connections event and lists
// exactly want, by id (rows come back in no set order).
func checkSnapshot(t *testing.T, ev event, want map[string]string) {
	t.Helper()
	if ev.typ != "connections" || ev.hasID {
		t.Fatalf("first replay event %+v, want connections", ev)
	}
	var list []json.RawMessage
	if err := json.Unmarshal([]byte(ev.data), &list); err != nil {
		t.Fatalf("connections %q: %v", ev.data, err)
	}
	got := map[string]string{}
	for _, raw := range list {
		var c struct{ Id string }
		json.Unmarshal(raw, &c)
		got[c.Id] = string(raw)
	}
	if len(got) != len(want) {
		t.Errorf("connections %s, want %v", ev.data, want)
	}
	for id, w := range want {
		if got[id] != w {
			t.Errorf("connection %s: %s, want %s", id, got[id], w)
		}
	}
}

func TestReplayRecreates(t *testing.T) {
	e := setup(t)
	u := e.addUser("alice")
	cfg := `{"Host":"irc.x","Nick":"n4","Channels":["#z"]}`
	e.addConn("c4", u, cfg)
	e.fake.SetStatus("c4", statusJSON("c4", "n4", false, false, `,"Config":{"Host":"irc.x"}`))

	c := e.open(u)
	evs := e.replayEvents(c)
	if len(evs) != 1 {
		t.Fatalf("events = %v", evs)
	}
	checkSnapshot(t, evs[0], map[string]string{
		"c4": `{"Id":"c4","Name":"irc.x","Nick":"n4","Connected":false,"Host":"irc.x"}`,
	})
	var created bool
	for _, call := range e.fake.Calls() {
		if call.Method == "POST" && call.Path == "/c4/create" {
			created = true
			if !testenv.SameJSON(call.Body, cfg) {
				t.Errorf("create body = %q, want %q", call.Body, cfg)
			}
		}
	}
	if !created {
		t.Errorf("no create call: %v", e.fake.Calls())
	}
}

// R4: one failing connection suppresses the whole replay; the stream stays open.
func TestReplayOneConnectionFails(t *testing.T) {
	e := setup(t)
	u := e.addUser("alice")
	e.liveConn("c1", u)
	e.addConn("c5", u, `{"Host":"irc.bad"}`)
	e.fake.Respond("GET", "/c5/status", 500, "boom")
	e.fake.Respond("POST", "/c5/create", 500, "boom")

	c := e.open(u)
	if evs := e.replayEvents(c); len(evs) != 0 {
		t.Fatalf("replay events = %v", evs)
	}
	e.s.PingInterval = 5 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go e.s.Run(ctx)
	for i := 0; i < 3; i++ {
		if ev := c.next(); ev.typ != "ping" {
			t.Fatalf("event %+v, want ping", ev)
		}
	}
	if e.s.count(u) != 1 {
		t.Error("stream not registered")
	}
}

// awaitSubscribed publishes probe messages for conn until every client has
// seen one, so later messages reach every consumer's channel.
func awaitSubscribed(t *testing.T, publish func(string, []byte), conn string, cs ...*client) {
	t.Helper()
	probe := []byte(fmt.Sprintf(`{"ConnectionId":%q,"MessageId":0,"probe":true}`, conn))
	deadline := time.Now().Add(waitFor)
	for _, c := range cs {
		for seen := false; !seen; {
			if time.Now().After(deadline) {
				t.Fatal("consumers never subscribed")
			}
			publish("logged", probe)
			timeout := time.After(50 * time.Millisecond)
		drain:
			for {
				select {
				case ev := <-c.events:
					if strings.Contains(ev.data, `"probe"`) {
						seen = true
					}
				case <-timeout:
					break drain
				}
				if seen {
					break
				}
			}
		}
	}
}

func TestLiveDelivery(t *testing.T) {
	e := setup(t)
	publish := e.notifyLogged()
	a, b := e.addUser("alice"), e.addUser("bob")
	e.liveConn("ca", a)
	e.liveConn("cb", b)
	a1, a2, b1 := e.openReplayed(a), e.openReplayed(a), e.openReplayed(b)
	awaitSubscribed(t, publish, "ca", a1, a2)
	awaitSubscribed(t, publish, "cb", b1)

	msgs := []struct{ body, id string }{
		{`{"ConnectionId":"ca", "MessageId":42,"Message":{"Command":"PRIVMSG","Params":["#a","hi  there"]}}`, "42"},
		{`{"ConnectionId":"ca","MessageId":0,"Message":{}}`, ""},
		{`{"ConnectionId":"ca","Message":{}}`, ""},
		{`{"ConnectionId":"ca","MessageId":null}`, ""},
	}
	// The logger sends ConnectionId as a string and MessageId as a number;
	// anything else is logged and dropped, so none of these reach a stream.
	for _, bad := range []string{
		`{"ConnectionId":"ca","MessageId":"0"}`,
		`{"ConnectionId":"ca","MessageId":"abc"}`,
		`{"ConnectionId":"ca","MessageId":1.5}`,
		`{"ConnectionId":1,"MessageId":5}`,
	} {
		publish("logged", []byte(bad))
	}
	for _, m := range msgs {
		publish("logged", []byte(m.body))
	}
	publish("logged", []byte(`{"ConnectionId":"cb","MessageId":7}`))
	publish("logged", []byte(`{"ConnectionId":"nobody","MessageId":8}`))

	for _, c := range []*client{a1, a2} {
		for _, m := range msgs {
			ev := c.nextIRC()
			if body := string(e.owned([]byte(m.body))); ev.data != body || ev.hasID != (m.id != "") || ev.id != m.id {
				t.Errorf("got %+v, want data %s id %q", ev, m.body, m.id)
			}
		}
	}
	// bob's first live event is his own message: none of alice's reached him.
	if ev := b1.nextIRC(); ev.data != string(e.owned([]byte(`{"ConnectionId":"cb","MessageId":7}`))) || ev.id != "7" {
		t.Errorf("bob got %+v", ev)
	}
}

func TestPingLastID(t *testing.T) {
	e := setup(t)
	publish := e.notifyLogged()
	a, b := e.addUser("alice"), e.addUser("bob")
	e.liveConn("ca", a)
	e.liveConn("cb", b)
	testenv.AddLog(t, e.db, 5, "ca", a)
	testenv.AddLog(t, e.db, 9, "ca", a)
	testenv.AddLog(t, e.db, 50, "cb", b)

	ac, bc := e.open(a), e.open(b)
	if id := lastID(t, ac.next()); id != 9 {
		t.Errorf("alice handshake last_id = %d, want 9", id)
	}
	if id := lastID(t, bc.next()); id != 50 {
		t.Errorf("bob handshake last_id = %d, want 50", id)
	}
	e.waitReplay()
	e.waitReplay()
	awaitSubscribed(t, publish, "ca", ac)

	// nextPing skips replay and probe events.
	nextPing := func(c *client) int64 {
		t.Helper()
		for {
			if ev := c.next(); ev.typ == "ping" {
				return lastID(t, ev)
			}
		}
	}
	publish("logged", []byte(`{"ConnectionId":"ca","MessageId":20}`))
	if ev := ac.nextIRC(); ev.id != "20" {
		t.Fatalf("got %+v, want message 20", ev)
	}
	e.s.pingAll()
	if id := nextPing(ac); id != 20 {
		t.Errorf("alice last_id after 20 = %d", id)
	}
	if id := nextPing(bc); id != 50 {
		t.Errorf("bob last_id = %d, want 50", id)
	}

	publish("logged", []byte(`{"ConnectionId":"ca","MessageId":15}`))
	if ev := ac.nextIRC(); ev.id != "15" {
		t.Fatalf("got %+v, want message 15", ev)
	}
	e.s.pingAll()
	if id := nextPing(ac); id != 20 {
		t.Errorf("alice last_id after 15 = %d, want 20", id)
	}
	if id := nextPing(bc); id != 50 {
		t.Errorf("bob last_id = %d, want 50", id)
	}
}

// A user's second stream reuses the newest id Deliver keeps current, rather
// than querying it again.
func TestSeedSkippedWhileStreamOpen(t *testing.T) {
	e := setup(t)
	u := e.addUser("alice")
	testenv.AddLog(t, e.db, 9, "ca", u)
	c1 := e.open(u)
	if id := lastID(t, c1.next()); id != 9 {
		t.Fatalf("first stream last_id = %d, want 9", id)
	}
	testenv.AddLog(t, e.db, 30, "ca", u) // logged, but never delivered
	c2 := e.open(u)
	if id := lastID(t, c2.next()); id != 9 {
		t.Errorf("second stream last_id = %d, want 9 (not queried again)", id)
	}
	c1.close()
	c2.close()
	poll(t, "streams to close", func() bool { return e.s.count(u) == 0 })
	if id := lastID(t, e.open(u).next()); id != 30 {
		t.Errorf("stream after the last closed: last_id = %d, want 30 (queried again)", id)
	}
}

func TestLatestDroppedWithLastStream(t *testing.T) {
	e := setup(t)
	u := e.addUser("alice")
	testenv.AddLog(t, e.db, 3, "ca", u)
	c1, c2 := e.open(u), e.open(u)
	latest := func() (int64, bool) {
		e.s.mu.Lock()
		defer e.s.mu.Unlock()
		id, ok := e.s.latest[u]
		return id, ok
	}
	if id, ok := latest(); !ok || id != 3 {
		t.Fatalf("latest = %d %v, want 3", id, ok)
	}
	c1.close()
	poll(t, "first stream to close", func() bool { return e.s.count(u) == 1 })
	if _, ok := latest(); !ok {
		t.Fatal("latest dropped while a stream is open")
	}
	c2.close()
	poll(t, "latest to be dropped", func() bool { _, ok := latest(); return !ok })
}

// A user with no connections still gets a connections snapshot: empty.
func TestEmptyConnectionsSnapshot(t *testing.T) {
	e := setup(t)
	u := e.addUser("alice")
	c := e.open(u)
	lastID(t, c.next())
	e.waitReplay()
	if ev := c.next(); ev.typ != "connections" || ev.data != "[]" {
		t.Fatalf("replay %+v, want an empty connections snapshot", ev)
	}
}

func TestWakePing(t *testing.T) {
	e := setup(t)
	u := e.addUser("alice")
	testenv.AddLog(t, e.db, 7, "ca", u)
	c1, c2 := e.open(u), e.open(u)
	lastID(t, c1.next())
	lastID(t, c2.next())
	e.waitReplay()
	e.waitReplay()
	for _, c := range []*client{c1, c2} {
		if ev := c.next(); ev.typ != "connections" {
			t.Fatalf("replay %+v, want the connections snapshot", ev)
		}
	}

	if res := e.post("/events/"+c1.id+"/ping", u); res.StatusCode != 204 {
		t.Fatalf("ping status %d, want 204", res.StatusCode)
	}
	if id := lastID(t, c1.next()); id != 7 {
		t.Errorf("wake ping last_id = %d, want 7", id)
	}
	// Only c1 was pinged: c2's next ping is pingAll's, with nothing after it.
	e.s.pingAll()
	lastID(t, c1.next())
	lastID(t, c2.next())
	select {
	case ev := <-c2.events:
		t.Errorf("c2 got an extra %+v", ev)
	case <-time.After(100 * time.Millisecond):
	}
}

func TestWakePingUnknown(t *testing.T) {
	e := setup(t)
	a, b := e.addUser("alice"), e.addUser("bob")
	c := e.open(a)

	req, _ := http.NewRequest("POST", e.srv.URL+"/events/nope/ping", nil)
	req.AddCookie(&http.Cookie{Name: "chats", Value: testenv.Login(e.t, e.db, a)})
	res, err := noKeepAlive().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != 404 || string(body) != `{"status":"error","error":"unknown stream"}` {
		t.Errorf("unknown stream: %d %s", res.StatusCode, body)
	}
	if res := e.post("/events/"+c.id+"/ping", b); res.StatusCode != 404 {
		t.Errorf("bob pinging alice's stream: %d, want 404", res.StatusCode)
	}
	c.close()
	poll(t, "stream to close", func() bool { return e.s.count(a) == 0 })
	if res := e.post("/events/"+c.id+"/ping", a); res.StatusCode != 404 {
		t.Errorf("closed stream: %d, want 404", res.StatusCode)
	}
}

func TestWakePingUnauthorized(t *testing.T) {
	e := setup(t)
	u := e.addUser("alice")
	c := e.open(u)
	if res := e.post("/events/"+c.id+"/ping", ""); res.StatusCode != 401 {
		t.Errorf("no cookie: %d, want 401", res.StatusCode)
	}
}

// Two stream servers on one database (two lierc-api processes) each get
// every logged message.
func TestTwoServersBothDeliver(t *testing.T) {
	e1 := setup(t)
	publish := e1.notifyLogged()
	e2 := setupWith(t, e1.db, e1.fake, e1.fake.URL)
	e2.notifyLogged() // its own LISTEN: every NOTIFY reaches both
	u := e1.addUser("alice")
	e1.liveConn("ca", u)
	c1, c2 := e1.openReplayed(u), e2.openReplayed(u)
	awaitSubscribed(t, publish, "ca", c1, c2)

	for i := 1; i <= 20; i++ {
		publish("logged", []byte(fmt.Sprintf(`{"ConnectionId":"ca","MessageId":%d}`, i)))
	}
	for _, c := range []*client{c1, c2} {
		for i := 1; i <= 20; i++ {
			if ev := c.nextIRC(); ev.id != fmt.Sprint(i) {
				t.Fatalf("got %+v, want id %d", ev, i)
			}
		}
	}
}

func TestConcurrentWritesRace(t *testing.T) {
	e := setup(t)
	publish := e.notifyLogged()
	u := e.addUser("alice")
	e.liveConn("ca", u)
	c := e.openReplayed(u)
	awaitSubscribed(t, publish, "ca", c)

	e.s.PingInterval = time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go e.s.Run(ctx)

	const viaNotify, workers, perWorker = 300, 4, 100
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < perWorker; i++ {
				e.s.Deliver(e.owned([]byte(fmt.Sprintf(`{"ConnectionId":"ca","MessageId":%d}`, 1+w*perWorker+i))))
			}
		}(w)
	}
	for i := 0; i < viaNotify; i++ {
		publish("logged", []byte(fmt.Sprintf(`{"ConnectionId":"ca","MessageId":%d}`, 100000+i)))
	}
	wg.Wait()

	seen := map[string]bool{}
	pings := 0
	for len(seen) < viaNotify+workers*perWorker {
		ev := c.next()
		switch {
		case ev.typ == "ping":
			pings++
		case strings.Contains(ev.data, `"probe"`):
		default:
			var m struct{ MessageId json.Number }
			if err := json.Unmarshal([]byte(ev.data), &m); err != nil || m.MessageId.String() != ev.id || seen[ev.id] {
				t.Fatalf("bad event %+v", ev)
			}
			seen[ev.id] = true
		}
	}
	c.checkErr()
	if pings == 0 {
		t.Error("no pings interleaved")
	}
}

// gate forwards to the fake liercd, except that the first GET /c1/status
// blocks until the caller gives up.
func gate(t *testing.T, fake *testenv.LiercdServer, entered chan<- struct{}) string {
	var once sync.Once
	hc := noKeepAlive()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		blocked := false
		if r.Method == "GET" && r.URL.Path == "/c1/status" {
			once.Do(func() { blocked = true })
		}
		if blocked {
			entered <- struct{}{}
			<-r.Context().Done()
			return
		}
		req, _ := http.NewRequest(r.Method, fake.URL+r.URL.Path, r.Body)
		res, err := hc.Do(req)
		if err != nil {
			http.Error(w, err.Error(), 502)
			return
		}
		defer res.Body.Close()
		w.WriteHeader(res.StatusCode)
		io.Copy(w, res.Body)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func TestCloseSavesChannels(t *testing.T) {
	d := testenv.Postgres(t)
	fake := testenv.FakeLiercd(t)
	entered := make(chan struct{}, 1)
	e := setupWith(t, d, fake, gate(t, fake, entered))
	u := e.addUser("alice")
	e.addConn("c1", u, `{"Host":"irc.x","Channels":["#old"],"Nick":"me"}`)
	fake.Respond("GET", "/c1/status", 200, statusJSON("c1", "me", true, true,
		`,"Isupport":[],"Channels":[{"Name":"#a"},{"Name":"#b"}]`))
	ctx := context.Background()

	runtime.GC()
	baseline := runtime.NumGoroutine()

	c := e.open(u)
	select {
	case <-entered:
	case <-time.After(waitFor):
		t.Fatal("replay never asked liercd for status")
	}
	if _, err := d.Pool.Exec(ctx, `UPDATE users SET last_login='2000-01-01' WHERE id=$1`, u); err != nil {
		t.Fatal(err)
	}
	c.close() // disconnect mid-replay

	e.waitReplay()
	poll(t, "last_login", func() bool {
		var old bool
		d.Pool.QueryRow(ctx, `SELECT last_login < '2001-01-01' FROM users WHERE id=$1`, u).Scan(&old)
		return !old
	})
	var cfg map[string]any
	var raw []byte
	if err := d.Pool.QueryRow(ctx, `SELECT config FROM connections WHERE id='c1'`).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	json.Unmarshal(raw, &cfg)
	if fmt.Sprint(cfg["Channels"]) != "[#a #b]" || cfg["Host"] != "irc.x" || cfg["Nick"] != "me" {
		t.Errorf("config = %s", raw)
	}
	if n := e.s.count(u); n != 0 {
		t.Errorf("%d streams still registered", n)
	}
	poll(t, "goroutines to return to baseline", func() bool {
		return runtime.NumGoroutine() <= baseline
	})
}

func TestWriteTimeout(t *testing.T) {
	e := setup(t)
	e.s.WriteTimeout = 200 * time.Millisecond
	u := e.addUser("alice")
	e.liveConn("ca", u)

	conn, err := net.Dial("tcp", e.srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.(*net.TCPConn).SetReadBuffer(4096)
	fmt.Fprintf(conn, "GET /events HTTP/1.1\r\nHost: x\r\nCookie: chats=%s\r\n\r\n", testenv.Login(e.t, e.db, u))
	// Never read from conn again.

	poll(t, "stream registration", func() bool { return e.s.count(u) == 1 })
	e.waitReplay()
	e.s.mu.Lock()
	var st *stream
	for _, v := range e.s.streams[u] {
		st = v
	}
	e.s.mu.Unlock()

	big := []byte(`{"ConnectionId":"ca","pad":"` + strings.Repeat("x", 256<<10) + `"}`)
	// Deliver one message at a time (never filling the buffer) until the
	// writer stalls on the full socket.
	for i := 0; ; i++ {
		if i == 400 {
			t.Fatal("writer never stalled")
		}
		e.s.Deliver(e.owned(big))
		drained := false
		for end := time.Now().Add(100 * time.Millisecond); time.Now().Before(end); time.Sleep(time.Millisecond) {
			if len(st.out) == 0 {
				drained = true
				break
			}
		}
		if !drained || e.s.count(u) == 0 {
			break
		}
	}
	poll(t, "slow client to be dropped", func() bool { return e.s.count(u) == 0 })
}

func TestSlowClientDropped(t *testing.T) {
	e := setup(t)
	e.s.WriteTimeout = time.Hour // only the buffer rule can drop it
	u := e.addUser("alice")
	e.liveConn("ca", u)

	conn, err := net.Dial("tcp", e.srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close() // unblocks the stalled writer so the handler can finish
	conn.(*net.TCPConn).SetReadBuffer(4096)
	fmt.Fprintf(conn, "GET /events HTTP/1.1\r\nHost: x\r\nCookie: chats=%s\r\n\r\n", testenv.Login(e.t, e.db, u))
	// Never read from conn again.

	poll(t, "stream registration", func() bool { return e.s.count(u) == 1 })
	e.waitReplay()
	e.s.mu.Lock()
	var st *stream
	for _, v := range e.s.streams[u] {
		st = v
	}
	e.s.mu.Unlock()

	msg := []byte(`{"ConnectionId":"ca","pad":"` + strings.Repeat("x", 32<<10) + `"}`)
	for i := 0; e.s.count(u) == 1; i++ {
		if i == 20000 {
			t.Fatal("stream never dropped")
		}
		e.s.Deliver(e.owned(msg))
	}
	// Deregistered by the delivery that overflowed, not later by the handler.
	select {
	case <-st.done:
	default:
		t.Error("stream deregistered but not stopped")
	}
	if len(st.out) != bufferSize {
		t.Errorf("dropped with %d queued, want a full buffer (%d)", len(st.out), bufferSize)
	}
	res := e.adminGet("/stats")
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if string(body) != "{}" {
		t.Errorf("stats after drop = %s", body)
	}
}

// A replay far larger than the live buffer, to a client that reads slowly,
// must not crowd out pings and live events and get the stream dropped.
func TestLargeReplaySurvivesLiveEvents(t *testing.T) {
	e := setup(t)
	u := e.addUser("alice")
	const channels = 3000
	chans := make([]string, channels)
	long := strings.Repeat("c", 300)
	for i := range chans {
		chans[i] = fmt.Sprintf(`{"Name":"#%s%04d"}`, long, i)
	}
	e.addConn("ca", u, `{"Host":"irc.example"}`)
	e.fake.Respond("GET", "/ca/status", 200, statusJSON("ca", "me", true, true,
		`,"Isupport":[],"Channels":[`+strings.Join(chans, ",")+`]`))

	// A small receive buffer, and no reading until the live events are queued,
	// so the replay backs up behind the socket.
	dialer := &net.Dialer{Control: func(_, _ string, rc syscall.RawConn) error {
		return rc.Control(func(fd uintptr) {
			syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_RCVBUF, 4096)
		})
	}}
	hc := &http.Client{Transport: &http.Transport{DisableKeepAlives: true, DialContext: dialer.DialContext}}
	req, _ := http.NewRequest("GET", e.srv.URL+"/events", nil)
	req.AddCookie(&http.Cookie{Name: "chats", Value: testenv.Login(e.t, e.db, u)})
	res, err := hc.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	c := &client{t: t, resp: res, events: make(chan event, 20000), errc: make(chan error, 1)}
	t.Cleanup(c.close)

	poll(t, "replay to fetch status", func() bool {
		for _, call := range e.fake.Calls() {
			if call.Path == "/ca/status" {
				return true
			}
		}
		return false
	})
	// Paced so the live events arrive while the replay is backed up behind the
	// unread socket (the replay itself takes no time to build).
	const live = 300
	for i := 0; i < live; i++ {
		time.Sleep(time.Millisecond)
		e.s.Deliver(e.owned([]byte(fmt.Sprintf(`{"ConnectionId":"ca","MessageId":%d}`, i+1))))
		if i%10 == 0 {
			e.s.pingAll()
		}
	}
	if e.s.count(u) != 1 {
		t.Fatal("stream dropped while replay was backed up")
	}

	br := bufio.NewReader(res.Body)
	pad := make([]byte, len(padding))
	if _, err := io.ReadFull(br, pad); err != nil || string(pad) != padding {
		t.Fatalf("padding = %q, %v", pad, err)
	}
	go c.parse(br)

	joins, seen := 0, map[string]bool{}
	for joins < channels || len(seen) < live {
		ev := c.next()
		switch {
		case ev.typ == "ping":
		case ev.hasID:
			seen[ev.id] = true
		case strings.Contains(ev.data, `"Command":"JOIN"`):
			joins++
		}
	}
	c.checkErr()
	if e.s.count(u) != 1 {
		t.Error("stream not registered after replay")
	}
}

// drained waits for the server to end c's stream, skipping any events.
func (c *client) drained() {
	c.t.Helper()
	for {
		select {
		case _, ok := <-c.events:
			if !ok {
				c.checkErr()
				return
			}
		case <-time.After(waitFor):
			c.t.Fatal("stream still open")
		}
	}
}

// Shutdown ends open streams at once instead of waiting out its deadline,
// and streams opened while it runs end as soon as they start.
func TestShutdownClosesStreams(t *testing.T) {
	e := setup(t)
	u := e.addUser("alice")
	e.liveConn("c1", u)
	c := e.openReplayed(u)
	e.srv.Config.RegisterOnShutdown(e.s.CloseStreams)

	ctx, cancel := context.WithTimeout(context.Background(), waitFor)
	defer cancel()
	start := time.Now()
	if err := e.srv.Config.Shutdown(ctx); err != nil {
		t.Fatalf("shutdown: %v after %v", err, time.Since(start))
	}
	c.drained()
	if n := e.s.count(u); n != 0 {
		t.Errorf("%d streams still registered", n)
	}
}

func TestStreamAfterCloseStreamsEnds(t *testing.T) {
	e := setup(t)
	u := e.addUser("alice")
	e.liveConn("c1", u)
	e.s.CloseStreams()
	c := e.open(u)
	c.drained()
	if n := e.s.count(u); n != 0 {
		t.Errorf("%d streams still registered", n)
	}
}

// liercd's status has fixed types: Registered and Connected booleans, ids,
// nicks, names, modes and topics strings, a topic's Time a number. A status
// with any other type is a status the stream can't read, so the replay sends
// nothing, as for any unreadable status.
func TestReplayRejectsLooseTypes(t *testing.T) {
	for name, st := range map[string]string{
		"string Registered": `{"Id":"c1","Nick":"me","Registered":"1","Status":{"Connected":true}}`,
		"number Connected":  `{"Id":"c1","Nick":"me","Registered":true,"Status":{"Connected":1}}`,
		"number Nick":       `{"Id":"c1","Nick":7,"Registered":true,"Status":{"Connected":true}}`,
		"string topic Time": statusJSON("c1", "me", true, true, `,"Channels":[{"Name":"#a","Topic":{"Topic":"t","User":"u","Time":"1"}}]`),
	} {
		t.Run(name, func(t *testing.T) {
			e := setup(t)
			u := e.addUser("alice")
			e.addConn("c1", u, `{"Host":"irc.one"}`)
			e.fake.Respond("GET", "/c1/status", 200, st)
			if evs := e.replayEvents(e.open(u)); len(evs) != 0 {
				t.Errorf("replay sent %d events for a status with a loose type: %+v", len(evs), evs[0])
			}
		})
	}
}

// A registered connection in no channels lists none in the snapshot, an
// empty list rather than none at all, so the UI drops every channel it has.
func TestReplayNoChannels(t *testing.T) {
	e := setup(t)
	u := e.addUser("alice")
	e.addConn("c1", u, `{"Host":"irc.one"}`)
	e.fake.Respond("GET", "/c1/status", 200, statusJSON("c1", "me", true, true, `,"Channels":null`))
	c := e.open(u)
	evs := e.replayEvents(c)
	checkSnapshot(t, evs[0], map[string]string{"c1": `{"Id":"c1","Name":"","Nick":"me","Connected":true,"Channels":[]}`})
	c.checkErr()
}

// Go sends null for a missing topic, nick list, status or channel list; the
// replay treats each as absent.
func TestReplayNulls(t *testing.T) {
	e := setup(t)
	u := e.addUser("alice")
	e.addConn("c1", u, `{"Host":"irc.one"}`)
	e.fake.Respond("GET", "/c1/status", 200,
		`{"Id":"c1","Nick":"me","Registered":true,"Status":null,"Config":null,"Isupport":null,"CapsAcked":null,`+
			`"Channels":[{"Name":"#a","Mode":"","Topic":null,"Nicks":null}]}`)
	c := e.open(u)
	evs := e.replayEvents(c)
	checkSnapshot(t, evs[0], map[string]string{"c1": `{"Id":"c1","Name":"","Nick":"me","Connected":false,"Channels":["#a"]}`})
	var lines []string
	for _, ev := range evs[1:] {
		_, line := decodeIRC(t, ev)
		lines = append(lines, line)
	}
	want := []string{
		`"c1" "liercd" 001 ["me","Welcome to the Internet Relay Network me"]`,
		`"c1" "me" JOIN ["#a"]`,
	}
	if strings.Join(lines, "\n") != strings.Join(want, "\n") {
		t.Errorf("replay:\n%s\nwant:\n%s", strings.Join(lines, "\n"), strings.Join(want, "\n"))
	}
	c.checkErr()
}

// A connection deleted after saveChannels lists it is skipped: it isn't
// recreated, and the others are still saved.
func TestSaveChannelsSkipsDeleted(t *testing.T) {
	e := setup(t)
	u := e.addUser("alice")
	ctx := context.Background()
	e.addConn("c1", u, `{"Host":"irc.x","Channels":["#old"]}`)
	e.addConn("c2", u, `{"Host":"irc.y","Channels":["#old"]}`)
	for _, id := range []string{"c1", "c2"} {
		e.fake.Respond("GET", "/"+id+"/status", 200, statusJSON(id, "me", true, true, `,"Channels":[{"Name":"#a"}]`))
	}
	e.fake.OnCall("GET", "/c1/status", func() {
		if err := e.db.DeleteConnection(ctx, "c1"); err != nil {
			t.Error(err)
		}
	})
	e.s.saveChannels(ctx, u)

	if _, ok, _ := e.db.LookupConfig(ctx, "c1"); ok {
		t.Error("deleted connection is back")
	}
	raw, _, _ := e.db.LookupConfig(ctx, "c2")
	if !testenv.SameJSON(string(raw), `{"Host":"irc.y","Channels":["#a"]}`) {
		t.Errorf("c2 config %s", raw)
	}
}

// saveChannels saves only to the connection it asked liercd about: an
// answer naming another connection, or none, changes nothing.
func TestSaveChannelsWrongId(t *testing.T) {
	e := setup(t)
	u := e.addUser("alice")
	ctx := context.Background()
	e.addConn("c1", u, `{"Host":"irc.x","Channels":["#old"]}`)
	e.addConn("c2", u, `{"Host":"irc.y","Channels":["#old"]}`)
	e.fake.Respond("GET", "/c1/status", 200, statusJSON("c2", "me", true, true, `,"Channels":[{"Name":"#x"}]`))
	e.fake.Respond("GET", "/c2/status", 200, statusJSON("", "me", true, true, `,"Channels":[{"Name":"#y"}]`))
	e.s.saveChannels(ctx, u)

	for _, c := range []struct{ id, want string }{
		{"c1", `{"Host":"irc.x","Channels":["#old"]}`},
		{"c2", `{"Host":"irc.y","Channels":["#old"]}`},
	} {
		raw, _, _ := e.db.LookupConfig(ctx, c.id)
		if !testenv.SameJSON(string(raw), c.want) {
			t.Errorf("%s config %s, want %s", c.id, raw, c.want)
		}
	}
}

// A liercd status answer other than 200 isn't saved, even with a body
// that reads as a status.
func TestSaveChannelsNon200(t *testing.T) {
	e := setup(t)
	u := e.addUser("alice")
	ctx := context.Background()
	e.addConn("c1", u, `{"Host":"irc.x","Channels":["#old"]}`)
	e.fake.Respond("GET", "/c1/status", 500, statusJSON("c1", "me", true, true, `,"Channels":[{"Name":"#x"}]`))
	e.s.saveChannels(ctx, u)

	raw, _, _ := e.db.LookupConfig(ctx, "c1")
	if !testenv.SameJSON(string(raw), `{"Host":"irc.x","Channels":["#old"]}`) {
		t.Errorf("c1 config %s", raw)
	}
}

// "0" is a user id like any other, not "no user".
func TestStatsUserZero(t *testing.T) {
	e := setup(t)
	e.open(e.addUser("alice"))
	res := e.adminGet("/stats?user=0")
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if string(body) != "[]" {
		t.Errorf("stats for user 0 = %s, want []", body)
	}
}

// A connection's metadata (avatars) comes after its modes as 761s, the
// way a server sends it on JOIN: targets, then keys, in order. NAMES
// entries with user@host pass through as they are.
func TestReplayMetadata(t *testing.T) {
	e := setup(t)
	u := e.addUser("alice")
	e.addConn("c1", u, `{"Host":"irc.one"}`)
	e.fake.Respond("GET", "/c1/status", 200, statusJSON("c1", "me1", true, true, `,
		"Channels":[{"Name":"#a","Mode":"+n","Topic":{"Topic":"","User":"","Time":0},"Nicks":["@me1!m@h","josh!j@h"]}],
		"Metadata":{"josh":{"avatar":"https://a/j.png"},"#a":{"url":"https://x","avatar":"https://a/c.png"}}`))
	e.addConn("c2", u, `{"Host":"irc.two"}`)
	e.fake.Respond("GET", "/c2/status", 200, statusJSON("c2", "me2", false, true, `,"Metadata":{"x":{"avatar":"https://a/x.png"}}`))
	e.addConn("c3", u, `{"Host":"irc.three"}`)
	e.fake.Respond("GET", "/c3/status", 200, statusJSON("c3", "me3", true, true, `,"Metadata":null`))

	c := e.open(u)
	evs := e.replayEvents(c)[1:]
	var got []string
	last := 0
	for _, ev := range evs {
		m, line := decodeIRC(t, ev)
		step, ok := stepOf[m.Message.Command]
		if !ok || step < last {
			t.Errorf("event out of step order: %s", line)
		}
		last = step
		if m.Message.Command == "761" || m.Message.Command == "353" {
			got = append(got, line)
		}
	}
	want := []string{
		`"c1" "liercd" 353 ["me1","=","#a","@me1!m@h josh!j@h"]`,
		`"c1" "liercd" 761 ["me1","#a","avatar","*","https://a/c.png"]`,
		`"c1" "liercd" 761 ["me1","#a","url","*","https://x"]`,
		`"c1" "liercd" 761 ["me1","josh","avatar","*","https://a/j.png"]`,
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	c.checkErr()
}

// People's flags (away G, bot B, registered r) come after the names as
// 352s, one per flagged person in a channel they're in, user@host from
// their NAMES entry (* when it has none), server *, hop count 0.
func TestReplayFlags(t *testing.T) {
	e := setup(t)
	u := e.addUser("alice")
	e.addConn("c1", u, `{"Host":"irc.one"}`)
	e.fake.Respond("GET", "/c1/status", 200, statusJSON("c1", "me1", true, true, `,
		"Channels":[{"Name":"#a","Mode":"+n","Topic":{"Topic":"","User":"","Time":0},"Nicks":["@me1!m@h","josh!j@h","kim"]},
			{"Name":"#b","Mode":"","Topic":{"Topic":"","User":"","Time":0},"Nicks":["me1!m@h","josh!j@h"]}],
		"Flags":{"josh":"GB","kim":"r","gone":"G"}`))

	c := e.open(u)
	evs := e.replayEvents(c)[1:]
	var got []string
	last := 0
	for _, ev := range evs {
		m, line := decodeIRC(t, ev)
		step, ok := stepOf[m.Message.Command]
		if !ok || step < last {
			t.Errorf("event out of step order: %s", line)
		}
		last = step
		if m.Message.Command == "352" {
			got = append(got, line)
		}
	}
	want := []string{
		`"c1" "liercd" 352 ["me1","#a","j","h","*","josh","GB","0 "]`,
		`"c1" "liercd" 352 ["me1","#a","*","*","*","kim","Hr","0 "]`,
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}
