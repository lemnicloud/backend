---
name: github
description: Use when creating or switching a service to a GitHub repository, or checking the namespace's GitHub connection, repositories, branches, or tags.
---

# Use GitHub as a service's source

GitHub connections belong to the namespace. A namespace key with Read + Write
access can list repositories and create a service from them; connecting or
installing the App needs a signed-in user in **Settings → Integrations**.

Run reads with `run_abcli_read_command` and changes with
`run_abcli_write_command`. `github repositories` and `github refs` are
read-only but need the write tool because their routes require Read + Write
access; `github connections` uses the read tool. Pass one string per argument,
and add `--namespace <slug>` only when the key reaches several
namespaces. Loading
this skill does not replace the `service-create` skill: load that too for
runtime, tier, region, volume, variable and deploy choices.

## 1. Check the connection

```json
["github", "connections"]
```

If `available` is false, GitHub isn't configured on this platform. Stop and tell
the user the operator must finish the GitHub App setup.

If no connection is live, ask the user to connect the account in **Settings →
Integrations** and install the App on the account or organization that owns the
repository. Then try again. Never ask for a token, never use `--git-secret` for
GitHub, and never put credentials in a repository URL.

## 2. Choose the repository and ref

```json
["github", "repositories"]
```

Pick a repository by `full_name`. It lists repositories across the namespace's
live connections. When the user gives a full URL such as
`https://github.com/acme/web`, use `acme/web`.

When the user names a branch or tag, or the repository may have several
choices, list its refs:

```json
["github", "refs", "acme/web"]
```

The result includes `default_branch`, `branches` and `tags`. Omit `--ref` to
follow the default branch; use `--ref` for a specific branch, tag, or commit.

If no connections are live, this fails or returns nothing. Go back to step 1.
If a repository isn't listed, the App can't read it: ask the user to add it to
the installation in GitHub, then run `github repositories` again.

Listing repositories and refs needs Read + Write access. A read-only key can
still run `github connections`.

## 3. Create the service

Use `service create` and the `service-create` skill for every non-GitHub
choice:

```json
["service", "create", "web", "--runtime", "node-24", "--tier", "x1", "--github-repo", "acme/web"]
```

Add `--root-dir` for a monorepo, such as `--root-dir apps/web`. Add `--ref` when
the user chose a branch or tag. Do not pass `--repo` or `--git-secret`: the App
connection supplies the credentials, and the backend fills `git_repo` and
`git_default_branch`.

For a public repository, the same code can also be deployed through the Git
source. Use GitHub when the user asked for GitHub, the App already reads the
repository, or push deploys are wanted.

## 4. Switch an existing service

Run `service show <service>` first to see its current provider, repository, ref
and `auto_deploy`. Then:

- Git → GitHub: `service update <service> --github-repo acme/web`
- GitHub → Git: `service update <service> --repo https://git.example.com/acme/web.git`

Ask before switching. The new source resets the checkout and build cache and
applies on the next deploy; running cells keep the current release until then.
If the service is a branch, has branches, or has an active deploy, the backend
refuses the switch. Report that instead of retrying; delete the branches or wait
for the deploy first. If the current `ref` doesn't exist in the new repository,
pass a branch or tag from `github refs`, or pass `--ref ""` to follow the new
repository's default branch.

A GitHub service needs no `--git-secret`. Switching to Git with a private
repository needs one; see `service-create`.

## 5. Automatic deploys and check runs

Automatic deploys are on by default for a GitHub service. A push to the branch
the service follows (the default branch when it has no ref), or of the tag it
follows, deploys the pushed commit and creates a GitHub check run without a
manual `service deploy`. A branch and a tag with the same name are different
refs: a tag push never deploys a service that follows that branch, nor a branch
push a service that follows that tag. To turn automatic deploys off:

```json
["service", "update", "<service>", "--auto-deploy=false"]
```

`--auto-deploy` is only for GitHub services. A GitHub **Re-run** starts a
deployment for that commit even when automatic deploys are off.

When a push or re-run starts a deployment, follow it with
`deployment list <service>` and `deployment show <service>`. A failed check is a
failed deployment: use the `service-deploy` skill to read the release log and
report the cause. The check run in GitHub shows the same outcome.

## 6. Branches

A GitHub service can have branches. `service branch` copies the provider,
installation, repository and automatic-deploy setting; the branch needs no
repository flags. A branch keeps its parent's source and can't switch; a parent
with branches keeps its source until they are deleted.

## Don't

- Don't invent a repository name, installation ID or repository ID. Take them
  from `github repositories`.
- Don't switch a service, or turn automatic deploys off, unless the user asked.
- Don't use the Git source for a private repository the App can already read,
  unless the user chose Git.
- Don't print tokens, or ask the user to paste one.
