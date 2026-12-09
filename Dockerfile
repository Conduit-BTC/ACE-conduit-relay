FROM golang:1.27-alpine AS builder

WORKDIR /src
RUN apk add --no-cache ca-certificates git

COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/conduit-relay ./cmd/conduit-relay

FROM alpine:3.21
RUN apk add --no-cache ca-certificates tzdata && adduser -D -u 10001 conduit
USER conduit
WORKDIR /app

COPY --from=builder /out/conduit-relay /app/conduit-relay
COPY --from=builder /src/config /app/config

EXPOSE 3334
ENTRYPOINT ["/app/conduit-relay"]
