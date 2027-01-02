# Your server settings go in local.mk (git-ignored; copy local.mk.example).
-include local.mk

# ssh target of the server that runs the containers, e.g. me@myserver.local
HOST ?=
# Remote directories on $(HOST) holding the app source and the shared Postgres stack.
REMOTE_DIR ?= ~/dinnerrecs
PG_DIR ?= ~/postgres

# Local throwaway Postgres for development and tests (make dev-db).
PG_IMAGE ?= postgres:19-alpine
DEV_DB ?= dinnerrecs-dev-db
DEV_PORT ?= 5432
DEV_URL = postgres://dinnerrecs:dinnerrecs@localhost:$(DEV_PORT)/dinnerrecs?sslmode=disable

.PHONY: test build run dev-db dev-db-stop deploy deploy-db db-create-app logs import-remote backup psql ts-status

test: dev-db
	TEST_DATABASE_URL='$(DEV_URL)' go test ./...

build:
	go build -o dinnerrecs ./cmd/dinnerrecs

run: build dev-db
	DATABASE_URL='$(DEV_URL)' ./dinnerrecs serve

# Start (or reuse) a local Postgres container and wait until it accepts connections.
dev-db:
	@docker inspect -f '{{.State.Running}}' $(DEV_DB) 2>/dev/null | grep -q true || \
	  (docker rm -f $(DEV_DB) >/dev/null 2>&1; \
	   docker run -d --name $(DEV_DB) -p 127.0.0.1:$(DEV_PORT):5432 \
	     -e POSTGRES_USER=dinnerrecs -e POSTGRES_PASSWORD=dinnerrecs -e POSTGRES_DB=dinnerrecs \
	     -v $(DEV_DB):/var/lib/postgresql $(PG_IMAGE) >/dev/null)
	@until docker exec $(DEV_DB) pg_isready -q -U dinnerrecs -d dinnerrecs; do sleep 0.5; done

dev-db-stop:
	docker rm -f $(DEV_DB)

# ---- server ($(HOST)) ----

# Every target below runs over ssh and needs HOST.
REMOTE_TARGETS = deploy-db db-create-app deploy logs import-remote backup psql ts-status
ifneq ($(filter $(REMOTE_TARGETS),$(MAKECMDGOALS)),)
ifeq ($(strip $(HOST)),)
$(error HOST is not set: copy local.mk.example to local.mk, or run make HOST=user@server ...)
endif
endif

# Install/update the shared Postgres server (deploy/postgres) on $(HOST).
# First time: create $(PG_DIR)/.env from .env.example on the host.
deploy-db:
	rsync -az deploy/postgres/ $(HOST):$(PG_DIR)/
	ssh $(HOST) 'cd $(PG_DIR) && test -f .env || { echo "create $(PG_DIR)/.env first (see .env.example)"; exit 1; }; \
	  docker network inspect pg >/dev/null 2>&1 || docker network create pg; \
	  docker compose up -d && docker compose ps'

# Create a role + database for an app: make db-create-app NAME=dinnerrecs
db-create-app:
	@test -n "$(NAME)" || { echo "usage: make db-create-app NAME=<app>"; exit 1; }
	ssh $(HOST) 'cd $(PG_DIR) && ./new-app-db.sh $(NAME)'

# Copy the source to $(HOST) and (re)build + restart the app container there.
deploy:
	rsync -az --delete --exclude .git --exclude .env --exclude local.mk --exclude '*.db*' --exclude /dinnerrecs --exclude /import --exclude /backups ./ $(HOST):$(REMOTE_DIR)/
	ssh $(HOST) 'cd $(REMOTE_DIR) && docker compose up -d --build && docker compose ps'

# Tailnet name and serve config, when compose.tailscale.yml is enabled.
ts-status:
	ssh $(HOST) 'docker exec dinnerrecs-tailscale tailscale status --self --peers=false && docker exec dinnerrecs-tailscale tailscale serve status'

logs:
	ssh $(HOST) 'cd $(REMOTE_DIR) && docker compose logs -f --tail=100'

# Import history files through the running container (it runs as a nonroot
# user, so the copies are made world-readable first):
#   make import-remote FILES="import/dinner-2024.xlsx ..." [COMMIT=1]
# Globs like FILES="import/*.xlsx" are expanded here, since the container has no shell.
import-remote: IMPORT_FILES = $(wildcard $(FILES))
import-remote:
	@test -n "$(IMPORT_FILES)" || { echo 'usage: make import-remote FILES="a.xlsx b.xlsx" [COMMIT=1]'; exit 1; }
	ssh $(HOST) 'rm -rf /tmp/dinner-import && mkdir -p /tmp/dinner-import'
	scp $(IMPORT_FILES) $(HOST):/tmp/dinner-import/
	ssh $(HOST) 'cd /tmp/dinner-import && chmod 644 * && for f in *; do docker cp "$$f" dinnerrecs:/tmp/"$$f"; done && \
	  docker exec dinnerrecs /dinnerrecs import $(if $(COMMIT),-commit) $(addprefix /tmp/,$(notdir $(IMPORT_FILES))); \
	  rm -rf /tmp/dinner-import'

# Copy the newest nightly dumps (all databases) from $(HOST) to ./backups/
backup:
	mkdir -p backups
	ssh $(HOST) 'cd $(PG_DIR) && docker compose exec -T backup sh -c "cd /backups && tar -cf - \$$(ls -1d */ | sort | tail -1)"' | tar -xf - -C backups
	@ls -1d backups/*/ | tail -1

# Interactive psql on the shared server as the superuser.
psql:
	ssh -t $(HOST) 'cd $(PG_DIR) && docker compose exec postgres psql -U postgres $(DB)'
