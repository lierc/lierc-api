// Package prune deletes old status window messages.
//
// Per connection, each status window keeps its Keep newest messages,
// however recent, and loses the rest, oldest first, in batches of up to
// Batch messages. Other channels are never touched.
package prune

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
// nick can start with. Their old messages are deleted. db's
// StatusCandidates selects the same names in SQL.
func IsStatus(channel string) bool {
	return channel == statusChannel || strings.HasPrefix(channel, "*")
}

type Options struct {
	Keep, Batch int
	// Connections limits Windows to these connection ids; empty means all.
	Connections []string
}

// Window is a status window of a connection.
type Window struct {
	Connection, Channel string
}

// Batch is a batch of messages deleted from a status window.
type Batch struct {
	Connection, Channel    string
	FirstID, LastID, Count int
}

func (o Options) check() error {
	if o.Keep < 1 || o.Batch < 1 {
		return fmt.Errorf("prune: keep (%d) and batch (%d) must be positive", o.Keep, o.Batch)
	}
	return nil
}

// Windows lists the status windows with messages to delete.
func Windows(ctx context.Context, store db.Store, o Options) ([]Window, error) {
	if err := o.check(); err != nil {
		return nil, err
	}
	cands, err := store.StatusCandidates(ctx, o.Keep, o.Connections)
	if err != nil {
		return nil, err
	}
	ws := make([]Window, 0, len(cands))
	for _, c := range cands {
		ws = append(ws, Window{Connection: c.Connection, Channel: c.Channel})
	}
	return ws, nil
}

// Prune deletes up to Batch of the oldest messages below the Keep newest
// of the status window w, reporting what it deleted. It returns false when
// none are left.
func Prune(ctx context.Context, store db.Store, w Window, o Options) (Batch, bool, error) {
	if err := o.check(); err != nil {
		return Batch{}, false, err
	}
	if !IsStatus(w.Channel) {
		return Batch{}, false, fmt.Errorf("prune: %s is not a status window", w.Channel)
	}
	r, ok, err := store.PruneStatusBatch(ctx, w.Connection, w.Channel, o.Keep, o.Batch)
	if err != nil || !ok {
		return Batch{}, false, err
	}
	return Batch{Connection: w.Connection, Channel: w.Channel, FirstID: r.FirstID, LastID: r.LastID, Count: r.Count}, true, nil
}
