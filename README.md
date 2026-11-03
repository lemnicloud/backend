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
go run . superuser upsert ops@example.com '<password>'
go run . serve --http 127.0.0.1:8090
```

The PocketBase dashboard is at `/_/`. Operators edit the platform's own collections there for now: runner pools, tier groups and tiers, runtimes, join tokens and `platform_config`. They also verify users there (`verified`): only verified users can create or change anything.

## Deploy with Ansible

On a host managed with per-service playbooks under `/data/srv/apps`, use [`deploy/angelcloud-backend.service/`](deploy/angelcloud-backend.service/ansible.yaml): copy the folder there, add the binary to `bin/` and the console build to `www/console/`, and run its `ansible.yaml`. It installs the `angelcloud_backend` service (port 3000 on all interfaces; keep it closed to the outside in pf), with data in `data/pb/` and logs in `/data/log/angelcloud/`. A new binary restarts the service, which runs migrations. Create the operator account once by hand:

```sh
bin/angelcloud-backend superuser upsert you@example.com '<password>' --dir data/pb
```

## Internal API

| Endpoint | Auth | Purpose |
|---|---|---|
| `GET /api/platform/info` | user | The services domain, whether users can create namespaces, the monitoring host (`monitoring_url`), and whether service logs are configured (`logs_available`) |
| `GET /api/platform/models` | user | Tier groups users can deploy to, each with its tiers, its runtimes and its runner pool's id |
| `GET /api/namespaces/{id}/usage` | user (namespace reader) | The namespace's limits and what its services, volumes and private networks are allocated |
| `GET /api/services/{id}/logs?range=15m&q=&limit=500` | user (namespace reader) | Read normalized service logs from VictoriaLogs; ranges are `15m`, `1h`, `6h` or `24h` |
| `GET /api/services/{id}/logs/tail?q=` | user (namespace reader) | Stream live service logs from VictoriaLogs as server-sent events |
| `POST /api/services/{id}/deploy` | user (verified namespace writer) | Deploy a service: check out `ref` (default: the service's), run its build script if any, and roll its cells |
| `PUT /api/services/{id}/env` | user (verified namespace writer) | Replace a service's environment variables; makes one release and rolls its cells |
| `POST /api/monitoring/services/{id}` | user token in the form body (`token`), namespace reader | Set up the namespace's Grafana org, start a monitoring session (cookie `angelcloud_grafana_session`) and redirect to the dashboard. Reached through the monitoring host's Caddy as `POST /angelcloud/{id}`. See `monitoring.md` in the docs repository |
| `GET /api/monitoring/verify` | monitoring session cookie | Caddy `forward_auth` for Grafana: 200 with `Remote-User`, or 401 |
| `GET /internal/tls/ask?domain=` | none | Caddy's on-demand TLS check |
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
