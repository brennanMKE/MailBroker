# MailBroker build and install. See README "Run in the background".
#
#   make                build ./mailbroker (cgo)
#   make test           gofmt, go vet, go test
#   make install        build, sign with SIGN_IDENTITY, install, load the launchd agent
#   make uninstall      unload the agent, remove the plist and binary
#   make plist          print the launchd plist install would write
#
# Settings (see scripts/install.sh): SIGN_IDENTITY, SIGN_ID, LABEL, PREFIX,
# LOG_DIR, AGENTS_DIR, PORT, ADMIN_PORT, HEALTH_URL, ADMIN_HEALTH_URL, SERVICE_ENV.

# Exported even when unset (as empty); the scripts treat empty as "use the default".
export SIGN_IDENTITY SIGN_ID LABEL PREFIX LOG_DIR AGENTS_DIR PORT ADMIN_PORT HEALTH_URL ADMIN_HEALTH_URL SERVICE_ENV

.PHONY: build test install uninstall plist

build:
	CGO_ENABLED=1 go build -trimpath -o mailbroker ./cmd/mailbroker

test:
	@out=$$(gofmt -l .); if [ -n "$$out" ]; then echo "gofmt needed:"; echo "$$out"; exit 1; fi
	go vet ./...
	go test ./...

install: build
	NO_BUILD=1 sh scripts/install.sh

uninstall:
	sh scripts/uninstall.sh

plist:
	@sh scripts/install.sh --print-plist
