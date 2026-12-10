package notify

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/lierc/lierc-api/internal/db"
	"github.com/lierc/lierc-api/internal/logger"
	"github.com/lierc/lierc-api/internal/mail"
	"golang.org/x/time/rate"
)

type Notifier struct {
	Client        *http.Client
	Notifications map[string]*Notification
	// Last is when each user was last emailed, LastPush last pushed to
	// (the user and push rate limits)
	Last     map[string]time.Time
	LastPush map[string]time.Time
	// held is what a rate limit held back, per user and method, until its
	// window ends (hold, sendHeld)
	held    map[heldKey]*Notification
	Mu      *sync.Mutex
	Limiter *rate.Limiter
	Config  *NotifierConfig
	Queue   chan *logger.LoggedMessage

	// PushHTTP sends web pushes; nil means a client that refuses private
	// addresses (newPushClient). Tests set it to reach httptest servers.
	PushHTTP *http.Client
	pushOnce sync.Once

	// Streams says whether a user is online; nil means asking API_STATS
	// over HTTP (StatsStreams, with Client).
	Streams StreamCounter

	// store is the logger's database, shared; nil in some tests
	store Store

	// accumulating is closed when Accumulate returns
	accumulating chan struct{}
}

// StreamCounter says how many event streams a user has open; a user with
// one gets no notification.
type StreamCounter interface {
	StreamCount(ctx context.Context, user string) (int, error)
}

// Store is the notifier's queries; *db.DB has them.
type Store interface {
	NotifyTarget(ctx context.Context, conn string) (db.NotifyTarget, bool, error)
	DeleteWebPush(ctx context.Context, user, endpoint string) error
}

const DefaultUserRateLimit = 10 * time.Minute

// DefaultPushRateLimit is how often a user may be pushed to without
// PUSH_RATE_LIMIT.
const DefaultPushRateLimit = 5 * time.Minute

type NotifierConfig struct {
	APIStats string
	APIURL   string
	// UnsubscribeSecret signs the emails' unsubscribe links
	// (UNSUBSCRIBE_SECRET); lierc-api checks them with the same one.
	UnsubscribeSecret string
	VAPIDPrivateKey   string
	VAPIDPublicKey    string
	// SMTP is where emails go (SMTP_OPTS, as lierc-api reads it); the
	// zero Opts is mail's defaults
	SMTP          mail.Opts
	Delay         time.Duration
	UserRateLimit time.Duration
	PushRateLimit time.Duration
}

// SetUserRateLimit sets how long to wait before emailing the same user
// again, from a duration string as found in the USER_RATE_LIMIT env var:
// for example 30s, 10m, 1h. An empty value falls back to 10m.
func (c *NotifierConfig) SetUserRateLimit(limit string) error {
	d, err := parseRateLimit(limit, DefaultUserRateLimit)
	if err != nil {
		return err
	}
	c.UserRateLimit = d
	return nil
}

// SetPushRateLimit sets how long to wait before pushing to the same user
// again, from PUSH_RATE_LIMIT; empty is 5m.
func (c *NotifierConfig) SetPushRateLimit(limit string) error {
	d, err := parseRateLimit(limit, DefaultPushRateLimit)
	if err != nil {
		return err
	}
	c.PushRateLimit = d
	return nil
}

func parseRateLimit(limit string, def time.Duration) (time.Duration, error) {
	limit = strings.TrimSpace(limit)
	if limit == "" {
		return def, nil
	}
	d, err := time.ParseDuration(limit)
	if err != nil {
		return 0, fmt.Errorf("invalid rate limit %s: %s", limit, err)
	}
	if d < 0 {
		return 0, fmt.Errorf("rate limit cannot be negative: %s", limit)
	}
	return d, nil
}

// statsTimeout bounds one stream count, so a hung stream server can't
// stall the queue.
var statsTimeout = 5 * time.Second

// StatsStreams asks the stream server's admin listener (API_STATS, on
// loopback, no key) for a user's open streams.
type StatsStreams struct {
	Client *http.Client
	URL    string
}

func (s StatsStreams) StreamCount(ctx context.Context, user string) (int, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", s.URL, nil)
	if err != nil {
		return 0, err
	}

	res, err := s.Client.Do(req)
	if err != nil {
		return 0, err
	}
	defer res.Body.Close()

	body, err := io.ReadAll(res.Body)
	if err != nil {
		return 0, err
	}
	if res.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("%s: %s", res.Status, strings.TrimSpace(string(body)))
	}

	var counts map[string]int
	if err := json.Unmarshal(body, &counts); err != nil {
		return 0, err
	}

	return counts[user], nil
}

// StreamCount is how many streams user has open, from Streams.
func (n *Notifier) StreamCount(user string) (int, error) {
	ctx, cancel := context.WithTimeout(context.Background(), statsTimeout)
	defer cancel()
	streams := n.Streams
	if streams == nil {
		streams = StatsStreams{Client: n.Client, URL: n.Config.APIStats}
	}
	return streams.StreamCount(ctx, user)
}

// openStreams is how many streams the user has open. If stats can't be
// fetched it logs and answers 0: notifying someone who may be online
// (still subject to the rate limits) beats dropping the notification.
func (n *Notifier) openStreams(user string) int {
	count, err := n.StreamCount(user)
	if err != nil {
		log.Printf("stream stats unavailable, notifying %s anyway: %v", user, err)
		return 0
	}
	return count
}

func (n *Notifier) RemoveNotification(user string) {
	n.Mu.Lock()
	defer n.Mu.Unlock()

	if o, ok := n.Notifications[user]; ok {
		o.Timer.Stop()
		delete(n.Notifications, user)
	}
}

func (n *Notifier) AddNotification(u string, p *NotificationPref, m *logger.LoggedMessage) {
	n.Mu.Lock()
	defer n.Mu.Unlock()

	if o, ok := n.Notifications[u]; ok {
		o.Messages = append(o.Messages, m)
		o.Timer.Reset(n.Config.Delay)
		log.Printf("highlight %d for %s added to pending notification (%d messages)", m.MessageId, u, len(o.Messages))
		return
	}

	log.Printf("highlight %d for %s: notifying in %s", m.MessageId, u, n.Config.Delay)

	o := &Notification{
		Pref:     p,
		User:     u,
		Messages: []*logger.LoggedMessage{m},
	}

	n.Notifications[u] = o

	o.Timer = time.AfterFunc(n.Config.Delay, func() {
		n.RemoveNotification(u)
		if streams := n.openStreams(u); streams > 0 {
			log.Printf("not notifying %s: %d open streams", u, streams)
			return
		}
		n.Send(o)
	})
}

// maxMessageAge is how old a highlight may be before it is discarded rather
// than notified, e.g. after the logger was down and nsqd replays a backlog of chats.
const maxMessageAge = 5 * time.Minute

// Accumulate handles what Notify queues, until Stop.
func (n *Notifier) Accumulate() {
	defer close(n.accumulating)
	for m := range n.Queue {
		n.accumulate(m)
	}
}

// Stop ends Accumulate, once it has handled the queue, and waits for it,
// so call it only once Accumulate has been started, and after the
// logger's Stop: a Notify after Stop panics.
// Notifications waiting for their delay, and messages a rate limit is
// holding, are not sent (the held ones are counted in the log).
func (n *Notifier) Stop() {
	close(n.Queue)
	<-n.accumulating
	n.Mu.Lock()
	held := 0
	for _, h := range n.held {
		h.Timer.Stop()
		held += len(h.Messages)
	}
	n.held = nil
	n.Mu.Unlock()
	if held > 0 {
		log.Printf("stopping: %d held message(s) not sent", held)
	}
}

// accumulate handles one highlight. Errors are logged and the highlight
// dropped, so one bad message or a database outage never stops the notifier.
func (n *Notifier) accumulate(m *logger.LoggedMessage) {
	received := time.Unix(int64(m.Message.Time), 0)
	if received.Add(maxMessageAge).Before(time.Now()) {
		log.Printf("discarding highlight %d on %s: too old (%s)", m.MessageId, m.ConnectionId, received.UTC().Format(time.RFC3339))
		return
	}

	user, p, err := n.lookup(m.ConnectionId)
	if err != nil {
		log.Printf("discarding highlight %d on %s: %v", m.MessageId, m.ConnectionId, err)
		return
	}

	// Skip if user has any streams open
	if streams := n.openStreams(user); streams > 0 {
		log.Printf("highlight %d for %s not notified: %d open streams", m.MessageId, user, streams)
		n.RemoveNotification(user)
		return
	}

	n.AddNotification(user, p, m)
}

// lookup finds the user who owns a connection and how to notify them.
func (n *Notifier) lookup(connection string) (string, *NotificationPref, error) {
	if n.store == nil {
		return "", nil, errors.New("no database")
	}
	t, ok, err := n.store.NotifyTarget(context.Background(), connection)
	if err != nil {
		return "", nil, fmt.Errorf("looking up connection: %w", err)
	}
	if !ok {
		return "", nil, fmt.Errorf("unknown connection")
	}

	p := &NotificationPref{EmailEnabled: t.EmailOn, EmailAddress: t.Email}
	for _, w := range t.WebPush {
		p.WebPushConfigs = append(p.WebPushConfigs, &WebPushConfig{User: t.User, Endpoint: w.Endpoint, Key: w.Key, Auth: w.Auth})
	}
	return t.User, p, nil
}

func (n *Notifier) userRateLimit() time.Duration {
	if n.Config.UserRateLimit == 0 {
		return DefaultUserRateLimit
	}
	return n.Config.UserRateLimit
}

func (n *Notifier) UserRateLimit(user string) bool {
	limit := n.userRateLimit()

	n.Mu.Lock()
	ts, ok := n.Last[user]
	n.Mu.Unlock()

	if ok {
		now := time.Now()
		if ts.Add(limit).After(now) {
			return true
		}
	}
	return false
}

func (n *Notifier) GlobalRateLimit() bool {
	rv := n.Limiter.Reserve()
	if !rv.OK() {
		return true
	}
	if delay := rv.Delay(); delay > 0 {
		log.Printf("global rate limit: waiting %s", delay)
		time.Sleep(delay)
	}
	return false
}

// via is a way to notify: email or web push, each with its own rate limit.
type via int

const (
	viaEmail via = iota
	viaPush
)

func (v via) String() string {
	if v == viaEmail {
		return "email"
	}
	return "web push"
}

type heldKey struct {
	user string
	via  via
}

func (n *Notifier) pushRateLimit() time.Duration {
	if n.Config.PushRateLimit == 0 {
		return DefaultPushRateLimit
	}
	return n.Config.PushRateLimit
}

// window is v's rate limit and when user was last notified by it (zero if
// never). n.Mu must be held.
func (n *Notifier) window(user string, v via) (time.Duration, time.Time) {
	if v == viaEmail {
		return n.userRateLimit(), n.Last[user]
	}
	return n.pushRateLimit(), n.LastPush[user]
}

// limited reports whether user was notified by v within its window, or
// has messages held for it still to send (which anything new joins).
func (n *Notifier) limited(user string, v via) bool {
	n.Mu.Lock()
	defer n.Mu.Unlock()
	if n.held[heldKey{user, v}] != nil {
		return true
	}
	limit, last := n.window(user, v)
	return !last.IsZero() && last.Add(limit).After(time.Now())
}

// Send notifies the user by email and every web push subscription they
// have. Email and push each have a rate limit (USER_RATE_LIMIT,
// PUSH_RATE_LIMIT): what one holds back isn't dropped but held, and sent
// with anything else held, as one email or push, when its window ends
// (hold). The global rate limit applies to both.
func (n *Notifier) Send(o *Notification) {
	email := o.Pref.EmailEnabled
	push := len(o.Pref.WebPushConfigs) > 0
	if !email && !push {
		log.Printf("not notifying %s: email off and no web push subscriptions", o.User)
		return
	}
	if email && n.limited(o.User, viaEmail) {
		n.hold(o, viaEmail)
		email = false
	}
	if push && n.limited(o.User, viaPush) {
		n.hold(o, viaPush)
		push = false
	}
	if email || push {
		n.deliver(o, email, push)
	}
}

// hold keeps o's messages for user's v until v's window ends, then sends
// them with anything else held for it (sendHeld).
func (n *Notifier) hold(o *Notification, v via) {
	k := heldKey{o.User, v}
	n.Mu.Lock()
	limit, last := n.window(o.User, v)
	if n.held == nil {
		n.held = map[heldKey]*Notification{}
	}
	h := n.held[k]
	if h == nil {
		h = &Notification{User: o.User}
		n.held[k] = h
		h.Timer = time.AfterFunc(time.Until(last.Add(limit)), func() { n.sendHeld(k) })
	}
	h.Pref = o.Pref
	h.Messages = append(h.Messages, o.Messages...)
	n.Mu.Unlock()
	verb := "emailed"
	if v == viaPush {
		verb = "pushed"
	}
	log.Printf("holding %d message(s) for %s's %s: %s less than %s ago", len(o.Messages), o.User, v, verb, limit)
}

// sendHeld sends what's held for k, by the user's settings now (email may
// have been turned off, or a push subscription removed, while it was
// held), unless the user has relaychat open by now, so has seen it.
func (n *Notifier) sendHeld(k heldKey) {
	n.Mu.Lock()
	h := n.held[k]
	delete(n.held, k)
	n.Mu.Unlock()
	if h == nil {
		return
	}
	not := func(why string) {
		log.Printf("not sending %d held message(s) to %s by %s: %s", len(h.Messages), k.user, k.via, why)
	}
	if n.store != nil {
		_, p, err := n.lookup(h.Messages[0].ConnectionId)
		if err != nil {
			not(err.Error())
			return
		}
		h.Pref = p
	}
	email := k.via == viaEmail && h.Pref.EmailEnabled
	push := k.via == viaPush && len(h.Pref.WebPushConfigs) > 0
	switch {
	case k.via == viaEmail && !email:
		not("email off")
		return
	case k.via == viaPush && !push:
		not("no web push subscriptions")
		return
	}
	if streams := n.openStreams(k.user); streams > 0 {
		not(fmt.Sprintf("%d open streams", streams))
		return
	}
	log.Printf("sending %d held message(s) to %s by %s", len(h.Messages), k.user, k.via)
	n.deliver(h, email, push)
}

// deliver sends o by email and/or web push now, each on its own, so one
// that fails, panics or hangs doesn't stop the others being tried.
func (n *Notifier) deliver(o *Notification, email, push bool) {
	if n.GlobalRateLimit() {
		log.Printf("not notifying %s: global rate limit", o.User)
		return
	}

	// Recorded before sending, so the rate limits hold while a slow send
	// is still going.
	now := time.Now()
	n.Mu.Lock()
	if email {
		n.Last[o.User] = now
	}
	if push {
		if n.LastPush == nil {
			n.LastPush = map[string]time.Time{}
		}
		n.LastPush[o.User] = now
	}
	n.Mu.Unlock()

	var wg sync.WaitGroup
	// Each send is counted once, under kind: by what f reports, or as a
	// failure if it panics.
	attempt := func(kind, what string, f func() bool) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			status := "failure"
			defer func() {
				if r := recover(); r != nil {
					log.Printf("%s for %s failed: panic: %v", what, o.User, r)
				}
				notificationsTotal[kind+"/"+status].Inc()
			}()
			if f() {
				status = "success"
			}
		}()
	}

	if email {
		attempt("email", "email", func() bool { return n.sendEmail(o) })
	}
	if push {
		for _, c := range o.Pref.WebPushConfigs {
			attempt("webpush", "web push to "+c.Endpoint, func() bool { return n.sendWebPush(o, c) })
		}
	}
	wg.Wait()
}

// sendEmail emails o, logs the outcome and reports whether it was sent.
func (n *Notifier) sendEmail(o *Notification) bool {
	if err := n.SendEmail(o.Messages, o.Pref.EmailAddress, o.User); err != nil {
		log.Printf("email to %s failed: %v", o.User, err)
		return false
	}
	log.Printf("emailed %s (%d messages)", o.User, len(o.Messages))
	return true
}

// sendWebPush pushes o to c, logs the outcome and reports whether the
// push service accepted it.
func (n *Notifier) sendWebPush(o *Notification, c *WebPushConfig) bool {
	res, body, err := n.SendWebPush(o.Messages, c)
	switch {
	case err != nil:
		log.Printf("web push to %s for %s failed: %v", c.Endpoint, c.User, err)
	case WebPushGone(res.StatusCode):
		log.Printf("web push to %s for %s: %s, deleting the subscription", c.Endpoint, c.User, res.Status)
		n.DeleteWebPushConfig(c)
	case res.StatusCode >= 400:
		log.Printf("web push to %s for %s failed: %s %s", c.Endpoint, c.User, res.Status, strings.TrimSpace(string(body)))
	default:
		log.Printf("web push to %s for %s: %s (%d messages)", c.Endpoint, c.User, res.Status, len(o.Messages))
		return true
	}
	return false
}

func (n *Notifier) DeleteWebPushConfig(c *WebPushConfig) {
	err := errors.New("no database")
	if n.store != nil {
		err = n.store.DeleteWebPush(context.Background(), c.User, c.Endpoint)
	}
	if err != nil {
		log.Printf("deleting web push %s for %s: %v", c.Endpoint, c.User, err)
	}
}
