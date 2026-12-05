-- Indexes for channel searches over any date range. The log archive goes
-- back into logs (lctl unarchive), and with it a channel's searches lose
-- their 31-day cap: they run over every row of the channel. Each index
-- starts with channel_id, so it reaches one channel's rows and no others.
-- This runs before `lctl unarchive` so the indexes fill as rows come back,
-- instead of being built over millions at once. Nothing existing is
-- dropped; logs_message_text goes later, with the archive's removal.
--
--   logs_channel_id_time_idx       a channel's date range
--   logs_channel_id_sender_id_idx  a sender's messages in a channel,
--                                  oldest first
--   logs_channel_id_text_idx       text within a channel; btree_gin lets
--                                  the GIN index carry the integer
--                                  channel_id beside the text vectors
--
-- Plain CREATE INDEX, not CONCURRENTLY (a migration runs in a transaction):
-- logs is ~155k rows in production until the archive returns, so each
-- builds in seconds.

CREATE EXTENSION IF NOT EXISTS btree_gin;

CREATE INDEX logs_channel_id_time_idx ON logs (channel_id, time);
CREATE INDEX logs_channel_id_sender_id_idx ON logs (channel_id, (message->'Prefix'->>'Name'), id);
CREATE INDEX logs_channel_id_text_idx ON logs USING gin (channel_id, to_tsvector('english', message->'Params'->1));
