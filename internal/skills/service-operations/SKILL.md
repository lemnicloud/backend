---
name: service-operations
description: Run a service's management operations, including post-creation setup after deploying a ready-made application such as PostgreSQL, MariaDB, WordPress, PocketBase, or Pocket ID. Covers listing operations, inspecting availability, reading forms and tables, invoking actions, generating one-time passwords, and following a run to completion. Use when asked to set up a newly created application, set a database administrator password, create a database user, install or configure WordPress, create a PocketBase administrator, open Pocket ID setup, manage users or databases from Actions, or run any service operation.
---

# Service operations

These are the same Actions the console shows on a service. Ready-made
applications often need them after the first deploy, before the app is
usable. Run every command with `run_abcli_command` (they all need Read +
Write). Pass one string per argument, and add `--namespace <slug>` when the
key reaches several namespaces. Look up any command you haven't used yet with
`discover_abcli_commands`.

If you just created or deployed the service, finish `service-deploy` first so
the current release is running, then come back here.

## 1. List operations

```json
["operations", "list", "<service>"]
```

The response has `descriptor`, `descriptor_hash`, `runtime_version`, and
`post_install_operations`. Save the hash and runtime version; invoke and
table reads need both. If this runtime has no management operations, the
command returns an error and you are done.

`post_install_operations` is the first-setup sequence, in order. It is
empty when the runtime has no post-creation steps. Those operations also
remain in `descriptor.operations` for later use. Skip hidden operations
unless you are invoking a table action with a row or header context.

## 2. Inspect availability

```json
["operations", "inspect", "<service>"]
```

Wait until `status` is `ready` and the next operation's `operations.<key>.available`
is true. If the service is still `starting`, wait several seconds and inspect
again. Use `operations.<key>.reason` (or the table's reason) to explain a
wait. Inspect again before each later step; availability can change after a
successful setup operation.

## 3. Post-creation setup

When `post_install_operations` is not empty, walk it in order after the
first deploy (and whenever the user still needs first-time setup):

1. Inspect until that operation is available.
2. If the operation has `read: true`, load current values with
   `operations read <service> <operation>`.
3. If `type` is `message`, do not invoke it. Build
   `https://<public host><link.path>` from the service's public URL and the
   link path, show it to the user, and mark the step done once they can open
   it. If the service has no public URL, say so and leave the path for them.
4. Otherwise collect field values (see below) and invoke it, then poll the
   run before moving on.

Typical sequences:

- PostgreSQL and MariaDB: `admin.password` sets the administrator password.
  User and database tables become available after that.
- WordPress: `site.configure` chooses the MariaDB service and credentials,
  then `site.install` creates the site and first administrator, then
  `dashboard.open` is a link to `/wp-admin/`.
- PocketBase: `superuser.create` creates the first administrator. An existing
  email is rejected; its password is not changed.
- Pocket ID: `setup.open` is a message with a link to `/setup`. The user
  finishes setup in the application.

After first-setup, keep helping with other Actions the user asked for, such
as creating a database user.

## 4. Read a form or table

```json
["operations", "read", "<service>", "<operation>"]
```

Only works for a visible operation with `read: true`. Password values are
never returned; `fields.<name>.is_set` only says whether a secret exists.

```json
["operations", "read-table", "<service>", "<table>", "--data", "{\"runtime_version\":\"<runtime_version>\",\"descriptor_hash\":\"<descriptor_hash>\",\"query\":{\"limit\":50}}"]
```

Use `next_cursor` as `query.cursor` for the next page. To load one row, send
`query.row_key` alone. Note each row's `id`, `revision`, and `actions` before
a row action.

## 5. Fill values

- **`password` and `password_random`**: generate a password that fits
  `password_charset` and `random_length` (or the length bounds). Show it to
  the user once, then send it in `values`. Do not expect to read it back, and
  do not print it again later or put a real password in examples.
- **`service`**: list choices with
  `namespaces service-options --network <network>`. The service's `network`
  is on `services get`. Send the choice's `endpoint`, a private `host:port`
  such as `mariadb.default.internal:3306`, not a service ID. If the API
  later says the choice is no longer valid, list options again and pick a
  current endpoint on the same private network.
- **`{url}`**: if a text, textarea, or url default or saved value contains
  `{url}`, replace it with the service's public HTTPS origin (no trailing
  slash), such as `https://blog.example.com`. The API rejects an unresolved
  `{url}`.
- **Select and boolean fields**: use a value from `options`, or the
  documented default. WordPress `user.create` needs a `role`.
- **No fields**: an operation can have empty `fields` and only a submit
  label, such as WordPress `database.upgrade`. Invoke it with `values: {}`.

## 6. Invoke and follow the run

```json
["operations", "invoke", "<service>", "<operation>", "--data", "{\"runtime_version\":\"<runtime_version>\",\"descriptor_hash\":\"<descriptor_hash>\",\"values\":{}}"]
```

Add `--request-key <key>` to retry the same attempt. If you omit it, the CLI
generates one and the returned run includes `request_key`. Reuse a key only
with the same operation and table context; a new attempt needs a new key.

For a hidden table action, add `context`. Header actions (table `actions`)
send `table` and `action`. Row actions also need `row_key` and `row_revision`
from the row. Do not send bound fields (the table's `bind` map) in `values`;
the API fills them from the row.

If the operation is `destructive`, or has a `confirm` field, get an explicit
yes from the user first, then send any required `confirm` value. Deleting a
database or user cannot be undone.

The invoke response is HTTP 202 with a run. Poll until `status` is
`succeeded`, `failed`, or `unknown`:

```json
["operation-runs", "get", "<service>", "<run>"]
```

Wait several seconds between polls. `queued` and `running` are still in
progress. Read `events` for progress and the result message. `unknown` means
the outcome could not be confirmed; inspect the app (tables or the
application itself) before retrying, and do not assume it failed or
succeeded. A 409 on invoke means the descriptor or a table row changed, or
the `request_key` was reused with a different operation or context. Run
`operations list` again and start that step over with a new key.

`operation-runs list <service>` shows recent runs if you need to find an ID.

## Don't

- Don't invoke a `message` operation.
- Don't use `run_abcli_ro_command` for these commands.
- Don't skip `post_install_operations` after deploying a ready-made
  application, unless the user asked to defer setup or inspect already shows
  that step is complete (for example, WordPress `site.install` is unavailable
  because the site is already installed).
- Don't invent operation keys, hashes, or endpoints. Take them from list,
  inspect, table reads, and `namespaces service-options`.
