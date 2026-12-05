package lctl

import (
	"context"
	"fmt"
	"time"
)

const unarchiveUsage = `unarchive [--move] [--connection ID[,ID...]]
        [--pause DURATION (1s)] [--budget DURATION (30m)] [--max-blocks N]

Moves archive blocks (log_archives) back into the log, undoing lctl archive.
Per connection and channel it moves the newest block first, then the next
newest, until the channel has none left, before it goes on to the next
channel. Without --move it's a dry run that lists the channels with archive
blocks and how many.

Run it with the nightly archive move stopped (lctl archive --status-only
leaves the blocks alone), or the next archive moves the rows out again.

--connection limits it to these connections (default all). --pause waits
after each block (default 1s; 0: no wait). --budget stops starting new blocks
after that long (default 30m; 0: no limit) and --max-blocks after that many
blocks (0: no limit); run it again to carry on. Ctrl-C stops between blocks.

Each block gets a line: connection, channel, first-last message id, count.
Run only one unarchive at a time.`

func unarchiveCmd(ctx context.Context, env *Env, args []string) error {
	fs := NewFlags(env, "unarchive", unarchiveUsage)
	move := fs.Bool("move", false, "move the blocks (otherwise only list what would move)")
	pause := fs.Duration("pause", time.Second, "how long to wait between blocks (0: none)")
	budget := fs.Duration("budget", 30*time.Minute, "stop starting new blocks after this long (0: no limit)")
	maxBlocks := fs.Int("max-blocks", 0, "stop after this many blocks (0: no limit)")
	conns := fs.String("connection", "", "only these connection ids, comma separated (default all)")
	if err := Parse(fs, args); err != nil {
		return err
	}
	switch {
	case fs.NArg() != 0:
		return &UsageError{Msg: "unarchive takes no arguments"}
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
	cands, err := env.Store.UnarchiveCandidates(ctx, ids)
	if err != nil {
		return err
	}
	out := env.Stdout

	if !*move {
		blocks := 0
		for _, c := range cands {
			fmt.Fprintf(out, "%s %s %d block(s)\n", c.Connection, c.Channel, c.Movable)
			blocks += c.Movable
		}
		fmt.Fprintf(out, "would move %d block(s) from %d channel(s)\n", blocks, len(cands))
		if len(cands) > 0 {
			fmt.Fprintln(out, "run again with --move to do it")
		}
		return nil
	}

	blocks, msgs := 0, 0
	totals := func() {
		fmt.Fprintf(out, "moved %d block(s), %d message(s)\n", blocks, msgs)
	}
	started := env.now()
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
			b, more, err := env.Store.UnarchiveBlock(ctx, c.Connection, c.Channel)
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
			fmt.Fprintf(out, "%s %s %d-%d %d\n", c.Connection, c.Channel, b.FirstID, b.LastID, b.Count)
			blocks++
			msgs += b.Count
			if *maxBlocks > 0 && blocks >= *maxBlocks {
				stopped = fmt.Sprintf("--max-blocks %d reached", *maxBlocks)
				break loop
			}
			// it can't tell which block is the last without asking for
			// another; it pauses after each one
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
