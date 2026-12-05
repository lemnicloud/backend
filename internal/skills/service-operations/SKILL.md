---
name: service-operations
description: Use when running service operations, including first setup of a ready-made app.
---

# Service actions

These are the same Actions the console shows on a service. Ready-made
applications often need them after the first deploy, before the app is usable.
Run `action run` with `run_abcli_write_command`; it needs a Read + Write key.
The other commands here only read: run them with `run_abcli_read_command`.
Pass one string per argument, and add `--namespace <slug>` when the key
reaches several namespaces.

If you just created or deployed the service, finish `service-deploy` first so
the current release is running, then come back here.

If `load_abcli_skill` lists a `use-runtime-<name>` skill for this service's
runtime, load it and follow it for runtime-specific setup and actions. That
skill is the place for first-setup sequences and field values that apply only
to one runtime.

## 1. List actions

```json
["action", "list", "<service>"]
```

It shows each action, whether it can run now and why not, its place in the
setup order, and the service's action tables. `setup_order` is the first-setup
sequence; it is empty when the runtime needs no setup. If the runtime has no
actions, the command says so and you are done.

Wait until `status` is `ready` and the next action is available. If the
service is still starting, wait several seconds and list again. Use the
`reason` to explain a wait. List again before each later step; availability
can change after a setup step succeeds.

## 2. Post-creation setup

When `setup_order` is not empty, walk it in order after the first deploy, and
whenever the user still needs first-time setup:

1. List until that action is available.
2. `action show <service> <action>` shows its fields as flags, their defaults
   and options, and current values when the action has them.
3. An action of type `instructions` has nothing to run. Build the address from
   the service's `url` (from `service show`) and the action's link path, show
   it to the user, and mark the step done once they can open it. If the
   service has no public URL, say so and give them the path.
4. Otherwise fill the fields (see below), run it, and wait for it to finish
   before moving on.

Follow any loaded `use-runtime-<name>` skill for the order of those steps and
for values specific to the runtime. After first setup, keep helping with other
actions the user asked for.

## 3. Fill the fields

Each field is a flag named after it in kebab case, such as `--site-url` for
`site_url`.

- **Generated passwords**: leave out a required `password_random` field and
  abcli generates one and prints it once. Show it to the user once. Don't print
  it again later or put a real password in examples.
- **Other passwords**: ask the user, or choose one that fits the field's rules
  and show it to the user once. Password values are never shown back.
- **Service**: pass a service name. abcli sends that service's private
  endpoint, so it must be on the same private network. To list choices:

```json
["network", "services", "<network>"]
```

- **Defaults with `{url}`**: abcli fills them from the service's URL. Pass the
  flag yourself only to use another address, such as a custom domain the user
  chose.
- **Select and boolean fields**: use a value from the field's options, or its
  default.
- **No fields**: run it with no field flags.

## 4. Run and follow it

```json
["action", "run", "blog", "site.install", "--title", "Blog", "--username", "admin", "--email", "me@example.com"]
```

abcli follows the run until it ends `succeeded`, `failed`, or `unknown`.
Through MCP it returns after about 40 seconds with the run so far and a `next`
command. Run `action result <service> <run> --wait` to keep following it.
`unknown` means the outcome could not be confirmed: check the app, through its
tables or the application itself, before retrying, and don't assume it failed
or succeeded.

If the action is `destructive`, or has a `confirm` field, get an explicit yes
from the user first. Then pass `--yes`, and the `confirm` value it asks for.
A destructive action cannot be undone.

A conflict error means the action or a table row changed meanwhile. List
again, check that the step still applies, and run it again.
`action runs <service>` shows recent runs.

## 5. Tables

`action table <service> <table>` shows a table's rows, such as a database's
users. Pass `--cursor` with the `next_cursor` of a result for the next page,
or `--row <row>` for one row. Note each row's `id` before a row action.

Run a table's own action with `--table <table>`, and a row action with
`--table <table> --row <row>` as well. Don't pass the fields the row already
supplies; the platform fills them from the row.

## Don't

- Don't run an `instructions` action.
- Don't skip the setup order after deploying a ready-made application, unless
  the user asked to defer setup or `action list` shows the step is unavailable
  because it already ran.
- Don't invent action keys, tables, rows, or services. Take them from
  `action list`, `action show`, `action table`, and the network's services.
