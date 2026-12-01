---
name: service-deploy
description: Create or update an Angelbase service and deploy it, from a Git repository, the Code editor, or a ready-made application runtime, then follow the deployment until it runs or fails. Covers choosing the runtime and tier, environment variables, and build failures. Use when asked to deploy, redeploy, ship, launch, or roll out a service, or to change a service's environment variables.
---

# Deploy a service

Run each command with `run_abcli_command`, or `run_abcli_ro_command` for reads.
Pass one string per argument. When the key reaches several namespaces, add
`--namespace <slug>` to every command. Look up any command you haven't used yet
with `discover_abcli_commands` before running it.

## 1. Find the service

For an existing service, run `services list`, then `services get <service>`.
Note its `type`, `runtime`, `tier`, `repo_url` or `source_filename`, `ref`, and
`desired_state`, then skip to step 4 or 5. For a new service, continue.

## 2. Choose the runtime

The runtime is the language or application the service runs, such as a
Node.js, Bun, Go, or Python version, or a ready-made application. **A service
can't change its runtime later**: switching means a new service. Choose
carefully, and confirm with the user when the code doesn't make it obvious.

`platform models` lists the models. Each model has tiers, and the runtimes that
run on those tiers. Pick the runtime and the tier **from the same model**,
because a runtime is only available on its model's tiers. Use only IDs from
these results; never guess one. `namespaces service-options` lists what the
namespace can use, including networks and Git secrets.

Match the runtime to the code: its language and version, from files such as
`package.json`, `go.mod`, `pyproject.toml`, or the user's request. Then read
what the runtime says:

| Field | What to do |
| --- | --- |
| `example_entrypoint`, `example_build_script` | Start from these for `entrypoint` and `build_script`, and adapt them to the code |
| `example_source_filename`, `example_source_code`, `example_entrypoint_editor` | Starting points for a Code editor service |
| `compiled_default`, `target_binary_example` | The build produces one binary. Set `compiled` to true and `target_binary` to its path |
| `required_envs` | Variables the service must have. Set them in step 4; store secret ones as secret |
| `min_cpu`, `min_memory_mb` | Choose a tier with at least this much CPU and memory |
| `requirements` | `private_network` means the service needs a `network`. `services` names runtimes that should already run on that network, such as a database |
| `env_reference` | The runtime's own documentation of its variables |

### Choose the tier

**Unless the user explicitly asks for a tier, use the smallest possible one.**
Among the tiers in the runtime's model, that is the one with the least CPU and
memory, and so the lowest `credits_per_hour`, that still meets the runtime's
`min_cpu` and `min_memory_mb`.

- Don't size up for expected traffic, a framework's reputation, or "to be
  safe". A user who wants more asks for it.
- A request like "a bigger tier", "2 GB of memory", or naming a tier counts as
  explicit: then pick the smallest tier that meets what they asked.
- Don't change an existing service's tier unless the user asks. A tier change
  redeploys the service.
- Tell the user which tier you chose and that they can change it.

### Application runtimes

A runtime with `application: true` is ready-made software. It brings its own
command, so it takes no repository, no editor code, and no entrypoint or build
script. Its port defaults to `default_port`, and the platform sets the service
`type` for you: `private` when the application keeps its port on the private
network, `web` when it has a public port, `worker` when it has none. When it
has a `required_mount_path`, the application keeps its data there: attach a
volume at that path with `volumes create`, so the data is on persistent
storage. Look up its fields with `discover_abcli_commands` first.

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

`services create` fills in the namespace. Change an existing service with
`services update <service> --data '{...}'`, sending only the fields that change.
Its runtime can't be among them.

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
Don't also run `services deploy` for it.

## 5. Deploy and follow it

Run `services deploy <service>`, adding `--ref <branch, tag, or commit>` to
deploy something other than the configured ref. It returns a deployment
record. Poll `deployments get <deployment>` until `status` is `succeeded` or
`failed`. It moves through `pending`, `checking_out`, and `rolling_out`, and its
`events` say what is happening. Wait several seconds between polls; a build can
take minutes.

When it fails, or seems stuck in `checking_out`:

1. `releases get <release>` from the deployment's `release`. Its `status` is
   `queued`, `checking_out`, `building`, `ready`, or `failed`, and `error` gives
   the cause.
2. `services build-log <service> <release>` shows the end of the build output.
3. Report the cause in plain words and the fix you suggest: a missing
   variable, a wrong entrypoint, port, or build script, a runtime that doesn't
   match the code's language or version, a build that needs more memory than
   the tier has, or a repository the platform can't reach. A runtime mismatch
   needs a new service; the others are fixed by updating this one. When the
   tier is too small, suggest the next larger tier and ask before changing it.

## 6. Report

A `web` service is served at `https://<name>.<namespace slug>.<services
domain>`. `platform info` gives `services_domain`, and `namespaces get` the slug.
Tell the user the URL, the release version, and what you chose for them, such
as the runtime and tier.

## Don't

- Don't delete or recreate a service to fix a deployment, unless it runs the
  wrong runtime. Update it and deploy again.
- Don't choose more than the smallest possible tier unless the user asks for it.
- Don't put credentials in `repo_url`, `source_code`, or non-secret variables.
- Don't print secret values back to the user.
