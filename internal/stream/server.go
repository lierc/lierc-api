// Package stream is the Server-Sent Events server.
package stream

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/lierc/lierc-api/internal/respond"

	"github.com/lierc/lierc-api/internal/auth"
	"github.com/lierc/lierc-api/internal/config"
	"github.com/lierc/lierc-api/internal/db"
	"github.com/lierc/lierc-api/internal/liercd"
)

// Server serves the event stream of the user logged in by the "chats" login
// cookie at /events, and wake pings at /events/<id>/ping, on the routes
// Routes registers. Admin serves /stats on a separate listener.
type Server struct {
	// PingInterval is the time between pings to every stream.
	PingInterval time.Duration
	// WriteTimeout is how long one write may block before the stream is closed.
	WriteTimeout time.Duration
	// LoginCheck is how often a stream re-checks that its login still exists
	// and has not expired.
	LoginCheck time.Duration
	// LoginCheckTimeout bounds each check, so a stuck query can't stall the
	// stream; a check that times out keeps the stream open, as a failed one does.
	// Zero means no limit.
	LoginCheckTimeout time.Duration
	// AwayAfter is how long a user can have no stream open before they're
	// marked away on their connections (away.go), unless their auto-away
	// pref says otherwise; zero turns it off for them.
	AwayAfter time.Duration
	awayUnit  time.Duration // the auto-away pref's unit: a minute (tests: less)

	cfg config.Config
	db  db.Store
	lc  *liercd.Client

	mu         sync.Mutex
	streams    map[string]map[string]*stream // user -> stream id -> stream
	awayTimers map[string]*time.Timer        // user -> away timer, while they have no stream
	awayGen    map[string]int                // user -> bumped on every stream open or close, so a timer armed for an older state isn't started
	latest     map[string]int64              // user -> newest message id, while the user has streams
	closed     bool                          // set by CloseStreams

	replayed func()                                            // test hook: runs when a stream's replay goroutine ends
	alive    func(ctx context.Context, id int64) (bool, error) // test hook: replaces login.Alive
}

func New(cfg config.Config, d db.Store, lc *liercd.Client) *Server {
	return &Server{
		PingInterval:      5 * time.Second,
		WriteTimeout:      3 * time.Minute,
		LoginCheck:        time.Minute,
		LoginCheckTimeout: 10 * time.Second,
		AwayAfter:         5 * time.Minute,
		awayUnit:          time.Minute,
		cfg:               cfg,
		db:                d,
		lc:                lc,
		streams:           map[string]map[string]*stream{},
		awayTimers:        map[string]*time.Timer{},
		awayGen:           map[string]int{},
		latest:            map[string]int64{},
	}
}

// Routes registers the stream and the wake ping on mux, behind users'
// login check.
func (s *Server) Routes(mux *http.ServeMux, users auth.Users) {
	stream := users.Require(s.serveEvents)
	mux.Handle("GET /events", stream)
	mux.Handle("GET /events/{$}", stream)
	mux.Handle("POST /events/{id}/ping", users.Require(func(w http.ResponseWriter, r *http.Request, user string) {
		s.servePing(w, user, r.PathValue("id"))
	}))
}

// serveEvents serves user's stream of all their connections.
func (s *Server) serveEvents(w http.ResponseWriter, r *http.Request, user string) {
	conns, err := s.db.Connections(r.Context(), user)
	if err != nil {
		respond.Internal(w, "stream: connections", err)
		return
	}
	s.serveStream(w, r, user, conns)
}

// servePing pings user's stream id at once, so a client waking from sleep
// learns whether its stream still works. Another user's stream is unknown.
func (s *Server) servePing(w http.ResponseWriter, user, id string) {
	s.mu.Lock()
	st := s.streams[user][id]
	if st != nil {
		s.pingLocked(st)
	}
	s.mu.Unlock()
	if st == nil {
		respond.Error(w, http.StatusNotFound, "unknown stream")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// Run pings every stream each PingInterval until ctx is done.
func (s *Server) Run(ctx context.Context) {
	if err := s.scheduleAway(ctx); err != nil {
		log.Printf("stream: schedule away: %v", err)
	}
	t := time.NewTicker(s.PingInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.pingAll()
		}
	}
}

func (s *Server) pingAll() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, user := range s.streams {
		for _, st := range user {
			s.pingLocked(st)
		}
	}
}

// pingLocked queues a ping carrying st's user's newest message id. s.mu must
// be held.
func (s *Server) pingLocked(st *stream) {
	s.offerLocked(st, pingEvent(s.latest[st.user]))
}

// raiseLatestLocked records id as user's newest message id unless a newer one
// is known. s.mu must be held.
func (s *Server) raiseLatestLocked(user string, id int64) {
	if id > s.latest[user] {
		s.latest[user] = id
	}
}

// offerLocked queues b on st, deregistering st at once if that drops it as a
// slow client. s.mu must be held. The stream's handler still does the cleanup.
func (s *Server) offerLocked(st *stream, b []byte) {
	if !st.offer(b) {
		s.deregisterLocked(st)
	}
}

// CloseStreams ends every open stream, and any opened after it as soon as it
// starts. Give it to http.Server.RegisterOnShutdown: streams never end on their
// own, so Shutdown would otherwise hold them open, silent, until its deadline.
// Each stream still runs its close work, and its client reconnects.
func (s *Server) CloseStreams() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	for user := range s.awayTimers {
		s.stopAwayLocked(user)
	}
	for _, user := range s.streams {
		for _, st := range user {
			st.stop()
		}
	}
}

func (s *Server) register(st *stream) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		st.stop()
	}
	if s.streams[st.user] == nil {
		s.streams[st.user] = map[string]*stream{}
	}
	s.streams[st.user][st.id] = st
	s.stopAwayLocked(st.user)
}

// ConnectedLogins is the logins of user that have a stream open now (the
// Logins dialog's "connected now"). Several streams on one login are one.
func (s *Server) ConnectedLogins(user string) map[int64]bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	ids := map[int64]bool{}
	for _, st := range s.streams[user] {
		if st.login != 0 {
			ids[st.login] = true
		}
	}
	return ids
}

func (s *Server) deregister(st *stream) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.deregisterLocked(st)
}

func (s *Server) deregisterLocked(st *stream) {
	if _, ok := s.streams[st.user][st.id]; !ok {
		return // already gone (a slow-client drop, then the handler's cleanup)
	}
	delete(s.streams[st.user], st.id)
	if len(s.streams[st.user]) == 0 {
		delete(s.streams, st.user)
		delete(s.latest, st.user)
		s.startAwayLocked(st.user)
	}
}

// Deliver sends one logged message, a NOTIFY payload from the logger (see
// db.ListenStream), to every stream of its owner,
// UserId. The body is passed through untouched. The logger sends
// ConnectionId and UserId as strings and MessageId as a number (its
// logger.LoggedMessage); a message with other types, or without a UserId,
// is logged and dropped. A MessageId of 0 or none means the event goes out
// without an id. liercd's 000 status line comes with its Status, which goes
// out after it as connection:connect or connection:disconnect.
func (s *Server) Deliver(body []byte) {
	var m struct {
		ConnectionId string
		MessageId    int64
		UserId       string
		Status       *struct{ Connected bool }
	}
	if err := json.Unmarshal(body, &m); err != nil {
		log.Printf("stream: bad message: %v", err)
		return
	}
	// liercd's fake connection events, replaced by the connection:* events
	// (an old liercd may still send them); CONNECT and DISCONNECT from an
	// old liercd pass through as irc events. Best effort: a message whose
	// Message isn't an object is delivered as before.
	var cmd struct{ Message struct{ Command string } }
	if json.Unmarshal(body, &cmd) == nil && (cmd.Message.Command == "CREATE" || cmd.Message.Command == "DELETE") {
		return
	}
	s.mu.Lock()
	idle := len(s.streams) == 0
	s.mu.Unlock()
	if idle {
		return // nobody to deliver to
	}
	owner := m.UserId
	if owner == "" {
		log.Printf("stream: message on %s without its owner (UserId), dropped", m.ConnectionId)
		return
	}

	var id string
	if m.MessageId != 0 {
		id = strconv.FormatInt(m.MessageId, 10)
	}
	evs := [][]byte{sseEvent("irc", body, id)}
	if m.Status != nil {
		typ := "connection:disconnect"
		if m.Status.Connected {
			typ = "connection:connect"
		}
		evs = append(evs, connEventBytes(typ, connEvent{Id: m.ConnectionId}))
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if m.MessageId != 0 && len(s.streams[owner]) > 0 {
		s.raiseLatestLocked(owner, m.MessageId)
	}
	for _, st := range s.streams[owner] {
		for _, ev := range evs {
			s.offerLocked(st, ev)
		}
	}
}

// sseEvent formats a Server-Sent Event: the id line only when id is non-empty.
func sseEvent(typ string, data []byte, id string) []byte {
	var b bytes.Buffer
	b.WriteString("event: ")
	b.WriteString(typ)
	b.WriteString("\ndata: ")
	b.Write(data)
	if id != "" {
		b.WriteString("\nid: ")
		b.WriteString(id)
	}
	b.WriteString("\n\n")
	return b.Bytes()
}

// pingEvent carries the time and the user's newest message id, so a client
// can tell it has missed messages.
func pingEvent(lastID int64) []byte {
	b, err := respond.Marshal(struct {
		Time   json.Number `json:"time"`
		LastID int64       `json:"last_id"`
	}{json.Number(hiresTime()), lastID})
	if err != nil {
		panic(err) // hiresTime is always a valid number
	}
	return sseEvent("ping", b, "")
}

// streamEvent tells a client its stream's id, which it names in wake pings.
func streamEvent(id string) []byte {
	b, err := respond.Marshal(struct {
		ID string `json:"id"`
	}{id})
	if err != nil {
		panic(err)
	}
	return sseEvent("stream", b, "")
}

// hiresTime is the Unix time in seconds, to the microsecond, with at most
// 15 significant digits.
func hiresTime() string {
	return strconv.FormatFloat(float64(time.Now().UnixMicro())/1e6, 'g', 15, 64)
}
