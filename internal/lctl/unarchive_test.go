package lctl

import (
	"context"
	"strings"
	"testing"
	"time"
)

// seedArchived is seedArchive with every old message but the newest 3 of
// each connection's #a moved into blocks of 2: three blocks (1-2, 3-4,
// 5-6) for c1 and three (11-12, 13-14, 15-16) for c2.
func seedArchived(t *testing.T, h *harness) {
	t.Helper()
	seedArchive(h)
	if err := h.run("archive", "--move", "--keep", "3", "--block", "2", "--pause", "0"); err != nil {
		t.Fatal(err)
	}
	if n := h.count(`SELECT count(*) FROM log_archives`); n != 6 {
		t.Fatalf("%d archive rows seeded, want 6", n)
	}
	h.stdout.Reset()
}

func TestUnarchiveDryRun(t *testing.T) {
	h := newHarness(t)
	seedArchived(t, h)
	if err := h.run("unarchive", "--connection", "c1"); err != nil {
		t.Fatal(err)
	}
	t.Log("\n" + h.out())
	h.has("c1 #a 3 block(s)\n", "would move 3 block(s) from 1 channel(s)\n", "run again with --move to do it\n")
	h.lacks("c2", "moved")
	if n := h.count(`SELECT count(*) FROM log_archives`); n != 6 {
		t.Errorf("%d archive rows after a dry run, want 6", n)
	}
	if n := h.count(`SELECT count(*) FROM logs`); n != 8 {
		t.Errorf("%d log rows after a dry run, want 8", n)
	}
}

func TestUnarchiveDryRunNothing(t *testing.T) {
	h := newHarness(t)
	seedArchive(h)
	if err := h.run("unarchive"); err != nil {
		t.Fatal(err)
	}
	h.has("would move 0 block(s) from 0 channel(s)\n")
	h.lacks("run again")
}

func TestUnarchiveMove(t *testing.T) {
	h := newHarness(t)
	seedArchived(t, h)
	if err := h.run("unarchive", "--move"); err != nil {
		t.Fatal(err)
	}
	t.Log("\n" + h.out())
	// all of one channel's blocks, newest first, then the next channel
	want := []string{"c1 #a 5-6 2\n", "c1 #a 3-4 2\n", "c1 #a 1-2 2\n", "c2 #a 15-16 2\n", "c2 #a 13-14 2\n", "c2 #a 11-12 2\n",
		"moved 6 block(s), 12 message(s)\n"}
	h.has(want...)
	if got := h.out(); strings.Index(got, want[2]) > strings.Index(got, want[3]) || strings.Index(got, want[0]) > strings.Index(got, want[1]) {
		t.Errorf("blocks out of order:\n%s", got)
	}
	h.lacks("stopped")
	if n := h.count(`SELECT count(*) FROM log_archives`); n != 0 {
		t.Errorf("%d archive rows left, want 0", n)
	}
	if n := h.count(`SELECT count(*) FROM logs`); n != 20 {
		t.Errorf("%d log rows, want 20", n)
	}
}

func TestUnarchiveMaxBlocks(t *testing.T) {
	h := newHarness(t)
	seedArchived(t, h)
	if err := h.run("unarchive", "--move", "--connection", "c1", "--max-blocks", "1"); err != nil {
		t.Fatal(err)
	}
	h.has("c1 #a 5-6 2\n", "stopped: --max-blocks 1 reached\n", "moved 1 block(s), 2 message(s)\n")
	if n := h.count(`SELECT count(*) FROM log_archives_v WHERE connection_id = 'c1'`); n != 2 {
		t.Errorf("c1 has %d blocks, want 2", n)
	}
	if n := h.count(`SELECT min(id) FROM logs_v WHERE connection_id = 'c1'`); n != 5 {
		t.Errorf("oldest c1 log row is %d, want 5 (the newest block comes back first)", n)
	}
	h.stdout.Reset()
	// a second run continues where it stopped
	if err := h.run("unarchive", "--move", "--connection", "c1"); err != nil {
		t.Fatal(err)
	}
	h.has("c1 #a 3-4 2\n", "c1 #a 1-2 2\n", "moved 2 block(s), 4 message(s)\n")
	h.lacks("5-6", "stopped")
	if n := h.count(`SELECT count(*) FROM log_archives`); n != 3 {
		t.Errorf("%d archive rows left, want c2's 3", n)
	}
	if n := h.count(`SELECT count(*) FROM logs_v WHERE connection_id = 'c1'`); n != 10 {
		t.Errorf("c1 has %d log rows, want 10", n)
	}
}

func TestUnarchivePauses(t *testing.T) {
	h := newHarness(t)
	seedArchived(t, h)
	if err := h.run("unarchive", "--move", "--connection", "c1"); err != nil {
		t.Fatal(err)
	}
	if len(h.slept) != 3 || h.slept[0] != time.Second || h.slept[2] != time.Second {
		t.Errorf("slept %v, want a 1s pause after each of three blocks", h.slept)
	}
	h.slept = nil
	if err := h.run("unarchive", "--move", "--connection", "c2", "--pause", "0"); err != nil {
		t.Fatal(err)
	}
	if len(h.slept) != 0 {
		t.Errorf("slept %v, want none", h.slept)
	}
}

func TestUnarchiveBudget(t *testing.T) {
	h := newHarness(t)
	seedArchived(t, h)
	clock := time.Now()
	h.env.Now = func() time.Time { return clock }
	h.beforeSleep = func() { clock = clock.Add(20 * time.Minute) }
	if err := h.run("unarchive", "--move", "--connection", "c1"); err != nil {
		t.Fatal(err)
	}
	h.has("stopped: budget spent\n", "moved 2 block(s), 4 message(s)\n")
	if n := h.count(`SELECT count(*) FROM log_archives_v WHERE connection_id = 'c1'`); n != 1 {
		t.Errorf("c1 has %d blocks, want 1", n)
	}
	h.stdout.Reset()
	// no limit: the rest in one go
	if err := h.run("unarchive", "--move", "--budget", "0"); err != nil {
		t.Fatal(err)
	}
	h.has("moved 4 block(s), 8 message(s)\n")
	h.lacks("stopped")
}

func TestUnarchiveInterrupted(t *testing.T) {
	h := newHarness(t)
	seedArchived(t, h)
	h.sleepErr = context.Canceled
	err := h.run("unarchive", "--move")
	if err != context.Canceled {
		t.Fatalf("got %v, want the interruption", err)
	}
	h.has("stopped: interrupted\n", "moved 1 block(s), 2 message(s)\n")
}

func TestUnarchiveConnection(t *testing.T) {
	h := newHarness(t)
	seedArchived(t, h)
	if err := h.run("unarchive", "--move", "--connection", "c2,c2", "--pause", "0"); err != nil {
		t.Fatal(err)
	}
	h.has("c2 #a 15-16 2\n", "moved 3 block(s), 6 message(s)\n")
	h.lacks("c1")
	if n := h.count(`SELECT count(*) FROM log_archives_v WHERE connection_id = 'c1'`); n != 3 {
		t.Errorf("c1 has %d blocks, want 3 untouched", n)
	}
}

func TestUnarchiveUnknownConnection(t *testing.T) {
	h := newHarness(t)
	seedArchived(t, h)
	err := h.run("unarchive", "--move", "--connection", "c1,nope")
	var ue *UsageError
	if err == nil || !asUsage(err, &ue) || !strings.Contains(err.Error(), "nope") {
		t.Fatalf("got %v, want a usage error naming nope", err)
	}
	if n := h.count(`SELECT count(*) FROM log_archives`); n != 6 {
		t.Errorf("%d archive rows after an unknown id, want 6", n)
	}
}

func TestUnarchiveUsage(t *testing.T) {
	h := newHarness(t)
	for _, args := range [][]string{
		{"--pause", "-1s"}, {"--budget", "-1s"}, {"--max-blocks", "-1"}, {"--connection", ","}, {"--keep", "3"}, {"extra"},
	} {
		var ue *UsageError
		if err := h.run("unarchive", args...); err == nil || !asUsage(err, &ue) {
			t.Errorf("%v: got %v, want a usage error", args, err)
		}
	}
}

// A connection deleted while it runs (its message fails the key check, or
// deadlocks with the delete's cascade) is skipped, and the run goes on with
// the others.
func TestUnarchiveSkipsDeletedConnection(t *testing.T) {
	h := newHarness(t)
	seedArchived(t, h)
	// stands in for c1's delete committing between the candidates and its block
	h.exec(`CREATE FUNCTION deleted_meanwhile() RETURNS trigger AS $$
	  BEGIN
	    IF (SELECT connection_id FROM channels WHERE id = NEW.channel_id) = 'c1' THEN
	      RAISE foreign_key_violation USING MESSAGE = 'c1 was deleted';
	    END IF;
	    RETURN NEW;
	  END $$ LANGUAGE plpgsql`)
	h.exec(`CREATE TRIGGER deleted_meanwhile BEFORE INSERT ON logs FOR EACH ROW EXECUTE FUNCTION deleted_meanwhile()`)
	if err := h.run("unarchive", "--move"); err != nil {
		t.Fatal(err)
	}
	h.has("skipped c1 #a: deleted meanwhile\n", "c2 #a 15-16 2\n", "moved 3 block(s), 6 message(s)\n")
	if n := h.count(`SELECT count(*) FROM log_archives_v WHERE connection_id = 'c2'`); n != 0 {
		t.Errorf("c2 has %d blocks left, want 0", n)
	}
	if n := h.count(`SELECT count(*) FROM log_archives_v WHERE connection_id = 'c1'`); n != 3 {
		t.Errorf("c1 has %d blocks, want 3 untouched", n)
	}
}

func TestArchiveStatusOnlyDryRun(t *testing.T) {
	h := newHarness(t)
	u := seedArchive(h)
	addOld(h, u, "c1", "status", 8)
	if err := h.run("archive", "--status-only", "--keep", "3", "--block", "2"); err != nil {
		t.Fatal(err)
	}
	t.Log("\n" + h.out())
	h.has("c1 status to delete\n", "would delete from 1 status window(s)\n", "run again with --move to do it\n")
	h.lacks("#a", "would archive")
	if n := h.count(`SELECT count(*) FROM logs`); n != 28 {
		t.Errorf("%d log rows after a dry run, want 28", n)
	}
}

func TestArchiveStatusOnlyMove(t *testing.T) {
	h := newHarness(t)
	u := seedArchive(h)
	addOld(h, u, "c1", "status", 10)
	addOld(h, u, "c1", "*status", 5)
	if err := h.run("archive", "--status-only", "--move", "--keep", "3", "--block", "3", "--pause", "0"); err != nil {
		t.Fatal(err)
	}
	t.Log("\n" + h.out())
	h.has("c1 status 21-23 3 deleted\n", "moved 0 block(s), 0 message(s); deleted 9 status message(s)\n")
	h.lacks("#a")
	if n := h.count(`SELECT count(*) FROM log_archives`); n != 0 {
		t.Errorf("%d archive rows, want none", n)
	}
	if n := h.count(`SELECT count(*) FROM logs_v WHERE channel = '#a'`); n != 20 {
		t.Errorf("%d #a rows, want all 20", n)
	}
	if n := h.count(`SELECT count(*) FROM logs_v WHERE channel IN ('status', '*status')`); n != 6 {
		t.Errorf("%d status rows left, want 3 each", n)
	}
}
