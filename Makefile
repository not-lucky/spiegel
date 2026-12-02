BINARY := bin/spiegel

.PHONY: build test bench vet clean

build:
	@mkdir -p bin
	go build -trimpath -ldflags="-s -w" -o $(BINARY) ./cmd/spiegel

vet:
	go vet ./...

test:
	go test -race -v -count=1 ./...

bench:
	go test -bench=. -benchmem -run='^$$' ./internal/server

clean:
	rm -rf bin
