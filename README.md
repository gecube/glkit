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
| [`webhook`](https://pkg.go.dev/github.com/gecube/glkit/webhook) | Receives GitLab's webhooks: the `X-Gitlab-Token` check in constant time, the events tools on merge requests read. |
| [`gitlabtest`](https://pkg.go.dev/github.com/gecube/glkit/gitlabtest) | A fake GitLab for tests, on a local port: merge requests, notes, labels, approvals, statuses, and faults on demand. |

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
| `stale` | the merge request's head is no longer `sha`: nothing was changed |
| `failed` | see the error; `Stands` says where it was left |

GitLab refuses an approval for a commit that is no longer the head, so a push
during the job cannot ride on it. An approval the bot already holds is
withdrawn and given again rather than trusted: with "remove all approvals
when commits are added" GitLab drops the previous head's approvals in a
background job some seconds after the push
([gitlab-org/gitlab#373846](https://gitlab.com/gitlab-org/gitlab/-/issues/373846)),
so a fast job can still see an approval that is about to disappear.

Before it writes, `SetApproval` reads the merge request's head. A job that
checked an older commit (an older pipeline that finished late, or a job
retried by hand) changes nothing: it would otherwise take back the approval
the newer commit got. `HeadMoved(sha)` is the same check, for a tool that
wants to leave its note and label alone too. The check and the write are two
requests, so two jobs of one merge request can still cross; a
`resource_group` per merge request runs them one at a time.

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

## Receiving webhooks

`webhook.Receiver` checks a webhook request and reads it. `Handler` serves
it on any `net/http` mux; `Receive` does the same for a handler of your own.

```go
rx := webhook.FromFile("/var/run/secrets/webhook/token")
rx.Logf = log.Printf
http.Handle("POST /webhook", rx.Handler(func(h *webhook.Hook) error {
	ev, err := h.Parse()
	if err != nil {
		return err
	}
	if mr, ok := ev.(*webhook.MergeRequestEvent); ok && mr.HasNewCommits() {
		queue <- mr // check mr.Project.ID, mr.ObjectAttributes.IID after answering
	}
	return nil // 204, for the events the tool does not want too
}))
```

- The `X-Gitlab-Token` is compared in constant time: SHA-256 digests are
  compared, every secret's, so how long it takes says nothing of how much
  of a secret is right, nor whether its length is.
- `webhook.New(old, new)` takes several secrets, to rotate one without
  dropping hooks; `webhook.FromFile` reads them, one a line, on every
  request, as from a mounted secret.
- A receiver without a secret refuses every request (500): a webhook without
  a secret is anybody's.
- The token is checked first, before the body is read; then the size
  (GitLab sends up to 25 MiB, `MaxBody` lowers it), `X-Gitlab-Event`, and
  the body, a JSON object. A refusal is a `*webhook.Rejected` with the
  status to answer (401, 413, 400 or 500); its text never quotes the token.
- `Hook` carries the delivery headers, `IdempotencyKey` among them, for
  telling a retried delivery from a new one, and the payload. `Hook.Parse`
  reads merge request, note, pipeline and push events; any other kind is
  `nil`, with the payload all there.
- `Handler` answers 500 when the function returns an error, and keeps the
  error's text in `Logf`: GitLab shows the answer to the project's
  maintainers.

GitLab waits 10 seconds for the answer and disables a webhook that keeps
failing: answer quickly, do the work afterwards.

## A fake GitLab for tests

`gitlabtest.New(t)` serves, from memory on a local port, the endpoints
`gitlab` and `mrci` call, and stops when the test ends. A test sets up users,
projects and merge requests, runs the tool against the fake, and reads back
what the tool left: notes, labels, approvals, statuses, the requests
themselves.

```go
func TestReport(t *testing.T) {
	gl := gitlabtest.New(t)
	bot := gl.AddUser("lint-bot")
	gl.AddUser("alice")
	gl.AddProject("group/app")
	iid := gl.AddMergeRequest("group/app", gitlabtest.NewMergeRequest{Author: "alice"})

	// The tool under test, as in a merge request pipeline of that MR.
	gl.SetCIEnv(t, "group/app", iid)
	t.Setenv("MY_LINT_APPROVER_TOKEN", bot.Token)
	// GitLab approves, the answer is lost on the way.
	gl.AddFault(gitlabtest.Fault{Method: "POST", Path: "/approve", LoseAnswer: true})
	report(true, "my-lint::passed", "all good\n<!-- my-lint key=0123456789abcdef -->")

	if got := gl.ApprovedBy("group/app", iid); !slices.Equal(got, []string{"lint-bot"}) {
		t.Errorf("approved by %v", got)
	}
}
```

The lost answer costs the tool a retry, and the retry waits 2 seconds, the
first of `mrci.RetryDelays`. A test that does not want the wait sets the
`Sleep` of the tool's `mrci.Client`, or makes `mrci.RetryDelays` zeros.

It answers as GitLab does where tools trip:

| | The fake |
|---|---|
| approval for a sha that is not the head (an empty one included) | 409 |
| a second approval by the same user | 401 |
| withdrawing an approval that is not there | 404 |
| editing or deleting another user's note | 403 |
| a scoped label | replaces its siblings; `SetScopedLabels(false)` for editions that do not |
| lists | pages with `X-Next-Page`; `SetMaxPerPage` makes them small |
| a commit status `running` → `running` | 400 `Cannot transition status via :run from :running`; a finished status is followed by a new one |
| a push | moves the head; approvals go at once, or with `PushResetLater` when `ResetApprovals` is called, as GitLab's delayed reset ([#373846](https://gitlab.com/gitlab-org/gitlab/-/issues/373846)) |
| `detailed_merge_status` | worked out: `not_open`, `draft_status`, `conflict`, `not_approved` (from the approval rules), `discussions_not_resolved`, `mergeable`; a test may set its own |

A `Fault` fails requests by method and path suffix: a status other than 502,
several times in a row or every time, with `Retry-After`, slowly, or after
doing them (`LoseAnswer`). `Handle` answers anything else, before the fake
does.

## Versioning

[Semantic versioning](https://semver.org). While the major version is 0, a
minor release may change the API; the changes are listed in the release
notes.

## License

[Apache License 2.0](LICENSE). Use it in closed-source tools and link it
statically; keep the license notice when you distribute binaries.
