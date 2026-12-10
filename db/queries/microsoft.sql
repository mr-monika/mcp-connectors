-- name: GetMSAccount :one
SELECT email, refresh_token_enc, updated_at FROM ms_account WHERE id = 1;

-- name: UpsertMSAccount :exec
INSERT INTO ms_account (id, email, refresh_token_enc, updated_at)
VALUES (1, $1, $2, now())
ON CONFLICT (id) DO UPDATE
SET email = EXCLUDED.email, refresh_token_enc = EXCLUDED.refresh_token_enc, updated_at = now();

-- name: DeleteMSAccount :exec
DELETE FROM ms_account WHERE id = 1;
