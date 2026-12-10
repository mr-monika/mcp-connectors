-- name: InsertSendLog :exec
INSERT INTO mail_send_log (account, recipients, subject) VALUES ($1, $2, $3);

-- name: CountSendsSince :one
SELECT count(*) FROM mail_send_log WHERE sent_at >= $1;

-- name: ListRecentSends :many
SELECT account, recipients, subject, sent_at
FROM mail_send_log
ORDER BY sent_at DESC
LIMIT $1;
