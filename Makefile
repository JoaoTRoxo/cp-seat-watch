BINARY := cp-seat-watch

.PHONY: build test vet clean

build:
	CGO_ENABLED=0 GOAMD64=v1 go build -trimpath -ldflags="-s -w" -tags netgo -o $(BINARY) .

test:
	go test -v -race ./...

vet:
	go vet ./...

clean:
	rm -f $(BINARY)
