# glkit

[![test](https://github.com/gecube/glkit/actions/workflows/test.yml/badge.svg)](https://github.com/gecube/glkit/actions/workflows/test.yml)
[![Go Reference](https://pkg.go.dev/badge/github.com/gecube/glkit.svg)](https://pkg.go.dev/github.com/gecube/glkit)

Go building blocks for linters and bots that review GitLab merge requests.
Standard library only, no GitLab SDK.

A linter that runs in a merge request pipeline, or a bot that reviews merge
requests, usually ends up writing the same glue: post its verdict as a note without flooding the MR, mark the MR
with a label people can filter by, approve when the check passes and take the
approval back when it does not, and survive GitLab answering 502 in the
middle of all that. glkit is that glue, taken out of several internal linters
where it had been copied verbatim.

## Packages

| Package | What it does |
|---|---|
| [`gitlab`](https://pkg.go.dev/github.com/gecube/glkit/gitlab) | The REST API v4 client: one transport with the retries the caller picks, a token read from a file on every request, and the endpoints reviewing tools use: merge requests, notes, approvals and approval rules, diff threads, commit statuses, labels, job artifacts, pipelines. |
| [`mrci`](https://pkg.go.dev/github.com/gecube/glkit/mrci) | The merge request the CI pipeline runs for: one note kept up to date, one label of a scope, the bot's approval for the checked commit. |
| [`approvals`](https://pkg.go.dev/github.com/gecube/glkit/approvals) | The approval rules of a merge request as a gate bot sees them: its CODEOWNERS section is the seal it gives last, every other rule must be met first. |
| [`cigit`](https://pkg.go.dev/github.com/gecube/glkit/cigit) | The git side of a merge request pipeline: the base commit, a worktree of it, the changed files. |
| [`mdnote`](https://pkg.go.dev/github.com/gecube/glkit/mdnote) | Markdown table rows and links to a file at a commit, for notes. |

## Install

```sh
go get github.com/gecube/glkit@latest
```

Go 1.26 or newer.

## Quick start

A linter job in a merge request pipeline:

```go
package main

import (
	"errors"
	"log"
	"regexp"

	"github.com/gecube/glkit/mrci"
)

// Every note the tool writes ends with this marker. The key is a hash of
// what the note says: same key, same verdict.
var marker = regexp.MustCompile(`<!-- my-lint key=([0-9a-f]{16}) -->$`)

func key(body string) (string, bool) {
	m := marker.FindStringSubmatch(body)
	if m == nil {
		return "", false
	}
	return m[1], true
}

var labels = []string{"my-lint::passed", "my-lint::blocked", "my-lint::error"}

func report(passed bool, label, body string) {
	c, err := mrci.FromEnv("my-lint", "MY_LINT_APPROVER_TOKEN")
	if err != nil {
		log.Printf("my-lint: MR not updated: %v", err) // not an MR pipeline, or no token
		return
	}
	// Approve the commit the author pushed, or withdraw the approval.
	if _, err := c.SetApproval(passed, mrci.Head()); err != nil {
		log.Printf("my-lint: approval: %v", err)
	}
	// The label is set even when the note fails: it is what MR lists filter by.
	if err := errors.Join(c.KeepNote(body, key), c.SetLabel(label, labels)); err != nil {
		log.Printf("my-lint: MR note: %v", err)
	}
}
```

```yaml
# .gitlab-ci.yml
my-lint:
  rules:
    - if: $CI_PIPELINE_SOURCE == "merge_request_event"
  script:
    - my-lint ci
```

`MY_LINT_APPROVER_TOKEN` is a masked CI/CD variable with the token of the
bot user (`api` scope). The bot must be allowed to approve the MR and to
comment on it. Its approval counts wherever an approval rule or a CODEOWNERS
section names the bot; files outside them still need their own owners.

## How `mrci` behaves

### The merge request

`FromEnv(prog, tokenVar)` takes the MR from GitLab's predefined variables
`CI_API_V4_URL`, `CI_PROJECT_ID` and `CI_MERGE_REQUEST_IID`, and the token from
`tokenVar`. Outside a merge request pipeline, or without the token, it returns
an error saying which is missing, and the tool can carry on without writing
to the MR. `prog` prefixes the lines the client writes to stderr.

`Head()` is the commit the author pushed: `CI_MERGE_REQUEST_SOURCE_BRANCH_SHA`
in a merged results pipeline, where the checkout is GitLab's merge commit,
otherwise `CI_COMMIT_SHA`.

### One note per tool

`KeepNote(body, key)` keeps a single note of the tool on the MR. `key` tells
the tool's notes apart and says what a note means; only notes written by the
token's user count, so pasting the marker into a comment does nothing.

| The latest note of the tool… | `KeepNote` |
|---|---|
| does not exist | posts the note |
| has the same key and the same text | does nothing |
| has the same key, different text | edits it in place, quietly: nobody is notified |
| has another key | posts a new note at the bottom, so people are notified and see it where they look, then deletes the older ones |

The older notes are deleted only after the new one is posted: a failed post
leaves the previous verdict on the MR. `OwnNotes`, `CreateNote`, `UpdateNote`
and `DeleteNotes` are there for anything else, such as removing the note
when the tool has nothing to say.

### One label of a scope

`SetLabel(want, set)` leaves the MR with `want` and none of the other labels
of `set`; `want == ""` removes them all. Scoped labels (`my-lint::passed`)
are exclusive where GitLab enforces it; the explicit removal covers the
editions where it does not. Nothing is written when the labels are already
right.

### The approval

`SetApproval(want, sha)` gives the bot's approval for `sha` or withdraws it,
and says whether the bot's approval stands afterwards. `SetApprovalOutcome`
says what it did:

| Outcome | Meaning |
|---|---|
| `given` | approved for `sha` |
| `already` | an earlier attempt of the same request approved it and its answer was lost |
| `removed` | the approval was withdrawn |
| `nothing` | there was no approval to withdraw |
| `failed` | see the error; `Stands` says where it was left |

GitLab refuses an approval for a commit that is no longer the head, so a push
during the job cannot ride on it. An approval the bot already holds is
withdrawn and given again rather than trusted: with "remove all approvals
when commits are added" GitLab drops the previous head's approvals in a
background job some seconds after the push
([gitlab-org/gitlab#373846](https://gitlab.com/gitlab-org/gitlab/-/issues/373846)),
so a fast job can still see an approval that is about to disappear.

### Requests and errors

- A request GitLab did not answer, or answered with 429 or 5xx, is retried
  after 2, 5 and 10 seconds. `Retry-After` wins, up to a minute.
  `Client.RetryDelays` changes the pauses for one client; an empty, non-nil
  slice turns retries off.
- The token goes only into the `PRIVATE-TOKEN` header. Errors carry the
  method, path, status and the start of GitLab's answer, with the token
  replaced by `***`.
- `IsNotFound(err)` tells GitLab's 404. `All[T]` collects every page of a
  list. `Do` sends any other request through the same retries.

### `gitlab` and its retries

`gitlab.New(instanceURL, token)` retries a GET after one and two seconds and
never retries a write: a retried note may land twice. `Client.Retry` changes
that per client: the pauses, whether writes are retried too, and whether
GitLab's `Retry-After` may replace a pause, up to a cap. `mrci` uses the
transport with writes retried and `Retry-After` honoured, because it checks
afterwards what a lost answer did.

`gitlab.FileToken(path)` reads the token on every request: a mounted secret
that appears after the start or is rotated takes effect without a restart.

`Unapprove` treats an approval that is gone already (404, some versions 401)
as withdrawn.

## Roadmap

- A webhook receiver with constant-time `X-Gitlab-Token` check.
- `gitlabtest`: a fake GitLab for tests.

## Versioning

[Semantic versioning](https://semver.org). While the major version is 0, a
minor release may change the API; the changes are listed in the release
notes.

## License

[Apache License 2.0](LICENSE). Use it in closed-source tools and link it
statically; keep the license notice when you distribute binaries.
