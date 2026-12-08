# angelcloud backend

Control plane built on PocketBase (used as a Go framework): the source of truth for namespaces, services, their cells (one jail each), releases and builds, environment variables, volumes, networks, runtimes and tiers, plus the internal API runners use. It also supplies kproxy with desired state and TLS assets over gRPC, and supports the legacy Caddy edge.

Design docs live in the `docs` repository (`architecture.md`, `collections.md`, `namespaces.md`).

## Layout

| Path | What |
|---|---|
| `main.go` | PocketBase app, migrations command, platform hooks |
| `api/` | Types of the internal API, imported by the runner |
| `internal/migrations/` | Hand-written Go migrations, applied in order when the server starts |
| `internal/platform/` | Record hooks, the config revision, runner registration, heartbeat and the watch feed |

## Run

```sh
go run . superuser upsert angelkawaii@example.com '<password>'
go run . serve --http 127.0.0.1:8090
```

The PocketBase dashboard is at `/_/`. Operators edit the platform's own collections there for now: runner pools, tier groups and tiers, runtimes, join tokens and `platform_config`. They also approve users there (`approved`): only approved users can create or change anything.

Runner gRPC listens on `127.0.0.1:7443` unless `--grpcListen` is set. An empty value turns it off. TLS is optional: provide both `--grpcCert` and `--grpcKey` to enable it; omit both for plaintext. Runners reach this process over gRPC. `GET /internal/tls/ask` stays for Caddy.

## angelbase CLI

Run `make cli` to build release binaries and checksums under `dist/abcli/`,
or `go build ./cmd/abcli` for your current platform. Use `abcli help` to
browse commands, `abcli services list --help` for command flags, and
`abcli completion --help` for shell setup.

Run `make deploy-cli` from a clean checkout to publish the latest CLI binaries
and installer independently of the backend service. Import
[`deploy/cli/Caddyfile`](deploy/cli/Caddyfile) inside the angelbase Caddy site
block once to serve `/cli/*`.

## Deploy with Ansible

On a host managed with per-service playbooks under `/data/srv/apps`, use [`deploy/angelcloud-backend.service/`](deploy/angelcloud-backend.service/ansible.yaml): copy the folder there, add the binary to `bin/` and the console build to `www/console/` (the user docs deploy to `www/docs/` beside it, where `--docsDir` finds them by default for `/llms.txt` and Markdown pages), and run its `ansible.yaml`. It installs the `angelcloud_backend` service (port 3000 on all interfaces; keep it closed to the outside in pf), with data in `data/pb/` and logs in `/data/log/angelcloud/`. A new binary restarts the service, which runs migrations. Create the operator account once by hand:

```sh
bin/angelcloud-backend superuser upsert angelkawaii@example.com '<password>' --dir data/pb
```

## Internal API

| Endpoint | Auth | Purpose |
|---|---|---|
| `GET /api/platform/info` | user | The services domain, whether users can create namespaces, and the monitoring host (`monitoring_url`) |
| `GET /api/platform/models` | user | Tier groups users can deploy to, each with its tiers, its runtimes and its runner pool's id |
| `GET /api/namespaces/{id}/latest-deployments` | user (namespace reader) | Latest deployment per service, with commit SHA; `source_only=true` excludes environment changes |
| `GET /api/namespaces/{id}/usage` | user (namespace reader) | The namespace's limits and what its services, volumes and private networks are allocated |
| `POST /api/namespaces/{id}/members` | approved namespace owner/admin | Add an existing account by exact handle. Admins cannot grant ownership |
| `POST /api/services/{id}/deploy` | user (approved namespace writer) | Deploy a service: check out `ref` (default: the service's), run its build script if any, and roll its cells |
| `GET /api/services/{id}/releases/{release}/build-log` | user (namespace reader) | The end of that release's build output, read from the namespace's VictoriaLogs tenant |
| `PUT /api/services/{id}/env` | user (approved namespace writer) | Replace a service's environment variables; makes one release and rolls its cells |
| `GET /api/monitoring/services/{id}` | authenticated namespace reader | Set up the namespace's Grafana org and return the dashboard URL with a signed JWT. See `monitoring.md` in the docs repository |
| `GET /api/monitoring/verify` | JWT in the URL or referrer forwarded by Caddy | Caddy `forward_auth` for Grafana returns 200 with `Remote-User` or 401 |
| `POST /api/services/{id}/domains` | approved namespace admin | Add a custom subdomain with a CNAME to the service hostname |
| `POST /api/services/{id}/domains/{domain}/check` | approved namespace admin | Verify DNS (30-second cooldown) |
| `PUT /api/services/{id}/domains/{domain}/verification` | approved namespace admin | Choose CNAME or TXT ownership verification |
| `PUT /api/services/{id}/domains/{domain}/redirect` | approved namespace admin | Redirect the service hostname to this verified domain, or stop redirecting |
| `PUT /api/services/{id}/domains/{domain}/certificate` | approved namespace admin | Upload a PEM certificate chain and private key for the domain |
| `DELETE /api/services/{id}/domains/{domain}/certificate` | approved namespace admin | Delete the uploaded certificate and return to automatic HTTPS |
| `DELETE /api/services/{id}/domains/{domain}` | approved namespace admin | Remove a custom-domain binding |
| `GET /internal/tls/ask?domain=` | none | Permit platform web hostnames and verified custom domains using automatic HTTPS |
| `POST /api/collections/runners/auth-with-password` | runner name + secret | PocketBase password check. gRPC `Authenticate` uses the same password |

Runners enroll, receive desired state, report status, and transfer files and shells over gRPC.

Join tokens are stored as SHA-256 hashes (`token_hash`); create one in the dashboard with the hash of a random token and give the token to the runner's admin.

## Test

```sh
go test ./...
```

The edge collection no longer has `console_upstream`. Edge processes serve applications; console/API and S3 HTTP traffic are not proxied to the backend. kproxy resolves HTTP-01 challenges using the authenticated `GetACMEChallenge` edge RPC.

The backend has no S3 HTTP handler or object relay. Direct storage is served by
kproxy and runners. The backend retains credential/policy/routing management,
private endpoint registration, encrypted certificates, accepted activity ingestion,
and the authenticated ListBuckets metadata RPC. S3 payload counters are exposed by
runners. Console file-browser streaming remains on its authenticated backend API.

## Runtime management operations

Runtime definitions can declare an absolute `rpc` executable path. The backend
exposes authorized service-operation APIs and records invoke requests in namespace
Activity; application execution runs on a capable runner as UID 1000. See
[Service operations](../docs/service-operations.md) for the JSON contract, Manage
UI, PocketBase adapter, r2 catalog and deployment order.

## Google Drive volume exports

Scheduled jobs support `volume.export`, using a user-connected Google Drive
account. Set the global `platform_config` key `storage.export.google_drive` to a JSON
object with `client_id`, `client_secret`, and `redirect_url` before enabling
connections. Changes take effect without restarting the backend. The callback is
`/app/google-drive/callback`. See
[`../docs/volume-backups.md`](../docs/volume-backups.md) for OAuth setup, provider
boundaries, retention, and recovery limits.
