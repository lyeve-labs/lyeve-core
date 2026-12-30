# LyEve Core

[LyEve](https://lyeve.com) is a self-hosted headless CMS written in Go, and
this repository is its engine. It is for developers who build a site or app
on it through its REST API, and for the editors who write in
[LyEve Console](https://github.com/lyeve-labs/lyeve-console), the browser app.
To start, run the [quick start](#quick-start).

The engine stores your content on PostgreSQL, MySQL or SQL Server.

![In LyEve Console, a Trip content type is built with five fields and saved, then the API reference sends a request to the content list route and shows the answer.](https://lyeve.com/docs/readme/lyeve-core.gif)

| | |
|---|---|
| **Status** | Pre-1.0. A minor release can change behavior, and its [CHANGELOG](CHANGELOG.md) entry says what to do before you upgrade |
| **License** | MIT |
| **Language** | Go, at the version `mise.toml` pins |
| **Databases** | PostgreSQL, MySQL 8.0 (8.0.14 or later) and 8.4, SQL Server and Azure SQL |
| **Image** | `ghcr.io/lyeve-labs/lyeve-core` |
| **Go module** | `github.com/lyeve-labs/lyeve-core` |
| **Changelog** | [CHANGELOG.md](CHANGELOG.md) |
| **Documentation** | [lyeve.com/docs](https://lyeve.com/docs/) |
| **Questions** | [GitHub Discussions](https://github.com/lyeve-labs/lyeve-core/discussions) |

## How LyEve fits together

LyEve runs as two services, each with its own repository and image.

| Repository | What it does | Image | Listens on |
|---|---|---|---|
| **lyeve-core**, this one | Stores and serves your content, accounts and tenants | `ghcr.io/lyeve-labs/lyeve-core` | `3001` admin API, `3002` content API |
| [lyeve-console](https://github.com/lyeve-labs/lyeve-console) | LyEve Console, the browser app your team uses to manage it | `ghcr.io/lyeve-labs/lyeve-console` | `3002`, in its own container |

Put both behind one address. A proxy sends `/api/admin/*` to the engine's
admin port. It sends every other `/api/*` path and `/.well-known/*` to the
content API, and every other path to the console. The
[Docker Compose guide](https://lyeve.com/docs/deploy/docker-compose/) sets up
the whole stack, TLS included, on one host.

## Features

- **Content API.** REST endpoints create, read, update, list and delete
  entries, which move between draft, published and archived. An update
  writes and validates only the fields it sends.
- **Tenants.** Every query is scoped to one tenant, on all three databases.
- **Databases.** PostgreSQL, MySQL and SQL Server behave the same. The engine
  detects which one it has from the connection string.
- **Accounts and access.** Sign-in issues short-lived tokens. Apps
  authenticate with API keys, every account has roles, and the engine accepts
  tokens from OIDC issuers you configure.
- **Privacy requests.** Export or erase the data an install holds about one
  person.
- **Operations.** Structured logs, OpenTelemetry traces, Prometheus metrics
  and health probes. Migrations run on boot.

Plugins in the official image add content types, media storage, webhooks,
translated reads and more. The [documentation](https://lyeve.com/docs/)
lists them.

## Quick start

You need Docker and a clone of this repository. Its `docker-compose.yml`
starts the engine and a PostgreSQL database.

1. Choose two secrets and start the stack:

   ```bash
   export JWT_SECRET=$(openssl rand -hex 24) ENCRYPTION_KEY=$(openssl rand -hex 24)
   docker compose up -d
   ```

   `ENCRYPTION_KEY` needs 32 characters or more, `JWT_SECRET` needs 16 or
   more, and the two must differ. The
   compose file sets `APP_ENV=development`, so this local trial starts
   without the production settings below.

2. Check that the engine answers. Both ports serve `GET /healthz`:

   ```bash
   curl -s localhost:3001/healthz
   ```

   ```json
   {"status":"ok","checked_at":"2026-12-19T12:29:45Z","checks":[{"name":"database","passed":true,"took":"54.109µs"}]}
   ```

3. Read the setup token. On a database with no accounts, the engine writes a
   one-time token to standard error, outside the log:

   ```bash
   docker compose logs core | grep setup_token=
   ```

   ```text
   core-1  | setup_token=612ca856...
   ```

   The log line that starts `setup: no account exists yet` does not carry
   the token.

4. Create the first super admin. Open LyEve Console, which shows its
   first-run page while no account exists, and enter the token there. Or
   call the admin API with the token from step 3:

   ```bash
   curl -s localhost:3001/api/admin/setup -H 'Content-Type: application/json' \
     -d '{"email":"you@example.com","password":"<your-password>","setup_token":"<your-setup-token>"}'
   ```

   The password needs 12 characters or more, with upper and lower case
   letters and a digit. The engine answers `201 Created` with the new
   account, whose `roles` are `["super_admin"]`. The token stops working once
   that account exists.

To run the image without Compose, point it at a database you already have:

```bash
docker run -p 3001:3001 -p 3002:3002 \
  -e APP_ENV=development \
  -e DATABASE_URL="postgres://user:pass@host:5432/cms?sslmode=disable" \
  -e JWT_SECRET="$(openssl rand -hex 24)" \
  -e ENCRYPTION_KEY="$(openssl rand -hex 24)" \
  ghcr.io/lyeve-labs/lyeve-core:latest
```

Replace the URL with your database's address. Point it at MySQL or SQL Server
instead and nothing else changes. A Kubernetes starting point is in
[`deploy/kubernetes.yaml`](deploy/kubernetes.yaml).

Templates that run the engine and LyEve Console on Render, DigitalOcean, Google
Cloud Run, Azure, AWS, Fly.io, Railway or any Ubuntu server are in
[`lyeve-template-deployment`](https://github.com/lyeve-labs/lyeve-template-deployment).

## Configuration

| Variable | Required | What it does |
|---|---|---|
| `DATABASE_URL` | yes | The database to use. In production its credentials must not be the defaults. Use TLS unless the database is on a private network. |
| `JWT_SECRET` | yes | A fallback signing secret, 16 characters or more. The engine signs tokens with a key it generates on first boot, and still refuses to boot without this. |
| `ENCRYPTION_KEY` | yes | Encrypts the secrets the engine stores. 32 characters or more, and different from `JWT_SECRET`. |
| `APP_ENV` | no | Unset means `production`. `development` relaxes the settings marked "in production". |
| `SECURE_COOKIE` | in production | `true`. Turns on HSTS and the HTTPS redirect. |
| `RATE_LIMIT_RPS` | in production | Requests per second from one client address, above 0. |
| `LYEVE_AUDIT_HMAC_KEY` | in production | 64 hex characters (`openssl rand -hex 32`). Makes the audit trail tamper-evident. |
| `LYEVE_CONSOLE_URL` | recommended | The console's public URL, https in production. Device sign-in and emailed links need it. |
| `LYEVE_CONSOLE_KEY` | no | A secret of 32 characters or more, shared with the console, so sign-in limits count each person rather than the console. |
| `LYEVE_SETUP_TOKEN` | no | Chooses the first-run token yourself, 16 characters or more. Set it when more than one replica runs. |
| `LYEVE_LICENSE_KEY` | no | A license key, which enables licensed plugins in the official image. |

When a setting is missing, the boot error names it. The
[configuration reference](https://lyeve.com/docs/reference/configuration/)
lists every variable, and the
[production checklist](https://lyeve.com/docs/deploy/production-checklist/)
covers the rest of a deployment.

Two optional modes:

- **Setup mode** (`LYEVE_SETUP_MODE=true`). The engine starts even with a
  missing database URL or secret, and the console shows what is missing,
  with fresh secrets to paste into your configuration.
- **Stateless mode** (`LYEVE_MODE=stateless`). The engine runs with no
  database, for an install that relays webhooks and runs flows. See
  [stateless mode](https://lyeve.com/docs/deploy/stateless-mode/).

## Working on the source

You need Docker, [mise](https://mise.jdx.dev) and a clone of this repository.

1. Install the tools and start a PostgreSQL database for the engine:

   ```bash
   mise install                    # Go and the lint tools, at the versions mise.toml pins
   docker run -d --name lyeve-dev-postgres -p 4321:5432 \
     -e POSTGRES_PASSWORD=postgres -e POSTGRES_DB=lyeve_dev postgres:16-alpine
   make env                        # writes .env from .env.example, pointing at that database
   ```

2. Open `.env` and set `JWT_SECRET` and `ENCRYPTION_KEY`, each to the output
   of its own `openssl rand -hex 24`. `make env` leaves both empty, and the
   engine does not start without them.

3. Build, check and run:

   ```bash
   go build ./...                  # build every package
   make verify lint-go             # lints, secret scan, vet and golangci-lint
   CI_DIALECT=postgres make test   # the tests, on PostgreSQL only
   make build-kernel               # writes bin/lyeve-core
   make run-go                     # runs the engine from the working tree
   ```

   The tests start their own database containers, so they need Docker but
   not the database from step 1. Without `CI_DIALECT` they run on all three
   databases.

`make build-kernel` and `make run-go` build `cmd/lyeve-core`, the engine on
its own. It serves setup, sign-in and the admin API. Content types come from
a plugin, so it serves no content until one is added. `cmd/lyeve` is the
official image's build. It needs modules that are not published, so it does
not build from a clone.

| Path | What is there |
|---|---|
| `pkg/core` | The public API a plugin builds against |
| `pkg/` | Packages other modules may import |
| `internal/` | The engine itself, which no other module can import |
| `migrations/` | The engine's schema, for all three databases |
| `cmd/lyeve-core` | The engine with no plugins |
| `tests/` | Integration tests |
| `deploy/`, `docker-compose.yml` | Starting points for Kubernetes and Compose |

## What is open source

Everything in this repository is MIT licensed.

The official image adds plugins on top. They are licensed under the
[Plugin EULA](https://lyeve.com/legal/eula) and are not published. A license
key enables licensed plugins in the official image without a new image. Enter
it in `LYEVE_LICENSE_KEY` or on the console's **Settings > License** page.
[Licensing](https://lyeve.com/docs/concepts/licensing-and-tiers/) explains how.
[Trust](https://lyeve.com/docs/trust/source-code/) shows how to check what the
image contains.

## Contributing

1. Run `mise install` once. Tool versions come from `mise.toml`.
2. Branch off `dev` and open the pull request against `dev`. Commit messages
   follow [Conventional Commits](https://www.conventionalcommits.org).
3. Run the checks under "Working on the source" before you push.

[CONTRIBUTING.md](CONTRIBUTING.md) has the details.

## Security

Report a vulnerability privately, as [SECURITY.md](SECURITY.md) describes.
Please do not open a public issue for it.

Passwords and API keys are stored hashed, and other secrets are encrypted at
rest with AES-256-GCM. Personal data and secrets never appear in logs or in
error messages. [Data protection](https://lyeve.com/docs/trust/data-protection/)
covers what the engine stores and for how long.

## License

MIT. See [LICENSE](LICENSE). The plugins in the official image are licensed
under the [Plugin EULA](https://lyeve.com/legal/eula), not MIT.
