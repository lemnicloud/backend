---
name: service-source-edit
description: Use when viewing or editing a Code editor service's source (no Git repo).
---

# Edit a Code editor service's source

A Code editor service keeps its code in a single file on Angelbase, shown as
`source_filename` by `service show <service>`. A service with a `repo_url` is
edited in its repository instead: change the code there and deploy, with the
`service-deploy` skill.

Run reads with `run_abcli_read_command` and edits with
`run_abcli_write_command`. Pass one string per argument, and add
`--namespace <slug>` when the key reaches several namespaces.

## 1. Read before editing

Never edit code you haven't read in this session.

- `source show <service> --start-line 1 --limit 500` returns numbered lines
  and the current `revision`. `--limit` is at most 500. Continue from
  `next_line` while it's present. Line numbers and text are separate fields:
  never copy a line number into an edit.
- `source grep <service> '<RE2 regex>' --context 2` finds lines by pattern.
  Use it to locate code in a long file, then read the surrounding range.
- `source deployed <service>` shows the source the running release was built
  from, which differs from the saved source until the next deploy.
- A line marked `truncated` is an excerpt. Read a smaller range for the full
  text before using it in an edit.

## 2. Edit with exact replacements

```json
["source", "replace", "<service>", "--revision", "<revision>", "--old", "<exact current text>", "--new", "<replacement>"]
```

- `--old` must match the saved source exactly, including indentation and line
  breaks, and occur exactly once. Include enough surrounding lines to make it
  unique.
- An empty `--new` deletes the match.
- Each successful replacement returns the changed region and a new
  `revision`. Use the new one for the next edit. Make several small
  replacements rather than one large one.
- **HTTP 409** means the source changed since you read it, perhaps edited in
  the console. Read it again, check the change still applies, and retry with
  the new revision. Never retry with the old revision or text you haven't
  re-read.
- An error that the text was not found or matches more than once means it
  doesn't match exactly once. Read the region again and adjust it.
- A response with `changed: false` means the new text equals the old, and
  nothing was saved.

Check the result: read the changed range again, and look for syntax errors
before deploying.

### The port is mandatory

A `web` service's code must listen on the port in the `PORT` environment
variable, on all interfaces (`0.0.0.0`), never on a hard-coded port or on
`localhost`. The platform sets `PORT` from the service's port, and the edge
reaches the app on that port over the cell's network. Code that listens
anywhere else starts, then never answers: the deployment succeeds and the
health check returns 502.

- Node.js: `Number(process.env.PORT)`. Go: `os.Getenv("PORT")`. Python:
  `int(os.environ["PORT"])`. Bun:
  `Bun.serve({ hostname: "0.0.0.0", port: Number(process.env.PORT) })`.
- Keep a fallback like `?? 3000` for running the code locally, but read `PORT`
  first.
- Extra ports come in `ADDITIONAL_PORT_<slot>`, 1 to 9, one for each of the
  service's additional ports, by slot.

When you write new code or rewrite how the server starts, keep this. When you
find code that ignores `PORT`, fix that first, and tell the user.

## 3. Deploy

Saving doesn't change the running service. When the user wants the change
live, run `service deploy <service>` and follow the deployment as the
`service-deploy` skill describes. Load that skill only if it isn't already in
this conversation; when it is, reuse it. If the user only asked to edit, say
the edit is saved and ask before deploying.

## Report

Summarize what you changed, which lines, and whether it is deployed. Show the
changed code in the reply when it's short.
