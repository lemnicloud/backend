---
name: service-create
description: Use when creating a service or changing its runtime, tier, repo, start command, port, or env vars.
---

# Create or change a service

Run Read commands with `run_abcli_read_command` and Write commands with
`run_abcli_write_command`. A command sent to the wrong tool fails and names the
right one. Pass one string per argument. When the key reaches several
namespaces, add `--namespace <slug>` to every command. Look up a command you
haven't used yet with `discover_abcli_commands`.

To change an existing service, run `service show <service>`, then skip to
step 3 or 4.

## 1. Choose the runtime

The runtime is the language or application the service runs, such as a
Node.js, Bun, Go, or Python version, or a ready-made application. **A service
can't change its runtime later**: switching means a new service. Confirm with
the user when the code doesn't make the choice obvious.

1. `runtime list` lists each runtime once with its `slug`, minimum size, and
   whether it is an `application`. Match it to the code's language and version,
   from files such as `package.json`, `go.mod`, or `pyproject.toml`, or to the
   user's request.
2. `runtime show <runtime>` shows that runtime in full. Read it before creating
   the service:

| Field | What to do |
| --- | --- |
| `required_envs` | Variables the service must have. Set them in step 4; store secret ones as secret |
| `requirements` | `private_network` means the service needs `--network <network>`. `services` names runtimes that should already run on that network, such as a database. `network list` shows the namespace's networks |
| `ondemand` | For a public web service requested on demand, pass `--ondemand --cells 1`. Pass `--cells 1` without `--ondemand` to run continuously, or `--cells 0` to scale to zero |
| `env_reference` | The runtime's own documentation of its variables |
| `models` | The tiers this runtime can use, per model, smallest first |

To see what already runs on a network:

```json
["network", "services", "<network>"]
```

`service create` fills the start command, build script, port, and compiled
binary from the runtime when you leave them out. Pass `--start`, `--build`, or
`--port` only when the code needs something else.

### Application runtimes

A runtime with `application: true` is ready-made software. It brings its own
command, so it takes no repository, no editor code, and no start command or
build script. The runtime sets its port and type. When it has a
`required_mount_path`, the application keeps its data there: attach a volume at
that path with `volume create`, so the data is on persistent storage.

## 2. Choose the tier

**Unless the user explicitly asks for a tier, use the smallest possible one:**
the first tier `runtime show <runtime>` lists. It lists only tiers that meet the
runtime's minimum, smallest first.

- Don't size up for expected traffic, a framework's reputation, or "to be
  safe". A user who wants more asks for it.
- A request like "a bigger tier", "2 GB of memory", or naming a tier counts as
  explicit: then pick the smallest tier that meets what they asked.
- Don't change an existing service's tier unless the user asks. A tier change
  redeploys the service.
- Tell the user which tier you chose and that they can change it.

## 3. Create or update it

Other runtimes use either a Git repository or the Code editor, never both.

- **Repository**: pass `--repo` and `--ref`, and `--root-dir` when the code
  isn't at the repository root. For a private repository, keep credentials out
  of the URL. Create a Git secret with `secret create`, or pick one from
  `secret list`, and pass its name as `--git-secret`.
- **Code editor**: pass `--source-filename` (one filename, no directories) and
  `--source-code`. Start from the runtime's example source when writing new
  code.

`--type` defaults to `web`, a public HTTP service. Use `worker` for background
work without a port.

```json
["service", "create", "hello", "--runtime", "node-24", "--tier", "x1", "--repo", "https://github.com/acme/hello.git", "--ref", "main"]
```

A new service starts running. Pass `--stopped` only when the user asks for it
stopped. Leave `--stay-current` as it is: it is on by default, and the service
then redeploys itself for compatible runtime upgrades.

Change an existing service with `service update <service>`, passing only the
flags that change. Its runtime can't change. Creating a service doesn't build
or run it.

## 4. Environment variables

Set the runtime's required variables and any the user asked for before the
first deploy. `env list <service>` shows them; secret values are never shown.
`env set` changes only the variables you name. Mark credentials with
`--secret <KEY>` and variables only the build needs with `--build <KEY>`.

```json
["env", "set", "<service>", "NODE_ENV=production", "API_TOKEN=...", "--secret", "API_TOKEN"]
```

`env unset <service> <KEY>` removes a variable. A change to a running service
creates a release and redeploys it on its own. Follow that deployment with
`deployment show <service> --wait`, as the `service-deploy` skill describes,
instead of starting another.

## 5. Deploy

Deploy the service and follow it with the `service-deploy` skill, loading it
only if it isn't already in this conversation. Tell the user what you chose for
them, such as the runtime and tier.

A `web` service's code must listen on the port in the `PORT` environment
variable, on `0.0.0.0`. The platform sets `PORT` from the service's port. The
runtime's example code already does this; keep it when you adapt the code.

An application runtime often needs first-time setup once that deploy succeeds,
such as setting a first administrator password. After the deploy finishes,
load the `service-operations` skill if it isn't already in this conversation,
and follow its post-creation setup. If `load_abcli_skill` lists a
`use-runtime-<name>` skill for the runtime you chose, load that skill too and
follow it for runtime-specific setup.

## Don't

- Don't delete or recreate a service, unless it runs the wrong runtime.
- Don't choose more than the smallest possible tier unless the user asks for it.
- Don't put credentials in `--repo`, `--source-code`, or non-secret variables.
- Don't print secret values back to the user.
