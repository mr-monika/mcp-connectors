package service

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net"
	"net/smtp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
	"github.com/emersion/go-message"
	"github.com/emersion/go-message/charset"
	"github.com/emersion/go-message/mail"
	"github.com/emersion/go-message/textproto"
)

// HetznerMailbox ist ein Postfach beim Hetzner-Webhosting (IMAP lesen, SMTP senden).
//
// Lesen verändert nichts: Ordner werden read-only geöffnet und Inhalte mit BODY.PEEK geholt,
// daher bleiben ungelesene Mails ungelesen.
type HetznerMailbox struct {
	address     string
	displayName string
	user        string
	password    string
	imapAddr    string // host:993
	smtpHost    string
	smtpPort    string // 587 (STARTTLS)
	heloName    string
}

func NewHetznerMailbox(address, displayName, user, password, imapHost, smtpHost, heloName string) *HetznerMailbox {
	if user == "" {
		user = address
	}
	return &HetznerMailbox{
		address:     address,
		displayName: displayName,
		user:        user,
		password:    password,
		imapAddr:    net.JoinHostPort(imapHost, "993"),
		smtpHost:    smtpHost,
		smtpPort:    "587",
		heloName:    heloName,
	}
}

func (h *HetznerMailbox) Address() string { return h.address }

const imapTimeout = 30 * time.Second

func (h *HetznerMailbox) dial() (*imapclient.Client, error) {
	c, err := imapclient.DialTLS(h.imapAddr, &imapclient.Options{
		WordDecoder: &mime.WordDecoder{CharsetReader: charset.Reader},
		Dialer:      &net.Dialer{Timeout: imapTimeout},
	})
	if err != nil {
		return nil, fmt.Errorf("IMAP-Verbindung zu %s: %w", h.imapAddr, err)
	}
	if err := c.Login(h.user, h.password).Wait(); err != nil {
		_ = c.Close()
		return nil, fmt.Errorf("IMAP-Login für %s fehlgeschlagen: %w", h.address, err)
	}
	return c, nil
}

func closeIMAP(c *imapclient.Client) {
	_ = c.Logout().Wait()
	_ = c.Close()
}

// IMAP-Nachrichten-IDs haben die Form "<uidvalidity>:<uid>:<ordner>".
// Die UIDVALIDITY schützt davor, nach einem Server-Umbau die falsche Mail zu erwischen.
func makeIMAPID(uidValidity uint32, uid imap.UID, folder string) string {
	return fmt.Sprintf("%d:%d:%s", uidValidity, uid, folder)
}

func parseIMAPID(id string) (uint32, imap.UID, string, error) {
	parts := strings.SplitN(id, ":", 3)
	if len(parts) != 3 || parts[2] == "" {
		return 0, 0, "", fmt.Errorf("ungültige Mail-ID %q", id)
	}
	v, err1 := strconv.ParseUint(parts[0], 10, 32)
	u, err2 := strconv.ParseUint(parts[1], 10, 32)
	if err1 != nil || err2 != nil {
		return 0, 0, "", fmt.Errorf("ungültige Mail-ID %q", id)
	}
	return uint32(v), imap.UID(u), parts[2], nil
}

func selectFolder(c *imapclient.Client, folder string, readOnly bool, wantValidity uint32) (*imap.SelectData, error) {
	data, err := c.Select(folder, &imap.SelectOptions{ReadOnly: readOnly}).Wait()
	if err != nil {
		return nil, fmt.Errorf("Ordner %q öffnen: %w", folder, err)
	}
	if wantValidity != 0 && data.UIDValidity != wantValidity {
		return nil, errors.New("die Mail-ID ist veraltet (Ordner wurde auf dem Server neu aufgebaut); bitte erneut suchen")
	}
	return data, nil
}

type specialFolders struct {
	drafts string
	sent   string
	all    []*imap.ListData
}

func findSpecialFolders(c *imapclient.Client) (*specialFolders, error) {
	list, err := c.List("", "*", &imap.ListOptions{ReturnSpecialUse: true}).Collect()
	if err != nil {
		// Server ohne SPECIAL-USE: ohne Option erneut versuchen.
		list, err = c.List("", "*", nil).Collect()
		if err != nil {
			return nil, fmt.Errorf("Ordner auflisten: %w", err)
		}
	}
	sf := &specialFolders{all: list}
	for _, l := range list {
		if slices.Contains(l.Attrs, imap.MailboxAttrDrafts) && sf.drafts == "" {
			sf.drafts = l.Mailbox
		}
		if slices.Contains(l.Attrs, imap.MailboxAttrSent) && sf.sent == "" {
			sf.sent = l.Mailbox
		}
	}
	byName := func(names ...string) string {
		for _, n := range names {
			for _, l := range list {
				if strings.EqualFold(l.Mailbox, n) {
					return l.Mailbox
				}
			}
		}
		return ""
	}
	if sf.drafts == "" {
		sf.drafts = byName("Drafts", "INBOX.Drafts", "Entwürfe", "INBOX.Entwürfe")
	}
	if sf.sent == "" {
		sf.sent = byName("Sent", "INBOX.Sent", "Sent Messages", "Gesendet", "INBOX.Gesendet")
	}
	return sf, nil
}

// ensureFolder legt einen fehlenden Standardordner an (wie es Mailprogramme auch tun).
// Manche Server verlangen das Präfix "INBOX." – dann wird das als zweiter Versuch genutzt.
func ensureFolder(c *imapclient.Client, sf *specialFolders, name string) (string, error) {
	delim := "."
	for _, l := range sf.all {
		if strings.EqualFold(l.Mailbox, "INBOX") && l.Delim != 0 {
			delim = string(l.Delim)
		}
	}
	// Hetzner (Dovecot) legt Standardordner als INBOX.Drafts / INBOX.Sent an; das zuerst probieren.
	candidates := []string{"INBOX" + delim + name, name}
	var lastErr error
	for _, cand := range candidates {
		if err := c.Create(cand, nil).Wait(); err != nil {
			lastErr = err
			continue
		}
		_ = c.Subscribe(cand).Wait()
		slog.Info("IMAP-Ordner angelegt", "ordner", cand)
		return cand, nil
	}
	return "", fmt.Errorf("Ordner %q konnte nicht angelegt werden: %w", name, lastErr)
}

func (h *HetznerMailbox) ListFolders(ctx context.Context) ([]MailFolder, error) {
	c, err := h.dial()
	if err != nil {
		return nil, err
	}
	defer closeIMAP(c)
	list, err := c.List("", "*", &imap.ListOptions{
		ReturnStatus: &imap.StatusOptions{NumMessages: true, NumUnseen: true},
	}).Collect()
	if err != nil {
		list, err = c.List("", "*", nil).Collect()
		if err != nil {
			return nil, fmt.Errorf("Ordner auflisten: %w", err)
		}
	}
	out := make([]MailFolder, 0, len(list))
	for _, l := range list {
		if slices.Contains(l.Attrs, imap.MailboxAttrNoSelect) {
			continue
		}
		f := MailFolder{ID: l.Mailbox, Name: l.Mailbox, Total: -1, Unread: -1}
		if l.Status != nil {
			if l.Status.NumMessages != nil {
				f.Total = int64(*l.Status.NumMessages)
			}
			if l.Status.NumUnseen != nil {
				f.Unread = int64(*l.Status.NumUnseen)
			}
		}
		out = append(out, f)
	}
	return out, nil
}

func (h *HetznerMailbox) Search(ctx context.Context, folder, query string, unreadOnly bool, limit int) ([]MailSummary, error) {
	if folder == "" {
		folder = "INBOX"
	}
	c, err := h.dial()
	if err != nil {
		return nil, err
	}
	defer closeIMAP(c)
	sel, err := selectFolder(c, folder, true, 0)
	if err != nil {
		return nil, err
	}
	if sel.NumMessages == 0 {
		return nil, nil
	}

	criteria := &imap.SearchCriteria{}
	if q := strings.TrimSpace(query); q != "" {
		criteria.Text = []string{q}
	}
	if unreadOnly {
		criteria.NotFlag = []imap.Flag{imap.FlagSeen}
	}
	res, err := c.UIDSearch(criteria, nil).Wait()
	if err != nil {
		return nil, fmt.Errorf("Suche: %w", err)
	}
	uids := res.AllUIDs()
	if len(uids) == 0 {
		return nil, nil
	}
	slices.Sort(uids)
	if len(uids) > limit {
		uids = uids[len(uids)-limit:] // höchste UIDs = neueste Mails
	}

	msgs, err := c.Fetch(imap.UIDSetNum(uids...), &imap.FetchOptions{
		UID:           true,
		Envelope:      true,
		Flags:         true,
		InternalDate:  true,
		BodyStructure: &imap.FetchItemBodyStructure{},
	}).Collect()
	if err != nil {
		return nil, fmt.Errorf("Mails abrufen: %w", err)
	}
	slices.SortFunc(msgs, func(a, b *imapclient.FetchMessageBuffer) int {
		return int(b.UID) - int(a.UID)
	})

	out := make([]MailSummary, 0, len(msgs))
	for _, m := range msgs {
		s := MailSummary{
			ID:     makeIMAPID(sel.UIDValidity, m.UID, folder),
			Date:   m.InternalDate,
			Unread: !slices.Contains(m.Flags, imap.FlagSeen),
		}
		if m.Envelope != nil {
			s.Subject = m.Envelope.Subject
			s.From = formatIMAPAddresses(m.Envelope.From)
			s.To = formatIMAPAddresses(m.Envelope.To)
			if !m.Envelope.Date.IsZero() {
				s.Date = m.Envelope.Date
			}
		}
		s.HasAttachments = hasAttachment(m.BodyStructure)
		out = append(out, s)
	}
	return out, nil
}

func hasAttachment(bs imap.BodyStructure) bool {
	found := false
	if bs == nil {
		return false
	}
	bs.Walk(func(path []int, part imap.BodyStructure) bool {
		if sp, ok := part.(*imap.BodyStructureSinglePart); ok {
			if d := sp.Disposition(); d != nil && strings.EqualFold(d.Value, "attachment") {
				found = true
			}
		}
		return !found
	})
	return found
}

func formatIMAPAddresses(addrs []imap.Address) string {
	parts := make([]string, 0, len(addrs))
	for _, a := range addrs {
		if a.Name != "" {
			parts = append(parts, fmt.Sprintf("%s <%s>", a.Name, a.Addr()))
		} else {
			parts = append(parts, a.Addr())
		}
	}
	return strings.Join(parts, ", ")
}

// fetchRaw holt eine komplette Mail ohne sie als gelesen zu markieren.
func (h *HetznerMailbox) fetchRaw(c *imapclient.Client, id string, readOnly bool) ([]byte, string, *imap.SelectData, error) {
	validity, uid, folder, err := parseIMAPID(id)
	if err != nil {
		return nil, "", nil, err
	}
	sel, err := selectFolder(c, folder, readOnly, validity)
	if err != nil {
		return nil, "", nil, err
	}
	sizeMsgs, err := c.Fetch(imap.UIDSetNum(uid), &imap.FetchOptions{UID: true, RFC822Size: true}).Collect()
	if err != nil {
		return nil, "", nil, fmt.Errorf("Mail abrufen: %w", err)
	}
	if len(sizeMsgs) == 0 {
		return nil, "", nil, errors.New("Mail nicht gefunden (evtl. gelöscht oder verschoben)")
	}
	if sizeMsgs[0].RFC822Size > maxDownloadBytes {
		return nil, "", nil, fmt.Errorf("Mail ist zu groß (%s, Grenze %s)", humanSize(sizeMsgs[0].RFC822Size), humanSize(maxDownloadBytes))
	}
	section := &imap.FetchItemBodySection{Peek: true}
	msgs, err := c.Fetch(imap.UIDSetNum(uid), &imap.FetchOptions{UID: true, BodySection: []*imap.FetchItemBodySection{section}}).Collect()
	if err != nil {
		return nil, "", nil, fmt.Errorf("Mail abrufen: %w", err)
	}
	if len(msgs) == 0 || len(msgs[0].BodySection) == 0 {
		return nil, "", nil, errors.New("Mail nicht gefunden (evtl. gelöscht oder verschoben)")
	}
	return msgs[0].BodySection[0].Bytes, folder, sel, nil
}

type parsedMail struct {
	header      mail.Header
	text        string
	attachments []Attachment
}

// parseMail zerlegt eine Mail in Text und Anhänge. Unbekannte Zeichensätze werden toleriert.
func parseMail(raw []byte) (*parsedMail, error) {
	mr, err := mail.CreateReader(bytes.NewReader(raw))
	if err != nil && !message.IsUnknownCharset(err) {
		return nil, fmt.Errorf("Mail lesen: %w", err)
	}
	p := &parsedMail{header: mr.Header}
	var plain, html string
	for {
		part, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			if message.IsUnknownCharset(err) || message.IsUnknownEncoding(err) {
				continue
			}
			return nil, fmt.Errorf("Mail-Teil lesen: %w", err)
		}
		switch hdr := part.Header.(type) {
		case *mail.InlineHeader:
			ct, params, _ := hdr.ContentType()
			body, err := io.ReadAll(io.LimitReader(part.Body, maxDownloadBytes))
			if err != nil {
				continue
			}
			switch {
			case ct == "text/plain" && plain == "":
				plain = string(body)
			case ct == "text/html" && html == "":
				html = string(body)
			case !strings.HasPrefix(ct, "text/") && !strings.HasPrefix(ct, "multipart/"):
				// Inline-Bilder o. ä. als Anhang führen
				name := params["name"]
				if name == "" {
					name = "inline-" + strconv.Itoa(len(p.attachments)+1)
				}
				p.attachments = append(p.attachments, Attachment{Name: name, ContentType: ct, Data: body})
			}
		case *mail.AttachmentHeader:
			name, _ := hdr.Filename()
			ct, _, _ := hdr.ContentType()
			body, err := io.ReadAll(io.LimitReader(part.Body, maxDownloadBytes))
			if err != nil {
				continue
			}
			if name == "" {
				name = "anhang-" + strconv.Itoa(len(p.attachments)+1)
			}
			p.attachments = append(p.attachments, Attachment{Name: name, ContentType: ct, Data: body})
		}
	}
	p.text = plain
	if p.text == "" && html != "" {
		p.text = HTMLToText(html)
	}
	return p, nil
}

func headerAddresses(h mail.Header, key string) string {
	list, err := h.AddressList(key)
	if err != nil || len(list) == 0 {
		v, _ := h.Text(key)
		return v
	}
	parts := make([]string, 0, len(list))
	for _, a := range list {
		parts = append(parts, a.String())
	}
	return strings.Join(parts, ", ")
}

func (h *HetznerMailbox) Read(ctx context.Context, id string) (*MailMessage, error) {
	c, err := h.dial()
	if err != nil {
		return nil, err
	}
	defer closeIMAP(c)
	raw, _, _, err := h.fetchRaw(c, id, true)
	if err != nil {
		return nil, err
	}
	p, err := parseMail(raw)
	if err != nil {
		return nil, err
	}
	subject, _ := p.header.Subject()
	date, _ := p.header.Date()
	msg := &MailMessage{
		MailSummary: MailSummary{
			ID:      id,
			Date:    date,
			From:    headerAddresses(p.header, "From"),
			To:      headerAddresses(p.header, "To"),
			Subject: subject,
		},
		Cc:   headerAddresses(p.header, "Cc"),
		Body: p.text,
	}
	for i, a := range p.attachments {
		msg.Attachments = append(msg.Attachments, AttachmentInfo{Index: i + 1, Name: a.Name, ContentType: a.ContentType, Size: int64(len(a.Data))})
	}
	msg.HasAttachments = len(msg.Attachments) > 0
	return msg, nil
}

func (h *HetznerMailbox) Attachment(ctx context.Context, id string, index int) (*Attachment, error) {
	c, err := h.dial()
	if err != nil {
		return nil, err
	}
	defer closeIMAP(c)
	raw, _, _, err := h.fetchRaw(c, id, true)
	if err != nil {
		return nil, err
	}
	p, err := parseMail(raw)
	if err != nil {
		return nil, err
	}
	if index < 1 || index > len(p.attachments) {
		return nil, fmt.Errorf("Anhang %d existiert nicht (die Mail hat %d Anhänge)", index, len(p.attachments))
	}
	a := p.attachments[index-1]
	return &a, nil
}

func (h *HetznerMailbox) CreateDraft(ctx context.Context, in DraftInput) (string, error) {
	to, err := cleanAddresses(in.To)
	if err != nil {
		return "", err
	}
	cc, err := cleanAddresses(in.Cc)
	if err != nil {
		return "", err
	}

	c, err := h.dial()
	if err != nil {
		return "", err
	}
	defer closeIMAP(c)

	subject := in.Subject
	body := in.Body
	var inReplyTo, references []string
	var toAddrs, ccAddrs []*mail.Address
	for _, a := range to {
		toAddrs = append(toAddrs, &mail.Address{Address: a})
	}
	for _, a := range cc {
		ccAddrs = append(ccAddrs, &mail.Address{Address: a})
	}

	if in.ReplyToID != "" {
		raw, _, _, err := h.fetchRaw(c, in.ReplyToID, true)
		if err != nil {
			return "", fmt.Errorf("Original-Mail: %w", err)
		}
		orig, err := parseMail(raw)
		if err != nil {
			return "", err
		}
		origSubject, _ := orig.header.Subject()
		if subject == "" {
			subject = origSubject
			if !strings.HasPrefix(strings.ToLower(subject), "re:") && !strings.HasPrefix(strings.ToLower(subject), "aw:") {
				subject = "Re: " + subject
			}
		}
		if msgID, err := orig.header.MessageID(); err == nil && msgID != "" {
			inReplyTo = []string{msgID}
			refs, _ := orig.header.MsgIDList("References")
			references = append(refs, msgID)
		}
		if len(toAddrs) == 0 {
			replyTo, _ := orig.header.AddressList("Reply-To")
			if len(replyTo) == 0 {
				replyTo, _ = orig.header.AddressList("From")
			}
			toAddrs = replyTo
			if in.ReplyAll {
				origTo, _ := orig.header.AddressList("To")
				origCc, _ := orig.header.AddressList("Cc")
				for _, a := range append(origTo, origCc...) {
					if !strings.EqualFold(a.Address, h.address) {
						ccAddrs = append(ccAddrs, a)
					}
				}
			}
		}
		origDate, _ := orig.header.Date()
		origFrom := headerAddresses(orig.header, "From")
		body = body + "\n\n" + quoteText(origDate, origFrom, orig.text)
	}
	if len(toAddrs) == 0 {
		return "", errors.New("mindestens ein Empfänger (to) ist nötig")
	}

	var hdr mail.Header
	hdr.SetDate(time.Now())
	hdr.SetAddressList("From", []*mail.Address{{Name: h.displayName, Address: h.address}})
	hdr.SetAddressList("To", toAddrs)
	if len(ccAddrs) > 0 {
		hdr.SetAddressList("Cc", ccAddrs)
	}
	hdr.SetSubject(subject)
	if err := hdr.GenerateMessageIDWithHostname(domainOf(h.address)); err != nil {
		return "", err
	}
	if len(inReplyTo) > 0 {
		hdr.SetMsgIDList("In-Reply-To", inReplyTo)
		hdr.SetMsgIDList("References", references)
	}
	hdr.SetContentType("text/plain", map[string]string{"charset": "utf-8"})
	hdr.Set("Content-Transfer-Encoding", "quoted-printable")

	var buf bytes.Buffer
	w, err := mail.CreateSingleInlineWriter(&buf, hdr)
	if err != nil {
		return "", err
	}
	if _, err := io.WriteString(w, strings.ReplaceAll(body, "\r\n", "\n")); err != nil {
		return "", err
	}
	if err := w.Close(); err != nil {
		return "", err
	}

	sf, err := findSpecialFolders(c)
	if err != nil {
		return "", err
	}
	if sf.drafts == "" {
		if sf.drafts, err = ensureFolder(c, sf, "Drafts"); err != nil {
			return "", err
		}
	}
	cmd := c.Append(sf.drafts, int64(buf.Len()), &imap.AppendOptions{Flags: []imap.Flag{imap.FlagDraft, imap.FlagSeen}})
	if _, err := cmd.Write(buf.Bytes()); err != nil {
		return "", fmt.Errorf("Entwurf speichern: %w", err)
	}
	if err := cmd.Close(); err != nil {
		return "", fmt.Errorf("Entwurf speichern: %w", err)
	}
	data, err := cmd.Wait()
	if err != nil {
		return "", fmt.Errorf("Entwurf speichern: %w", err)
	}
	if data.UID == 0 {
		return "", errors.New("Entwurf gespeichert, aber der Server liefert keine ID (UIDPLUS fehlt)")
	}
	return makeIMAPID(data.UIDValidity, data.UID, sf.drafts), nil
}

func quoteText(date time.Time, from, text string) string {
	var b strings.Builder
	if !date.IsZero() {
		fmt.Fprintf(&b, "Am %s schrieb %s:\n", date.Format("02.01.2006 15:04"), from)
	} else {
		fmt.Fprintf(&b, "%s schrieb:\n", from)
	}
	for _, line := range strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n") {
		b.WriteString("> ")
		b.WriteString(line)
		b.WriteString("\n")
	}
	return b.String()
}

func domainOf(addr string) string {
	if i := strings.LastIndex(addr, "@"); i >= 0 {
		return addr[i+1:]
	}
	return "localhost"
}

func (h *HetznerMailbox) SendDraft(ctx context.Context, id string) (*SentInfo, error) {
	c, err := h.dial()
	if err != nil {
		return nil, err
	}
	defer closeIMAP(c)

	sf, err := findSpecialFolders(c)
	if err != nil {
		return nil, err
	}
	_, uid, folder, err := parseIMAPID(id)
	if err != nil {
		return nil, err
	}
	if sf.drafts == "" || folder != sf.drafts {
		return nil, errors.New("gesendet werden können nur Mails aus dem Entwürfe-Ordner")
	}
	raw, _, _, err := h.fetchRaw(c, id, false)
	if err != nil {
		return nil, err
	}

	// Header lesen, Empfänger ermitteln, Bcc entfernen und Datum auf jetzt setzen.
	br := bufio.NewReader(bytes.NewReader(raw))
	th, err := textproto.ReadHeader(br)
	if err != nil {
		return nil, fmt.Errorf("Entwurf lesen: %w", err)
	}
	hdr := mail.Header{Header: message.Header{Header: th}}
	var recipients []string
	for _, key := range []string{"To", "Cc", "Bcc"} {
		list, err := hdr.AddressList(key)
		if err != nil {
			return nil, fmt.Errorf("Empfänger im Feld %s unlesbar: %w", key, err)
		}
		for _, a := range list {
			recipients = append(recipients, a.Address)
		}
	}
	if len(recipients) == 0 {
		return nil, errors.New("der Entwurf hat keine Empfänger")
	}
	subject, _ := hdr.Subject()
	hdr.Del("Bcc")
	hdr.SetDate(time.Now())

	var out bytes.Buffer
	if err := textproto.WriteHeader(&out, hdr.Header.Header); err != nil {
		return nil, err
	}
	if _, err := io.Copy(&out, br); err != nil {
		return nil, err
	}

	if err := h.smtpSend(recipients, out.Bytes()); err != nil {
		return nil, err
	}

	// Ab hier ist die Mail verschickt. Fehler beim Aufräumen nur melden.
	var warnings []string
	if sf.sent == "" {
		if sf.sent, err = ensureFolder(c, sf, "Sent"); err != nil {
			slog.Warn("Gesendet-Ordner fehlt", "err", err)
		}
	}
	if sf.sent != "" {
		cmd := c.Append(sf.sent, int64(out.Len()), &imap.AppendOptions{Flags: []imap.Flag{imap.FlagSeen}})
		_, werr := cmd.Write(out.Bytes())
		cerr := cmd.Close()
		_, waitErr := cmd.Wait()
		if err := errors.Join(werr, cerr, waitErr); err != nil {
			warnings = append(warnings, "Kopie in 'Gesendet' fehlgeschlagen")
		}
	}
	if err := c.Store(imap.UIDSetNum(uid), &imap.StoreFlags{Op: imap.StoreFlagsAdd, Flags: []imap.Flag{imap.FlagDeleted}, Silent: true}, nil).Close(); err != nil {
		warnings = append(warnings, "Entwurf konnte nicht entfernt werden")
	} else if err := c.UIDExpunge(imap.UIDSetNum(uid)).Close(); err != nil {
		warnings = append(warnings, "Entwurf konnte nicht entfernt werden")
	}
	if len(warnings) > 0 {
		subject = subject + " (Hinweis: " + strings.Join(warnings, "; ") + ")"
	}
	return &SentInfo{Recipients: recipients, Subject: subject}, nil
}

// smtpSend verschickt über Port 587 und verlangt STARTTLS.
func (h *HetznerMailbox) smtpSend(recipients []string, raw []byte) error {
	conn, err := net.DialTimeout("tcp", net.JoinHostPort(h.smtpHost, h.smtpPort), imapTimeout)
	if err != nil {
		return fmt.Errorf("SMTP-Verbindung: %w", err)
	}
	_ = conn.SetDeadline(time.Now().Add(2 * time.Minute))
	c, err := smtp.NewClient(conn, h.smtpHost)
	if err != nil {
		_ = conn.Close()
		return fmt.Errorf("SMTP: %w", err)
	}
	defer c.Close()
	if err := c.Hello(h.heloName); err != nil {
		return fmt.Errorf("SMTP HELO: %w", err)
	}
	if ok, _ := c.Extension("STARTTLS"); !ok {
		return errors.New("SMTP-Server bietet kein STARTTLS an; Versand abgebrochen")
	}
	if err := c.StartTLS(&tls.Config{ServerName: h.smtpHost, MinVersion: tls.VersionTLS12}); err != nil {
		return fmt.Errorf("SMTP STARTTLS: %w", err)
	}
	if err := c.Auth(smtp.PlainAuth("", h.user, h.password, h.smtpHost)); err != nil {
		return fmt.Errorf("SMTP-Login: %w", err)
	}
	if err := c.Mail(h.address); err != nil {
		return fmt.Errorf("SMTP MAIL FROM: %w", err)
	}
	for _, r := range recipients {
		if err := c.Rcpt(r); err != nil {
			return fmt.Errorf("SMTP Empfänger %s abgelehnt: %w", r, err)
		}
	}
	w, err := c.Data()
	if err != nil {
		return fmt.Errorf("SMTP DATA: %w", err)
	}
	if _, err := w.Write(raw); err != nil {
		return fmt.Errorf("SMTP senden: %w", err)
	}
	if err := w.Close(); err != nil {
		return fmt.Errorf("SMTP senden: %w", err)
	}
	return c.Quit()
}
