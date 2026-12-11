package service

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/mr-monika/mcp-connectors/internal/repo"
)

type MailFolder struct {
	ID     string
	Name   string
	Total  int64 // -1 = unbekannt
	Unread int64 // -1 = unbekannt
}

type MailSummary struct {
	ID             string
	Date           time.Time
	From           string
	To             string
	Subject        string
	Preview        string
	Unread         bool
	HasAttachments bool
}

type AttachmentInfo struct {
	Index       int
	Name        string
	ContentType string
	Size        int64
}

type MailMessage struct {
	MailSummary
	Cc          string
	Body        string
	Attachments []AttachmentInfo
}

type Attachment struct {
	Name        string
	ContentType string
	Data        []byte
}

type DraftInput struct {
	To          []string
	Cc          []string
	Subject     string
	Body        string
	ReplyToID   string
	ReplyAll    bool
	NoSignature bool // eingebaute Signatur des Postfachs weglassen
}

type SentInfo struct {
	Recipients []string
	Subject    string
}

// Mailbox ist ein Postfach, egal ob Outlook (Graph) oder Hetzner (IMAP/SMTP).
type Mailbox interface {
	Address() string
	ListFolders(ctx context.Context) ([]MailFolder, error)
	Search(ctx context.Context, folder, query string, unreadOnly bool, limit int) ([]MailSummary, error)
	Read(ctx context.Context, id string) (*MailMessage, error)
	Attachment(ctx context.Context, id string, index int) (*Attachment, error)
	CreateDraft(ctx context.Context, in DraftInput) (string, error)
	SendDraft(ctx context.Context, id string) (*SentInfo, error)
}

// MailService bündelt alle Postfächer und setzt das Tageslimit für den Versand durch.
type MailService struct {
	q          *repo.Queries
	boxes      []Mailbox
	dailyLimit int64
	loc        *time.Location
}

func NewMailService(q *repo.Queries, boxes []Mailbox, dailyLimit int64, loc *time.Location) *MailService {
	return &MailService{q: q, boxes: boxes, dailyLimit: dailyLimit, loc: loc}
}

func (s *MailService) Addresses() []string {
	out := make([]string, 0, len(s.boxes))
	for _, b := range s.boxes {
		out = append(out, b.Address())
	}
	return out
}

func (s *MailService) Box(address string) (Mailbox, error) {
	address = strings.ToLower(strings.TrimSpace(address))
	for _, b := range s.boxes {
		if strings.ToLower(b.Address()) == address {
			return b, nil
		}
	}
	return nil, fmt.Errorf("unbekanntes Postfach %q. Verfügbar: %s", address, strings.Join(s.Addresses(), ", "))
}

// SendDraft prüft das Tageslimit, sendet und protokolliert.
func (s *MailService) SendDraft(ctx context.Context, address, draftID string) (*SentInfo, error) {
	box, err := s.Box(address)
	if err != nil {
		return nil, err
	}
	now := time.Now().In(s.loc)
	startOfDay := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, s.loc)
	count, err := s.q.CountSendsSince(ctx, pgtype.Timestamptz{Time: startOfDay, Valid: true})
	if err != nil {
		return nil, err
	}
	if count >= s.dailyLimit {
		return nil, fmt.Errorf("Tageslimit erreicht (%d Mails heute gesendet). Senden ist erst morgen wieder möglich", count)
	}
	info, err := box.SendDraft(ctx, draftID)
	if err != nil {
		return nil, err
	}
	if err := s.q.InsertSendLog(ctx, repo.InsertSendLogParams{
		Account:    box.Address(),
		Recipients: strings.Join(info.Recipients, ", "),
		Subject:    info.Subject,
	}); err != nil {
		// Mail ist raus; das Protokoll darf den Erfolg nicht verschleiern.
		slog.Error("Versandprotokoll schreiben", "err", err)
	}
	slog.Info("MAIL_SENT", "account", box.Address(), "recipients", len(info.Recipients))
	return info, nil
}

func (s *MailService) SentToday(ctx context.Context) (int64, error) {
	now := time.Now().In(s.loc)
	startOfDay := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, s.loc)
	return s.q.CountSendsSince(ctx, pgtype.Timestamptz{Time: startOfDay, Valid: true})
}

func (s *MailService) DailyLimit() int64 { return s.dailyLimit }

func (s *MailService) RecentSends(ctx context.Context, n int32) ([]repo.ListRecentSendsRow, error) {
	return s.q.ListRecentSends(ctx, n)
}

// cleanAddresses entfernt Leerzeichen und leere Einträge und prüft grob das Format.
func cleanAddresses(in []string) ([]string, error) {
	var out []string
	for _, a := range in {
		for _, part := range strings.Split(a, ",") {
			part = strings.TrimSpace(part)
			if part == "" {
				continue
			}
			if !strings.Contains(part, "@") || strings.ContainsAny(part, "\r\n<>\" ") {
				return nil, fmt.Errorf("ungültige Adresse %q (bitte nur name@domain.de)", part)
			}
			out = append(out, part)
		}
	}
	return out, nil
}
