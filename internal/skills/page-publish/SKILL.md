---
name: page-publish
description: Use when publishing a static site, such as a built frontend, docs or a landing page, or when creating, uploading to, troubleshooting or adding a custom domain to a page.
---

# Publish a static site as a page

A page serves the files of a public S3 volume as a website at
`https://<page>.<namespace slug>.<pages domain>`. There is no build or deploy:
upload files to the volume and they are live at once. Use a page for anything
that is only files: a built React, Vue or Svelte app, a docs site, a landing
page. Use a service instead when the site needs server code.

Run `page list`, `page show`, `volume list` and `region list` with
`run_abcli_read_command`; `page create`, `update`, `connect`, `disconnect`,
`volume create`, `volume update`, `secret create`, `domain add`, `check` and
`redirect` with `run_abcli_write_command`; `page delete` and `domain remove`
with `run_abcli_delete_command`. Pass one string per argument, and add
`--namespace <slug>` only when the key reaches several namespaces.

## How a page serves

- `/` serves `index.html`; `/about` serves `about`, then `about.html`, then
  `about/index.html` (redirecting to `/about/`).
- With `--spa`, a path with no file and no extension serves `index.html`, so a
  client-side router works. Turn it on for React, Vue, Svelte and similar apps.
- A missing path serves the site's own `404.html` when it has one.
- `--root /folder` serves one folder of the volume, such as `/dist` or
  `/blog`. Every path above resolves inside it. `/` (the default) serves the
  whole volume.
- HTML is always revalidated; other files are cached for 60 seconds.
- Several pages can share one volume, each with its own root.
- The volume only needs to be public S3 in the page's region. It may also be
  attached to a service, so an app can write the files a page serves.
- Everything in a public volume is readable by anyone, through the page and
  through the volume's S3 address. Never upload `.env` files, `.git/`, keys
  or anything private.

## 1. Choose a region and a volume

Pages exist only in regions with a `pages_domain`:

```json
["region", "list"]
```

Use an existing public volume in that region (`volume list` shows `s3` and
`public`; turn them on with `volume update <volume> --s3 --public`), or create
one:

```json
["volume", "create", "site", "--region", "sgp1", "--size", "1024", "--s3", "--public"]
```

1024 MB is plenty for most sites; storage is billed by what is stored.

## 2. Create the page

```json
["page", "create", "blog", "--region", "sgp1", "--volume", "site", "--spa"]
```

- The name is a DNS label of 3 to 50 lowercase letters, digits or dashes, and
  it and the region can't change later. `www`, `api`, `admin`, `app`,
  `status`, `console` and `new` are reserved.
- Leave out `--volume` to reserve the address and connect one later with
  `page connect blog --volume site`.
- Add `--root /blog` when the site lives in a folder or shares the volume.
- A refusal that static sites aren't enabled for the namespace, or that the
  page limit is reached, needs the platform operator; say so plainly.

## 3. Upload the files

Upload into the page's root in its volume. The endpoint is
`https://<namespace slug>.<s3_domain>`, with `s3_domain` from `volume show`;
in a terminal, `page show` prints the whole command:

```sh
aws s3 sync ./dist s3://site/blog --endpoint-url https://acme.s3.example.com
```

The bucket is the volume name, followed by the page's root without its leading
slash; a root of `/` syncs to `s3://site`.

Uploading needs an S3 key. Create one if the namespace has none
(`secret list` shows keys of kind `s3`):

```json
["secret", "create", "site-upload", "--kind", "s3", "--generate"]
```

The secret is shown once. Give it to the user, or use it yourself only if you
have a shell: set `AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY` and
`AWS_REGION=auto`, then run the sync from the build output directory. Add
`--delete` to remove files that are no longer in the build. Without a shell,
give the user the command and the variables to set.

Build first: upload the build output (`dist`, `build`, `out`), not the
project's source.

## 4. Check it

```json
["page", "show", "blog"]
```

`status` should be `ready`; `url` is the address. Otherwise `status_reason`
says what to fix:

| Status | Fix |
|---|---|
| `unconfigured` | `page connect <page> --volume <volume>` |
| `needs_s3`, `needs_public` | `volume update <volume> --s3 --public` |
| `volume_unavailable` | The volume isn't ready or is being deleted; wait or connect another |
| `volume_wrong_region` | Connect a volume in the page's region |
| `disabled` | `page update <page> --enabled` |
| `namespace_restricted` | The balance is below zero; the site keeps serving but ask the user to add credits |
| `needs_direct_s3` | Static sites aren't enabled for the namespace; the platform operator turns them on |

A `ready` page that answers 404 for `/` has no `index.html` in its root:
check the upload target and `--root`.

## 5. Custom domains

```json
["domain", "add", "blog", "docs.example.com", "--page"]
```

The result names the DNS record to create: a CNAME to the page's address, or,
for a root domain such as `example.com`, a flattened CNAME or ALIAS plus a TXT
record. Once the user has created it:

```json
["domain", "check", "docs.example.com"]
```

DNS can take a while to propagate; check again later rather than repeatedly.
When the domain is ready, it serves over HTTPS. To send the page's default
address there too:

```json
["domain", "redirect", "docs.example.com"]
```

`domain list blog --page` lists a page's domains. A page's address is fixed by
its name, so a page recreated with a deleted page's name can't take over that
page's CNAME-verified domains; use another name or verify with TXT
(`domain verify <hostname> --method txt`).

## Reporting

By default, report only the address, and the upload command with the key
when the user will upload. Once the user shows technical skill, also name the
volume, root and region you used. Get a yes before `page delete`, `page
disconnect` or `--delete` on a sync the user didn't ask for: they take the
site offline or remove files.
