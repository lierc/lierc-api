package lctl

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/lierc/lierc-api/internal/archive"
)

const archiveUsage = `archive [--move] [--keep N] [--block N] [--connection ID[,ID...]]
        [--pause DURATION (1s)] [--budget DURATION (30m)] [--max-blocks N]

Deletes status windows' old messages: per connection, each status window
(status, and names starting with *, like ZNC's *status) keeps its newest
--keep (default 1000) messages, however old, and loses the rest, oldest
first, in batches of --block (default 500). Other channels are never
touched. Without --move it's a dry run that lists the status windows with
old messages to delete, without counting them.

--status-only is accepted and does nothing: deleting status windows' old
messages is all archive does.

--connection limits it to these connections (default all). --pause waits
after each batch (default 1s; 0: no wait). --budget stops starting new
batches after that long (default 30m; 0: no limit) and --max-blocks after
that many batches (0: no limit); run it again to carry on. Ctrl-C stops
between batches.

Each batch gets a line: connection, status window, first-last message id,
count, "deleted". Run only one archive at a time.`

func archiveCmd(ctx context.Context, env *Env, args []string) error {
	fs := NewFlags(env, "archive", archiveUsage)
	move := fs.Bool("move", false, "delete the messages (otherwise only list the status windows)")
	fs.Bool("status-only", false, "does nothing; kept so older invocations still run")
	keep := fs.Int("keep", 1000, "newest messages to keep in each status window")
	block := fs.Int("block", 500, "messages per batch")
	pause := fs.Duration("pause", time.Second, "how long to wait between batches (0: none)")
	budget := fs.Duration("budget", 30*time.Minute, "stop starting new batches after this long (0: no limit)")
	maxBlocks := fs.Int("max-blocks", 0, "stop after this many batches (0: no limit)")
	conns := fs.String("connection", "", "only these connection ids, comma separated (default all)")
	if err := Parse(fs, args); err != nil {
		return err
	}
	switch {
	case fs.NArg() != 0:
		return &UsageError{Msg: "archive takes no arguments"}
	case *keep < 1:
		return &UsageError{Msg: "--keep must be at least 1"}
	case *block < 1:
		return &UsageError{Msg: "--block must be at least 1"}
	case *pause < 0:
		return &UsageError{Msg: "--pause can't be negative"}
	case *budget < 0:
		return &UsageError{Msg: "--budget can't be negative"}
	case *maxBlocks < 0:
		return &UsageError{Msg: "--max-blocks can't be negative"}
	}

	ids, err := connectionIDs(ctx, env, *conns)
	if err != nil {
		return err
	}

	opts := archive.Options{Keep: *keep, Block: *block, Connections: ids}
	cands, err := archive.Candidates(ctx, env.Store, opts)
	if err != nil {
		return err
	}
	out := env.Stdout

	if !*move {
		for _, c := range cands {
			fmt.Fprintf(out, "%s %s to delete\n", c.Connection, c.Channel)
		}
		fmt.Fprintf(out, "would delete from %d status window(s)\n", len(cands))
		if len(cands) > 0 {
			fmt.Fprintln(out, "run again with --move to do it")
		}
		return nil
	}

	deleted := 0
	totals := func() {
		fmt.Fprintf(out, "deleted %d status message(s)\n", deleted)
	}
	started := env.now()
	done := 0
	var stopErr error
	stopped := ""
loop:
	for _, c := range cands {
		for {
			if err := ctx.Err(); err != nil {
				stopErr, stopped = err, "interrupted"
				break loop
			}
			if *budget > 0 && env.now().Sub(started) >= *budget {
				stopped = "budget spent"
				break loop
			}
			b, more, err := archive.DropStatus(ctx, env.Store, c, opts)
			if deletedMeanwhile(err) {
				fmt.Fprintf(out, "skipped %s %s: deleted meanwhile\n", c.Connection, c.Channel)
				break
			}
			if err != nil {
				fmt.Fprintf(out, "stopped at %s %s: %v\n", c.Connection, c.Channel, err)
				totals()
				return err
			}
			if !more {
				break
			}
			done++
			fmt.Fprintf(out, "%s %s %d-%d %d deleted\n", b.Connection, b.Channel, b.FirstID, b.LastID, b.Count)
			deleted += b.Count
			if *maxBlocks > 0 && done >= *maxBlocks {
				stopped = fmt.Sprintf("--max-blocks %d reached", *maxBlocks)
				break loop
			}
			// counts are capped at a batch, so it can't tell which batch
			// is the last; it pauses after each one
			if *pause > 0 {
				if err := env.Sleep(ctx, *pause); err != nil {
					stopErr, stopped = err, "interrupted"
					break loop
				}
			}
		}
	}
	if stopped != "" {
		fmt.Fprintf(out, "stopped: %s\n", stopped)
	}
	totals()
	return stopErr
}

// connectionIDs splits a --connection value into its distinct ids, in
// order, and checks that each is a saved connection. An empty value means
// all connections: no ids.
func connectionIDs(ctx context.Context, env *Env, value string) ([]string, error) {
	var ids []string
	seen := map[string]bool{}
	for _, id := range strings.Split(value, ",") {
		if id = strings.TrimSpace(id); id != "" && !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	if value != "" && len(ids) == 0 {
		return nil, &UsageError{Msg: "--connection needs connection ids"}
	}
	for _, id := range ids {
		_, ok, err := env.Store.LookupConfig(ctx, id)
		if err != nil {
			return nil, fmt.Errorf("looking up %s: %v", id, err)
		}
		if !ok {
			return nil, &UsageError{Msg: fmt.Sprintf("unknown connection %s", id)}
		}
	}
	return ids, nil
}

// deletedMeanwhile reports whether err is a batch's connection being
// deleted while the archive ran: the batch fails its key check (23503), or
// deadlocks with the delete's cascade (40P01).
func deletedMeanwhile(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && (pgErr.Code == "23503" || pgErr.Code == "40P01")
}
