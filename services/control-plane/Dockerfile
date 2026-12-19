# FILE: services/control-plane/Dockerfile
FROM golang:1.26-alpine AS builder

LABEL org.opencontainers.image.source="https://github.com/lob-bench/lob-bench"
LABEL org.opencontainers.image.description="Unified control-plane for LOB-bench submissions, test orchestration, scoring, and WebSocket fan-out"

WORKDIR /build

COPY go.mod go.sum* ./
RUN go mod download

COPY . .
RUN CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -ldflags="-s -w" -o /app/control-plane .

FROM gcr.io/distroless/static:nonroot

COPY --from=builder /app/control-plane /app/control-plane

EXPOSE 8080

USER nonroot:nonroot

ENTRYPOINT ["/app/control-plane"]
