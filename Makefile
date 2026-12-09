ifneq (,$(wildcard .env))
include .env
export
endif

APP           := appswitch
PREFIX        := /usr/local/bin
SERVICE       := appswitch.service
SERVICE_USER  ?= $(USER)
SERVICE_GROUP ?= docker
ADDR          ?= 0.0.0.0:9090
DATA_DIR      ?= /var/lib/appswitch
HOST          ?=
GOARCH        ?= amd64
LDFLAGS       := -s -w

.PHONY: help test build build-linux run install update deploy deploy-service clean

help:
	@echo "Targets (reads optional .env):"
	@echo "  make test            Run go vet and race-enabled unit tests"
	@echo "  make build           Build $(APP) binary for the current OS/arch"
	@echo "  make build-linux     Build static Linux binary (GOARCH=$(GOARCH))"
	@echo "  make run             Run locally on $(ADDR)"
	@echo "  make install         Build, install binary + rendered systemd unit, and enable on boot (on server)"
	@echo "  make update          Pull latest git changes, rebuild, install, and restart (on server)"
	@echo "  make deploy          Cross-compile locally and deploy binary to HOST (set in .env)"
	@echo "  make deploy-service  Render $(SERVICE) from .env, copy to HOST, daemon-reload, and restart"
	@echo "  make clean           Remove local built binary"

test:
	go vet ./...
	go test -race -v ./...

build:
	go build -trimpath -ldflags="$(LDFLAGS)" -o $(APP) .

build-linux:
	CGO_ENABLED=0 GOOS=linux GOARCH=$(GOARCH) go build -trimpath -ldflags="$(LDFLAGS)" -o $(APP) .

run:
	go run . --addr $(ADDR)

define render_service
	sed -e 's|^User=.*|User=$(SERVICE_USER)|' \
	    -e 's|^Group=.*|Group=$(SERVICE_GROUP)|' \
	    -e 's|^Environment=ADDR=.*|Environment=ADDR=$(ADDR)|' \
	    -e 's|^Environment=DATA_DIR=.*|Environment=DATA_DIR=$(DATA_DIR)|' \
	    $(SERVICE)
endef

install: build
	sudo install -m 0755 $(APP) $(PREFIX)/$(APP)
	sudo mkdir -p $(DATA_DIR)
	sudo chown -R $(SERVICE_USER):$(SERVICE_GROUP) $(DATA_DIR)
	$(call render_service) | sudo tee /etc/systemd/system/$(SERVICE) > /dev/null
	sudo systemctl daemon-reload
	sudo systemctl enable --now $(APP)
	sudo systemctl status $(APP) --no-pager

update:
	git pull
	$(MAKE) build
	sudo install -m 0755 $(APP) $(PREFIX)/$(APP)
	sudo systemctl restart $(APP)
	sudo systemctl status $(APP) --no-pager

deploy:
	@test -n "$(HOST)" || (echo "Error: HOST is not set. Copy .env.example to .env or pass HOST=user@ip" >&2; exit 1)
	CGO_ENABLED=0 GOOS=linux GOARCH=$(GOARCH) go build -trimpath -ldflags="$(LDFLAGS)" -o /tmp/$(APP) .
	scp /tmp/$(APP) $(HOST):/tmp/$(APP)
	rm -f /tmp/$(APP)
	ssh -t $(HOST) 'sudo install -m 0755 /tmp/$(APP) $(PREFIX)/$(APP) && rm -f /tmp/$(APP) && sudo systemctl restart $(APP) && sudo systemctl status $(APP) --no-pager'

deploy-service:
	@test -n "$(HOST)" || (echo "Error: HOST is not set. Copy .env.example to .env or pass HOST=user@ip" >&2; exit 1)
	$(call render_service) > /tmp/$(SERVICE)
	scp /tmp/$(SERVICE) $(HOST):/tmp/$(SERVICE)
	rm -f /tmp/$(SERVICE)
	ssh -t $(HOST) 'sudo mv /tmp/$(SERVICE) /etc/systemd/system/$(SERVICE) && sudo systemctl daemon-reload && sudo systemctl restart $(APP) && sudo systemctl status $(APP) --no-pager'

clean:
	rm -f $(APP)
