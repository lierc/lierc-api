// Package archive deletes old status window messages.
//
// Per connection, each status window keeps its Keep newest messages,
// however recent, and loses the rest, oldest first, in batches of up to
// Block messages. Other channels are never touched.
package archive

import (
	"context"
	"fmt"
	"strings"

	"github.com/lierc/lierc-api/internal/db"
)

// statusChannel is the channel name the logger uses for status windows.
const statusChannel = "status"

// IsStatus reports whether a channel is connection noise rather than a
// conversation: the status window, or a name starting with * (ZNC's
// *status and other modules, server notices like *.freenode.net), which no
// nick can start with. Their old messages are deleted.
func IsStatus(channel string) bool {
	return channel == statusChannel || strings.HasPrefix(channel, "*")
}

type Options struct {
	Keep, Block int
	// Connections limits Candidates to these connection ids; empty means all.
	Connections []string
}

// Channel is a status window of a connection.
type Channel struct {
	Connection, Channel string
}

// Block is a batch of messages deleted from a status window.
type Block struct {
	Connection, Channel    string
	FirstID, LastID, Count int
}

func (o Options) check() error {
	if o.Keep < 1 || o.Block < 1 {
		return fmt.Errorf("archive: keep (%d) and block (%d) must be positive", o.Keep, o.Block)
	}
	return nil
}

// Candidates lists the status windows with messages to delete.
func Candidates(ctx context.Context, store db.Store, o Options) ([]Channel, error) {
	if err := o.check(); err != nil {
		return nil, err
	}
	counts, err := store.ArchiveCandidates(ctx, o.Keep, o.Block, o.Connections)
	if err != nil {
		return nil, err
	}
	var cs []Channel
	for _, n := range counts {
		if IsStatus(n.Channel) {
			cs = append(cs, Channel{Connection: n.Connection, Channel: n.Channel})
		}
	}
	return cs, nil
}

// DropStatus deletes up to Block of the oldest messages below the Keep
// newest of the status window c, reporting what it deleted. It returns false when none
// are left.
func DropStatus(ctx context.Context, store db.Store, c Channel, o Options) (Block, bool, error) {
	if err := o.check(); err != nil {
		return Block{}, false, err
	}
	if !IsStatus(c.Channel) {
		return Block{}, false, fmt.Errorf("archive: %s is not a status window", c.Channel)
	}
	r, ok, err := store.DropStatusBlock(ctx, c.Connection, c.Channel, o.Keep, o.Block)
	if err != nil || !ok {
		return Block{}, false, err
	}
	return Block{Connection: c.Connection, Channel: c.Channel, FirstID: r.FirstID, LastID: r.LastID, Count: r.Count}, true, nil
}
