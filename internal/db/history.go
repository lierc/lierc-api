package db

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	sq "github.com/Masterminds/squirrel"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// The history reads. Message is the stored JSON as it is, in jsonb's key
// order.

// Message is a channel message as the channel reads send it.
type Message struct {
	MessageId    int64
	Message      json.RawMessage
	ConnectionId string
	Highlight    bool
}

// UserMessage is a message as /log and /highlight send it, with Self.
type UserMessage struct {
	MessageId    int64
	Message      json.RawMessage
	ConnectionId string
	Self         bool
	Highlight    bool
}

// LogMax is how many newer messages LogSince returns at most; the API
// refuses when it returns more than LogMax-1.
const LogMax = 251

// LogSince is user's messages with ids above after, oldest first, at most
// LogMax of them.
func (d *DB) LogSince(ctx context.Context, user string, after int32) ([]UserMessage, error) {
	rows, err := query(ctx, d.Pool, logSinceQuery(user, after))
	if err != nil {
		return nil, err
	}
	return collect(rows, scanUserMessage)
}

// The per-user reads go channel by channel: the user's channels
// (userChannels), each one's newest rows through its (channel_id, id DESC)
// index, then one sort of at most channels × limit rows. As one
// channel_id IN (...) ORDER BY id DESC LIMIT n, Postgres may read every
// row the user has.
const userChannels = `channels AS ch JOIN connections AS c ON c.id = ch.connection_id`

func logSinceQuery(user string, after int32) sq.Sqlizer {
	return sq.Expr(`SELECT * FROM (
		SELECT l.id, l.message::text, ch.connection_id, l.self, l.highlight
		FROM `+userChannels+`
		CROSS JOIN LATERAL (
			SELECT id, message, self, highlight FROM logs
			WHERE channel_id = ch.id AND id > $2
			ORDER BY id DESC LIMIT $3
		) l
		WHERE c.user_id = $1
		ORDER BY l.id DESC LIMIT $3
	) newest ORDER BY id ASC`, user, after, LogMax)
}

// Highlights is user's highlighted messages, newest first, below before
// when it is set. They're read from highlights, not logs, so they're kept
// when their log rows are deleted.
func (d *DB) Highlights(ctx context.Context, user string, before *int32, limit int) ([]UserMessage, error) {
	rows, err := query(ctx, d.Pool, highlightsQuery(user, before, limit))
	if err != nil {
		return nil, err
	}
	return collect(rows, scanUserMessage)
}

func highlightsQuery(user string, before *int32, limit int) sq.Sqlizer {
	return sq.Expr(`SELECT h.id, h.message::text, ch.connection_id, h.self, true
		FROM `+userChannels+`
		CROSS JOIN LATERAL (
			SELECT id, message, self FROM highlights
			WHERE channel_id = ch.id AND id < coalesce($2::int, 2147483647) -- no before: any
			ORDER BY id DESC LIMIT $3
		) h
		WHERE c.user_id = $1
		ORDER BY h.id DESC LIMIT $3`, user, before, limit)
}

// ChannelLogs is the newest limit messages of channel on conn, newest
// first.
func (d *DB) ChannelLogs(ctx context.Context, conn, channel string, limit int) ([]Message, error) {
	return d.channelPage(ctx, conn, channel, nil, limit)
}

// ChannelLogsBefore is ChannelLogs below message before.
func (d *DB) ChannelLogsBefore(ctx context.Context, conn, channel string, before int32, limit int) ([]Message, error) {
	return d.channelPage(ctx, conn, channel, &before, limit)
}

// channelPage is up to limit messages of channel on conn below before (any,
// when nil), newest first.
func (d *DB) channelPage(ctx context.Context, conn, channel string, before *int32, limit int) ([]Message, error) {
	// the channel's channels row: none, no messages
	ch, ok, err := lookupChannel(ctx, d.Pool, conn, channel)
	if err != nil || !ok {
		return []Message{}, err
	}
	q := psql.Select("id", "message::text").Column("?::text", conn).Column("highlight").From("logs").
		Where(sq.Eq{"channel_id": ch})
	if before != nil {
		q = q.Where(sq.Lt{"id": *before})
	}
	rows, err := query(ctx, d.Pool, q.OrderBy("id DESC").Limit(uint64(limit)))
	if err != nil {
		return nil, err
	}
	return collect(rows, scanMessage)
}

// lookupChannel is the id of channel on conn's channels row; ok is false
// when there's none (nothing was ever logged there).
func lookupChannel(ctx context.Context, r runner, conn, channel string) (int32, bool, error) {
	var id int32
	err := queryRow(ctx, r, psql.Select("id").From("channels").
		Where(sq.Eq{"connection_id": conn, "channel": channel})).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, false, nil
	}
	return id, err == nil, err
}

// ChannelLast is the last week's PRIVMSGs in channel matching query, with
// the match marked. A nil query matches nothing.
func (d *DB) ChannelLast(ctx context.Context, conn, channel string, query *string, limit int) ([]Message, error) {
	return d.messages(ctx, Query("channel_last"), channel, conn, query, limit)
}

// MessageByMsgid is conn's PRIVMSG or NOTICE with IRC msgid msgid, for a
// reply's original; ok is false when there's none. message_ids (0008
// mapped what was in logs before it) says where it was logged.
func (d *DB) MessageByMsgid(ctx context.Context, conn, msgid string) (Message, bool, error) {
	var ch, logID int32
	err := queryRow(ctx, d.Pool, messageIDsLookup(conn, msgid)).Scan(&ch, &logID)
	if errors.Is(err, pgx.ErrNoRows) {
		return Message{}, false, nil
	}
	if err != nil {
		return Message{}, false, err
	}
	return d.oneMessage(ctx, psql.Select("id", "message::text").Column("?::text", conn).Column("highlight").From("logs").
		Where(sq.Eq{"id": logID, "channel_id": ch}).Where(sq.Eq{"command": []string{"PRIVMSG", "NOTICE"}}))
}

// messageIDsLookup is where conn's copy of msgid was logged, its channels
// row and logs id, from message_ids through message_ids_msgid_idx: each
// connection logs its own copy, so the msgid alone isn't enough; the
// earliest if it was logged twice.
func messageIDsLookup(conn, msgid string) sq.SelectBuilder {
	return psql.Select("m.channel_id", "m.log_id").From("message_ids AS m").
		Join("channels AS c ON c.id = m.channel_id").
		Where(sq.Eq{"m.msgid": msgid, "c.connection_id": conn}).
		OrderBy("m.log_id").Limit(1)
}

// oneMessage is the first Message q selects, ok false when none.
func (d *DB) oneMessage(ctx context.Context, q sq.SelectBuilder) (Message, bool, error) {
	rows, err := query(ctx, d.Pool, q.Limit(1))
	if err != nil {
		return Message{}, false, err
	}
	ms, err := collect(rows, scanMessage)
	if err != nil || len(ms) == 0 {
		return Message{}, false, err
	}
	return ms[0], true, nil
}

// ErrUnknownTimeZone is ChannelDate's error for a time zone Postgres
// doesn't know.
var ErrUnknownTimeZone = errors.New("unknown time zone")

// ChannelDateTimeout is how long a date search may run before Postgres
// cancels it. Fastly's first_byte_timeout is 30 s, so a 30 s limit would
// always show as Fastly's 503 instead of the API's 400 message; 25 s leaves
// room for the pool, BEGIN and the response.
var ChannelDateTimeout = 25 * time.Second

// ErrChannelDateTimeout is ChannelDate's error for a search canceled after
// ChannelDateTimeout.
var ErrChannelDateTimeout = errors.New("date search took too long")

// ChannelDate is the messages of channel on conn from date from through
// date to, days in time zone tz (an IANA name), oldest first, at most limit
// of them; text and sender filter when set. It runs for at most
// ChannelDateTimeout.
func (d *DB) ChannelDate(ctx context.Context, conn, channel, from, to, tz string, text, sender *string, limit int) ([]Message, error) {
	ms, err := d.channelDate(ctx, conn, channel, from, to, tz, text, sender, limit)
	var pe *pgconn.PgError
	switch {
	// invalid_parameter_value: time zone "..." not recognized
	case errors.As(err, &pe) && pe.Code == "22023" && strings.Contains(pe.Message, "time zone"):
		return nil, ErrUnknownTimeZone
	// query_canceled, by statement_timeout rather than the caller leaving
	case errors.As(err, &pe) && pe.Code == "57014" && ctx.Err() == nil:
		return nil, ErrChannelDateTimeout
	case err != nil:
		return nil, err
	}
	return ms, nil
}

func (d *DB) channelDate(ctx context.Context, conn, channel, from, to, tz string, text, sender *string, limit int) ([]Message, error) {
	tx, err := d.Pool.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	// SET LOCAL statement_timeout; 0 would mean none
	timeout := strconv.FormatInt(max(ChannelDateTimeout.Milliseconds(), 1), 10)
	if _, err := tx.Exec(ctx, `SELECT set_config('statement_timeout', $1, true)`, timeout); err != nil {
		return nil, err
	}
	// SET LOCAL plan_cache_mode: pgx prepares and caches statements, and a
	// generic plan doesn't see the dates or the text, which could undo the
	// plans channelDateQuery was measured with
	if _, err := tx.Exec(ctx, `SELECT set_config('plan_cache_mode', 'force_custom_plan', true)`); err != nil {
		return nil, err
	}
	sql, args := channelDateQuery(conn, channel, from, to, tz, text, sender, limit)
	rows, err := tx.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	ms, err := collect(rows, scanMessage)
	if err != nil {
		return nil, err
	}
	return ms, tx.Commit(ctx)
}

// channelDateQuery is ChannelDate's SQL and arguments, with only the
// filters that are set: "$n IS NULL OR ..." would keep a generic plan from
// using the filter's index. The channel is found by its channels row; a
// conversation with none has no messages. The range is from date from's
// midnight in tz up to the midnight after date to, so a day that changes
// daylight saving time is 23 or 25 hours long. text is websearch_to_tsquery
// syntax (plain words, "phrases", or, -word; never a syntax error); sender
// is the exact nick.
//
// With text, the order is id + 0, not id: ordered by id, Postgres may walk
// the channel's (channel_id, id) index parsing every row's text until it
// has limit matches, seconds for a common word over a busy channel's years,
// where the (channel_id, text) GIN index and a sort take under one.
func channelDateQuery(conn, channel, from, to, tz string, text, sender *string, limit int) (string, []any) {
	args := []any{conn, channel, from, to, tz}
	sql := `SELECT id, message::text, $1::text, highlight
FROM logs
WHERE channel_id = (SELECT id FROM channels WHERE connection_id = $1 AND channel = $2)
  AND time >= (date($3)::timestamp AT TIME ZONE $5::text)
  AND time < ((date($4) + 1)::timestamp AT TIME ZONE $5::text)`
	order := "id"
	if text != nil {
		args = append(args, *text)
		sql += fmt.Sprintf("\n  AND to_tsvector('english', message->'Params'->1) @@ websearch_to_tsquery($%d::text)", len(args))
		order = "id + 0"
	}
	if sender != nil {
		args = append(args, *sender)
		sql += fmt.Sprintf("\n  AND message->'Prefix'->>'Name' = $%d::text", len(args))
	}
	args = append(args, limit)
	sql += fmt.Sprintf("\nORDER BY %s\nLIMIT $%d::int", order, len(args))
	return sql, args
}

func (d *DB) messages(ctx context.Context, sql string, args ...any) ([]Message, error) {
	rows, err := d.Pool.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	return collect(rows, scanMessage)
}

func scanMessage(row pgx.CollectableRow) (Message, error) {
	var m Message
	var msg string
	err := row.Scan(&m.MessageId, &msg, &m.ConnectionId, &m.Highlight)
	m.Message = json.RawMessage(msg)
	return m, err
}

func scanUserMessage(row pgx.CollectableRow) (UserMessage, error) {
	var m UserMessage
	var msg string
	err := row.Scan(&m.MessageId, &msg, &m.ConnectionId, &m.Self, &m.Highlight)
	m.Message = json.RawMessage(msg)
	return m, err
}
