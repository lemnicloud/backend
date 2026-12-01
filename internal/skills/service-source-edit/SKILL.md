---
name: service-source-edit
description: Read, search, and edit the source of an Angelbase Code editor service with exact replacements, then deploy the change. Use when asked to view, fix, change, or refactor the code of a service that has no Git repository, one whose source lives in the Angelbase editor.
---

# Edit a Code editor service's source

A Code editor service keeps its code in a single file on Angelbase, shown as
`source_filename` by `services get`. A service with a `repo_url` is edited in
its repository instead: change the code there and deploy, with the
`service-deploy` skill.

Run reads with `run_abcli_ro_command` and edits with `run_abcli_command`. Pass
one string per argument, and add `--namespace <slug>` when the key reaches
several namespaces.

## 1. Read before editing

Never edit code you haven't read in this session.

- `services source-read <service> --start-line 1 --limit 100 --format json`
  returns numbered lines and the current `revision`. Continue from `next_line`
  while it's present. Line numbers and text are separate fields: never copy a
  line number into an edit.
- `services source-grep <service> --pattern '<RE2 regex>' --context 2 --format json`
  finds lines by pattern, at most 25 per call. Use it to locate code in a long
  file, then read the surrounding range.
- A line marked `truncated` is an excerpt. Read a smaller range for the full
  text before using it in an edit.

`services deployed-source <service>` shows the code the running release uses.
Compare it with the saved source when the user asks why the live service
differs from the editor.

## 2. Edit with exact replacements

```json
["services", "source-replace", "<service>", "--revision", "<revision>", "--old-string", "<exact current text>", "--new-string", "<replacement>"]
```

- `old-string` must match the saved source exactly, including indentation and
  line breaks, and occur exactly once. Include enough surrounding lines to make
  it unique.
- An empty `new-string` deletes the match.
- Each successful replacement returns the changed region and a new `revision`.
  Use the new one for the next edit. Make several small replacements rather
  than one large one.
- **HTTP 409** means the source changed since you read it, perhaps edited in
  the console. Read it again, check the change still applies, and retry with the
  new revision. Never retry with the old revision or text you haven't re-read.
- "old_string was not found" or "old_string matches more than once" means it
  doesn't match exactly once. Read the region again and adjust it.
- A response with `changed: false` means the new text equals the old, and
  nothing was saved.

Check the result: read the changed range again, and look for syntax errors
before deploying.

## 3. Deploy

Saving doesn't change the running service. When the user wants the change
live, run `services deploy <service>` and follow the deployment as the
`service-deploy` skill describes. If the user only asked to edit, say the edit
is saved and ask before deploying.

## Report

Summarize what you changed, which lines, and whether it is deployed. Show the
changed code in the reply when it's short.
