package lctl

import (
	"strings"
	"testing"
	"time"
)

// seedStatus adds users and connections c1 and c2, each with 10 old
// messages in #a and then 10 in its status window (ids come in insertion
// order: c1 #a 1-10, c2 #a 11-20, c1 status 21-30, c2 status 31-40), and
// returns the user.
func seedStatus(h *harness) string {
	u := h.user("ann")
	insertConn(h, "c1", u, cfg)
	insertConn(h, "c2", u, cfg)
	addOld(h, u, "c1", "#a", 10)
	addOld(h, u, "c2", "#a", 10)
	addOld(h, u, "c1", "status", 10)
	addOld(h, u, "c2", "status", 10)
	return u
}

func addOld(h *harness, user, conn, channel string, n int) {
	h.exec(`INSERT INTO logs (channel_id, time, message)
	  SELECT test_channel_id($1, $2), now() - interval '60 days' + g * interval '1 second', '{}' FROM generate_series(1, $3::int) g`,
		conn, channel, n)
}

func TestPruneStatusDryRun(t *testing.T) {
	h := newHarness(t)
	seedStatus(h)
	if err := h.run("prune-status", "--keep", "3", "--batch", "2", "--connection", "c1"); err != nil {
		t.Fatal(err)
	}
	t.Log("\n" + h.out())
	// no counts: a dry run only says which status windows have old
	// messages to delete
	h.has("c1 status to delete\n", "would delete from 1 status window(s)\n", "run again with --delete to do it\n")
	h.lacks("#a", "c2", "c1 status 2", "deleted\n")
	if n := h.count(`SELECT count(*) FROM logs`); n != 40 {
		t.Errorf("%d log rows after a dry run, want 40", n)
	}
	if len(h.slept) != 0 {
		t.Errorf("a dry run slept %v", h.slept)
	}
}

func TestPruneStatusDryRunNothing(t *testing.T) {
	h := newHarness(t)
	u := h.user("ann")
	insertConn(h, "c1", u, cfg)
	addOld(h, u, "c1", "#a", 1600)
	if err := h.run("prune-status"); err != nil {
		t.Fatal(err)
	}
	h.has("would delete from 0 status window(s)\n")
	h.lacks("#a", "run again")
}

// Each status window keeps its newest --keep messages and loses the rest,
// oldest first, in batches of --batch; other channels are never touched.
func TestPruneStatusDeletesStatus(t *testing.T) {
	h := newHarness(t)
	seedStatus(h)
	if err := h.run("prune-status", "--delete", "--keep", "3", "--batch", "3", "--pause", "0"); err != nil {
		t.Fatal(err)
	}
	t.Log("\n" + h.out())
	h.has("c1 status 21-23 3 deleted\n", "c1 status 24-26 3 deleted\n", "c1 status 27-27 1 deleted\n",
		"c2 status 31-33 3 deleted\n", "c2 status 37-37 1 deleted\n", "deleted 14 status message(s)\n")
	h.lacks("#a", "block(s)", "moved")
	if n := h.count(`SELECT count(*) FROM logs_v WHERE channel = '#a'`); n != 20 {
		t.Errorf("%d #a rows, want all 20", n)
	}
	if n := h.count(`SELECT count(*) FROM logs_v WHERE channel = 'status'`); n != 6 {
		t.Errorf("%d status rows left, want 3 each", n)
	}
}

func TestPruneStatusPauses(t *testing.T) {
	h := newHarness(t)
	seedStatus(h)
	if err := h.run("prune-status", "--delete", "--keep", "3", "--batch", "3", "--connection", "c1", "--pause", "7s"); err != nil {
		t.Fatal(err)
	}
	// a pause after every batch: it can't know which is the last
	if len(h.slept) != 3 || h.slept[0] != 7*time.Second || h.slept[2] != 7*time.Second {
		t.Errorf("slept %v, want a 7s pause after each of three batches", h.slept)
	}
}

func TestPruneStatusDefaultPause(t *testing.T) {
	h := newHarness(t)
	seedStatus(h)
	if err := h.run("prune-status", "--delete", "--keep", "3", "--batch", "3", "--connection", "c1"); err != nil {
		t.Fatal(err)
	}
	if len(h.slept) != 3 || h.slept[0] != time.Second || h.slept[2] != time.Second {
		t.Errorf("slept %v, want a 1s pause after each of three batches", h.slept)
	}
}

func TestPruneStatusDefaultBudget(t *testing.T) {
	h := newHarness(t)
	seedStatus(h)
	clock := time.Now()
	h.env.Now = func() time.Time { return clock }
	h.beforeSleep = func() { clock = clock.Add(20 * time.Minute) }
	if err := h.run("prune-status", "--delete", "--keep", "3", "--batch", "3", "--connection", "c1"); err != nil {
		t.Fatal(err)
	}
	h.has("deleted 6 status message(s)", "budget")
}

func TestPruneStatusNoPauseNoBudget(t *testing.T) {
	h := newHarness(t)
	seedStatus(h)
	clock := time.Now()
	h.env.Now = func() time.Time { return clock }
	h.beforeSleep = func() { clock = clock.Add(20 * time.Minute) }
	if err := h.run("prune-status", "--delete", "--keep", "3", "--batch", "3", "--connection", "c1", "--pause", "0", "--budget", "0"); err != nil {
		t.Fatal(err)
	}
	h.has("deleted 7 status message(s)")
	if len(h.slept) != 0 {
		t.Errorf("slept %v, want none", h.slept)
	}
}

func TestPruneStatusMaxBatches(t *testing.T) {
	h := newHarness(t)
	seedStatus(h)
	if err := h.run("prune-status", "--delete", "--keep", "3", "--batch", "3", "--max-batches", "2"); err != nil {
		t.Fatal(err)
	}
	h.has("stopped: --max-batches 2 reached\n", "deleted 6 status message(s)\n")
	if n := h.count(`SELECT count(*) FROM logs_v WHERE channel = 'status'`); n != 14 {
		t.Errorf("%d status rows left, want 14", n)
	}
}

func TestPruneStatusConnection(t *testing.T) {
	h := newHarness(t)
	seedStatus(h)
	if err := h.run("prune-status", "--keep", "3", "--batch", "3", "--connection", "c1"); err != nil {
		t.Fatal(err)
	}
	h.has("c1 status to delete\n")
	h.lacks("c2")
	if err := h.run("prune-status", "--delete", "--keep", "3", "--batch", "3", "--connection", "c1", "--pause", "0"); err != nil {
		t.Fatal(err)
	}
	if n := h.count(`SELECT count(*) FROM logs_v WHERE connection_id = 'c2' AND channel = 'status'`); n != 10 {
		t.Errorf("c2 has %d status rows, want 10", n)
	}
	// both, with a repeated id listed once
	if err := h.run("prune-status", "--delete", "--keep", "3", "--batch", "3", "--connection", "c1,c2,c2", "--pause", "0"); err != nil {
		t.Fatal(err)
	}
	h.has("c2 status 31-33 3 deleted\n", "deleted 7 status message(s)\n")
	if n := h.count(`SELECT count(*) FROM logs_v WHERE channel = 'status'`); n != 6 {
		t.Errorf("%d status rows left, want 3 each", n)
	}
}

func TestPruneStatusUnknownConnection(t *testing.T) {
	h := newHarness(t)
	seedStatus(h)
	err := h.run("prune-status", "--delete", "--keep", "3", "--batch", "3", "--connection", "c1,nope")
	var ue *UsageError
	if err == nil || !asUsage(err, &ue) || !strings.Contains(err.Error(), "nope") {
		t.Fatalf("got %v, want a usage error naming nope", err)
	}
	if n := h.count(`SELECT count(*) FROM logs`); n != 40 {
		t.Errorf("%d log rows after an unknown id, want 40", n)
	}
}

func TestPruneStatusBudget(t *testing.T) {
	h := newHarness(t)
	seedStatus(h)
	clock := time.Now()
	h.env.Now = func() time.Time { return clock }
	h.beforeSleep = func() { clock = clock.Add(40 * time.Second) }
	if err := h.run("prune-status", "--delete", "--keep", "3", "--batch", "3", "--connection", "c1", "--pause", "1s", "--budget", "1m"); err != nil {
		t.Fatal(err)
	}
	t.Log("\n" + h.out())
	h.has("deleted 6 status message(s)", "budget")
}

func TestPruneStatusUsage(t *testing.T) {
	h := newHarness(t)
	for _, args := range [][]string{
		{"--min-age", "7d"}, {"--keep", "0"}, {"--batch", "0"},
		{"--pause", "-1s"}, {"--budget", "-1s"}, {"--max-batches", "-1"}, {"extra"},
		// archive's old flags are unknown, so a script still using them fails
		// instead of silently doing a dry run
		{"--move"}, {"--block", "2"}, {"--max-blocks", "2"}, {"--status-only"},
	} {
		var ue *UsageError
		if err := h.run("prune-status", args...); err == nil || !asUsage(err, &ue) {
			t.Errorf("%v: got %v, want a usage error", args, err)
		}
	}
}

// Age doesn't count: a status window of recent messages loses all but its
// newest --keep, like one of old messages.
func TestPruneStatusIgnoresAge(t *testing.T) {
	h := newHarness(t)
	u := h.user("ann")
	insertConn(h, "c1", u, cfg)
	insertConn(h, "c2", u, cfg)
	for _, w := range []struct {
		conn string
		age  string
	}{{"c1", "10 days"}, {"c2", "1 hour"}} {
		h.exec(`INSERT INTO logs (channel_id, time, message)
		  SELECT test_channel_id($1, 'status'), now() - $2::interval + g * interval '1 second', '{}' FROM generate_series(1, 10) g`,
			w.conn, w.age)
	}
	if err := h.run("prune-status", "--delete", "--keep", "3", "--batch", "3", "--pause", "0"); err != nil {
		t.Fatal(err)
	}
	for _, conn := range []string{"c1", "c2"} {
		if n := h.count(`SELECT count(*) FROM logs_v WHERE connection_id = $1`, conn); n != 3 {
			t.Errorf("%s: %d status rows left, want 3 (messages from the last hour go too)", conn, n)
		}
	}
}

// By default a status window keeps its newest 1,000 messages: of 1,600,
// 600 are deleted, in batches of 500.
func TestPruneStatusDefaultKeep(t *testing.T) {
	h := newHarness(t)
	u := h.user("ann")
	insertConn(h, "c1", u, cfg)
	addOld(h, u, "c1", "status", 1600)
	if err := h.run("prune-status", "--delete", "--connection", "c1", "--pause", "0"); err != nil {
		t.Fatal(err)
	}
	h.has("c1 status 1-500 500 deleted\n", "c1 status 501-600 100 deleted\n", "deleted 600 status message(s)\n")
	if n := h.count(`SELECT count(*) FROM logs_v WHERE connection_id = 'c1'`); n != 1000 {
		t.Errorf("%d messages left in log, want 1000", n)
	}
}

// ZNC's *status is deleted like the status window, and named in the output.
func TestPruneStatusStarStatus(t *testing.T) {
	h := newHarness(t)
	u := h.user("ann")
	insertConn(h, "c1", u, cfg)
	addOld(h, u, "c1", "*status", 10)
	if err := h.run("prune-status", "--keep", "3", "--batch", "3", "--connection", "c1"); err != nil {
		t.Fatal(err)
	}
	h.has("c1 *status to delete\n", "would delete from 1 status window(s)\n")
	if err := h.run("prune-status", "--delete", "--keep", "3", "--batch", "3", "--connection", "c1", "--pause", "0"); err != nil {
		t.Fatal(err)
	}
	h.has("c1 *status 1-3 3 deleted\n", "deleted 7 status message(s)\n")
	if n := h.count(`SELECT count(*) FROM logs`); n != 3 {
		t.Errorf("%d log rows left, want 3", n)
	}
}

// A connection deleted while the prune runs (its batch fails the key
// check, or deadlocks with the delete's cascade) is skipped, and the run
// goes on with the others.
func TestPruneStatusSkipsDeletedConnection(t *testing.T) {
	h := newHarness(t)
	seedStatus(h)
	// stands in for c1's delete committing between the candidates and its batch
	h.exec(`CREATE FUNCTION deleted_meanwhile() RETURNS trigger AS $$
	  BEGIN
	    IF (SELECT connection_id FROM channels WHERE id = OLD.channel_id) = 'c1' THEN
	      RAISE foreign_key_violation USING MESSAGE = 'c1 was deleted';
	    END IF;
	    RETURN OLD;
	  END $$ LANGUAGE plpgsql`)
	h.exec(`CREATE TRIGGER deleted_meanwhile BEFORE DELETE ON logs FOR EACH ROW EXECUTE FUNCTION deleted_meanwhile()`)
	if err := h.run("prune-status", "--delete", "--keep", "3", "--batch", "3", "--pause", "0"); err != nil {
		t.Fatal(err)
	}
	h.has("skipped c1 status: deleted meanwhile\n", "c2 status 31-33 3 deleted\n", "deleted 7 status message(s)\n")
	if n := h.count(`SELECT count(*) FROM logs_v WHERE connection_id = 'c1' AND channel = 'status'`); n != 10 {
		t.Errorf("c1 has %d status rows, want 10 untouched", n)
	}
}

// The validation messages use the flag names.
func TestPruneStatusUsageMessages(t *testing.T) {
	h := newHarness(t)
	for args, want := range map[string]string{
		"--batch 0":        "--batch must be at least 1",
		"--max-batches -1": "--max-batches can't be negative",
		"extra":            "prune-status takes no arguments",
	} {
		err := h.run("prune-status", strings.Fields(args)...)
		var ue *UsageError
		if err == nil || !asUsage(err, &ue) || ue.Msg != want {
			t.Errorf("%s: got %v, want usage error %q", args, err, want)
		}
	}
}
