-- The status window's messages are stored under the channel "*" instead of
-- "status", which a nick can be: a private conversation with someone named
-- status was mixed into the status window (and pruned with it). No nick or
-- channel can be "*". Each status window keeps its row, so its messages and
-- seen marker stay with it. lierc-api answers "status" as "*" until the UI
-- asks for "*" (internal/api channel).
UPDATE channels SET channel = '*' WHERE channel = 'status';
