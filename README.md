# angelbase backend

[![License: BSD-3-Clause](https://img.shields.io/badge/license-BSD--3--Clause-blue.svg)](LICENSE)

The control plane of angelbase, a PaaS that runs every service in its own FreeBSD jail. It also contains `abcli`, the angelbase command-line client, and the hosted MCP server.

## What this is

angelbase is a Heroku- and fly.io-style platform: you push code or pick an application, and the platform builds it, runs it in jails on FreeBSD hosts, and puts it behind HTTPS. Site and user documentation: <https://angelbase.ai.id> and <https://angelbase.ai.id/docs/>.

This repository is the backend. It is built on [PocketBase](https://pocketbase.io/) used as a Go framework, so collections, hooks, cron jobs and custom routes ship in one binary with an embedded SQLite database. The backend is the source of truth for namespaces, services, releases, runtimes, volumes, networks and domains. It does not run workloads itself: runners do, and the edge proxy serves traffic, both driven by the backend over gRPC.

`angelcloud` is the project's code name. It still appears in binary names, service scripts, deploy paths and Go module paths, and those names are kept as they are.

### Related repositories

All in the [lemnicloud](https://github.com/lemnicloud) organization:

| Repository | Role |
|---|---|
| [backend](https://github.com/lemnicloud/backend) | This repository: control plane, API, MCP server and `abcli` |
| [frontend](https://github.com/lemnicloud/frontend) | Console SPA served under `/app`, and the landing page |
| [runner](https://github.com/lemnicloud/runner) | Per-host agent that builds and runs services in FreeBSD jails |
| [runtimes](https://github.com/lemnicloud/runtimes) | Runtime catalog: languages and applications services run on |
| [kproxy](https://github.com/lemnicloud/kproxy) | Stateless Rust edge proxy |
| [kproxy-logs-ingest](https://github.com/lemnicloud/kproxy-logs-ingest) | Collector for kproxy access logs |
| [cli](https://github.com/lemnicloud/cli) | Small standalone JavaScript client; the full `abcli` is built from this repository |
| [user-docs](https://github.com/lemnicloud/user-docs) | Source of the user documentation |

FreeBSD builds of software the platform runs: [workerd-freebsd-build](https://github.com/lemnicloud/workerd-freebsd-build), [workerd-example-service](https://github.com/lemnicloud/workerd-example-service), [pocketbase-freebsd-build](https://github.com/lemnicloud/pocketbase-freebsd-build), [vaultwarden-freebsd-build](https://github.com/lemnicloud/vaultwarden-freebsd-build), [wkhtmltopdf-freebsd-build](https://github.com/lemnicloud/wkhtmltopdf-freebsd-build).

## Features

- **Deploys.** A deploy snapshots a service's Git or editor source into a release and hands the build to a runner. Build scripts run in a throwaway jail, then new cells replace old ones slot by slot. Pushes can trigger deploys through GitHub, GitLab, Gitea or generic webhooks, or through the GitHub App integration.
- **Environment and secrets.** Variables are stored encrypted and versioned per service. Changing them creates a new release that reuses the running code, and cells roll onto the new values.
- **Placement and scaling.** A service's cells run on one runner, in the runner pool selected by its tier. Services can sleep when idle and wake on the next request.
- **Runtimes.** Operator-defined runtimes are records that runners build into ZFS templates. The backend pins a runtime version per release and retires unused versions.
- **Storage.** Volumes, snapshots, scheduled snapshots, volume exports (including to Google Drive), and S3-compatible access to volumes, with access policies the backend sends to runners.
- **Networks.** Private namespace networks addressed by the backend.
- **Edge and TLS.** The backend owns routes, ACME certificates, custom domains and encrypted certificate storage, and streams serving snapshots to kproxy edges over gRPC.
- **Access control.** Browser sessions, namespace and user API keys with Read, Write or Delete access, and an OAuth authorization server for the CLI and MCP clients.
- **Activity log.** Namespace changes are recorded with sanitized metadata.
- **Observability.** The console and CLI read service logs and metrics through the backend, which queries VictoriaLogs and VictoriaMetrics. Logs and metrics are not stored in SQLite.
- **Scheduled jobs** on services, with run history.
- **Credits.** Tier prices per cell-hour, storage and export prices, and redeemable credit codes.
- **Website serving.** With a built console, the backend serves the console, landing page, legal pages, API reference, `llms.txt`, and Markdown copies of the user docs.

## Architecture

```text
   console (browser)      abcli       MCP clients
          \                 |              /
           \  HTTPS: REST API, /mcp, OAuth /
            v               v             v
        +-------------------------------------+
        |  backend (PocketBase + Go)          |
        |  SQLite: collections and state      |
        +-------------------------------------+
          ^ gRPC              ^ gRPC        | HTTP queries
          |                   |             v
     runners (jails)     kproxy edges   VictoriaLogs / VictoriaMetrics
```

Runners and edges connect to the backend's gRPC listener. Runners receive desired state, builds, file operations and shells; edges receive routes and certificates. Runners also receive their S3 storage policies this way. The protocols are in `api/runner/v1`, `api/edge/v1` and `api/storage/v1`.

## Requirements

- Go 1.27.3 or newer (see `go.mod`). PocketBase and SQLite are Go dependencies, so nothing else is needed to build and run the backend.
- [Bun](https://bun.sh/), for `make api-lint`.
- `protoc`, for `make proto` and `make proto-check`. The Go plugins are installed at pinned versions by the Makefile.
- For `make deploy`: `ssh` and `scp` locally, and a FreeBSD host with `sudo`, `sqlite3` and `ansible-playbook`. `make deploy-cli` also needs `python3` locally.

The backend runs on any platform Go supports for local development. Runners, and therefore real workloads, need FreeBSD.

## Build and run locally

```sh
# Create an operator account.
go run . superuser upsert admin@example.com '<a strong password>'

# Start the API and the PocketBase dashboard.
go run . serve --http 127.0.0.1:8090
```

- `http://127.0.0.1:8090/_/` is the PocketBase dashboard, where operators edit platform records.
- `http://127.0.0.1:8090/api/health` is the health check.
- `http://127.0.0.1:8090/app/` serves the console when you pass a built console with `--consoleDir`.

To work on the console, run the [frontend](https://github.com/lemnicloud/frontend) dev server instead; it proxies `/api` to `127.0.0.1:8090`.

A new installation has no regions, runner pools, tiers or runtimes. Operators create them as records. Users can sign in and look around, but can only create or change resources once their account is approved, which happens when they confirm their email or when an operator sets `approved` on the user.

To build the FreeBSD binary:

```sh
make all    # GOOS=freebsd GOARCH=amd64 by default; writes ./angelcloud-backend
```

## Configuration

### Flags

| Flag | Default | Purpose |
|---|---|---|
| `--http` | PocketBase default (`127.0.0.1:8090`) | HTTP listen address |
| `--dir` | `pb_data` | PocketBase data directory |
| `--consoleDir` | empty | Built console; enables `/app`, the landing page and other website routes |
| `--docsDir` | `docs` beside `--consoleDir` | Built user docs, for `llms.txt` and Markdown pages |
| `--grpcListen` | `127.0.0.1:7443` | gRPC listener for runners and edges; empty disables it |
| `--grpcCert`, `--grpcKey` | empty | TLS certificate and key for the gRPC listener |

### Platform key

On first start the backend creates `platform.key` beside the data directory (not inside it). It encrypts certificate keys, namespace keys and other sealed fields. Database backups do not include it, so keep a separate copy. If the key is missing while encrypted data exists, the backend refuses to start.

### Platform settings

Most settings are records in the `platform_config` collection, scoped `global` or `runner:<id>`, validated against a schema per key, and applied without a restart. Operators edit them in the dashboard. Credentials such as OAuth client secrets, DNS API tokens and the GitHub App key belong there or in the backend's protected environment file, never in the repository.

For example, Google Drive exports are enabled by setting the global key `storage.export.google_drive` to `{"client_id": "...", "client_secret": "...", "redirect_url": "https://<host>/app/google-drive/callback"}`.

### Environment variables

| Variable | Read by | Purpose |
|---|---|---|
| `ANGELBASE_OAUTH_ISSUER` | backend | Public HTTPS origin used as the OAuth issuer. Defaults to `https://angelbase.ai.id` |
| `CLOUDFLARE_API_TOKEN` | backend, once | Imported into `platform_config` by a migration if no token is stored yet |
| `ANGELBASE_URL` | abcli | API origin. Defaults to `https://angelbase.ai.id` |
| `ANGELBASE_API_KEY` | abcli | Namespace or user API key, instead of `abcli login` |
| `ANGELBASE_NAMESPACE` | abcli | Namespace to use when the credential reaches several |
| `ANGELBASE_CLI_FORMAT` | abcli | Default output format: `human`, `json`, `yaml` or `toon` |

## Testing

```sh
go test ./...
go vet ./...
make api-lint      # lint api/openapi.yaml
make proto-check   # regenerate the protobuf bindings and fail if they differ
```

Some end-to-end tests start a real kproxy. They are skipped unless `KPROXY_TEST_BINARY` points at a built `kproxy` binary.

## Deployment

The backend is deployed as a per-service directory on a FreeBSD host, managed by the Ansible playbook in [`deploy/angelcloud-backend.service/`](deploy/angelcloud-backend.service/ansible.yaml). The playbook installs a launcher and an rc.d script, loads an optional protected `env` file, and starts the `angelcloud_backend` service on `0.0.0.0:3000`. Its `acb_root` variable sets the directory; the default is `/data/srv/apps/angelcloud-backend.service`.

`make deploy` builds the binary, copies it and the playbook to `HOST`, backs up the current binary and database under `APP/data/`, installs the new files, runs the playbook, and waits for `/api/health`. Migrations run when the service starts.

The deploy targets need `HOST` (an ssh destination) and `APP` (the service directory on that host, matching the playbook's `acb_root`). Pass them on the command line:

```sh
make deploy HOST=deploy.example.com APP=/data/srv/apps/angelcloud-backend.service
```

or keep them in an untracked `local.mk` beside the Makefile:

```make
HOST = deploy.example.com
APP  = /data/srv/apps/angelcloud-backend.service
```

Without them, `make deploy` and `make deploy-cli` stop with an error. Copy the built console to `APP/www/console/` and, optionally, the user docs to `APP/www/docs/`.

[`rc.d/angelcloud_backend`](rc.d/angelcloud_backend) is a standalone rc.d script for installs that don't use the playbook.

## abcli and the MCP server

`abcli` is the command-line client for angelbase. Commands read as `abcli <noun> <verb>`, for example `abcli service deploy web` or `abcli env set web KEY=value`, and cover services, releases, deployments, environment, secrets, domains, routes, networks, volumes, snapshots, backups, jobs, webhooks, members, GitHub, runtimes and tiers. `abcli api` sends raw API requests.

```sh
go build ./cmd/abcli   # for this machine
make cli               # all platforms, with SHA256SUMS, under dist/abcli/
```

Sign in with `abcli login`, or set `ANGELBASE_API_KEY`. Installing released binaries and using the CLI are covered in the [API keys guide](https://angelbase.ai.id/docs/api-keys/). `make deploy-cli` publishes a clean build to `APP/www/cli/` on `HOST`; [`deploy/cli/Caddyfile`](deploy/cli/Caddyfile) is an example of serving it.

The backend serves an MCP server at `/mcp` (Streamable HTTP), authenticated with an API key or an OAuth access token. Its tools run abcli commands at the caller's access level, and it serves agent skills from [`internal/skills/`](internal/skills/). See the [MCP guide](https://angelbase.ai.id/docs/mcp/) for connecting clients.

## API

[`api/openapi.yaml`](api/openapi.yaml) is the API contract. The backend embeds it and serves it at `/api/openapi.json`; the console renders it at `/api/`. Each key-accessible operation declares the API key access it needs with `x-access-level`.

## Project layout

| Path | Contents |
|---|---|
| `main.go` | App wiring, website serving, operator subcommands |
| `agent_docs.go` | `llms.txt` and Markdown variants of the user docs |
| `api/` | OpenAPI spec, shared types, and helpers used by the runner |
| `api/runner/v1/`, `api/edge/v1/`, `api/storage/v1/` | Protobuf definitions and generated gRPC code |
| `internal/platform/` | Hooks, access control, activity, deploys, gRPC servers, scheduler, certificates, edges, MCP |
| `internal/migrations/` | Hand-written schema and data migrations, applied in order at startup |
| `internal/pbauth/` | OAuth authorization server |
| `internal/platformkey/` | Platform key and derived ciphers |
| `internal/github/` | GitHub App and OAuth client |
| `internal/abcli/` | abcli implementation, also used by the MCP server |
| `internal/skills/` | Agent skills served over MCP |
| `internal/apiformat/` | Translation between the API's JSON and YAML or TOON |
| `cmd/abcli/` | abcli entry point |
| `backup/` | Volume exports and the Google Drive destination |
| `s3auth/` | SigV4 request validation, shared with the runner |
| `deploy/` | Ansible playbook and CLI publishing scripts |
| `rc.d/` | FreeBSD rc.d script |

### Operator subcommands

Besides PocketBase's own commands (`serve`, `superuser`, `migrate`), the binary has:

```sh
angelcloud-backend namespace-zfs-key <namespace id> | zfs ...   # raw ZFS key, refuses a terminal
angelcloud-backend service-state <service id> running|stopped
angelcloud-backend edge-configure-kproxy <edge id> --caddy-storage <dir> --env-file <new file>
```

## Contributing

Issues and pull requests are welcome.

- Read [AGENTS.md](AGENTS.md) before changing routes, collection access, or anything that mutates namespace data. Its rules apply to people and coding agents alike, and tests enforce them.
- Write migrations by hand in `internal/migrations/`; don't generate them from dashboard edits.
- Run `go test ./...`, `go vet ./...` and `make api-lint` before sending a change, and `make proto-check` if you touch a `.proto` file.
- Never commit credentials, platform keys, private keys or production data.

## Security

Please report vulnerabilities privately. See [SECURITY.md](SECURITY.md).

## License

BSD-3-Clause. See [LICENSE](LICENSE).
