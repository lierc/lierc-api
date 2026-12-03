package stream

import (
	"context"
	"slices"
	"testing"
	"time"
)

// rawBodies is what was POSTed to id's /raw, in order.
func (e *env) rawBodies(id string) []string {
	var out []string
	for _, c := range e.fake.Calls() {
		if c.Method == "POST" && c.Path == "/"+id+"/raw" {
			out = append(out, c.Body)
		}
	}
	return out
}

// waitRaw waits (up to 2s) until id's /raw got want, failing otherwise.
func (e *env) waitRaw(id, want string) {
	e.t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if slices.Contains(e.rawBodies(id), want) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	e.t.Fatalf("%s/raw never got %q; got %q", id, want, e.rawBodies(id))
}

// noRaw checks id's /raw got nothing within d.
func (e *env) noRaw(id string, d time.Duration) {
	e.t.Helper()
	time.Sleep(d)
	if got := e.rawBodies(id); len(got) > 0 {
		e.t.Fatalf("%s/raw got %q", id, got)
	}
}

// awayConn adds a registered connection for user, its own nick "me", with
// flags (a Flags JSON object, "" for none).
func (e *env) awayConn(id, user, flags string) {
	e.addConn(id, user, `{"Host":"irc.example"}`)
	extra := ""
	if flags != "" {
		extra = `,"Flags":` + flags
	}
	e.fake.Respond("GET", "/"+id+"/status", 200, statusJSON(id, "me", true, true, extra))
	e.fake.Respond("POST", "/"+id+"/raw", 200, "ok")
}

// closeAndSettle closes c and waits for its stream to deregister.
func (e *env) closeAndSettle(c *client) {
	c.close()
	time.Sleep(100 * time.Millisecond)
}

// No stream for AwayAfter: AWAY :Away on each registered connection that
// isn't away.
func TestAwayAfterLastStream(t *testing.T) {
	e := setup(t)
	e.s.AwayAfter = 50 * time.Millisecond
	u := e.addUser("alice")
	e.awayConn("c1", u, "")
	e.awayConn("c2", u, `{"me":"G"}`)
	e.addConn("c3", u, `{"Host":"irc.example"}`)
	e.fake.Respond("GET", "/c3/status", 200, statusJSON("c3", "me", false, false, ""))
	e.fake.Respond("POST", "/c3/raw", 200, "ok")

	c := e.open(u)
	e.replayEvents(c)
	e.closeAndSettle(c)
	e.waitRaw("c1", "AWAY :Away (idle)")
	// c2 was away (not by auto-away): left as it is
	e.noRaw("c2", 0)
	e.noRaw("c3", 0)
}

// A stream back within AwayAfter: nothing sent.
func TestAwayCancelledByReconnect(t *testing.T) {
	e := setup(t)
	e.s.AwayAfter = 300 * time.Millisecond
	u := e.addUser("alice")
	e.awayConn("c1", u, "")

	c := e.open(u)
	e.replayEvents(c)
	e.closeAndSettle(c)
	c2 := e.open(u)
	e.replayEvents(c2)
	e.noRaw("c1", 500*time.Millisecond)
	c2.close()
}

// Another stream still open: no timer.
func TestAwayNotWhileAnotherStream(t *testing.T) {
	e := setup(t)
	e.s.AwayAfter = 50 * time.Millisecond
	u := e.addUser("alice")
	e.awayConn("c1", u, "")

	a := e.open(u)
	e.replayEvents(a)
	b := e.open(u)
	e.replayEvents(b)
	e.closeAndSettle(a)
	e.noRaw("c1", 300*time.Millisecond)
	b.close()
}

// Shutdown closes every stream: that doesn't start anyone's timer.
func TestAwayNotOnShutdown(t *testing.T) {
	e := setup(t)
	e.s.AwayAfter = 50 * time.Millisecond
	u := e.addUser("alice")
	e.awayConn("c1", u, "")

	c := e.open(u)
	e.replayEvents(c)
	e.s.CloseStreams()
	e.closeAndSettle(c)
	e.noRaw("c1", 300*time.Millisecond)
}

// A stream opening while auto-away has us away (the saved away is its
// message, which liercd restores after a restart too): a bare AWAY, after
// the replay. Not for any other away (the user's), nor when not away.
func TestBackOnStream(t *testing.T) {
	e := setup(t)
	u := e.addUser("alice")
	cfg := func(id, away string) {
		e.addConn(id, u, `{"Host":"irc.example"}`)
		e.fake.Respond("GET", "/"+id+"/status", 200, statusJSON(id, "me", true, true,
			`,"Config":{"Host":"irc.example","Away":"`+away+`"},"Flags":{"me":"G"}`))
		e.fake.Respond("POST", "/"+id+"/raw", 200, "ok")
	}
	cfg("c1", "Away (idle)")
	cfg("c2", "lunch")
	e.awayConn("c3", u, `{"me":"G"}`) // away, but nothing saved: not ours

	c := e.open(u)
	e.replayEvents(c)
	e.waitRaw("c1", "AWAY")
	e.noRaw("c2", 0)
	e.noRaw("c3", 0)
	c.close()
}

// At startup, every user with connections and no stream gets the timer;
// a stream opening first cancels it.
func TestAwayAtStartup(t *testing.T) {
	e := setup(t)
	e.s.AwayAfter = 300 * time.Millisecond
	gone := e.addUser("gone")
	e.awayConn("c1", gone, "")
	back := e.addUser("back")
	e.awayConn("c2", back, "")

	if err := e.s.scheduleAway(context.Background()); err != nil {
		t.Fatal(err)
	}
	c := e.open(back)
	e.replayEvents(c)
	e.waitRaw("c1", "AWAY :Away (idle)")
	e.noRaw("c2", 300*time.Millisecond)
	c.close()
}

// The auto-away pref: minutes until away (here in awayUnit), 0 off;
// unset or not a number, AwayAfter.
func TestAwayPref(t *testing.T) {
	e := setup(t)
	e.s.AwayAfter = time.Hour // the default: never in this test
	e.s.awayUnit = 50 * time.Millisecond
	soon := e.addUser("soon")
	e.awayConn("c1", soon, "")
	if err := e.db.SetPref(context.Background(), soon, "auto-away", `"1"`); err != nil {
		t.Fatal(err)
	}
	off := e.addUser("off")
	e.awayConn("c2", off, "")
	if err := e.db.SetPref(context.Background(), off, "auto-away", "0"); err != nil {
		t.Fatal(err)
	}

	for _, u := range []string{soon, off} {
		c := e.open(u)
		e.replayEvents(c)
		e.closeAndSettle(c)
	}
	e.waitRaw("c1", "AWAY :Away (idle)")
	e.noRaw("c2", 300*time.Millisecond)
}

// With auto-away off, opening a stream leaves an away as it is (a /away).
func TestNoBackWhenOff(t *testing.T) {
	e := setup(t)
	u := e.addUser("alice")
	e.addConn("c1", u, `{"Host":"irc.example"}`)
	e.fake.Respond("GET", "/c1/status", 200, statusJSON("c1", "me", true, true, `,"Config":{"Host":"irc.example","Away":"Away (idle)"},"Flags":{"me":"G"}`))
	e.fake.Respond("POST", "/c1/raw", 200, "ok")
	if err := e.db.SetPref(context.Background(), u, "auto-away", "0"); err != nil {
		t.Fatal(err)
	}
	c := e.open(u)
	e.replayEvents(c)
	e.noRaw("c1", 300*time.Millisecond)
	c.close()
}

// A manual away (the user's /away, saved in the config as Away): auto-away
// leaves it alone, neither setting it nor clearing it.
func TestManualAwayLeftAlone(t *testing.T) {
	e := setup(t)
	e.s.AwayAfter = 50 * time.Millisecond
	u := e.addUser("alice")
	e.addConn("c1", u, `{"Host":"irc.example"}`)
	e.fake.Respond("GET", "/c1/status", 200, statusJSON("c1", "me", true, true, `,"Config":{"Host":"irc.example","Away":"lunch"},"Flags":{"me":"G"}`))
	e.fake.Respond("POST", "/c1/raw", 200, "ok")

	c := e.open(u)
	e.replayEvents(c)
	e.noRaw("c1", 200*time.Millisecond) // no back on opening
	e.closeAndSettle(c)
	e.noRaw("c1", 300*time.Millisecond) // nor auto-away after closing
}
