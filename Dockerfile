# Stage 1: Go Binary bauen (nativ auf der Build-Plattform, Cross-Compile nach TARGETARCH)
FROM --platform=$BUILDPLATFORM golang:1.26-alpine AS builder
ARG TARGETARCH
WORKDIR /app
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=linux GOARCH=$TARGETARCH go build -trimpath -ldflags="-s -w" -o server ./cmd/server

# Stage 2: Minimales Runtime-Image
FROM alpine:3.21
RUN apk --no-cache add ca-certificates
WORKDIR /app
COPY --from=builder /app/server .
COPY templates/ templates/
COPY static/ static/
COPY db/migrations/ db/migrations/
# Läuft als unprivilegierter Nutzer "nobody"
USER 65534:65534
EXPOSE 8080
CMD ["./server"]
