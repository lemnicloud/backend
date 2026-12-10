---
name: service-operations
description: Use when running service operations, including first setup of a ready-made app.
---

# Service actions

These are the Actions the console shows on a service. Ready-made applications
often need them after the first deploy before they are usable. Run
`action run` with `run_abcli_write_command`; it needs a Read + Write key. Run
the other commands here with `run_abcli_read_command`. Pass one string per
argument, and put `--namespace <slug>` at the start of the command when the
key reaches several namespaces.

If you just created or deployed the service, finish `service-deploy` first,
then come back here. The exception is a runtime whose setup must run before
the service becomes ready, such as a database on a fresh volume: start that
setup while the deploy is still rolling out. The runtime skill says when.

If `load_abcli_skill` lists a `use-runtime-<name>` skill for this service's
runtime, load it and follow it. It gives the setup order and field values for
that runtime.

Put `--namespace <slug>` first, before the subcommand. For `service exec`,
anything after `--` is the command, so the flag must come before it.

## Running commands

`service exec <service> -- <command>` runs a command in a running cell, as the
service's user, in `/srv`, with its variables, and returns stdout, stderr and
the exit code. Run it with `run_abcli_write_command`; through MCP it stops
after 35 seconds. A sleeping On-demand service wakes first.

```json
["--namespace", "<slug>", "service", "exec", "blog", "--", "wp plugin list"]
```

- One argument is passed to the shell as written, so pipes and `&&` work.
  `--stdin` gives the command input, up to 1 MB.
- Get the user's yes before a command that deletes or overwrites data, such as
  `rm`, `DROP`, `TRUNCATE` or a migration that drops tables.
- Every command is recorded in the namespace's activity log. Never put a
  password or token in a command; ask the user to run that one in the
  console's Shell tab or with `abcli service shell`.
- For an interactive session, point the user to the Shell tab or
  `abcli service shell <service>`. abcli has no restart command.

## 1. List actions

```json
["--namespace", "<slug>", "action", "list", "<service>"]
```

It shows each action, whether it can run now and why not, the setup order, and
the service's tables. `setup_order` is empty when no setup is needed. If the
runtime has no actions, it says so and you are done.

Wait until `status` is `ready` and the next action is available. If the
service is still starting, wait several seconds and list again. Use the
`reason` to explain a wait. List again before each step, since availability
changes after a step succeeds.

## 2. First-time setup

When `setup_order` is not empty, walk it in order after the first deploy, and
whenever the user still needs first-time setup:

1. List until the action is available.
2. `action show <service> <action>` shows its fields as flags, with their
   defaults, options, and current values.
3. An action of type `instructions` has nothing to run. Join the service's
   `url` (from `service show`) and the action's link path, give the address to
   the user, and mark the step done once they can open it. If the service has
   no public URL, say so and give them the path.
4. Otherwise fill the fields, run it, and wait for it to finish before moving
   on.

After setup, keep helping with other actions the user asks for.

## 3. Fill the fields

Each field is a flag named after it in kebab case, such as `--site-url` for
`site_url`. A field you leave out keeps the action's current value, then its
default. Pass only what the user chose or what has no usable default.

Ask the user only for fields only they can know, such as a title, username,
or email, all at once. Leave the rest at their defaults. For a technical
user, also list the defaults you're keeping, so they can change them.

- **Generated passwords**: leave out a required generated password, and abcli
  generates one and prints it once. Show it to the user once. Don't print it
  again or put a real password in examples.
- **Other passwords**: choose one that fits the field's rules and show it to
  the user once. A technical user may want to pick it: offer. Password values are never shown back.
- **Service**: pass a service name on the same private network. To list
  choices:

```json
["--namespace", "<slug>", "network", "services", "<network>"]
```

- **`{url}` defaults**: these use the service's URL. Pass the flag only for
  another address, such as a custom domain the user chose.
- **Yes/no fields**: plain flags, such as `--create-database` or
  `--create-database=false`.
- **Select fields**: use a value from the field's options.

## 4. Run and follow it

```json
["--namespace", "<slug>", "action", "run", "blog", "site.install", "--title", "Blog", "--username", "admin", "--email", "me@example.com"]
```

The run ends `succeeded`, `failed`, or `unknown`. Through MCP the command
waits about 40 seconds. If the run is still going, such as a long install, it
returns `finished: false` and `next`: the arguments of
`action result <service> <run> --wait`. Run `next`, again each time it returns
unfinished, until the run ends. Passwords abcli generated for the run are in
`generated` right away; show them then, since they aren't shown again. `unknown` means
the outcome isn't confirmed: check the app, through its tables or the app
itself, before retrying.

If the action is `destructive`, or has a `confirm` field, get an explicit yes
from the user first. Then pass `--yes`, and the `confirm` value it asks for.
A destructive action cannot be undone.

A conflict error means the action or a table row changed meanwhile. List
again, check that the step still applies, and run it again.
`action runs <service>` shows recent runs.

## 5. Tables

`action table <service> <table>` shows a table's rows, such as a database's
users. Pass `--cursor` with a result's `next_cursor` for the next page, or
`--row <row>` for one row. Note the row's `id` before a row action.

Run a table action with `--table <table>`, and a row action with
`--table <table> --row <row>`. Fields from the row are filled in; don't pass
them.

## Changing the runtime

`service update <service> --runtime <slug>` moves a service to another runtime,
such as Node.js 24 to Bun. The name, address, domains, variables, volumes and
history stay. The change applies on the next deploy, which builds the service
from scratch on the new runtime; until then the running cells keep the old one.
A service that is an application stays one, and an application's runtime can't
change. Runtimes that keep their data on a volume, such as workerd, can't be
changed to or from either; create a new service on one instead.

The start command and build script usually need updating for the new runtime, and
the build cache still holds the old runtime's files. Ask before changing a
runtime. When the service matters, try it on a branch first: `service branch`
copies the runtime, and the branch changes it on its own.

## Don't

- Don't run an `instructions` action.
- Don't skip the setup order after deploying a ready-made application, unless
  the user asked to defer setup or `action list` shows the step already ran.
- Don't invent action keys, tables, rows, or services. Take them from
  `action list`, `action show`, `action table`, and the network's services.
