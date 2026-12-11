# mcp-connectors

Zwei Connectors für claude.ai, beide in einer Go-Binary auf dem Hetzner-Server:

| Connector | URL | Inhalt |
|---|---|---|
| **Mail** | `https://mcp.mnr-solutions.de/mail` | andreas.monninger@outlook.com, info@mnr-energieberatung.de, info@mnr-solutions.de, shop@mehr-nebel.de |
| **OneDrive** | `https://mcp.mnr-solutions.de/data` | privates OneDrive |
| Verwaltung | `https://mcp.mnr-solutions.de/admin` | Microsoft verbinden, Sitzungen abmelden, Versandprotokoll |

Die Connectors werden einmal in claude.ai angelegt (Einstellungen → Connectors). Sie stehen dann automatisch auch in der Claude-Desktop-App, auf dem Handy und in Claude Code zur Verfügung (dort als „claude.ai E-Mail“).

## Was Claude darf

**Mail**
- Postfächer und Ordner auflisten, Mails suchen und lesen, Anhänge lesen (PDF, Word, Excel, Bilder …).
- Entwürfe anlegen (neue Mail oder Antwort). Sie liegen im Ordner „Entwürfe“ und sind auch im normalen Mailprogramm sichtbar.
- Postfächer mit Signatur (derzeit info@mnr-energieberatung.de: MNR-Signatur mit Logo und Experten-Siegel) bekommen sie automatisch angehängt, als HTML-Mail mit eingebetteten Bildern plus Textfassung. Die Signatur liegt in `internal/service/signatures/` (Quelle: Projekt mnr-energieberatung) und wird per `HETZNER_MAILBOX_n_SIGNATURE=mnr` einem Postfach zugeordnet. Ändert sich die Signatur im MNR-Projekt, muss sie hier nachgezogen werden.
- Senden nur über einen vorhandenen Entwurf (`send_draft`), höchstens 20 Mails pro Tag.
- Anhänge direkt als Originaldatei nach OneDrive kopieren (`save_attachment_to_onedrive`, bis 25 MB).
- Kein Löschen und kein Verschieben. Lesen markiert Mails nicht als gelesen.

**OneDrive** – Claude darf im gesamten OneDrive arbeiten:
- Ordner auflisten, suchen, Dateien lesen (bis 25 MB). Gescannte PDFs ohne Text bekommt Claude als Seitenbilder (4 Seiten pro Abruf) und liest sie selbst; das gilt auch für Mail-Anhänge.
- Dateien in jedem Ordner speichern (bis 25 MB). Fehlende Ordner werden dabei angelegt. Wird nur ein Dateiname ohne Pfad angegeben, landet die Datei in `/Claude-Ablage`.
- Vorhandene Dateien überschreiben, aber nur mit dem ausdrücklichen Schalter `overwrite`. Die vorherige Fassung bleibt im OneDrive-Versionsverlauf.
- Ordner anlegen, Dateien und Ordner umbenennen und verschieben. Dabei wird nichts überschrieben.
- Löschen verschiebt Dateien und Ordner **in den OneDrive-Papierkorb**. Endgültiges Löschen ist nicht eingebaut. Höchstens 200 Löschungen pro Tag (`ONEDRIVE_DELETE_LIMIT_PER_DAY`).
- Die oberste Ebene von OneDrive kann weder gelöscht noch verschoben werden. Der Persönliche Tresor ist gesperrt, solange du ihn nicht selbst entsperrst.
- Selbst erstellte Dateien (z. B. eine PDF aus einem Skill) lädt Claude über einen **Einmal-Upload-Link** hoch (`create_upload_link`). Voraussetzung: In claude.ai unter Einstellungen → Funktionen → „Erlaubte Websites“ ist `mcp.mnr-solutions.de` freigegeben.
- Dateien und ganze Ordner (als ZIP, mit Unterordnern) holt sich Claude über einen **Einmal-Download-Link** in seine Arbeitsumgebung (`create_download_link`), z. B. Fotos für ein PDF. Mit `format=jpg` kommen iPhone-Fotos (HEIC) als JPG in voller Auflösung; die Umwandlung macht OneDrive selbst. Grenzen: 500 Dateien, 2 GB pro Ordner.
- Es wird nichts dauerhaft auf dem Server gespeichert. Uploads laufen nur kurz durch den Arbeitsspeicher.

## Sicherheit

- **Anmeldung:** Wer einen Connector verbindet, muss dein Passwort **und** einen Code aus der Authenticator-App eingeben. Jeder Code gilt nur einmal.
- **Fremde Clients ausgeschlossen:** Nur claude.ai mit der Client-ID und dem Client-Secret aus der `.env` kann sich verbinden. Eine offene Registrierung gibt es nicht.
- **Getrennte Zugriffe:** Ein Mail-Token funktioniert nicht für OneDrive und umgekehrt. Zugriffstokens gelten 1 Stunde, Refresh-Tokens 30 Tage und sind jeweils nur einmal verwendbar.
- **Begrenzte Login-Versuche:** Nach 5 Fehlversuchen ist die IP 15 Minuten gesperrt. Nach 20 Fehlversuchen pro Stunde sperrt der Server alle Logins für eine Stunde.
- **Sichere Speicherung:** Tokens liegen in der Datenbank nur als Hash, der Microsoft-Zugang verschlüsselt (AES-256-GCM). Die `.env` hat die Rechte 600.
- **IP-Filter:** Die Endpunkte `/mail` und `/data` nehmen nur Anfragen aus Anthropics Netzen an (`160.79.104.0/21`, `153.61.208.0/20`). Das gilt für claude.ai und Claude Code. Die Login-Seiten bleiben erreichbar.
- **Upload- und Download-Links** (`/upload/…`, `/download/…`): ohne IP-Filter, weil Claudes Arbeitsumgebung andere Adressen hat. Jeder Link ist zufällig (256 Bit), gilt 15 Minuten, nur einmal und nur für die beim Erzeugen festgelegte Datei bzw. den Ordner. Höchstens 20 offene Links je Art. Restrisiko: Wer einen noch unbenutzten Download-Link kennt, kann die Datei laden – Claude ist angewiesen, Links nie in Mails, Dateien oder Antworten an Dritte zu schreiben. Ein Link entsteht nur über den angemeldeten OneDrive-Connector.
- **Container:** läuft als unprivilegierter Nutzer mit schreibgeschütztem Dateisystem, begrenzt auf 256 MB RAM und eine halbe CPU. Er ist nur über Caddy erreichbar.
- **Änderungsprotokoll:** Jede Änderung in OneDrive steht mit Pfad im Server-Log (`DRIVE gespeichert`, `überschrieben`, `Ordner angelegt`, `verschoben/umbenannt`, `gelöscht (Papierkorb)`).
- **Restrisiko:** Eine präparierte E-Mail oder Datei könnte versuchen, Claude zum Senden, Überschreiben oder Löschen zu bewegen. Die verändernden Werkzeuge (`send_draft`, `save_file`, `create_upload_link`, `save_attachment_to_onedrive`, `move_item`, `delete_item`) sind deshalb als „verändernd“ gekennzeichnet, und claude.ai fragt vor jedem Aufruf nach. Für `send_draft` und `delete_item` solltest du nie „Immer erlauben“ wählen.

## Notfall: Zugriff sofort sperren

1. `https://mcp.mnr-solutions.de/admin` → **Alle abmelden**. Damit ist claude.ai sofort ausgesperrt.
2. Microsoft-Zugriff entziehen: account.microsoft.com → Datenschutz → **Apps und Dienste** → „Claude Connector“ entfernen.
3. Komplett abschalten: `ssh mnr-server 'cd ~/projects/mcp-connectors && docker compose down'`

## OneDrive: etwas wiederherstellen

| Was ist passiert? | So holst du es zurück |
|---|---|
| Datei oder Ordner gelöscht | onedrive.live.com → **Papierkorb** → Wiederherstellen (etwa 30 Tage, bei knappem Speicher kürzer) |
| Datei überschrieben | onedrive.live.com → Rechtsklick auf die Datei → **Versionsverlauf** (die letzten 25 Versionen, mindestens 30 Tage) |
| Datei verschoben oder umbenannt | Im Log nachsehen, wohin: `ssh mnr-server 'cd ~/projects/mcp-connectors && docker compose logs app \| grep DRIVE'` |
| Älter als 30 Tage | Aus dem täglichen NAS-Snapshot |

## Wartung

| Aufgabe | Wie |
|---|---|
| Alle Verbindungen prüfen | `ssh mnr-server 'cd ~/projects/mcp-connectors && docker compose exec -T app ./server check'` |
| Download testen (nur lesend) | `… docker compose exec -T app ./server check-download "/Pfad/Ordner"` (mit `"?Suchwort"` statt Pfad: suchen) |
| OneDrive-Schreibfunktionen testen | `… docker compose exec -T app ./server check-drive-write` (legt einen Testordner an und schiebt ihn danach in den Papierkorb) |
| Logs ansehen | `ssh mnr-server 'cd ~/projects/mcp-connectors && docker compose logs --tail 100 app'` |
| Mail-Passwort geändert | `cd ~/projects/mcp-connectors && bash einrichten.sh` (Enter überspringt alles andere) |
| Neues Hetzner-Postfach | In `.env` `HETZNER_MAILBOX_4_ADDRESS=…` ergänzen, dann `bash einrichten.sh` |
| Login-Passwort oder Authenticator neu | `bash einrichten.sh` |
| **Microsoft-Schlüssel läuft ab (24 Monate nach Erstellung)** | Im Entra-Portal einen neuen geheimen Clientschlüssel anlegen, `bash einrichten.sh`, danach unter `/admin` neu verbinden |
| Update einspielen | `./deploy.sh` (lokal): testet, baut für arm64, spielt ein, macht den Selbsttest |

## Technik

- Go 1.26, Chi, offizielles MCP-Go-SDK (Streamable HTTP, zustandslos), pgx/sqlc/goose
- Datenbank `mcp_connectors` in der gemeinsamen Postgres-Instanz (Tabellen: `oauth_tokens`, `ms_account`, `mail_send_log`)
- Outlook und OneDrive über Microsoft Graph (`/consumers`-Endpunkt), Hetzner über IMAP (993) und SMTP (587, STARTTLS)
- Caddy: `mcp.mnr-solutions.de { reverse_proxy 127.0.0.1:8090 }`
- IP-Filter: `MCP_ALLOWED_CIDRS` in `.env` (leer = aus). Falls Anthropic seine Adressen ändert und der Connector plötzlich „403“ liefert: aktuelle Liste unter platform.claude.com/docs/en/api/ip-addresses prüfen.
- Tool-Aufrufe werden protokolliert (Tool, Dauer, Fehler), Inhalte nicht.
- Fehlende Ordner „Drafts“/„Sent“ werden bei Hetzner beim ersten Bedarf als `INBOX.Drafts`/`INBOX.Sent` angelegt.
- Code-Sicherung auf GitHub (`mr-monika/mcp-connectors`, privat). Bewusst **ohne** GitHub Actions: Deploy per `./deploy.sh` – das Programm wird lokal für arm64 gebaut, auf dem Server entsteht daraus nur ein kleines Image.

### Lokal entwickeln

```bash
go test ./...
~/go/bin/sqlc generate          # nach Änderungen in db/queries/
go build -o server ./cmd/server
```
