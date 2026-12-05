package db

import (
	"time"
)

// MigrateLockKey is the advisory lock key Migrate holds, for tests.
const MigrateLockKey = migrateLockKey

// SetListenPing sets how long ListenHighlights waits before pinging, for
// tests; it returns a func that puts it back.
func SetListenPing(d time.Duration) func() {
	old := listenPing
	listenPing = d
	return func() { listenPing = old }
}

// MessageIDsLookupSQL is the message_ids lookup's SQL, for EXPLAIN in tests.
func MessageIDsLookupSQL(conn, msgid string) (string, []any, error) {
	return messageIDsLookup(conn, msgid).ToSql()
}

// LatestMessageIDSQL, LogSinceSQL and HighlightsSQL are the per-user
// reads' SQL, for EXPLAIN in tests.
func LatestMessageIDSQL(user string) (string, []any, error) {
	return latestMessageIDQuery(user).ToSql()
}

func LogSinceSQL(user string, after int32) (string, []any, error) {
	return logSinceQuery(user, after).ToSql()
}

func HighlightsSQL(user string, before *int32, limit int) (string, []any, error) {
	return highlightsQuery(user, before, limit).ToSql()
}

// ChannelDateQuery is ChannelDate's SQL and arguments, for the shape test.
func ChannelDateQuery(conn, channel, from, to, tz string, text, sender *string, limit int) (string, []any) {
	return channelDateQuery(conn, channel, from, to, tz, text, sender, limit)
}
