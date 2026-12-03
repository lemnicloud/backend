---
name: service-deploy
description: Deploy an existing Angelbase service, follow the deployment until it succeeds or fails, and check that a web service answers at its URL, or find the cause of a failure in its release and build log. Use when asked to deploy, redeploy, roll out, or ship a service, to deploy saved changes, or to find out why a deployment failed. To create a service or change its settings first, use service-create.
---

# Deploy a service

Run reads with `run_abcli_ro_command` and the deploy with `run_abcli_command`.
Pass one string per argument, and add `--namespace <slug>` when the key reaches
several namespaces.

## 1. Check it is meant to run

`services get <service>` shows its `desired_state` and its current `release`. A deployment builds the release either way, but a service whose
`desired_state` is `stopped` runs nothing: the deployment succeeds, and its
last event says "The service is stopped, so no cells were started". When the
user wants it live, start it first:

```json
["services", "update", "<service>", "--desired-state", "running"]
```

A running On-demand service can deploy while sleeping. Its first HTTP request, including a probe, wakes the new release. Keep the saved scale setting when deploying.

Starting an always-on service that already has a `release` runs that release right away,
without a deployment record: check it with the probe in step 4. If the user
asked for new code, or the service has no release yet, deploy as below.

## 2. Deploy

Run `services deploy <service>`, adding `--ref <branch, tag, or commit>` to
deploy something other than the configured ref. It returns a deployment
record.

Add `--wait` to follow the deployment in the same call. It returns the
finished deployment, with `status` `succeeded` or `failed` and its `events`.
`--timeout <seconds>` sets the longest wait, 60 by default and 900 at most.
If the wait times out, the deployment keeps going: the error names it, so
follow it as in step 3.

Changing a running service's environment variables or tier already starts a
deployment. Find it with `deployments list` and follow it instead of starting
another.

## 3. Follow it

If you did not use `--wait`, or it timed out, poll `deployments get <deployment>`
until `status` is `succeeded` or `failed`.
It moves through `pending`, `checking_out`, `building`, and `rolling_out`, and its `events`
say what is happening. Wait several seconds between polls; a build can take
minutes. Don't report success from the deploy request alone. Read the last
event before reporting: "succeeded" with "no cells were started" means the
service is stopped, not running.

## 4. Check that it answers

For a `web` service, a succeeded deployment means its cells started, not that
the app serves requests. Run `services probe <service>`, adding
`--path /health` or another path the app serves. Angelbase sends one GET to the
service's URL and returns `status`, `duration_ms`, a few headers, and the start
of the body.

- A 2xx or 3xx `status` means the service answers. A redirect is reported, not
  followed; its target is in `headers.location`.
- A 502, 503, or 504 usually means the app isn't listening on the service's
  `port`, or crashed after starting. Compare the `entrypoint` and `port` with the
  code, and say what you found.
- An `error` instead of a `status` means it couldn't be reached at all, or
  didn't answer within 10 seconds.
- A 4xx from the app itself, such as 404 on `/`, can be normal. Probe a path
  the app is known to serve before calling it broken.

Probes are limited per service, so probe once, then again only after a change.

## 5. When it fails

Also look when it stays in `checking_out` or `building` for long.

1. `releases get <release>` from the deployment's `release`. Its `status` is
   `queued`, `checking_out`, `building`, `ready`, or `failed`, and `error` gives
   the cause.
2. `services build-log <service> <release>` shows the end of the build output.
3. Report the cause in plain words and the fix you suggest: a missing
   variable, a wrong entrypoint, port, or build script, a runtime that doesn't
   match the code's language or version, a build that needs more memory than
   the tier has, or a repository the platform can't reach. A runtime mismatch
   needs a new service; the others are fixed by updating this one, with the
   `service-create` skill. When the tier is too small, suggest the next larger
   tier and ask before changing it.

Don't delete or recreate the service to fix a deployment.

## 6. Report

Tell the user the outcome, the release version, and for a `web` service its
URL, the probe's `url` without the path, and what the probe returned.

## 7. Post-creation setup

If this service uses a ready-made application runtime (`application: true`
on the runtime from `platform runtimes`), load the `service-operations` skill
if it isn't already in this conversation, and follow its post-creation setup
before telling the user the app is ready to use. Some applications do
nothing useful until those operations run, such as setting the first
administrator password. `operations list <service>` returns
`post_install_operations` when the runtime has those steps; if the command
says the runtime has no management operations, you are done. If `load_skill`
lists a `use-runtime-<name>` skill for this service's runtime, load that skill too and follow it for runtime-specific setup.
