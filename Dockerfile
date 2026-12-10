FROM golang:1.24.2-bookworm AS builder

WORKDIR /app

COPY go.mod go.sum ./
RUN go mod download

COPY . .

RUN CGO_ENABLED=1 GOOS=linux go build -o /app/notification-service ./cmd/server

FROM debian:bookworm-slim

WORKDIR /app

COPY --from=builder /app/notification-service .
COPY --from=builder /app/migrations ./migrations

EXPOSE 50055

CMD ["./notification-service"]