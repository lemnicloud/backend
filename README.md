# angelcloud backend

The control plane of **angelcloud**, a self-hosted PaaS that runs every application in its own FreeBSD jail. It is built on [PocketBase](https://pocketbase.io/) used as a Go framework, so the collections, hooks, cron jobs and custom endpoints live in one binary.

The backend is the source of truth for the platform: namespaces, services, releases, builds, cells, volumes, networks, runtimes and tiers. It does not run workloads. Runners do, and they receive desired state, file operations and shells over a persistent gRPC connection. The backend also gives `kproxy` its route and TLS snapshots over gRPC, issues and renews certificates, and — when given a built console — serves the web console under `/app` and the public landing page at `/`.

> The hosted edition is branded **angelbase**, which is why the CLI (`abcli`) and some environment variables use `ANGELBASE_` instead of `angelcloud_`. The codebase is the same.

## How it fits

```text
                    console / API / landing page
                                 │
   runners ──gRPC──►  backend (PocketBase + Go)  ◄──gRPC── kproxy
                       │  desired state,          routes + certificates
                       │  deploys, TLS
                       ▼
                  SQLite (PocketBase data)
```

| Repository | Role |
|---|---|
| `backend` | Control plane: API, collections, deploy orchestration, runner/edge gRPC |
| `frontend` | Console SPA served under `/app` and the public landing page |
| `runner` | Per-host agent: builds runtimes and services, runs cells as FreeBSD jails |
| `kproxy` | Stateless HTTP/1.1, HTTP/2 and HTTP/3 edge |
| `kproxy-logs-ingest` | Ships kproxy access logs to VictoriaLogs |
| `runtimes` | Editable runtime catalog (FreeBSD userlands, languages, applications) |
| `user-docs` | End-user documentation site |
| `docs` | Design documents and operational runbooks |

Design documents live in the sibling `docs` repository; [`architecture.md`](../docs/architecture.md) is the best starting point.

## Requirements

- Go 1.27.3 or newer (see `go.mod`).
- PocketBase is a Go module dependency; there is nothing else to install for a basic run.
- [Bun](https://bun.sh/) 1.4.4+ for `make api-lint` and for building the console.
- `protoc` plus the pinned `protoc-gen-go` plugins for regenerating gRPC bindings.
- SQLite is embedded; the database is a single file under `--dir`.

## Quick start

```sh
# Create the first superuser (role: operator).
go run . superuser upsert admin@example.com '<a strong password>'

# Start the API and dashboard on localhost.
go run . serve --http 127.0.0.1:8090
```

Open:

- `http://127.0.0.1:8090/_/` — PocketBase dashboard, used by operators to edit platform collections.
- `http://127.0.0.1:8090/api/health` — liveness.
- `http://127.0.0.1:8090/app/` — the console, if built and passed with `--consoleDir`.

Without `--consoleDir` the backend serves only the API and dashboard. To develop the console locally, run the frontend's Vite server (it proxies `/api` to `127.0.0.1:8090`).

Users must be **approved** before they can create or change resources. On a fresh installation, approve the first account in the dashboard (`users.approved`) or follow the email verification flow described in [`install.md`](../docs/install.md).

## Flags

| Flag | Default | Purpose |
|---|---|---|
| `--http` | PocketBase default (`127.0.0.1:8090` for `serve`) | HTTP listen address |
| `--dir` | `pb_data` | PocketBase data directory (database, uploads) |
| `--consoleDir` | empty | Built console directory; serves `/app` and the landing page |
| `--docsDir` | `docs` beside `consoleDir` | Built user docs, for `/llms.txt` and Markdown page variants |
| `--grpcListen` | `127.0.0.1:7443` | Runner and edge gRPC listener. An empty value disables it |
| `--grpcCert`, `--grpcKey` | empty | Optional TLS for the gRPC listener; set both or neither |

Plaintext gRPC is the default, including over a private network or WireGuard. Set both certificate flags to require verified TLS.

## What the control plane does

- **Deploys.** `POST /api/services/{id}/deploy` snapshots the service's Git or editor source into a queued release and assigns source preparation to a runner. Build scripts run in a throwaway jail; healthy cells then roll in slot by slot.
- **Placement and scale.** A service's cells stay on one runner, in the runner pool selected by its tier. Scaling adds cells or moves the service to a bigger tier.
- **Environment.** Variables are stored encrypted, versioned per service, and applied by creating a new release. Changing only variables reuses the existing source tree.
- **Runtimes.** Operator-defined FreeBSD userlands are records in `runtimes`; runners build them into ZFS templates. The backend decides which version a release pins and retires unused versions.
- **Networks and volumes.** Namespace networks, WireGuard/VXLAN addressing, volumes, snapshots and scheduled backups are all coordinated here.
- **Edge state.** The backend owns kproxy routes, ACME certificates, custom domains and encrypted certificate storage. Proxies receive only serving material, over gRPC.
- **Observability.** The console and CLI query logs and metrics through backend proxies; logs and metrics never go into PocketBase's SQLite.
- **Activity.** Namespace mutations are recorded in an append-only activity log with sanitized metadata.
- **Console and docs.** The backend serves the SPA, the landing page, the API reference, legal pages, `llms.txt` and Markdown copies of user documentation.

### Collections

The full field-level schema and access rules are in [`collections.md`](../docs/collections.md). Collections fall into four groups:

| Group | Collections |
|---|---|
| Identity and ownership | `users`, `namespaces`, `namespace_members`, API keys |
| Services and runtime | `services`, `releases`, `deployments`, `cells`, `env_vars`, `volumes`, `networks`, `domains`, `service_routes` |
| Platform configuration | `regions`, `runner_pools`, `tier_groups`, `tiers`, `runtimes`, `runtime_versions`, `platform_config`, `credit_codes` |
| Infrastructure | `runners` (auth), `edges`, `pool_join_tokens`, `repo_orphans`, `repo_drops` |

Runners are an auth collection, so API rules such as `runner = @request.auth.id` limit each agent to its own records. Edges are ordinary records with a separate shared credential used over gRPC.

## API

- **OpenAPI:** [`api/openapi.yaml`](api/openapi.yaml) is the source of truth. The backend embeds and serves it at `/api/openapi.json`; the console's API reference page loads that URL.
- **Authentication:** browser sessions, namespace API keys, user API keys, and OAuth/MCP tokens. Keys carry Read, Read + Write, or Read + Write + Delete access. See [`api-keys.md`](../docs/api-keys.md).
- **Runner and edge gRPC:** defined in `api/runner/v1`, `api/edge/v1` and `api/storage/v1`. The runner protocol is documented in [`runner-grpc.md`](../docs/runner-grpc.md); the edge protocol in [`kproxy.md`](../docs/kproxy.md).
- **Internal endpoints:** `GET /internal/tls/ask` remains for the legacy Caddy edge and TLS permission checks.

Key endpoints:

| Endpoint | Auth | Purpose |
|---|---|---|
| `POST /api/services/{id}/deploy` | namespace writer | Queue a release and roll its cells |
| `GET /api/services/{id}/releases/{release}/build-log` | namespace reader | Tail of the release's build output |
| `PUT /api/services/{id}/env` | namespace writer | Replace environment variables in one new release |
| `GET /api/platform/models` | signed-in user | Public tier groups with their tiers and runtimes |
| `GET /api/namespaces/{id}/usage` | namespace reader | Limits and allocated resources |
| `GET /api/monitoring/services/{id}` | namespace reader | Grafana dashboard URL with a signed token |
| `POST /api/services/{id}/shell`, `.../exec` | namespace writer | Interactive shell or one-shot command in a cell |
| `GET /internal/tls/ask?domain=` | none | Permit a platform host or verified custom domain |

The complete contract is in the OpenAPI spec and the console's API reference.

When you add or change a route, follow [`AGENTS.md`](AGENTS.md) and [`permissions-plan.md`](../docs/permissions-plan.md): register access in `internal/platform/access.go`, add the collection policy, and update `api/openapi.yaml` with `x-access-level`. `make api-lint` validates the spec.

## Layout

| Path | Contents |
|---|---|
| `main.go` | App wiring, static console/landing serving, operator subcommands |
| `api/` | Shared types and generated gRPC bindings imported by the runner; OpenAPI spec |
| `api/runnerpb/`, `api/edge/`, `api/storage/` | Generated protocol code and helpers |
| `internal/migrations/` | Hand-written Go migrations, applied in order at startup |
| `internal/platform/` | Hooks, access control, activity, deploy orchestration, gRPC servers, scheduler, certificates, edges |
| `internal/platformkey/` | The platform root key and per-purpose derived ciphers |
| `internal/abcli/` | The full command-line client implementation |
| `internal/skills/` | Agent skill documents served to AI clients |
| `cmd/abcli/` | CLI entry point |
| `s3auth/` | SigV4 validation helpers for direct S3 |
| `deploy/` | Per-service Ansible playbook and CLI publishing helpers |
| `rc.d/` | FreeBSD service script |

## Migrations and the database

Migrations are written by hand in `internal/migrations/` and run when the server starts. Never generate them from dashboard edits. Collections are part of the code review, not live schema drift.

The database is SQLite. Back it up with Litestream, `sqlite3 .backup`, or ZFS snapshots plus `zfs send`. The platform key (`platform.key`, stored beside the data directory) encrypts stored certificate keys and namespace keys; **it is not in the database backup**. Keep an off-host copy. If the key is missing while encrypted data exists, the backend refuses to start.

## Tests

```sh
go test ./...
make api-lint        # validates api/openapi.yaml
make proto-check     # regenerates protobuf bindings and fails on drift
```

`go test ./...` includes end-to-end tests that start kproxy and a real gRPC connection when `KPROXY_TEST_BINARY` points at a built `kproxy` binary. See the kproxy README for the full command.

## Command-line client

The full `abcli` is built from this repository:

```sh
make cli             # cross-platform binaries and SHA256SUMS under dist/abcli/
go build ./cmd/abcli # or just your current platform
abcli --help
```

It authenticates with `ANGELBASE_URL` and `ANGELBASE_API_KEY` (a namespace or user API key), remembers the selected namespace, and covers services, environments, releases, deployments, domains, routes, networks, volumes, snapshots, jobs, backups, members, runtimes, tiers, actions and raw API requests. See [`abcli.md`](../docs/abcli.md) for the command map.

> The standalone JavaScript client in the `cli` repository is a separate, minimal client. Use this binary for the complete command set.

To publish CLI binaries, run `make deploy-cli` from a clean checkout and serve `dist/abcli/` from your download host. [`deploy/cli/Caddyfile`](deploy/cli/Caddyfile) is an example snippet.

## Operator commands

```sh
angelcloud-backend superuser upsert <email> <password>   # create/update an operator
angelcloud-backend serve --http 0.0.0.0:3000 --dir /var/db/angelcloud/pb
angelcloud-backend migrate                               # apply pending migrations only
angelcloud-backend namespace-zfs-key <namespace id>      # pipe a raw ZFS key to zfs(8)
angelcloud-backend service-state <service id> running|stopped
angelcloud-backend edge-configure-kproxy <edge id> \
  --caddy-storage <caddy-data-dir> --env-file <new-env-file>
```

`namespace-zfs-key` refuses to write to a terminal; pipe it into the `zfs` command that needs it. `edge-configure-kproxy` imports existing Caddy TLS assets and writes a protected environment file with the new kproxy credential.

## Deployment

Each component is deployed as an Ansible-managed per-service directory (`/data/srv/apps/<component>.service` is one convention). This repository ships [`deploy/angelcloud-backend.service/`](deploy/angelcloud-backend.service/): copy it to the host, put the binary in `bin/` and the built console in `www/console/` (optionally the user docs in `www/docs/`), then run its `ansible.yaml`.

```sh
make all
make deploy HOST=your-host.example.com APP=/srv/apps/angelcloud-backend.service
```

> The Makefile defaults describe the maintainers' development host. Always pass `HOST` and `APP` for your own deployment.

`make deploy` backs up the binary and database, installs the new binary, runs the playbook, and waits for `/api/health`. Migrations run on start. A backend restart pauses new deploys; services that are already running keep serving their last state.

For a first installation, see [`install.md`](../docs/install.md). For upgrades, backups, TLS and the platform key, see [`deploy.md`](../docs/deploy.md) and [`encryption.md`](../docs/encryption.md).

## Configuration

Platform configuration is data, not code: records in `platform_config` are scoped `global` or `runner:<id>`, validated against a per-key JSON schema, and applied live. Operators edit these records in the dashboard. Secrets such as OAuth client secrets, Cloudflare DNS tokens and GitHub App keys live there (or in the backend's protected environment), not in the repository.

Some features also read environment variables on the backend process:

| Variable | Used for |
|---|---|
| `ANGELBASE_OAUTH_ISSUER` | Public issuer URL for OAuth discovery |
| `CLOUDFLARE_API_TOKEN` | One-time migration import of an existing DNS token |

Runtime, pool and tier definitions are operator-created records. angelcloud ships with **no** runtimes, pools or tiers, so a new installation starts empty by design.

Scheduled volume exports can use a user-connected Google Drive account. Set the global `platform_config` key `storage.export.google_drive` to a JSON object with `client_id`, `client_secret` and `redirect_url`; the OAuth callback is `/app/google-drive/callback`. Changes apply without a restart. See [`volume-backups.md`](../docs/volume-backups.md).

## Contributing

- Read [`AGENTS.md`](AGENTS.md) before changing routes, collection access, or namespace activity. It is the repository's contributor contract and applies to humans and agents alike.
- Keep design docs in the `docs` repository.
- Run `go test ./...`, `make api-lint` and `make proto-check` before sending a change.
- Never commit credentials, platform keys, private keys, or production data.

## License

BSD-3-Clause. See [LICENSE](LICENSE).
