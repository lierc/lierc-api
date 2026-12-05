-- The log archive is gone (docs: 2026-12-04 remove the log archive): every
-- block has gone back into logs (lctl unarchive --move), and nothing reads
-- or writes log_archives any more. Refuses, changing nothing, while a block
-- is left, so no archived message is lost. Also drops logs_message_text,
-- the text index over every channel: logs_channel_id_text_idx (0012)
-- serves the channel searches, and channel_last.sql's expression never
-- matched it. Irreversible: undoing it means restoring a dump.
--
-- The lock on log_archives comes first, before the emptiness check: without
-- it, an insert committing between the check and the DROP would be dropped
-- unseen.

LOCK TABLE log_archives IN ACCESS EXCLUSIVE MODE;

DO $$
BEGIN
  IF EXISTS (SELECT 1 FROM log_archives) THEN
    RAISE EXCEPTION 'log_archives is not empty: run lctl unarchive --move first';
  END IF;
END $$;

DROP TABLE log_archives;
DROP INDEX logs_message_text;
