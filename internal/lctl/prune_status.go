package lctl

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/lierc/lierc-api/internal/prune"
)

const pruneStatusUsage = `prune-status [--delete] [--keep N] [--batch N] [--connection ID[,ID...]]
        [--pause DURATION (1s)] [--budget DURATION (30m)] [--max-batches N]

Deletes status windows' old messages: per connection, each status window
(status, and names starting with *, like ZNC's *status) keeps its newest
--keep (default 1000) messages, however old, and loses the rest, oldest
first, in batches of --batch (default 500). Other channels are never
touched. Without --delete it's a dry run that lists the status windows with
old messages to delete, without counting them.

--connection limits it to these connections (default all). --pause waits
after each batch (default 1s; 0: no wait). --budget stops starting new
batches after that long (default 30m; 0: no limit) and --max-batches after
that many batches (0: no limit); run it again to carry on. Ctrl-C stops
between batches.

Each batch gets a line: connection, status window, first-last message id,
count, "deleted". Run only one prune-status at a time.`

func pruneStatus(ctx context.Context, env *Env, args []string) error {
	fs := NewFlags(env, "prune-status", pruneStatusUsage)
	del := fs.Bool("delete", false, "delete the messages (otherwise only list the status windows)")
	keep := fs.Int("keep", 1000, "newest messages to keep in each status window")
	batch := fs.Int("batch", 500, "messages per batch")
	pause := fs.Duration("pause", time.Second, "how long to wait between batches (0: none)")
	budget := fs.Duration("budget", 30*time.Minute, "stop starting new batches after this long (0: no limit)")
	maxBatches := fs.Int("max-batches", 0, "stop after this many batches (0: no limit)")
	conns := fs.String("connection", "", "only these connection ids, comma separated (default all)")
	if err := Parse(fs, args); err != nil {
		return err
	}
	switch {
	case fs.NArg() != 0:
		return &UsageError{Msg: "prune-status takes no arguments"}
	case *keep < 1:
		return &UsageError{Msg: "--keep must be at least 1"}
	case *batch < 1:
		return &UsageError{Msg: "--batch must be at least 1"}
	case *pause < 0:
		return &UsageError{Msg: "--pause can't be negative"}
	case *budget < 0:
		return &UsageError{Msg: "--budget can't be negative"}
	case *maxBatches < 0:
		return &UsageError{Msg: "--max-batches can't be negative"}
	}

	ids, err := connectionIDs(ctx, env, *conns)
	if err != nil {
		return err
	}

	opts := prune.Options{Keep: *keep, Batch: *batch, Connections: ids}
	windows, err := prune.Windows(ctx, env.Store, opts)
	if err != nil {
		return err
	}
	out := env.Stdout

	if !*del {
		for _, c := range windows {
			fmt.Fprintf(out, "%s %s to delete\n", c.Connection, c.Channel)
		}
		fmt.Fprintf(out, "would delete from %d status window(s)\n", len(windows))
		if len(windows) > 0 {
			fmt.Fprintln(out, "run again with --delete to do it")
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
	for _, c := range windows {
		for {
			if err := ctx.Err(); err != nil {
				stopErr, stopped = err, "interrupted"
				break loop
			}
			if *budget > 0 && env.now().Sub(started) >= *budget {
				stopped = "budget spent"
				break loop
			}
			b, more, err := prune.Prune(ctx, env.Store, c, opts)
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
			if *maxBatches > 0 && done >= *maxBatches {
				stopped = fmt.Sprintf("--max-batches %d reached", *maxBatches)
				break loop
			}
			// it can't tell which batch is the last, so it pauses after each one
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
// deleted while prune-status ran: the batch fails its key check (23503), or
// deadlocks with the delete's cascade (40P01).
func deletedMeanwhile(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && (pgErr.Code == "23503" || pgErr.Code == "40P01")
}
