-- +goose Up

-- Tokens, die claude.ai von uns bekommt. Gespeichert wird nur der SHA-256-Hash.
CREATE TABLE oauth_tokens (
    id          bigserial PRIMARY KEY,
    token_hash  bytea       NOT NULL UNIQUE,
    kind        text        NOT NULL CHECK (kind IN ('access', 'refresh')),
    audience    text        NOT NULL,
    expires_at  timestamptz NOT NULL,
    created_at  timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX oauth_tokens_expires_at_idx ON oauth_tokens (expires_at);

-- Verbindung zum Microsoft-Konto. Genau eine Zeile; der Refresh-Token ist AES-GCM-verschlüsselt.
CREATE TABLE ms_account (
    id                 bigint      PRIMARY KEY CHECK (id = 1),
    email              text        NOT NULL,
    refresh_token_enc  bytea       NOT NULL,
    updated_at         timestamptz NOT NULL DEFAULT now()
);

-- Protokoll gesendeter Mails (für das Tageslimit und die Übersicht).
CREATE TABLE mail_send_log (
    id          bigserial PRIMARY KEY,
    account     text        NOT NULL,
    recipients  text        NOT NULL,
    subject     text        NOT NULL,
    sent_at     timestamptz NOT NULL DEFAULT now()
);

-- +goose Down
DROP TABLE mail_send_log;
DROP TABLE ms_account;
DROP TABLE oauth_tokens;
