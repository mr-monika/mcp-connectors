#!/usr/bin/env bash
# Baut mcp-connectors lokal für den ARM-Server und spielt es ein.
# Auf dem Server wird nur ein kleines Image aus dem fertigen Programm gebaut (kein Kompilieren).
#
#   ./deploy.sh          testen, bauen, deployen, Selbsttest
set -euo pipefail
cd "$(dirname "$0")"

SERVER=mnr-server
DIR=projects/mcp-connectors
BUILD=$(mktemp -d)
trap 'rm -rf "$BUILD"' EXIT

echo "== Tests"
go vet ./...
go test ./...

echo "== Bauen (linux/arm64)"
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags="-s -w" -o "$BUILD/server" ./cmd/server
cp -r templates static "$BUILD/"
mkdir -p "$BUILD/db" && cp -r db/migrations "$BUILD/db/"
cat > "$BUILD/Dockerfile" <<'DOCKER'
FROM alpine:3.21
RUN apk --no-cache add ca-certificates
WORKDIR /app
COPY server .
COPY templates/ templates/
COPY static/ static/
COPY db/migrations/ db/migrations/
USER 65534:65534
EXPOSE 8080
CMD ["./server"]
DOCKER

echo "== Hochladen"
ssh "$SERVER" "rm -rf ~/$DIR/build"
scp -qr "$BUILD" "$SERVER:$DIR/build"
scp -q docker-compose.yml .env.example einrichten.sh "$SERVER:$DIR/"

echo "== Image bauen und neu starten"
ssh "$SERVER" "set -e; cd ~/$DIR && chmod 700 einrichten.sh \
  && cd build && nice -n 10 docker build -q -t ghcr.io/mr-monika/mcp-connectors:latest . >/dev/null \
  && cd .. && rm -rf build && docker compose up -d && docker image prune -f >/dev/null"

sleep 3
echo "== Selbsttest"
ssh "$SERVER" "cd ~/$DIR && docker compose ps --format '{{.Status}}' && docker compose exec -T app ./server check 2>&1 | grep -E '^(OK|FEHLER)'"
