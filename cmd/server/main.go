package main

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"image"
	_ "image/jpeg"
	"io"
	"log/slog"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"
	_ "time/tzdata"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/pressly/goose/v3"

	"github.com/mr-monika/mcp-connectors/internal/handler"
	"github.com/mr-monika/mcp-connectors/internal/repo"
	"github.com/mr-monika/mcp-connectors/internal/service"
)

func main() {
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stdout, nil)))

	// Hilfsbefehl für das Einrichtungsskript: Passwort von stdin lesen, Hash ausgeben.
	if len(os.Args) > 1 && os.Args[1] == "hash-password" {
		if err := hashPassword(); err != nil {
			fmt.Fprintln(os.Stderr, "Fehler:", err)
			os.Exit(1)
		}
		return
	}

	// Selbsttest: meldet sich bei allen Postfächern und bei OneDrive an (zeigt keine Inhalte).
	if len(os.Args) > 1 && (os.Args[1] == "check" || os.Args[1] == "check-drive-write" || os.Args[1] == "check-download") {
		if err := run(true); err != nil {
			fmt.Fprintln(os.Stderr, "Fehler:", err)
			os.Exit(1)
		}
		return
	}

	if err := run(false); err != nil {
		slog.Error("Server beendet", "err", err)
		os.Exit(1)
	}
}

func hashPassword() error {
	line, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if err != nil && line == "" {
		return fmt.Errorf("kein Passwort auf stdin: %w", err)
	}
	pw := strings.TrimRight(line, "\r\n")
	if len(pw) < 12 {
		return errors.New("das Passwort muss mindestens 12 Zeichen haben")
	}
	hash, err := service.HashPassword(pw)
	if err != nil {
		return err
	}
	fmt.Println(hash)
	return nil
}

type config struct {
	baseURL       string
	port          string
	databaseURL   string
	encryptionKey string
	sessionSecret string
	passwordHash  string
	totpSecret    string
	clientID      string
	clientSecret  string
	redirectURIs  []string
	allowedCIDRs  []netip.Prefix
	msClientID    string
	msSecret      string
	outlookAddr   string
	uploadFolder  string
	imapHost      string
	smtpHost      string
	sendLimit     int64
	deleteLimit   int
	hetzner       []hetznerBox
}

type hetznerBox struct {
	address, name, user, password string
	signature                     string // Name einer eingebauten Signatur, z. B. "mnr"
}

func loadConfig() (*config, error) {
	var missing []string
	need := func(key string) string {
		v := strings.TrimSpace(os.Getenv(key))
		if v == "" {
			missing = append(missing, key)
		}
		return v
	}
	opt := func(key, def string) string {
		if v := strings.TrimSpace(os.Getenv(key)); v != "" {
			return v
		}
		return def
	}

	c := &config{
		baseURL:       strings.TrimRight(need("BASE_URL"), "/"),
		port:          opt("PORT", "8080"),
		databaseURL:   need("DATABASE_URL"),
		encryptionKey: need("ENCRYPTION_KEY"),
		sessionSecret: need("SESSION_SECRET"),
		passwordHash:  need("LOGIN_PASSWORD_HASH"),
		totpSecret:    need("TOTP_SECRET"),
		clientID:      need("OAUTH_CLIENT_ID"),
		clientSecret:  need("OAUTH_CLIENT_SECRET"),
		msClientID:    opt("MS_CLIENT_ID", ""),
		msSecret:      opt("MS_CLIENT_SECRET", ""),
		outlookAddr:   opt("OUTLOOK_ADDRESS", ""),
		uploadFolder:  opt("ONEDRIVE_UPLOAD_FOLDER", "Claude-Ablage"),
		imapHost:      opt("HETZNER_IMAP_HOST", "mail.your-server.de"),
		smtpHost:      opt("HETZNER_SMTP_HOST", "mail.your-server.de"),
	}
	c.redirectURIs = splitList(opt("OAUTH_REDIRECT_URIS",
		"https://claude.ai/api/mcp/auth_callback,https://claude.com/api/mcp/auth_callback"))

	limit, err := strconv.ParseInt(opt("MAIL_SEND_LIMIT_PER_DAY", "20"), 10, 64)
	if err != nil || limit < 0 {
		return nil, fmt.Errorf("MAIL_SEND_LIMIT_PER_DAY ist keine gültige Zahl")
	}
	c.sendLimit = limit

	delLimit, err := strconv.Atoi(opt("ONEDRIVE_DELETE_LIMIT_PER_DAY", "200"))
	if err != nil || delLimit < 0 {
		return nil, fmt.Errorf("ONEDRIVE_DELETE_LIMIT_PER_DAY ist keine gültige Zahl")
	}
	c.deleteLimit = delLimit

	for _, s := range splitList(opt("MCP_ALLOWED_CIDRS", "")) {
		p, err := netip.ParsePrefix(s)
		if err != nil {
			return nil, fmt.Errorf("MCP_ALLOWED_CIDRS: %q ist kein gültiges Netz: %w", s, err)
		}
		c.allowedCIDRs = append(c.allowedCIDRs, p)
	}

	for i := 1; i <= 9; i++ {
		prefix := fmt.Sprintf("HETZNER_MAILBOX_%d_", i)
		addr := strings.TrimSpace(os.Getenv(prefix + "ADDRESS"))
		if addr == "" {
			continue
		}
		pw := os.Getenv(prefix + "PASSWORD")
		if pw == "" {
			missing = append(missing, prefix+"PASSWORD")
		}
		c.hetzner = append(c.hetzner, hetznerBox{
			address:   addr,
			name:      os.Getenv(prefix + "NAME"),
			user:      os.Getenv(prefix + "USER"),
			password:  pw,
			signature: strings.TrimSpace(os.Getenv(prefix + "SIGNATURE")),
		})
	}

	if len(missing) > 0 {
		return nil, fmt.Errorf("Umgebungsvariablen fehlen: %s", strings.Join(missing, ", "))
	}
	if !strings.HasPrefix(c.baseURL, "https://") && !strings.HasPrefix(c.baseURL, "http://localhost") {
		return nil, errors.New("BASE_URL muss mit https:// beginnen")
	}
	if len(c.clientSecret) < 32 || len(c.sessionSecret) < 32 {
		return nil, errors.New("OAUTH_CLIENT_SECRET und SESSION_SECRET müssen mindestens 32 Zeichen haben")
	}
	return c, nil
}

func splitList(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func run(checkOnly bool) error {
	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Datenbank + Migrationen
	pool, err := pgxpool.New(ctx, cfg.databaseURL)
	if err != nil {
		return fmt.Errorf("DB-Verbindung: %w", err)
	}
	defer pool.Close()
	if err := pool.Ping(ctx); err != nil {
		return fmt.Errorf("DB nicht erreichbar: %w", err)
	}
	if err := runMigrations(stdlib.OpenDBFromPool(pool)); err != nil {
		return fmt.Errorf("Migrationen: %w", err)
	}
	q := repo.New(pool)

	// Services
	box, err := service.NewBox(cfg.encryptionKey)
	if err != nil {
		return err
	}
	login, err := service.NewLogin(cfg.passwordHash, cfg.totpSecret)
	if err != nil {
		return err
	}
	signer := service.NewSigner(cfg.sessionSecret)
	audiences := map[string]string{cfg.baseURL + "/mail": "mail", cfg.baseURL + "/data": "data"}
	oauth := service.NewOAuth(q, cfg.clientID, cfg.clientSecret, cfg.redirectURIs, audiences)
	go oauth.CleanupLoop(ctx)

	ms := service.NewMicrosoft(q, box, cfg.msClientID, cfg.msSecret, cfg.baseURL+"/ms/callback")

	var mailboxes []service.Mailbox
	if cfg.outlookAddr != "" {
		if !ms.Configured() {
			return errors.New("OUTLOOK_ADDRESS ist gesetzt, aber MS_CLIENT_ID/MS_CLIENT_SECRET fehlen")
		}
		mailboxes = append(mailboxes, service.NewOutlook(ms, cfg.outlookAddr))
	}
	host := strings.TrimPrefix(strings.TrimPrefix(cfg.baseURL, "https://"), "http://")
	for _, hb := range cfg.hetzner {
		sig, err := service.LoadSignature(hb.signature)
		if err != nil {
			return fmt.Errorf("%s: %w", hb.address, err)
		}
		mailboxes = append(mailboxes, service.NewHetznerMailbox(hb.address, hb.name, hb.user, hb.password, cfg.imapHost, cfg.smtpHost, host, sig))
	}
	berlin, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		return err
	}
	mail := service.NewMailService(q, mailboxes, cfg.sendLimit, berlin)
	drive := service.NewOneDrive(ms, cfg.uploadFolder, cfg.deleteLimit, berlin)

	if checkOnly {
		if os.Args[1] == "check-drive-write" {
			return driveWriteCheck(ctx, drive)
		}
		if os.Args[1] == "check-download" {
			if len(os.Args) < 3 {
				return errors.New("Aufruf: server check-download /Pfad/zu/Datei-oder-Ordner")
			}
			return downloadCheck(ctx, drive, os.Args[2])
		}
		return selfCheck(ctx, mailboxes, drive)
	}

	// Handler
	pages, err := handler.NewPages("templates")
	if err != nil {
		return fmt.Errorf("Templates laden: %w", err)
	}
	connectors := map[string]string{"mail": "E-Mail", "data": "OneDrive"}
	oh := handler.NewOAuthHandler(cfg.baseURL, oauth, login, pages, connectors)
	secure := strings.HasPrefix(cfg.baseURL, "https://")
	ah := handler.NewAdminHandler(login, signer, oauth, ms, mail, pages, secure)

	mcpOpts := &mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true}
	mailServer := handler.NewMailServer(mail, drive)
	mailServer.AddReceivingMiddleware(handler.ToolLog("mail"))
	uploadLinks := service.NewUploadLinks()
	downloadLinks := service.NewDownloadLinks()
	dataServer := handler.NewDataServer(drive, uploadLinks, downloadLinks, cfg.baseURL)
	dataServer.AddReceivingMiddleware(handler.ToolLog("data"))
	mailMCP := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return mailServer }, mcpOpts)
	dataMCP := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return dataServer }, mcpOpts)

	allow := handler.IPAllowlist(cfg.allowedCIDRs)
	protect := func(aud string, h http.Handler) http.Handler {
		return allow(auth.RequireBearerToken(oh.Verifier(aud), &auth.RequireBearerTokenOptions{
			ResourceMetadataURL: cfg.baseURL + "/.well-known/oauth-protected-resource/" + aud,
		})(h))
	}

	r := chi.NewRouter()
	r.Use(handler.RequestLog)
	r.Use(handler.SecurityHeaders)

	r.Get("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = w.Write([]byte("ok\n"))
	})
	r.Handle("/static/*", http.StripPrefix("/static/", http.FileServer(http.Dir("static"))))

	// OAuth-Metadaten und Endpunkte
	r.Get("/.well-known/oauth-authorization-server", oh.AuthServerMetadata)
	r.Method(http.MethodGet, "/.well-known/oauth-protected-resource/mail", oh.ResourceMetadata("/mail", "E-Mail"))
	r.Method(http.MethodGet, "/.well-known/oauth-protected-resource/data", oh.ResourceMetadata("/data", "OneDrive"))
	r.Method(http.MethodGet, "/.well-known/oauth-protected-resource", oh.ResourceMetadata("", "Connectors"))
	r.Get("/authorize", oh.Authorize)
	r.Post("/token", oh.Token)

	// MCP-Endpunkte
	r.Handle("/mail", protect("mail", mailMCP))
	r.Handle("/data", protect("data", dataMCP))

	// Einmal-Upload-Links (Token-geschützt, ohne IP-Filter)
	r.Put("/upload/{token}", handler.Upload(uploadLinks, drive))
	r.Post("/upload/{token}", handler.Upload(uploadLinks, drive))
	r.Get("/download/{token}", handler.Download(downloadLinks, drive))

	// Browser-Formulare: Schutz gegen Cross-Site-Anfragen (prüft Sec-Fetch-Site/Origin).
	// Bewusst nicht für /token und die MCP-Endpunkte, die claude.ai serverseitig aufruft.
	r.Group(func(r chi.Router) {
		r.Use(http.NewCrossOriginProtection().Handler)
		r.Post("/authorize", oh.AuthorizeSubmit)
		r.Get("/admin/login", ah.LoginForm)
		r.Post("/admin/login", ah.LoginSubmit)
		r.Group(func(r chi.Router) {
			r.Use(ah.RequireAdmin)
			r.Get("/admin", ah.Dashboard)
			r.Post("/admin/logout", ah.Logout)
			r.Post("/admin/revoke", ah.RevokeAll)
			r.Get("/admin/ms/connect", ah.MSConnect)
			r.Post("/admin/ms/disconnect", ah.MSDisconnect)
			r.Get("/ms/callback", ah.MSCallback)
		})
	})

	srv := &http.Server{
		Addr:              ":" + cfg.port,
		Handler:           r,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       3 * time.Minute, // Uploads bis 25 MB
		WriteTimeout:      5 * time.Minute,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    64 << 10,
	}

	errCh := make(chan error, 1)
	go func() {
		slog.Info("Server startet", "port", cfg.port, "postfaecher", mail.Addresses(), "ip_filter", len(cfg.allowedCIDRs) > 0)
		errCh <- srv.ListenAndServe()
	}()

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	return srv.Shutdown(shutdownCtx)
}

func runMigrations(db *sql.DB) error {
	if err := goose.SetDialect("postgres"); err != nil {
		return err
	}
	return goose.Up(db, "db/migrations")
}

// selfCheck prüft jede Verbindung einmal und gibt nur Ordnernamen bzw. Anzahlen aus.
func selfCheck(ctx context.Context, boxes []service.Mailbox, drive *service.OneDrive) error {
	failed := 0
	for _, b := range boxes {
		ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
		folders, err := b.ListFolders(ctx)
		cancel()
		if err != nil {
			failed++
			fmt.Printf("FEHLER  %-32s %v\n", b.Address(), err)
			continue
		}
		var inbox string
		for _, f := range folders {
			if strings.EqualFold(f.Name, "INBOX") || strings.EqualFold(f.Name, "Posteingang") || strings.EqualFold(f.Name, "Inbox") {
				if f.Total >= 0 {
					inbox = fmt.Sprintf(", Posteingang: %d Mails (%d ungelesen)", f.Total, f.Unread)
				}
			}
		}
		fmt.Printf("OK      %-32s %d Ordner%s\n", b.Address(), len(folders), inbox)
		names := make([]string, 0, len(folders))
		for _, f := range folders {
			names = append(names, f.Name)
		}
		fmt.Printf("        Ordner: %s\n", strings.Join(names, ", "))
	}
	ctx2, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	items, err := drive.ListFolder(ctx2, "/")
	if err != nil {
		failed++
		fmt.Printf("FEHLER  %-32s %v\n", "OneDrive", err)
	} else {
		fmt.Printf("OK      %-32s %d Einträge in der obersten Ebene\n", "OneDrive", len(items))
	}
	if failed > 0 {
		return fmt.Errorf("%d Prüfung(en) fehlgeschlagen", failed)
	}
	return nil
}

// driveWriteCheck testet alle schreibenden OneDrive-Funktionen in einem eigenen Testordner,
// der am Ende in den Papierkorb wandert.
func driveWriteCheck(ctx context.Context, d *service.OneDrive) error {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	base := "/Claude-Test-" + time.Now().Format("20060102-150405")
	step := func(name string, err error) error {
		if err != nil {
			fmt.Printf("FEHLER  %s: %v\n", name, err)
			return fmt.Errorf("%s: %w", name, err)
		}
		fmt.Printf("OK      %s\n", name)
		return nil
	}
	cleanup := func() {
		if _, err := d.Delete(context.Background(), base); err != nil {
			fmt.Printf("HINWEIS Testordner %s bitte von Hand löschen: %v\n", base, err)
		}
	}

	if _, _, err := d.CreateFolder(ctx, base+"/Unterordner"); step("Ordner mit Zwischenebene anlegen", err) != nil {
		return err
	}
	if _, created, err := d.CreateFolder(ctx, base+"/Unterordner"); step("vorhandenen Ordner erneut anlegen (kein Fehler)", errIf(err, created, "wurde doppelt angelegt")) != nil {
		cleanup()
		return err
	}
	if _, _, err := d.Save(ctx, base+"/Unterordner/test.txt", []byte("Version 1"), false); step("Datei speichern", err) != nil {
		cleanup()
		return err
	}
	if _, _, err := d.Save(ctx, base+"/Unterordner/test.txt", []byte("Version 2"), false); step("ohne overwrite nicht überschreiben", expectErr(err)) != nil {
		cleanup()
		return err
	}
	if _, replaced, err := d.Save(ctx, base+"/Unterordner/test.txt", []byte("Version 2"), true); step("mit overwrite ersetzen", errIf(err, !replaced, "nicht als ersetzt erkannt")) != nil {
		cleanup()
		return err
	}
	_, data, err := d.Download(ctx, base+"/Unterordner/test.txt")
	if step("Inhalt zurücklesen", errIf(err, string(data) != "Version 2", "Inhalt ist "+string(data))) != nil {
		cleanup()
		return err
	}
	big := make([]byte, 6<<20) // 6 MB -> Upload in mehreren Teilen
	for i := range big {
		big[i] = byte(i % 251)
	}
	bigItem, _, err := d.Save(ctx, base+"/gross.bin", big, false)
	if step("große Datei (6 MB) in Teilen hochladen", errIf(err, err == nil && bigItem.Size != int64(len(big)), fmt.Sprintf("Größe %d", sizeOf(bigItem)))) != nil {
		cleanup()
		return err
	}
	if _, err := d.Move(ctx, base+"/Unterordner/test.txt", "", "umbenannt.txt"); step("umbenennen", err) != nil {
		cleanup()
		return err
	}
	moved, err := d.Move(ctx, base+"/Unterordner/umbenannt.txt", base, "")
	if step("verschieben", errIf(err, err == nil && moved.Path != base+"/umbenannt.txt", "landete in "+pathOf(moved))) != nil {
		cleanup()
		return err
	}
	if _, err := d.Move(ctx, base, base+"/Unterordner", ""); step("Ordner nicht in sich selbst verschieben", expectErr(err)) != nil {
		cleanup()
		return err
	}
	if _, err := d.Delete(ctx, "/"); step("oberste Ebene nicht löschbar", expectErr(err)) != nil {
		cleanup()
		return err
	}
	_, err = d.Delete(ctx, base)
	return step("Testordner in den Papierkorb", err)
}

func errIf(err error, bad bool, msg string) error {
	if err != nil {
		return err
	}
	if bad {
		return errors.New(msg)
	}
	return nil
}

func expectErr(err error) error {
	if err == nil {
		return errors.New("hätte abgelehnt werden müssen")
	}
	return nil
}

func pathOf(it *service.DriveItem) string {
	if it == nil {
		return "?"
	}
	return it.Path
}

func sizeOf(it *service.DriveItem) int64 {
	if it == nil {
		return -1
	}
	return it.Size
}

// downloadCheck liest eine Datei oder einen Ordner so, wie ein Download-Link es täte (nur lesend).
func downloadCheck(ctx context.Context, d *service.OneDrive, ref string) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	if q, ok := strings.CutPrefix(ref, "?"); ok {
		items, err := d.Search(ctx, q, 25)
		if err != nil {
			return err
		}
		for _, it := range items {
			fmt.Printf("%v  %s  %s\n", it.IsFolder, it.Label(), humanBytes(it.Size))
		}
		return nil
	}
	it, err := d.Item(ctx, ref)
	if err != nil {
		return err
	}
	if !it.IsFolder {
		start := time.Now()
		body, name, how, err := d.OpenFile(ctx, *it, true)
		if err != nil {
			return err
		}
		defer body.Close()
		data, err := io.ReadAll(body)
		if err != nil {
			return err
		}
		dim := ""
		if cfg, _, err := image.DecodeConfig(bytes.NewReader(data)); err == nil {
			dim = fmt.Sprintf(", %dx%d px", cfg.Width, cfg.Height)
		}
		fmt.Printf("OK      %s -> %s, %s, %s%s, %v\n", it.Name, name, how, humanBytes(int64(len(data))), dim, time.Since(start).Round(time.Millisecond))
		return nil
	}
	files, size, heic, err := d.FolderSummary(ctx, *it)
	if err != nil {
		return err
	}
	fmt.Printf("Ordner %s: %d Dateien, %s, davon %d HEIC\n", it.Label(), files, humanBytes(size), heic)
	start := time.Now()
	cw := &countWriter{}
	n, err := d.WriteZip(ctx, cw, *it, true)
	if err != nil {
		return err
	}
	fmt.Printf("OK      ZIP mit %d Dateien, %s, %v\n", n, humanBytes(cw.n), time.Since(start).Round(time.Millisecond))
	return nil
}

type countWriter struct{ n int64 }

func (c *countWriter) Write(p []byte) (int, error) { c.n += int64(len(p)); return len(p), nil }

func humanBytes(n int64) string { return fmt.Sprintf("%.1f MB", float64(n)/(1<<20)) }
