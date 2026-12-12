# Changelog

## v0.4.1 (2026-12-12)

- **`gitlab`**: `MergeRequest.Conflicts` counts `detailed_merge_status`
  `conflict` even when `has_conflicts` is false. The list of open merge
  requests shows a merge request so after its target branch moved on
  (`merge_status` `cannot_be_merged_recheck`), until a GET of that merge
  request makes GitLab check it again. Before, a tool that went through the
  list took such a merge request for a mergeable one (atlantis-planner kept
  asking Atlantis for a plan that failed on the conflict).

## v0.4.0 (2026-12-11)

A job that checked an older commit no longer touches the approval.

- **`mrci`**: `SetApproval` and `SetApprovalOutcome` read the merge request's
  head before they write. When it is no longer the commit the job checked,
  they change nothing and report the new outcome `OutcomeStale`; `Stands`
  says whether the bot's approval is on the merge request. Before, a job of an
  older pipeline that finished late (one that was not cancelled, or one
  retried by hand) withdrew the approval the newer commit had got, or
  withdrew it and then failed to approve the old sha with 409, and the merge
  request waited for a re-run. The check costs one GET when there is
  something to write; if it fails, the call goes on as before and logs it.
- **`mrci`**: `HeadMoved(sha)` is the same check, for tools that want to leave
  their note and label alone as well.
- The check and the write are two requests, so two jobs of one merge request
  can still cross; a `resource_group` per merge request runs them one at a
  time (README, "The approval").

Callers that switch on `Outcome` should handle `stale`. `SetApproval`'s
result is still whether the bot's approval stands.

## v0.3.0 (2026-12-09)

New packages; the roadmap is done. Standard library only, as before.

- **`webhook`**: receives GitLab's webhooks. `X-Gitlab-Token` is compared in
  constant time (SHA-256 digests, every secret's), several secrets for
  rotation (`New(old, new)`) or read from a file on every request
  (`FromFile`); a receiver without a secret refuses everything. The token is
  checked before the body is read, then the size (25 MiB, `MaxBody`),
  `X-Gitlab-Event` and the JSON body; a refusal is a `*Rejected` with the
  status to answer. `Handler` serves it on `net/http`. `Hook.Parse` reads
  merge request, note, pipeline and push events; `Hook` carries
  `IdempotencyKey` and the other delivery headers.
- **`gitlabtest`**: a fake GitLab for tests on a local port, serving the
  endpoints `gitlab` and `mrci` call from memory, answering as GitLab does
  where tools trip (409 on a stale or empty sha, 401 on a second approval,
  404 when there is no approval to withdraw, 403 on another user's note,
  scoped labels, pages, commit status transitions, `detailed_merge_status`,
  approvals reset on push at once or later). `Fault` fails requests by method
  and path. `SetCIEnv` sets the CI variables of a merge request pipeline.

No changes to the existing packages.

## v0.2.0 (2026-12-04)

New packages, taken out of internal linters and bots where they had been
copied:

- **`gitlab`**: the REST API v4 client. One transport; the retries are the
  caller's (`Client.Retry`). `New` retries a GET after 1 s and 2 s and never a
  write. `FileToken` reads the token on every request. Endpoints for merge
  requests, notes, approvals and approval state, diffs, diff threads, commit
  statuses, labels, job artifacts, pipelines. Tokens are scrubbed from every
  error; `APIError` unwraps to the network error.
- **`approvals`**: the approval rules as a gate bot sees them (its CODEOWNERS
  section is the seal it gives last).
- **`cigit`**: the base commit of an MR pipeline, a worktree of it, the
  changed files.
- **`mdnote`**: markdown table rows, links to a file at a commit.

`mrci`: same API and behaviour; its requests now go through `gitlab`, and
`MergeRequest` and `Note` are `gitlab`'s types. New: `MarkerKey`.

## v0.1.1 (2026-12-04)

No change in behaviour or API. Go 1.26 or newer (was 1.23); CI runs
oldstable and stable. More `mrci` tests.

## v0.1.0 (2026-11-27)

First release. `mrci`: one note kept up to date (`KeepNote`), one label of a
scope (`SetLabel`), the bot's approval for the checked commit (`SetApproval`,
`SetApprovalOutcome`). Retries network errors, 429 and 5xx, honouring
`Retry-After`; the token never appears in errors. Standard library only.
