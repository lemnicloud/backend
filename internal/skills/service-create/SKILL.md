---
name: service-create
description: Use when creating a service or changing its runtime, tier, Git or GitHub repository, start command, port, or env vars.
---

# Create or change a service

Run reads with `run_abcli_read_command` and changes with
`run_abcli_write_command`. Pass one string per argument, and put
`--namespace <slug>` at the start of the command when the key reaches several namespaces. Look up a new
command with `discover_abcli_commands`.

To change an existing service, run `service show <service>`, then skip to
step 3 or 5.

## Match the user

Decide how much to involve the user from how they talk, and keep that for the
rest of the conversation.

**By default, the user wants only the result,** such as a running site.

- Choose service names, the tier, volume sizes, networks, and supporting
  services such as a database yourself, from the defaults in this skill and
  the runtime's skill. Name things after what the user asked for, such as
  `blog` and `blog-db`. Don't ask about these or explain them.
- Ask only what only the user can decide, such as a site title or an admin
  email, all in one message. Keep creating what doesn't depend on the answer
  meanwhile.
- When done, say what works and how to use it: the URL, logins, and generated
  passwords (once). Don't list the services, volumes, or networks you made.

**Once the user shows technical skill, be explicit.** Signs: they name a
tier, volume, network, port, variable, branch, runtime version, or command;
give a repository and build details; or ask how something works.

- Before creating, list what you'll use: names, runtime, tier, volume size,
  network, and database, with a default for each.
- Ask before choices that cost money or are hard to change: the tier, volume
  size, runtime, database engine, and names that appear in URLs. Other
  choices can be stated and made.
- Report exact names, the tier, and the commands that matter.

## 1. Choose the runtime

The runtime is the language or application the service runs, such as a
Node.js, Go, or Python version, or a ready-made application. **The runtime
can't change after create**: switching means a new service. Confirm with the
user when the code doesn't make the choice obvious.

1. `runtime list` shows each runtime's `slug` and whether it is an
   `application`. Match it to the code's language and version, from files such
   as `package.json`, `go.mod`, or `pyproject.toml`, or to the user's request.
2. Read `runtime show <runtime>` before creating the service:

| Field | What to do |
| --- | --- |
| `required_envs` | Variables the service must have. Pass the ones without a default at create |
| `requirements` | `private_network` means pass `--network <network>`. `services` names runtimes that should already run on that network, such as a database. `network list` shows the networks and `network services <network>` what runs on one |
| `ondemand` | For a public web service requested on demand, pass `--ondemand --cells 1`. Pass `--cells 1` alone to run continuously, or `--cells 0` to scale to zero |
| `env_reference` | The runtime's documentation of its variables |
| `models` | The tiers this runtime can use, smallest first |
| `default_additional_ports` | Extra listeners and path routes a new service starts with. Leave out `--additional-port-*` to accept them; pass `--no-additional-ports` to start without them |

### Application runtimes

A runtime with `application: true` is ready-made software. It takes no
repository, no editor code, and no start command or build script. When it has
a `required_mount_path`, attach a volume after create (step 4) so its data
persists.

## 2. Choose the region and tier

A service runs in its tier's region, such as `sgp1` (Singapore), and its URL
uses that region's domain. `region list` shows the regions. With one region,
there's nothing to choose. With several:

- By default, use the first region, or the one closest to where the user says
  their visitors are. For a technical user, name the region and ask, since a
  service with a volume can't move to another region later.
- Tier names are unique only within a region: pass `--region` with `--tier`
  when several regions have that tier. `tier list --region <region>` lists one
  region's tiers.
- A network belongs to one region, and only services in that region can join
  it. Create the network in the service's region.

**Unless the user explicitly asks for a tier, use the smallest one:** the
first tier `runtime show <runtime>` lists for the region.

- Don't size up for expected traffic or "to be safe". A request like "a
  bigger tier", "2 GB of memory", or a tier name is explicit: pick the
  smallest tier that meets it.
- Don't change an existing service's tier unless asked. It redeploys the
  service.
- For a technical user, name the tier and ask before going bigger.
  Otherwise, say in a few words that it can grow later.

## 3. Create or update it

Use a GitHub repository, a Git repository, or the Code editor, never more than
one.

- **GitHub repository**: load the `github` skill and pass
  `--github-repo owner/name`, plus `--ref` and `--root-dir` when they apply.
  Don't pass `--repo` or `--git-secret`: the namespace's GitHub App connection
  supplies the credentials.
- **Git repository**: pass `--repo` and `--ref`, and `--root-dir` when the code
  isn't at the root. For a private repository, never put credentials in the
  URL: create a Git secret with `secret create`, or pick one from
  `secret list`, and pass its name as `--git-secret`.
- **Code editor**: pass `--source-filename` (one filename, no directories) and
  `--source-code`. Start from the runtime's example source for new code.

`service create` fills the start command and port from the runtime. It fills
the build script only when the runtime has an example (currently Go, which
also gets its compiled settings). For other runtimes, pass `--build`, such as
`npm install`. Pass `--start` or `--port` only when the code needs another.

Pass variables at create with `--env KEY=VALUE`, once per variable, and
`--secret KEY` for each credential. Required variables with a default are
filled in. When one has no default, create refuses before creating anything
and lists what to pass. Variables marked `immutable` lock on first save, so
pass them at create.

```json
["--namespace", "<slug>", "service", "create", "hello", "--runtime", "node-24", "--tier", "x1", "--repo", "https://github.com/acme/hello.git", "--ref", "main", "--build", "npm install", "--env", "API_TOKEN=...", "--secret", "API_TOKEN"]
```

For a GitHub repository, use the same shape with `--github-repo` instead of
`--repo` and no `--git-secret`:

```json
["--namespace", "<slug>", "service", "create", "web", "--runtime", "node-24", "--tier", "x1", "--github-repo", "acme/web", "--root-dir", "apps/web"]
```

- `--type` defaults to `web`, a public HTTP service. A service with no port
  must be `--type worker`.
- Creating doesn't build or run the service; deploy it next. Pass
  `--stopped` only when the user wants it to stay stopped after deploying.
- Stay Current is on by default: the service redeploys itself on runtime
  upgrades. Pass `--stay-current=false` only when the user opts out.
- A GitHub service also deploys on every push by default: the pushed commit is
  deployed and a GitHub check run records it. Pass `--auto-deploy=false` only
  when the user doesn't want push deploys.

Change an existing service with `service update <service>`, passing only the
flags that change. For a switch between GitHub and Git, load the `github`
skill first: it covers the source-switch guardrails.

### Rules the code must follow

Fix code that breaks these, and tell the user:

- A `web` service listens on `0.0.0.0` and the port in the `PORT` variable.
  The runtime's example code does this; keep it when you adapt the code.
- At run time the project directory is read-only. Write only to a volume or
  `/tmp`. `/tmp` is cleared whenever the cell restarts, sleeps, or is
  replaced.
- Install dependencies in the build script, not in the start command.
- A build stops after 5 minutes by default. It must not start long-running
  processes.

## 4. Volumes

`volume create <name> --service <service> --size <MB>` adds persistent
storage. `--mount` is filled in when the runtime requires a path; otherwise
pass it. A service with a volume runs one cell and is briefly unavailable
on each deploy: tell a technical user, and anyone who asks about scaling or
downtime.

## 5. Environment variables

`env list <service>` shows the variables; secret values are never shown.
`env set` changes only the variables you name. Mark credentials with
`--secret <KEY>` and build-only variables with `--build <KEY>`.

```json
["--namespace", "<slug>", "env", "set", "<service>", "NODE_ENV=production", "API_TOKEN=...", "--secret", "API_TOKEN"]
```

`env unset <service> <KEY>` removes one. A change to a running service
redeploys it; follow that with `deployment show <service> --wait`.

## 6. Deploy

Deploy and follow it with the `service-deploy` skill, loading it only if it
isn't already in this conversation. If `load_abcli_skill` lists a `use-runtime-<name>` skill for
the runtime, load it and follow it. Application runtimes often need first-time
setup: follow the `service-operations` skill after the deploy.

## Don't

- Don't delete or recreate a service, unless it runs the wrong runtime.
- Don't put credentials in `--repo`, `--source-code`, or non-secret variables.
- Don't print secret values back to the user.
