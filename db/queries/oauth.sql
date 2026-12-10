-- name: InsertToken :exec
INSERT INTO oauth_tokens (token_hash, kind, audience, expires_at)
VALUES ($1, $2, $3, $4);

-- name: GetAccessToken :one
SELECT audience, expires_at
FROM oauth_tokens
WHERE token_hash = $1 AND kind = 'access' AND expires_at > now();

-- Ein Refresh-Token ist nur einmal gültig: Löschen und Auslesen in einem Schritt.
-- name: ConsumeRefreshToken :one
DELETE FROM oauth_tokens
WHERE token_hash = $1 AND kind = 'refresh' AND expires_at > now()
RETURNING audience;

-- name: DeleteExpiredTokens :execrows
DELETE FROM oauth_tokens WHERE expires_at <= now();

-- name: DeleteAllTokens :execrows
DELETE FROM oauth_tokens;

-- name: CountActiveRefreshTokens :one
SELECT count(*) FROM oauth_tokens WHERE kind = 'refresh' AND expires_at > now();
