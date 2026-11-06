# angelcloud backend

Control plane built on PocketBase (used as a Go framework): the source of truth for namespaces, services, their cells (one jail each), releases and builds, environment variables, volumes, networks, runtimes and tiers, plus the internal API runners use. It also drives the Caddy edge.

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

The PocketBase dashboard is at `/_/`. Operators edit the platform's own collections there for now: runner pools, tier groups and tiers, runtimes, join tokens and `platform_config`. They also verify users there (`verified`): only verified users can create or change anything.

Runner gRPC listens on `127.0.0.1:7443` unless `--grpcListen` is set. An empty value turns it off. A non-loopback address needs `--grpcCert` and `--grpcKey`. Runners reach this process over gRPC. `GET /internal/tls/ask` stays for Caddy.

## Deploy with Ansible

On a host managed with per-service playbooks under `/data/srv/apps`, use [`deploy/angelcloud-backend.service/`](deploy/angelcloud-backend.service/ansible.yaml): copy the folder there, add the binary to `bin/` and the console build to `www/console/`, and run its `ansible.yaml`. It installs the `angelcloud_backend` service (port 3000 on all interfaces; keep it closed to the outside in pf), with data in `data/pb/` and logs in `/data/log/angelcloud/`. A new binary restarts the service, which runs migrations. Create the operator account once by hand:

```sh
bin/angelcloud-backend superuser upsert angelkawaii@example.com '<password>' --dir data/pb
```

## Internal API

| Endpoint | Auth | Purpose |
|---|---|---|
| `GET /api/platform/info` | user | The services domain, whether users can create namespaces, and the monitoring host (`monitoring_url`) |
| `GET /api/platform/models` | user | Tier groups users can deploy to, each with its tiers, its runtimes and its runner pool's id |
| `GET /api/namespaces/{id}/usage` | user (namespace reader) | The namespace's limits and what its services, volumes and private networks are allocated |
| `POST /api/namespaces/{id}/members` | verified namespace owner/admin | Add an existing account by exact handle. Admins cannot grant ownership |
| `POST /api/services/{id}/deploy` | user (verified namespace writer) | Deploy a service: check out `ref` (default: the service's), run its build script if any, and roll its cells |
| `GET /api/services/{id}/releases/{release}/build-log` | user (namespace reader) | The end of that release's build output, read from the namespace's VictoriaLogs tenant |
| `PUT /api/services/{id}/env` | user (verified namespace writer) | Replace a service's environment variables; makes one release and rolls its cells |
| `POST /api/monitoring/services/{id}` | user token in the form body (`token`), namespace reader | Set up the namespace's Grafana org, copy the PocketBase token and namespace into HttpOnly cookies, and redirect to the dashboard. Reached through the monitoring host's Caddy as `POST /angelcloud/{id}`. See `monitoring.md` in the docs repository |
| `GET /api/monitoring/verify` | PocketBase token and namespace cookies | Caddy `forward_auth` for Grafana: 200 with `Remote-User`, or 401 |
| `POST /api/services/{id}/domains` | verified namespace admin | Add a custom subdomain with a CNAME to the service hostname |
| `POST /api/services/{id}/domains/{domain}/check` | verified namespace admin | Verify DNS (30-second cooldown) |
| `PUT /api/services/{id}/domains/{domain}/verification` | verified namespace admin | Choose CNAME or TXT ownership verification |
| `PUT /api/services/{id}/domains/{domain}/redirect` | verified namespace admin | Redirect the service hostname to this verified domain, or stop redirecting |
| `PUT /api/services/{id}/domains/{domain}/certificate` | verified namespace admin | Upload a PEM certificate chain and private key for the domain |
| `DELETE /api/services/{id}/domains/{domain}/certificate` | verified namespace admin | Delete the uploaded certificate and return to automatic HTTPS |
| `DELETE /api/services/{id}/domains/{domain}` | verified namespace admin | Remove a custom-domain binding |
| `GET /internal/tls/ask?domain=` | none | Permit platform web hostnames and verified custom domains using automatic HTTPS |
| `POST /internal/runners/register` | join token in body | Create a runner identity; returns its name and secret once |
| `POST /api/collections/runners/auth-with-password` | runner name + secret | PocketBase login for runners |
| `POST /internal/heartbeat` | runner | Liveness and the revision the runner has applied |
| `GET /internal/watch?since=<rev>` | runner | Long-poll: the runner's full desired state once the revision is newer than `since`, or 204 after 55s |
| `POST /internal/cells/{id}/status` | runner | Report a cell's state |
| `POST /internal/releases/{id}/status` | runner | Report a checkout's or build's progress and result, with the build log |
| `POST /internal/volumes/{id}/status` | runner | Report a volume's state and used space, or that its dataset was destroyed |
| `POST /internal/runtime-versions/{id}/status` | runner | Report a runtime version build, or that a retired version's dataset was destroyed |

Join tokens are stored as SHA-256 hashes (`token_hash`); create one in the dashboard with the hash of a random token and give the token to the runner's admin.

## Test

```sh
go test ./...
```
