# angelcloud backend

Control plane built on PocketBase (used as a Go framework): the source of truth for namespaces, services, their cells (one jail each), releases and environment variables, plus the internal API runners use.

Design docs live in the `docs` repository (`architecture.md`, `collections.md`, `namespaces.md`).

## Layout

| Path | What |
|---|---|
| `main.go` | PocketBase app, migrations command, platform hooks |
| `api/` | Types of the internal API, imported by the runner |
| `internal/migrations/` | Hand-written Go migrations (the v0 collections) |
| `internal/platform/` | Record hooks, the config revision, runner registration, heartbeat and the watch feed |

## Run

```sh
go run . superuser upsert ops@example.com '<password>'
go run . serve --http 127.0.0.1:8090
```

The PocketBase dashboard is at `/_/`; the platform's operator collections (pools, tiers, runtimes, join tokens) are edited there for now.

## Deploy with Ansible

On a host managed with per-service playbooks under `/data/srv/apps`, use [`deploy/angelcloud-backend.service/`](deploy/angelcloud-backend.service/ansible.yaml): copy the folder there, add the binary to `bin/` and the console build to `www/console/`, and run its `ansible.yaml`. It installs the `angelcloud_backend` service (port 3000 on all interfaces; keep it closed to the outside in pf), with data in `data/pb/` and logs in `/data/log/angelcloud/`. A new binary restarts the service, which runs migrations. Create the operator account once by hand:

```sh
bin/angelcloud-backend superuser upsert you@example.com '<password>' --dir data/pb
```

## Internal API

| Endpoint | Auth | Purpose |
|---|---|---|
| `POST /api/services/{id}/deploy` | user (namespace writer) | Deploy a service: check out `ref` (default: the service's) and roll its cells |
| `PUT /api/services/{id}/env` | user (namespace writer) | Replace a service's environment variables; makes one release and rolls its cells |
| `GET /internal/tls/ask?domain=` | none | Caddy's on-demand TLS check |
| `POST /internal/runners/register` | join token in body | Create a runner identity; returns its name and secret once |
| `POST /api/collections/runners/auth-with-password` | runner name + secret | PocketBase login for runners |
| `POST /internal/heartbeat` | runner | Liveness and the revision the runner has applied |
| `GET /internal/watch?since=<rev>` | runner | Long-poll: the runner's full desired state once the revision is newer than `since`, or 204 after 55s |
| `POST /internal/cells/{id}/status` | runner | Report a cell's state |
| `POST /internal/releases/{id}/status` | runner | Report a checkout's result |
| `POST /internal/runtime-versions/{id}/status` | runner | Report a runtime version build |

Join tokens are stored as SHA-256 hashes (`token_hash`); create one in the dashboard with the hash of a random token and give the token to the runner's admin.

## Test

```sh
go test ./...
```
