package service

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Outlook ist das private Outlook.com-Postfach über Microsoft Graph.
type Outlook struct {
	ms      *Microsoft
	address string
}

func NewOutlook(ms *Microsoft, address string) *Outlook {
	return &Outlook{ms: ms, address: address}
}

func (o *Outlook) Address() string { return o.address }

type graphRecipient struct {
	EmailAddress struct {
		Name    string `json:"name,omitempty"`
		Address string `json:"address"`
	} `json:"emailAddress"`
}

type graphMessage struct {
	ID               string           `json:"id"`
	Subject          string           `json:"subject"`
	From             *graphRecipient  `json:"from"`
	ToRecipients     []graphRecipient `json:"toRecipients"`
	CcRecipients     []graphRecipient `json:"ccRecipients"`
	BccRecipients    []graphRecipient `json:"bccRecipients"`
	ReceivedDateTime time.Time        `json:"receivedDateTime"`
	BodyPreview      string           `json:"bodyPreview"`
	IsRead           bool             `json:"isRead"`
	IsDraft          bool             `json:"isDraft"`
	HasAttachments   bool             `json:"hasAttachments"`
	Body             *struct {
		ContentType string `json:"contentType"`
		Content     string `json:"content"`
	} `json:"body"`
}

const graphMsgSelect = "id,subject,from,toRecipients,receivedDateTime,bodyPreview,isRead,hasAttachments"

var wellKnownFolders = map[string]bool{
	"inbox": true, "drafts": true, "sentitems": true, "deleteditems": true,
	"junkemail": true, "archive": true, "outbox": true,
}

func formatRecipient(r *graphRecipient) string {
	if r == nil {
		return ""
	}
	if r.EmailAddress.Name != "" && r.EmailAddress.Name != r.EmailAddress.Address {
		return fmt.Sprintf("%s <%s>", r.EmailAddress.Name, r.EmailAddress.Address)
	}
	return r.EmailAddress.Address
}

func formatRecipients(rs []graphRecipient) string {
	parts := make([]string, 0, len(rs))
	for i := range rs {
		parts = append(parts, formatRecipient(&rs[i]))
	}
	return strings.Join(parts, ", ")
}

func toGraphRecipients(addrs []string) []graphRecipient {
	out := make([]graphRecipient, 0, len(addrs))
	for _, a := range addrs {
		var r graphRecipient
		r.EmailAddress.Address = a
		out = append(out, r)
	}
	return out
}

func (m *graphMessage) summary() MailSummary {
	return MailSummary{
		ID:             m.ID,
		Date:           m.ReceivedDateTime,
		From:           formatRecipient(m.From),
		To:             formatRecipients(m.ToRecipients),
		Subject:        m.Subject,
		Preview:        m.BodyPreview,
		Unread:         !m.IsRead,
		HasAttachments: m.HasAttachments,
	}
}

func (o *Outlook) ListFolders(ctx context.Context) ([]MailFolder, error) {
	var resp struct {
		Value []struct {
			ID               string `json:"id"`
			DisplayName      string `json:"displayName"`
			TotalItemCount   int64  `json:"totalItemCount"`
			UnreadItemCount  int64  `json:"unreadItemCount"`
			ChildFolderCount int64  `json:"childFolderCount"`
		} `json:"value"`
	}
	if err := o.ms.GraphJSON(ctx, http.MethodGet, "/me/mailFolders?$top=200&$select=id,displayName,totalItemCount,unreadItemCount,childFolderCount", nil, &resp); err != nil {
		return nil, err
	}
	out := make([]MailFolder, 0, len(resp.Value))
	for _, f := range resp.Value {
		out = append(out, MailFolder{ID: f.ID, Name: f.DisplayName, Total: f.TotalItemCount, Unread: f.UnreadItemCount})
	}
	return out, nil
}

// resolveFolder akzeptiert Graph-Kurznamen (inbox, sentitems, …), Ordner-IDs oder Anzeigenamen.
func (o *Outlook) resolveFolder(ctx context.Context, folder string) (string, error) {
	f := strings.TrimSpace(folder)
	if f == "" {
		return "", nil
	}
	if wellKnownFolders[strings.ToLower(f)] {
		return strings.ToLower(f), nil
	}
	folders, err := o.ListFolders(ctx)
	if err != nil {
		return "", err
	}
	for _, x := range folders {
		if x.ID == f || strings.EqualFold(x.Name, f) {
			return x.ID, nil
		}
	}
	return "", fmt.Errorf("Ordner %q nicht gefunden (siehe list_mail_folders)", folder)
}

func (o *Outlook) Search(ctx context.Context, folder, query string, unreadOnly bool, limit int) ([]MailSummary, error) {
	folderID, err := o.resolveFolder(ctx, folder)
	if err != nil {
		return nil, err
	}
	query = strings.TrimSpace(query)

	base := "/me/messages"
	if folderID != "" {
		base = "/me/mailFolders/" + url.PathEscape(folderID) + "/messages"
	} else if query == "" {
		base = "/me/mailFolders/inbox/messages"
	}

	v := url.Values{}
	v.Set("$select", graphMsgSelect)
	if query != "" {
		// $search lässt sich nicht mit $filter/$orderby kombinieren; ungelesen filtern wir danach.
		v.Set("$search", `"`+strings.ReplaceAll(query, `"`, ``)+`"`)
		v.Set("$top", fmt.Sprint(min(limit*3, 100)))
	} else {
		v.Set("$orderby", "receivedDateTime desc")
		v.Set("$top", fmt.Sprint(limit))
		if unreadOnly {
			v.Set("$filter", "isRead eq false")
		}
	}

	var resp struct {
		Value []graphMessage `json:"value"`
	}
	if err := o.ms.GraphJSON(ctx, http.MethodGet, base+"?"+v.Encode(), nil, &resp); err != nil {
		return nil, err
	}
	out := make([]MailSummary, 0, len(resp.Value))
	for i := range resp.Value {
		if unreadOnly && resp.Value[i].IsRead {
			continue
		}
		out = append(out, resp.Value[i].summary())
		if len(out) >= limit {
			break
		}
	}
	return out, nil
}

type graphAttachmentMeta struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	ContentType string `json:"contentType"`
	Size        int64  `json:"size"`
	ODataType   string `json:"@odata.type"`
}

func (o *Outlook) listAttachments(ctx context.Context, id string) ([]graphAttachmentMeta, error) {
	var resp struct {
		Value []graphAttachmentMeta `json:"value"`
	}
	path := "/me/messages/" + url.PathEscape(id) + "/attachments?$select=id,name,contentType,size"
	if err := o.ms.GraphJSON(ctx, http.MethodGet, path, nil, &resp); err != nil {
		return nil, err
	}
	return resp.Value, nil
}

func (o *Outlook) Read(ctx context.Context, id string) (*MailMessage, error) {
	path := "/me/messages/" + url.PathEscape(id) + "?$select=" + graphMsgSelect + ",ccRecipients,body"
	resp, err := o.ms.Graph(ctx, http.MethodGet, path, nil, map[string]string{
		"Prefer": `outlook.body-content-type="text"`,
	})
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var m graphMessage
	if err := decodeJSON(resp.Body, &m); err != nil {
		return nil, err
	}
	msg := &MailMessage{MailSummary: m.summary(), Cc: formatRecipients(m.CcRecipients)}
	if m.Body != nil {
		msg.Body = m.Body.Content
		if strings.EqualFold(m.Body.ContentType, "html") {
			msg.Body = HTMLToText(msg.Body)
		}
	}
	if m.HasAttachments {
		atts, err := o.listAttachments(ctx, id)
		if err != nil {
			return nil, err
		}
		for i, a := range atts {
			msg.Attachments = append(msg.Attachments, AttachmentInfo{Index: i + 1, Name: a.Name, ContentType: a.ContentType, Size: a.Size})
		}
	}
	return msg, nil
}

func (o *Outlook) Attachment(ctx context.Context, id string, index int) (*Attachment, error) {
	atts, err := o.listAttachments(ctx, id)
	if err != nil {
		return nil, err
	}
	if index < 1 || index > len(atts) {
		return nil, fmt.Errorf("Anhang %d existiert nicht (die Mail hat %d Anhänge)", index, len(atts))
	}
	meta := atts[index-1]
	if meta.Size > maxDownloadBytes {
		return nil, fmt.Errorf("Anhang ist zu groß (%s, Grenze %s)", humanSize(meta.Size), humanSize(maxDownloadBytes))
	}
	var full struct {
		ODataType    string `json:"@odata.type"`
		ContentBytes string `json:"contentBytes"`
	}
	path := "/me/messages/" + url.PathEscape(id) + "/attachments/" + url.PathEscape(meta.ID)
	if err := o.ms.GraphJSON(ctx, http.MethodGet, path, nil, &full); err != nil {
		return nil, err
	}
	if full.ContentBytes == "" {
		return nil, errors.New("dieser Anhang ist eine eingebettete Mail/ein Termin und kann nicht als Datei gelesen werden")
	}
	data, err := base64.StdEncoding.DecodeString(full.ContentBytes)
	if err != nil {
		return nil, fmt.Errorf("Anhang dekodieren: %w", err)
	}
	return &Attachment{Name: meta.Name, ContentType: meta.ContentType, Data: data}, nil
}

func (o *Outlook) CreateDraft(ctx context.Context, in DraftInput) (string, error) {
	to, err := cleanAddresses(in.To)
	if err != nil {
		return "", err
	}
	cc, err := cleanAddresses(in.Cc)
	if err != nil {
		return "", err
	}

	var created graphMessage
	if in.ReplyToID != "" {
		action := "createReply"
		if in.ReplyAll {
			action = "createReplyAll"
		}
		payload := map[string]any{"comment": in.Body}
		if len(to) > 0 || len(cc) > 0 {
			msg := map[string]any{}
			if len(to) > 0 {
				msg["toRecipients"] = toGraphRecipients(to)
			}
			if len(cc) > 0 {
				msg["ccRecipients"] = toGraphRecipients(cc)
			}
			payload["message"] = msg
		}
		path := "/me/messages/" + url.PathEscape(in.ReplyToID) + "/" + action
		if err := o.ms.GraphJSON(ctx, http.MethodPost, path, payload, &created); err != nil {
			return "", err
		}
		if in.Subject != "" {
			if err := o.ms.GraphJSON(ctx, http.MethodPatch, "/me/messages/"+url.PathEscape(created.ID), map[string]any{"subject": in.Subject}, nil); err != nil {
				return "", err
			}
		}
		return created.ID, nil
	}

	if len(to) == 0 {
		return "", errors.New("mindestens ein Empfänger (to) ist nötig")
	}
	payload := map[string]any{
		"subject":      in.Subject,
		"body":         map[string]string{"contentType": "Text", "content": in.Body},
		"toRecipients": toGraphRecipients(to),
	}
	if len(cc) > 0 {
		payload["ccRecipients"] = toGraphRecipients(cc)
	}
	if err := o.ms.GraphJSON(ctx, http.MethodPost, "/me/messages", payload, &created); err != nil {
		return "", err
	}
	return created.ID, nil
}

func (o *Outlook) SendDraft(ctx context.Context, id string) (*SentInfo, error) {
	var m graphMessage
	path := "/me/messages/" + url.PathEscape(id) + "?$select=isDraft,subject,toRecipients,ccRecipients,bccRecipients"
	if err := o.ms.GraphJSON(ctx, http.MethodGet, path, nil, &m); err != nil {
		return nil, err
	}
	if !m.IsDraft {
		return nil, errors.New("diese Nachricht ist kein Entwurf; gesendet werden können nur Entwürfe")
	}
	var recipients []string
	for _, list := range [][]graphRecipient{m.ToRecipients, m.CcRecipients, m.BccRecipients} {
		for _, r := range list {
			recipients = append(recipients, r.EmailAddress.Address)
		}
	}
	if len(recipients) == 0 {
		return nil, errors.New("der Entwurf hat keine Empfänger")
	}
	if err := o.ms.GraphJSON(ctx, http.MethodPost, "/me/messages/"+url.PathEscape(id)+"/send", nil, nil); err != nil {
		return nil, err
	}
	return &SentInfo{Recipients: recipients, Subject: m.Subject}, nil
}
