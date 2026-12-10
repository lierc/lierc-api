package notify

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lierc/lierc-api/internal/db"
)

// waitLog waits up to 5s for the log to contain sub.
func waitLog(t *testing.T, logs *syncBuf, sub string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(logs.String(), sub) {
		if time.Now().After(deadline) {
			t.Fatalf("log has no %q:\n%s", sub, logs.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func notification(pref *NotificationPref, n int) *Notification {
	o := &Notification{User: "u1", Pref: pref}
	for i := 0; i < n; i++ {
		o.Messages = append(o.Messages, highlight("c1", time.Now()))
	}
	return o
}

// A rate-limited email isn't dropped: its messages are held and sent
// together, in one email, once the window ends.
func TestHeldEmailSentWhenWindowEnds(t *testing.T) {
	logs := captureLog(t)
	n := sendNotifier(t, refusedAddr(t))
	n.Config.UserRateLimit = 300 * time.Millisecond
	n.Last["u1"] = time.Now()
	pref := &NotificationPref{EmailEnabled: true}
	n.Send(notification(pref, 1))
	n.Send(notification(pref, 2))
	logs.mustContain(t, "holding 1 message(s) for u1's email: emailed less than 300ms ago",
		"holding 2 message(s) for u1's email: emailed less than 300ms ago")
	if strings.Contains(logs.String(), "email to u1 failed") {
		t.Fatal("emailed inside the window")
	}
	waitLog(t, logs, "sending 3 held message(s) to u1 by email")
	waitLog(t, logs, "email to u1 failed") // refusedAddr: the attempt
	if strings.Count(logs.String(), "email to u1 failed") != 1 {
		t.Errorf("not one email:\n%s", logs.String())
	}
}

// Pushes have their own, shorter window, held the same way; email and push
// don't limit each other.
func TestHeldPushSentWhenWindowEnds(t *testing.T) {
	logs := captureLog(t)
	n := sendNotifier(t, refusedAddr(t))
	n.Config.UserRateLimit = time.Hour
	n.Config.PushRateLimit = 300 * time.Millisecond
	url, got := pushService(t, http.StatusCreated)
	pref := &NotificationPref{WebPushConfigs: []*WebPushConfig{subscription(t, url)}}

	n.Send(notification(pref, 1))
	received(t, "first push", got)
	n.Send(notification(pref, 1))
	n.Send(notification(pref, 2))
	logs.mustContain(t, "holding 1 message(s) for u1's web push: pushed less than 300ms ago")
	select {
	case <-got:
		t.Fatal("pushed inside the window")
	case <-time.After(100 * time.Millisecond):
	}
	waitLog(t, logs, "sending 3 held message(s) to u1 by web push")
	received(t, "held push", got)
	waitLog(t, logs, "web push to "+url+" for u1: 201 Created (3 messages)")
	if n.UserRateLimit("u1") {
		t.Error("pushes started the email limit")
	}
}

// Held messages aren't sent if the user has opened relaychat by the time
// the window ends: they've seen them.
func TestHeldDroppedForOpenStreams(t *testing.T) {
	logs := captureLog(t)
	var open atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if open.Load() {
			w.Write([]byte(`{"u1":1}`))
		} else {
			w.Write([]byte(`{}`))
		}
	}))
	defer srv.Close()
	n := sendNotifier(t, refusedAddr(t))
	n.Config.APIStats = srv.URL + "/stats"
	n.Config.UserRateLimit = 200 * time.Millisecond
	n.Last["u1"] = time.Now()
	n.Send(notification(&NotificationPref{EmailEnabled: true}, 1))
	open.Store(true)
	waitLog(t, logs, "not sending 1 held message(s) to u1 by email: 1 open streams")
	if strings.Contains(logs.String(), "email to u1 failed") {
		t.Error("emailed although the user is online")
	}
}

// prefStore answers NotifyTarget with whatever target holds now.
type prefStore struct {
	mu     sync.Mutex
	target db.NotifyTarget
}

func (s *prefStore) NotifyTarget(ctx context.Context, conn string) (db.NotifyTarget, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.target, true, nil
}

func (s *prefStore) DeleteWebPush(ctx context.Context, user, endpoint string) error { return nil }

func (s *prefStore) set(t db.NotifyTarget) {
	s.mu.Lock()
	s.target = t
	s.mu.Unlock()
}

// Held messages go by the user's settings when they're sent, not when they
// were held: turning email off (or unsubscribing) meanwhile stops them.
func TestHeldEmailFollowsCurrentPref(t *testing.T) {
	logs := captureLog(t)
	n := sendNotifier(t, refusedAddr(t))
	st := &prefStore{target: db.NotifyTarget{User: "u1", Email: "u1@example.com", EmailOn: true}}
	n.store = st
	n.Config.UserRateLimit = 300 * time.Millisecond
	n.Last["u1"] = time.Now()
	n.Send(notification(&NotificationPref{EmailEnabled: true, EmailAddress: "u1@example.com"}, 1))
	st.set(db.NotifyTarget{User: "u1", Email: "u1@example.com", EmailOn: false})
	waitLog(t, logs, "not sending 1 held message(s) to u1 by email: email off")
	if strings.Contains(logs.String(), "email to u1 failed") {
		t.Error("emailed after email was turned off")
	}
}

// What arrives after a window ends but before its held messages are sent
// joins them: one send, not two.
func TestSendJoinsPendingHeld(t *testing.T) {
	logs := captureLog(t)
	n := sendNotifier(t, refusedAddr(t))
	n.Config.UserRateLimit = time.Hour
	n.Last["u1"] = time.Now()
	pref := &NotificationPref{EmailEnabled: true}
	n.Send(notification(pref, 1))
	// the window ends, the held timer not yet fired
	n.Mu.Lock()
	n.Last["u1"] = time.Now().Add(-2 * time.Hour)
	n.Mu.Unlock()
	n.Send(notification(pref, 1))
	logs.mustContain(t, "holding 1 message(s) for u1's email")
	if strings.Contains(logs.String(), "email to u1 failed") {
		t.Errorf("sent apart from the held messages:\n%s", logs.String())
	}
	if c := strings.Count(logs.String(), "holding 1 message(s) for u1's email"); c != 2 {
		t.Errorf("held %d times, want 2:\n%s", c, logs.String())
	}
}
