# Backend contributor instructions

This repository is angelcloud's control plane. Design documents belong in the
sibling `docs` repository. Run backend Git and Go commands from this directory.

## Namespace activity

Read [Namespace activity](../docs/namespace-activity.md) before adding or
changing a namespace API, including PocketBase record API mutations, custom
routes, incoming webhooks, and S3 operations, or the automatic runtime upgrade and
scheduled-action dispatch paths.

Activity infrastructure is implemented in `internal/platform/activity.go` and
`activity_requests.go`. Register custom mutation actions in the request registry,
keep record mutation fields in the explicit safe-field lists, and use
`writeActivity` for explicit backend automation. Activity coverage is part of
completing every new mutation API and in-scope automation handler. Update the
coverage documentation and tests in the same change.

- Classify the operation by behavior. A POST can be read-only; an upload part can
  be one step of a larger operation. Document explicit exclusions rather than
  silently omitting coverage.
- Use the shared activity writer and registered action/detail builders. Emit one
  event per logical API operation, not per internal save or cascading change.
  Update the operation registry and coverage tests in the same change.
- Derive the namespace from authorized resources and record the actual user,
  operator, webhook, S3 credential, system component, or schedule. Do not trust a caller-supplied namespace or
  actor, or use process-global request identity.
- Store only allowlisted metadata. Never log raw bodies, headers, query strings,
  environment values, credentials, tokens, redeem codes, private keys, source
  code, or file contents. Capture safe names before deleting resources.
- Database mutations and their success events must commit together. External or
  streamed writes follow the plan's API-boundary recording rules; preserve
  streaming and do not imply external work can be rolled back with the database.
- Record asynchronous work as requested/accepted. Do not add runner changes,
  protocol fields, reconciliation events, or completion tracking to satisfy
  activity requirements. Automatic runtime upgrades and scheduled dispatch/retention
  requests are explicit backend-only sources; other background saves stay excluded.
  Use system/schedule actors and durable operation keys, suppress scanner/retry
  duplicates, and never log execution completion from polling.
- Record failed requests only after namespace authority is established, using
  sanitized errors. Do not expose unauthenticated or cross-namespace probes.
- Test attribution, namespace isolation, redaction, duplicate suppression, and
  the correct outcome. For transactional changes, test rollback behavior. For
  read-only or excluded operations, verify that no activity event is produced.

When changing an existing API or in-scope automation handler, review its activity semantics too: new mutable
fields, new credentials, bulk operations, or a switch to asynchronous execution
can require changes to its event builder and tests.
