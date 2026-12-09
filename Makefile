.PHONY: build run test vet supabase-up supabase-reset

build:
	go build -o bin/conduit-relay ./cmd/conduit-relay

run:
	go run ./cmd/conduit-relay

test:
	go test -v -race ./...

vet:
	go vet ./...

supabase-up:
	supabase start && supabase db reset

supabase-push:
	supabase db push
