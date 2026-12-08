package db

import (
	"context"
)

// StatusWindow is a status window of a connection.
type StatusWindow struct {
	Connection, Channel string
}

// PrunedBatch is the id range and size of a batch of messages deleted
// from a status window.
type PrunedBatch struct {
	FirstID, LastID, Count int
}

// below selects the ids of connection $1, channel $2 older than its
// newest $3 = keep, as CTEs named ch (its channels row), keep_id and below
// (oldest first, at most $4 = batch).
const below = `
ch AS (
	SELECT id FROM channels WHERE connection_id = $1 AND channel = $2
),
keep_id AS (
	SELECT id FROM logs WHERE channel_id = (SELECT id FROM ch)
	ORDER BY id DESC OFFSET $3::int - 1 LIMIT 1
),
below AS (
	SELECT id FROM logs
	WHERE channel_id = (SELECT id FROM ch) AND id < (SELECT id FROM keep_id)
	ORDER BY id LIMIT $4::int
)`

// statusCandidates lists the status windows (the channel names prune's
// IsStatus accepts: status, and any starting with *) with a message older
// than their newest $1 = keep. A window with at least keep messages has a
// keep'th newest, through logs (channel_id, id DESC); one older message is
// all it takes, so nothing is counted.
const statusCandidates = `
SELECT p.connection_id, p.channel
FROM channels p
CROSS JOIN LATERAL (
	SELECT id FROM logs WHERE channel_id = p.id
	ORDER BY id DESC OFFSET $1::int - 1 LIMIT 1
) k
WHERE (p.channel = 'status' OR left(p.channel, 1) = '*')
AND EXISTS (SELECT 1 FROM logs WHERE channel_id = p.id AND id < k.id LIMIT 1)`

// StatusCandidates lists the status windows (of conns, when not empty)
// with messages older than their newest keep.
func (d *DB) StatusCandidates(ctx context.Context, keep int, conns []string) ([]StatusWindow, error) {
	sql := statusCandidates
	args := []any{keep}
	if len(conns) > 0 {
		sql += ` AND p.connection_id = ANY($2::text[])`
		args = append(args, conns)
	}
	rows, err := d.Pool.Query(ctx, sql+` ORDER BY p.connection_id, p.channel`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ws []StatusWindow
	for rows.Next() {
		var w StatusWindow
		if err := rows.Scan(&w.Connection, &w.Channel); err != nil {
			return nil, err
		}
		ws = append(ws, w)
	}
	return ws, rows.Err()
}

// PruneStatusBatch deletes up to batch of the oldest messages below the
// newest keep of a channel, reporting what it deleted. It returns false when
// none are left.
func (d *DB) PruneStatusBatch(ctx context.Context, conn, channel string, keep int, batch int) (PrunedBatch, bool, error) {
	var b PrunedBatch
	err := d.Pool.QueryRow(ctx, `WITH `+below+`,
dropped AS (
	DELETE FROM logs WHERE id IN (SELECT id FROM below) RETURNING id
)
SELECT coalesce(min(id), 0), coalesce(max(id), 0), count(*)::int FROM dropped`,
		conn, channel, keep, batch,
	).Scan(&b.FirstID, &b.LastID, &b.Count)
	if err != nil {
		return PrunedBatch{}, false, err
	}
	if b.Count == 0 {
		return PrunedBatch{}, false, nil
	}
	return b, true, nil
}
