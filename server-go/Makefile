.PHONY: test vet build e2e e2e-phase2 e2e-phase2-selftest

test:
	go test -race -timeout 60s -count=1 ./...

vet:
	go vet ./...

build:
	CGO_ENABLED=0 go build -o /dev/null ./cmd/server

e2e:
	go run ./tools/e2e

e2e-phase2:
	go run ./tools/e2e -phase1=false -phase2

e2e-phase2-selftest:
	go run ./tools/e2e -phase1=false -phase2-selftest
