# filharmony-winpost: the block production daemon.

.PHONY: all test clean

all:
	@mkdir -p bin
	go build -o bin/filharmony-winpost ./cmd/filharmony-winpost

test:
	go vet ./...
	go test -race -timeout 30m ./...

clean:
	rm -rf bin
