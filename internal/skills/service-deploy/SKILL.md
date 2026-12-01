---
name: service-deploy
description: Deploy an existing Angelbase service and follow the deployment until it succeeds or fails, then find the cause of a failure in its release and build log. Use when asked to deploy, redeploy, roll out, or ship a service, to deploy saved changes, or to find out why a deployment failed. To create a service or change its settings first, use service-create.
---

# Deploy a service

Run reads with `run_abcli_ro_command` and the deploy with `run_abcli_command`.
Pass one string per argument, and add `--namespace <slug>` when the key reaches
several namespaces.

## 1. Deploy

Run `services deploy <service>`, adding `--ref <branch, tag, or commit>` to
deploy something other than the configured ref. It returns a deployment
record.

Changing a running service's environment variables or tier already starts a
deployment. Find it with `deployments list` and follow it instead of starting
another.

## 2. Follow it

Poll `deployments get <deployment>` until `status` is `succeeded` or `failed`.
It moves through `pending`, `checking_out`, and `rolling_out`, and its `events`
say what is happening. Wait several seconds between polls; a build can take
minutes. Don't report success from the deploy request alone.

## 3. When it fails

Also look when it stays in `checking_out` for long.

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

## 4. Report

A `web` service is served at `https://<name>.<namespace slug>.<services
domain>`. `platform info` gives `services_domain`, and `namespaces get` the slug.
Tell the user the outcome, the URL, and the release version.
