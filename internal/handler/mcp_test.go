package handler

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/mr-monika/mcp-connectors/internal/service"
)

func listTools(t *testing.T, s *mcp.Server) []string {
	t.Helper()
	ctx := context.Background()
	ct, st := mcp.NewInMemoryTransports()
	if _, err := s.Connect(ctx, st, nil); err != nil {
		t.Fatal(err)
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	cs, err := client.Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	res, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tool := range res.Tools {
		names = append(names, tool.Name)
	}
	slices.Sort(names)
	return names
}

func TestMailTools(t *testing.T) {
	mail := service.NewMailService(nil, nil, 20, time.UTC)
	got := listTools(t, NewMailServer(mail, nil))
	want := []string{"create_draft", "list_mail_folders", "list_mailboxes", "read_email", "read_email_attachment", "save_attachment_to_onedrive", "search_emails", "send_draft"}
	if !slices.Equal(got, want) {
		t.Fatalf("got %v", got)
	}
}

func TestDataTools(t *testing.T) {
	got := listTools(t, NewDataServer(service.NewOneDrive(nil, "Claude-Ablage", 200, time.UTC), service.NewUploadLinks(), service.NewDownloadLinks(), "https://x"))
	want := []string{"create_download_link", "create_folder", "create_upload_link", "delete_item", "list_files", "move_item", "read_file", "save_file", "search_files"}
	if !slices.Equal(got, want) {
		t.Fatalf("got %v", got)
	}
}

func TestUnknownMailboxIsToolError(t *testing.T) {
	ctx := context.Background()
	ct, st := mcp.NewInMemoryTransports()
	s := NewMailServer(service.NewMailService(nil, nil, 20, time.UTC), nil)
	if _, err := s.Connect(ctx, st, nil); err != nil {
		t.Fatal(err)
	}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "read_email", Arguments: map[string]any{"account": "x@y.de", "email_id": "1"}})
	if err != nil {
		t.Fatal(err)
	}
	if !res.IsError {
		t.Fatal("unbekanntes Postfach muss als Tool-Fehler zurückkommen")
	}
}
