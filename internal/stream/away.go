package stream

import (
	"context"
	"encoding/json"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/lierc/lierc-api/internal/db"
)

// awayMessage is the away message for a user with no browser open. liercd
// saves every away in the config (and sets it again on reconnect); this
// message is how auto-away tells its own from the user's /away.
const awayMessage = "Away (idle)"

// awayTimeout bounds marking one user away (their connections' statuses
// and AWAY lines).
const awayTimeout = 30 * time.Second

// awayPref is the preference holding a user's auto-away delay, in
// minutes; 0 turns auto-away off.
const awayPref = "auto-away"

// awayDelay is how long user can have no stream before being marked away:
// their auto-away pref in minutes (awayUnit), 0 when off; AwayAfter when
// unset or not a whole number, or when it can't be read.
func (s *Server) awayDelay(ctx context.Context, user string) time.Duration {
	prefs, err := s.db.Prefs(ctx, user)
	if err != nil {
		log.Printf("stream: auto-away pref for %s: %v", user, err)
		return s.AwayAfter
	}
	for _, p := range prefs {
		if p.Name != awayPref {
			continue
		}
		// stored as JSON (the UI sends a number); a quoted one is taken too
		n, err := strconv.Atoi(strings.Trim(p.Value, "\" "))
		if err != nil || n < 0 {
			return s.AwayAfter
		}
		return time.Duration(n) * s.awayUnit
	}
	return s.AwayAfter
}

// startAwayLocked arms user's away timer, when their last stream has gone:
// after their delay (awayDelay, read without s.mu held) with none back,
// they're marked away. Not once streams are closing for a shutdown (the
// next process arms it, scheduleAway). s.mu must be held.
func (s *Server) startAwayLocked(user string) {
	s.stopAwayLocked(user)
	if s.closed {
		return
	}
	gen := s.awayGen[user]
	go s.armAway(user, gen)
}

// armAway reads user's delay and starts the timer, unless a stream opened
// meanwhile (gen moved on) or auto-away is off.
func (s *Server) armAway(user string, gen int) {
	ctx, cancel := context.WithTimeout(context.Background(), awayTimeout)
	delay := s.awayDelay(ctx, user)
	cancel()
	s.mu.Lock()
	defer s.mu.Unlock()
	if delay <= 0 || s.closed || s.awayGen[user] != gen || len(s.streams[user]) > 0 {
		return
	}
	var t *time.Timer
	t = time.AfterFunc(delay, func() {
		s.mu.Lock()
		current := s.awayTimers[user] == t && s.awayGen[user] == gen && len(s.streams[user]) == 0 && !s.closed
		if s.awayTimers[user] == t {
			delete(s.awayTimers, user)
		}
		s.mu.Unlock()
		if current {
			s.markAway(user)
		}
	})
	s.awayTimers[user] = t
}

// stopAwayLocked cancels user's away timer, and one still being armed (a
// stream opened). s.mu must be held.
func (s *Server) stopAwayLocked(user string) {
	s.awayGen[user]++
	if t := s.awayTimers[user]; t != nil {
		t.Stop()
		delete(s.awayTimers, user)
	}
}

// awayStatus is the part of a liercd status auto-away reads.
type awayStatus struct {
	Nick       string
	Registered bool
	Flags      map[string]string
	// Config.Away is the saved away: auto-away's (awayMessage) or the
	// user's own
	Config *struct{ Away string }
}

// saved is st's saved away message, "" for none.
func (st awayStatus) saved() string {
	if st.Config == nil {
		return ""
	}
	return st.Config.Away
}

// away reports whether st shows our own nick away (G in its flags).
func (st awayStatus) away() bool {
	return strings.Contains(st.Flags[st.Nick], "G")
}

// markAway sends AWAY :Away on each of user's registered connections that
// isn't away already.
func (s *Server) markAway(user string) {
	ctx, cancel := context.WithTimeout(context.Background(), awayTimeout)
	defer cancel()
	conns, err := s.db.Connections(ctx, user)
	if err != nil {
		log.Printf("stream: away for %s: %v", user, err)
		return
	}
	for _, c := range conns {
		res, err := s.lc.Do(ctx, http.MethodGet, c.ID+"/status", nil)
		if err != nil || res.Status != http.StatusOK {
			continue // not running in liercd: nothing to mark
		}
		var st awayStatus
		// away already, by us or the user: left as it is
		if json.Unmarshal(res.Body, &st) != nil || !st.Registered || st.away() || st.saved() != "" {
			continue
		}
		s.sendRaw(ctx, c.ID, "AWAY :"+awayMessage)
	}
}

// markBack sends a bare AWAY (back) on each registered connection whose
// saved away is auto-away's (awayMessage): a stream has opened. Any other
// away is the user's, and stays. Nothing with auto-away off.
func (s *Server) markBack(ctx context.Context, user string, ids []string, statuses []*status) {
	if s.awayDelay(ctx, user) <= 0 {
		return
	}
	for i, stat := range statuses {
		if stat != nil && stat.Registered && stat.Config != nil && stat.Config.Away == awayMessage {
			s.sendRaw(ctx, ids[i], "AWAY")
		}
	}
}

func (s *Server) sendRaw(ctx context.Context, id, line string) {
	res, err := s.lc.Do(ctx, http.MethodPost, id+"/raw", []byte(line))
	if err != nil {
		log.Printf("stream: %s on %s: %v", line, id, err)
		return
	}
	if res.Status != http.StatusOK {
		log.Printf("stream: %s on %s: %d %s", line, id, res.Status, strings.TrimSpace(string(res.Body)))
	}
}

// scheduleAway starts the away timer for every user with connections and
// no stream, at startup: a restart forgets the timers, and users with no
// browser open would otherwise never be marked away.
func (s *Server) scheduleAway(ctx context.Context) error {
	rows, err := s.db.ListConnections(ctx, db.ConnectionFilter{})
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	seen := map[string]bool{}
	for _, r := range rows {
		if r.User == "" || seen[r.User] {
			continue
		}
		seen[r.User] = true
		if len(s.streams[r.User]) == 0 {
			s.startAwayLocked(r.User)
		}
	}
	return nil
}
