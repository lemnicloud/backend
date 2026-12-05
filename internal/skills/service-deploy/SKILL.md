---
name: service-deploy
description: Use when deploying a service or finding why a deploy failed.
---

# Deploy a service

Run reads with `run_abcli_read_command` and the deploy with
`run_abcli_write_command`. Pass one string per argument, and add
`--namespace <slug>` when the key reaches several namespaces.

## 1. Check it is meant to run

`service show <service>` shows its `desired_state`, its current release
version, its `url`, and for a running `web` service a health check. A
deployment builds the release either way, but a stopped service runs nothing:
the deployment succeeds, and its last event says "The service is stopped, so
no cells were started". When the user wants it live, start it first with
`service start <service>`.

A running On-demand service can deploy while sleeping. Its first HTTP request,
including a health check, wakes the new release. Keep the saved scale setting
when deploying.

Starting an always-on service that already has a release runs that release
right away, without a deployment: check it as in step 4. If the user asked for
new code, or the service has no release yet, deploy as below.

## 2. Deploy

```json
["service", "deploy", "<service>"]
```

Add `--ref <branch, tag, or commit>` to deploy something other than the
configured ref. abcli follows the deployment and prints its events. Through
MCP it returns after about 40 seconds with the deployment so far and a `next`
command. The deployment keeps going: run `deployment show <service> --wait` to
keep following it, as often as needed.

Changing a running service's variables or tier already starts a deployment.
Follow it with `deployment show <service> --wait` instead of starting another.

## 3. Read the outcome

A deployment moves through `pending`, `checking_out`, `building`, and
`rolling_out`, and ends `succeeded` or `failed`. Don't report success before it
ends. Read the last event before reporting: "succeeded" with "no cells were
started" means the service is stopped, not running.

## 4. Check that it answers

For a `web` service, a succeeded deployment means its cells started, not that
the app serves requests. `service show <service>` includes a `health` check of
`/`. To check another path the app serves, run
`service check <service> --path /health`. Angelbase sends one GET to the
service's URL and returns the status, the time it took, a few headers, and the
start of the body.

- A 2xx or 3xx status means the service answers. A redirect is reported, not
  followed; its target is in the `location` header.
- A 502, 503, or 504 usually means the app isn't listening on the service's
  port, or crashed after starting. Compare the start command and port in
  `service show` with the code, and say what you found.
- An `error` instead of a status means it couldn't be reached at all, or
  didn't answer within 10 seconds.
- A 4xx from the app itself, such as 404 on `/`, can be normal. Check a path
  the app is known to serve before calling it broken.

Checks are limited per service, so check once, then again only after a change.

## 5. When it fails

Also look when it stays in `checking_out` or `building` for long.

1. `release show <service> latest` shows the release's `status` and its
   `error`.
2. `release log <service>` shows the end of the build output. Add a version,
   such as `v12`, for an older release.
3. Report the cause in plain words and the fix you suggest: a missing
   variable, a wrong start command, port, or build script, a runtime that
   doesn't match the code's language or version, a build that needs more
   memory than the tier has, or a repository the platform can't reach. A
   runtime mismatch needs a new service; the others are fixed by updating this
   one, with the `service-create` skill. When the tier is too small, suggest
   the next larger tier and ask before changing it.

Don't delete or recreate the service to fix a deployment.

## 6. Report

Tell the user the outcome, the release version, and for a `web` service its
`url` and what the health check returned.

## 7. Post-creation setup

If the service uses a ready-made application runtime (`application: true` in
`runtime show <runtime>`), load the `service-operations` skill if it isn't
already in this conversation, and follow its post-creation setup before telling
the user the app is ready to use. Some applications do nothing useful until
that setup runs. `action list <service>` shows the setup steps and their order;
if it reports that the runtime has no actions, you are done. If
`load_abcli_skill` lists a `use-runtime-<name>` skill for this service's
runtime, load that skill too and follow it for runtime-specific setup.
