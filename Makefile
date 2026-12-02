BINARY  := bg-ser-tui
PREFIX  ?= $(HOME)/.local
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo 0.1.0)
LDFLAGS := -s -w -X main.version=$(VERSION)

.PHONY: build install uninstall test clean

build:
	go build -trimpath -ldflags "$(LDFLAGS)" -o $(BINARY) .

# Per-user install by default (no sudo): make install
# System-wide:                           sudo make install PREFIX=/usr/local
install: build
	install -d $(DESTDIR)$(PREFIX)/bin
	install -m 0755 $(BINARY) $(DESTDIR)$(PREFIX)/bin/$(BINARY)
	@echo "Installed to $(DESTDIR)$(PREFIX)/bin/$(BINARY)"

uninstall:
	rm -f $(DESTDIR)$(PREFIX)/bin/$(BINARY)

test:
	go vet ./... && go test ./...

clean:
	rm -f $(BINARY)
