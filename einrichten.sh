#!/usr/bin/env bash
# Einrichtung der Geheimnisse für mcp-connectors.
#
# Aufruf auf dem Server:
#   cd ~/projects/mcp-connectors && bash einrichten.sh
#
# Fragt alles Geheime ab und schreibt es in .env. Nichts davon erscheint im Terminal-Verlauf.
# Erneut ausführbar: Enter übernimmt jeweils den vorhandenen Wert.
set -euo pipefail

cd "$(dirname "$0")"
ENV_FILE=.env

if [[ ! -f "$ENV_FILE" ]]; then
  echo "Fehler: $ENV_FILE fehlt. Bitte zuerst die Grundkonfiguration anlegen lassen." >&2
  exit 1
fi
chmod 600 "$ENV_FILE"

get() { grep -E "^$1=" "$ENV_FILE" | head -1 | cut -d= -f2- || true; }

# Setzt KEY=VALUE in .env (ersetzt vorhandene Zeile oder hängt an). Wert wird nicht ausgegeben.
set_env() {
  local key="$1" value="$2" tmp
  tmp=$(mktemp)
  KEY="$key" VALUE="$value" awk '
    BEGIN { k = ENVIRON["KEY"]; v = ENVIRON["VALUE"]; done = 0 }
    index($0, k "=") == 1 { print k "=" v; done = 1; next }
    { print }
    END { if (!done) print k "=" v }
  ' "$ENV_FILE" > "$tmp"
  cat "$tmp" > "$ENV_FILE"
  rm -f "$tmp"
}

is_placeholder() { [[ -z "$1" || "$1" == *"___________"* ]]; }

# Liest ein Geheimnis und zeigt pro Zeichen ein Sternchen.
# Rücktaste löscht ein Zeichen, Strg+U die ganze Eingabe.
ask_secret() {
  local prompt="$1" value="" char
  printf '%s' "$prompt" >&2
  while IFS= read -r -s -n1 char; do
    [[ -z "$char" ]] && break                      # Enter
    case "$char" in
      $'\x7f'|$'\b')                               # Rücktaste
        if [[ -n "$value" ]]; then value="${value%?}"; printf '\b \b' >&2; fi ;;
      $'\x15')                                     # Strg+U
        while [[ -n "$value" ]]; do value="${value%?}"; printf '\b \b' >&2; done ;;
      *)
        value+="$char"; printf '*' >&2 ;;
    esac
  done
  if [[ -n "$value" ]]; then printf '  (%d Zeichen)' "${#value}" >&2; fi
  echo >&2
  printf '%s' "$value"
}

echo "== 1/5 Interne Schlüssel"
for key in ENCRYPTION_KEY SESSION_SECRET OAUTH_CLIENT_SECRET; do
  if is_placeholder "$(get $key)"; then
    if [[ $key == ENCRYPTION_KEY ]]; then
      set_env "$key" "$(openssl rand -hex 32)"
    else
      set_env "$key" "$(openssl rand -base64 48 | tr -d '\n/+=' | cut -c1-48)"
    fi
    echo "   $key erzeugt"
  else
    echo "   $key vorhanden"
  fi
done
is_placeholder "$(get OAUTH_CLIENT_ID)" && set_env OAUTH_CLIENT_ID "claude-ai"

echo
echo "== 2/5 Dein Login-Passwort (für die Anmeldung beim Verbinden in claude.ai)"
if is_placeholder "$(get LOGIN_PASSWORD_HASH)"; then
  current=""
else
  current="(Enter = behalten) "
fi
while true; do
  pw1=$(ask_secret "   Neues Passwort, mind. 12 Zeichen $current: ")
  if [[ -z "$pw1" && -n "$current" ]]; then echo "   Passwort unverändert"; break; fi
  if [[ ${#pw1} -lt 12 ]]; then echo "   Zu kurz, bitte mindestens 12 Zeichen."; continue; fi
  pw2=$(ask_secret "   Passwort wiederholen: ")
  if [[ "$pw1" != "$pw2" ]]; then echo "   Stimmt nicht überein, bitte nochmal."; continue; fi
  hash=$(printf '%s\n' "$pw1" | docker compose run --rm -T --no-deps app ./server hash-password)
  set_env LOGIN_PASSWORD_HASH "$hash"
  echo "   Passwort gespeichert"
  break
done
unset pw1 pw2

echo
echo "== 3/5 Authenticator-App"
if is_placeholder "$(get TOTP_SECRET)"; then
  set_env TOTP_SECRET "$(head -c 20 /dev/urandom | base32 | tr -d '=')"
  new_totp=1
else
  read -r -p "   Authenticator ist schon eingerichtet. Neu einrichten? (j/N) " ans
  if [[ "$ans" == "j" || "$ans" == "J" ]]; then
    set_env TOTP_SECRET "$(head -c 20 /dev/urandom | base32 | tr -d '=')"
    new_totp=1
  else
    new_totp=0
  fi
fi
if [[ $new_totp == 1 ]]; then
  secret=$(get TOTP_SECRET)
  echo
  echo "   In der Authenticator-App (Microsoft/Google Authenticator) ein Konto hinzufügen,"
  echo "   'Code manuell eingeben' wählen und eintragen:"
  echo
  echo "     Kontoname: Claude Connectors"
  echo "     Schlüssel: $(echo "$secret" | sed 's/.\{4\}/& /g')"
  echo "     Typ:       zeitbasiert"
  echo
  while true; do
    read -r -p "   Zur Kontrolle den 6-stelligen Code aus der App eingeben: " code
    if SECRET="$secret" CODE="$code" python3 - <<'PY'
import base64, hmac, hashlib, os, struct, sys, time
s = os.environ["SECRET"]
key = base64.b32decode(s + "=" * (-len(s) % 8))
code = os.environ["CODE"].strip()
now = int(time.time()) // 30
for step in (now - 1, now, now + 1):
    h = hmac.new(key, struct.pack(">Q", step), hashlib.sha1).digest()
    o = h[-1] & 15
    v = (struct.unpack(">I", h[o:o+4])[0] & 0x7fffffff) % 1000000
    if f"{v:06d}" == code:
        sys.exit(0)
sys.exit(1)
PY
    then
      echo "   Code stimmt. Authenticator ist eingerichtet."
      break
    else
      echo "   Code stimmt nicht. Uhrzeit am Handy prüfen und nochmal versuchen."
    fi
  done
fi

echo
echo "== 4/5 Microsoft (Outlook + OneDrive)"
if is_placeholder "$(get MS_CLIENT_ID)"; then
  read -r -p "   Anwendungs-ID (Client) aus dem Entra-Portal: " ms_id
  [[ -n "$ms_id" ]] && set_env MS_CLIENT_ID "$ms_id"
else
  echo "   Anwendungs-ID vorhanden: $(get MS_CLIENT_ID)"
fi
current_secret=$(get MS_CLIENT_SECRET)
label="(Enter = behalten) "
if is_placeholder "$current_secret"; then
  label=""
elif (( ${#current_secret} < 30 || ${#current_secret} > 50 )); then
  echo "   Achtung: Der gespeicherte Schlüssel hat ${#current_secret} Zeichen, üblich sind etwa 40. Bitte neu eingeben."
  label=""
fi
unset current_secret
while true; do
  ms_secret=$(ask_secret "   Geheimer Clientschlüssel (der 'Wert') $label: ")
  ms_secret="${ms_secret//[[:space:]]/}"
  if [[ -z "$ms_secret" ]]; then
    [[ -n "$label" ]] && break
    echo "   Bitte den Schlüssel eingeben."; continue
  fi
  if (( ${#ms_secret} < 30 || ${#ms_secret} > 50 )); then
    echo "   ${#ms_secret} Zeichen sind ungewöhnlich (üblich: etwa 40). Vielleicht doppelt eingefügt? Bitte nochmal."
    continue
  fi
  read -r -p "   Beginnt mit '${ms_secret:0:3}', ${#ms_secret} Zeichen. Passt das zum Azure-Portal? (J/n) " ans
  if [[ "$ans" == "n" || "$ans" == "N" ]]; then continue; fi
  set_env MS_CLIENT_SECRET "$ms_secret"
  echo "   gespeichert"
  break
done
unset ms_secret

echo
echo "== 5/5 Hetzner-Postfächer"
for i in 1 2 3 4 5 6 7 8 9; do
  addr=$(get "HETZNER_MAILBOX_${i}_ADDRESS")
  [[ -z "$addr" ]] && continue
  label="(Enter = behalten) "
  is_placeholder "$(get "HETZNER_MAILBOX_${i}_PASSWORD")" && label=""
  pw=$(ask_secret "   Passwort für $addr $label: ")
  if [[ -n "$pw" ]]; then set_env "HETZNER_MAILBOX_${i}_PASSWORD" "$pw"; echo "   gespeichert"; fi
done
unset pw

chmod 600 "$ENV_FILE"

missing=$(grep -E '___________' "$ENV_FILE" | cut -d= -f1 | tr '\n' ' ' || true)
echo
if [[ -n "$missing" ]]; then
  echo "Achtung, noch nicht ausgefüllt: $missing"
  echo "Skript einfach erneut starten, sobald die Werte vorliegen."
  exit 1
fi

echo "== Neustart"
docker compose up -d --force-recreate
sleep 3
docker compose logs --tail 5 app

echo
echo "================================================================"
echo " Fertig. In claude.ai: Einstellungen -> Connectors ->"
echo " 'Benutzerdefinierten Connector hinzufügen', zweimal:"
echo
echo "   Name: Mail      URL: $(get BASE_URL)/mail"
echo "   Name: OneDrive  URL: $(get BASE_URL)/data"
echo
echo " Jeweils unter 'Erweiterte Einstellungen':"
echo "   OAuth Client ID:     $(get OAUTH_CLIENT_ID)"
echo "   OAuth Client Secret: $(get OAUTH_CLIENT_SECRET)"
echo
echo " Danach Microsoft verbinden: $(get BASE_URL)/admin"
echo "================================================================"
