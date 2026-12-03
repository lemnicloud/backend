---
name: service-create
description: Create an Angelbase service, or change an existing one's settings, from a Git repository, the Code editor, or a ready-made application runtime. Covers choosing the runtime and the smallest suitable tier, repository credentials, and environment variables. Use when asked to create, set up, or launch a new service, or to change a service's tier, repository, start command, port, or environment variables. Deploy it afterwards with the service-deploy skill.
---

# Create or change a service

Run each command with `run_abcli_command`, or `run_abcli_ro_command` for reads.
Pass one string per argument. When the key reaches several namespaces, add
`--namespace <slug>` to every command. Look up any command you haven't used yet
with `discover_abcli_commands` before running it.

To change an existing service, run `services get <service>`, then skip to
step 3 or 4.

## 1. Choose the runtime

The runtime is the language or application the service runs, such as a
Node.js, Bun, Go, or Python version, or a ready-made application. **A service
can't change its runtime later**: switching means a new service. Confirm with
the user when the code doesn't make the choice obvious.

1. `platform runtimes` lists each runtime once: its `slug`, name, minimum CPU
   and memory, and the smallest tier that meets that minimum in each model.
   Match it to the code's language and version, from files such as
   `package.json`, `go.mod`, or `pyproject.toml`, or to the user's request.
2. `platform runtimes --runtime <slug> --format json` returns that runtime in
   full, with every tier it can run on. Read it before creating the service:

| Field | What to do |
| --- | --- |
| `example_entrypoint`, `example_build_script` | Start from these for `entrypoint` and `build_script`, and adapt them to the code |
| `example_source_filename`, `example_source_code`, `example_entrypoint_editor` | Starting points for a Code editor service |
| `compiled_default`, `target_binary_example` | The build produces one binary. Set `compiled` to true and `target_binary` to its path |
| `required_envs` | Variables the service must have. Set them in step 4; store secret ones as secret |
| `requirements` | `private_network` means the service needs a `network`. `services` names runtimes that should already run on that network, such as a database. `networks list` shows the namespace's networks, and `namespaces service-options --network <network>` the services already on one |
| `ondemand` | For a public web service requested on demand, set `--ondemand --cell-count 1`. Use `--ondemand=false --cell-count 1` to run continuously or `--ondemand=false --cell-count 0` to scale to zero |
| `env_reference` | The runtime's own documentation of its variables |
| `models` | The tiers this runtime can use, per model, smallest first |

Use only IDs from these results; never guess one.

### Application runtimes

A runtime with `application: true` is ready-made software. It brings its own
command, so it takes no repository, no editor code, and no entrypoint or build
script. Its port defaults to `default_port`, and the platform sets the service
`type` for you: `private` when the application keeps its port on the private
network, `web` when it has a public port, `worker` when it has none. When it
has a `required_mount_path`, the application keeps its data there: attach a
volume at that path with `volumes create`, so the data is on persistent
storage. Look up its fields with `discover_abcli_commands` first.

## 2. Choose the tier

**Unless the user explicitly asks for a tier, use the smallest possible one:**
the first tier listed for a model in the runtime's `models`. Each list holds
only tiers that meet the runtime's minimum, smallest first. The runtime and the
tier must come from the same model.

- Don't size up for expected traffic, a framework's reputation, or "to be
  safe". A user who wants more asks for it.
- A request like "a bigger tier", "2 GB of memory", or naming a tier counts as
  explicit: then pick the smallest tier that meets what they asked.
- Don't change an existing service's tier unless the user asks. A tier change
  redeploys the service.
- Tell the user which tier you chose and that they can change it.

## 3. Create or update it

Other runtimes use either a Git repository or the Code editor, never both.

- **Repository**: set `repo_url` and `ref`, and `root_dir` and `build_script`
  when the code needs them. For a private repository, take credentials out of
  the URL. Create a Git secret with `secrets create`, or pick one from
  `secrets list`, and set `git_secret` to its ID.
- **Code editor**: set `source_filename` (one filename, no directories) and
  `source_code`. Start from the runtime's example source when writing new code.

`type` is `web` for a public HTTP service, which needs `port`, or `worker` for
background work without a port. Set `entrypoint` to the start command, and
`desired_state` to `running`. If `platform info` shows `stay_current_required`,
leave `stay_current` on: the service then redeploys itself for compatible
runtime upgrades.

```json
["services", "create", "--data", "{\"name\":\"hello\",\"type\":\"web\",\"runtime\":\"<runtime id>\",\"tier\":\"<tier id>\",\"repo_url\":\"https://github.com/acme/hello.git\",\"ref\":\"main\",\"entrypoint\":\"node server.js\",\"port\":3000,\"desired_state\":\"running\"}"]
```

`services create` fills in the namespace. A new service starts in the
`desired_state` you set: use `running` unless the user asked for it stopped.
Change an existing service with
`services update <service> --data '{...}'`, sending only the fields that change.
Its runtime can't be among them. Creating a service doesn't build or run it.

## 4. Environment variables

Set the runtime's required variables and any the user asked for before the
first deploy. `services env <service>` shows them; secret values are never
returned. `services set-env` **replaces the whole list**, so send every
variable you want to keep. Omit `value` to keep an existing value, set
`"secret": true` for credentials, and `"stage": "build"` for variables the build
needs.

```json
["services", "set-env", "<service>", "--data", "{\"vars\":[{\"key\":\"NODE_ENV\",\"value\":\"production\"},{\"key\":\"DATABASE_URL\"},{\"key\":\"API_TOKEN\",\"value\":\"...\",\"secret\":true}]}"]
```

A change to a running service creates a release and redeploys it on its own.
Follow that deployment as the `service-deploy` skill describes, instead of
starting another.

## 5. Deploy

Deploy the service and follow it with the `service-deploy` skill, loading it
only if it isn't already in this conversation. Tell the user what you chose for
them, such as the runtime and tier.

A `web` service's code must listen on the port in the `PORT` environment
variable, on `0.0.0.0`. The platform sets `PORT` from the service's `port`. The
runtime's example code already does this; keep it when you adapt the code.

A runtime with `application: true` often needs post-creation setup once that
deploy succeeds, such as setting a first administrator password or creating
the first application account. After deploy finishes, load the
`service-operations` skill if it isn't already in this conversation, and
follow its post-creation setup. `operations list <service>` returns
`post_install_operations` when those steps exist. If `load_skill` lists a
`use_runtime_<name>` skill for the runtime you chose (the runtime slug,
with hyphens written as underscores),
load that skill too and follow it for runtime-specific setup.

## Don't

- Don't delete or recreate a service, unless it runs the wrong runtime.
- Don't choose more than the smallest possible tier unless the user asks for it.
- Don't put credentials in `repo_url`, `source_code`, or non-secret variables.
- Don't print secret values back to the user.
