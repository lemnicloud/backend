---
name: service-source-edit
description: Use when viewing or editing a Code editor service's source (no Git repo).
---

# Edit a Code editor service's source

A Code editor service has one source file, named by `source_filename` in
`service show <service>`. A service with a `repo_url` is edited in its
repository instead: change the code there and deploy with the
`service-deploy` skill.

Run reads with `run_abcli_read_command` and edits with
`run_abcli_write_command`. Pass one string per argument, and put
`--namespace <slug>` at the start of the command when the key reaches several namespaces.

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
["--namespace", "<slug>", "source", "replace", "<service>", "--revision", "<revision>", "--old", "<exact current text>", "--new", "<replacement>"]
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

### Rules for the code

A `web` service's code must listen on `0.0.0.0` and the port in the `PORT`
variable, never on a hard-coded port or on `localhost`. Code that listens
anywhere else starts but never answers: the deployment succeeds and the health
check returns 502.

- Node.js: `Number(process.env.PORT)`. Go: `os.Getenv("PORT")`. Python:
  `int(os.environ["PORT"])`. Bun:
  `Bun.serve({ hostname: "0.0.0.0", port: Number(process.env.PORT) })`.
- Keep a fallback like `?? 3000` for running the code locally, but read `PORT`
  first.
- Additional ports come in `ADDITIONAL_PORT_1` to `ADDITIONAL_PORT_9`, by
  slot.
- Write files only to a volume or `/tmp`. The source directory is read-only at
  run time, and `/tmp` is cleared whenever the cell restarts, sleeps, or is
  replaced.

Keep these rules when you write new code or change how the server starts.
When you find code that breaks them, fix that first and say so: in plain
words by default, and with the exact change for a technical user.

## 3. Deploy

Saving doesn't change the running service. When the user wants the change
live, run `service deploy <service>` and follow it with the `service-deploy`
skill, loading it only if it isn't already in this conversation. If the user
only asked to edit, say the edit is saved and ask before deploying.

## Report

Say what changed and whether it is live. By default, describe it in plain
words, such as "the page now shows the date". For a technical user, name the
lines and show the changed code when it's short.
