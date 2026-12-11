---
name: service-deploy
description: Use when deploying a service or finding why a deploy failed.
---

# Deploy a service

Run reads with `run_abcli_read_command` and the deploy with
`run_abcli_write_command`. Pass one string per argument, and add `--namespace <slug>` only when the key reaches several
namespaces.

## 1. Check it is meant to run

`service show <service>` shows its `desired_state`, release version, `url`,
and for a running `web` service a health check. A stopped service builds but
runs nothing: the deployment succeeds and its last event says "The service is
stopped, so no cells were started". When the user wants it live, run
`service start <service>` first.

Starting an always-on service that already has a release runs that release
without a deployment: check it as in step 4. Deploy when the user wants new
code or the service has no release yet. An On-demand service that is asleep is
woken by the deployment, and the new release starts a cell. Don't change its cells.

## 2. Deploy

```json
["service", "deploy", "<service>"]
```

Add `--ref <branch, tag, or commit>` to deploy something other than the
configured ref. Through MCP the command waits about 40 seconds. If the
deployment is still going, it returns `finished: false`, the current `status`,
and `next`: the arguments of `deployment show <service> <id> --wait`. Run
`next`, again each time it returns unfinished, until the status is
`succeeded` or `failed`. The deployment keeps going meanwhile.

- A change to a running service's variables or tier already starts a
  deployment. Follow it instead of starting another.
- A service with a volume runs one cell and is briefly unavailable during each
  deploy. Before redeploying a live one, say the site is briefly down.
- Stay Current, on by default, redeploys on runtime upgrades, which explains
  a deployment nobody started. `--stay-current=false` opts out.

**Setup during the rollout.** Some runtimes, such as a database on a fresh
volume, can't finish deploying until a setup action runs. The runtime's
`use-runtime-<name>` skill says when. Then run
`service deploy <service> --detach`, start the setup action with the
`service-operations` skill while the deploy rolls out, and follow the deploy
with `deployment show <service> --wait`.

### GitHub pushes

When a GitHub service has automatic deploys on (the default), a push to the
branch it follows, or of the tag it follows, deploys the pushed commit and
creates a GitHub check run without `service deploy`. A same-named tag or branch
of the other kind doesn't deploy it.
Follow it with `deployment list <service>` and `deployment show <service>`.
A failed check is a failed deployment, so use the release-log steps below.
A GitHub **Re-run** starts a deployment for that commit even when automatic
deploys are off. `service deploy` stays the manual path, such as after a
settings change or for a ref that hasn't been pushed.

## 3. Read the outcome

A deployment moves through `pending`, `checking_out`, `building`, and
`rolling_out`, and ends `succeeded` or `failed`. Don't report success before it
ends. "succeeded" with "no cells were started" means the service is stopped.

## 4. Check that it answers

For a `web` service, success means the service started, not that the app
answers. `service show <service>` checks `/`. To check another path, run
`service check <service> --path /health`. It returns the status, the time, a
few headers, and the start of the body. Check once, then again only after a
change.

- 2xx or 3xx: it answers. A redirect isn't followed; see `location`.
- 502, 503, or 504: the app isn't listening on `0.0.0.0` and the `PORT`
  variable, or crashed after starting. Compare the start command and port in
  `service show` with the code.
- `error` instead of a status: unreachable, or no answer within 10 seconds.
- A 4xx, such as 404 on `/`, can be normal. Try a path the app serves.

## 5. When it fails or stays in `checking_out` or `building` for long

1. `release show <service> latest` shows the release's `status` and `error`.
2. `release log <service>` shows the end of the build output. Add a version,
   such as `v12`, for an older release.
3. Report the cause and the fix: in plain words by default, with the
   failing log lines for a technical user. Fix what's yours to fix, such as
   a build script or start command, then say what you changed. Common causes:
   - A missing variable, a wrong start command, port, or build script, or
     dependencies installed at start instead of in the build script.
   - A build over its 5-minute default limit, or one that starts a
     long-running process.
   - The app writes to the project directory, which is read-only at run time.
     Write to a volume or `/tmp` instead.
   - A service with no port that isn't `--type worker`.
   - A private repository without a Git secret: create one with
     `secret create`, pass it as `--git-secret`, never credentials in the URL.
   - A build that needs more memory than the tier has. Suggest the next tier
     and ask before changing it.
   - A runtime that doesn't match the code. It can't change after create, so
     this needs a new service. Fix the others with `service update <service>`
     and the `service-create` skill.

Don't delete or recreate the service to fix a deployment.

## 6. Report

By default, say whether it works and give the `url`. For a technical user,
add the release version, the commit, and what the health check returned.

## 7. First-time setup

For a ready-made application (`application: true` in `runtime show <runtime>`),
follow the `service-operations` skill's first-time setup before saying the app
is ready. If `load_abcli_skill` lists a `use-runtime-<name>` skill for the
runtime, load and follow it too. Load each skill only once per conversation.
