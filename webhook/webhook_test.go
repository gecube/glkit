package webhook

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func request(body string, header ...string) *http.Request {
	r := httptest.NewRequest(http.MethodPost, "/webhook", strings.NewReader(body))
	for i := 0; i+1 < len(header); i += 2 {
		r.Header.Set(header[i], header[i+1])
	}
	return r
}

func hook(token, event, body string) *http.Request {
	return request(body, "X-Gitlab-Token", token, "X-Gitlab-Event", event)
}

// status is the status of a *Rejected, 0 for nil and -1 for any other error.
func status(err error) int {
	var r *Rejected
	switch {
	case err == nil:
		return 0
	case errors.As(err, &r):
		return r.Status
	}
	return -1
}

// Trimmed from the examples in GitLab's webhook events documentation.
const mergeRequest = `{
  "object_kind": "merge_request", "event_type": "merge_request",
  "user": {"id": 1, "name": "Administrator", "username": "root", "avatar_url": null, "email": "[REDACTED]"},
  "project": {"id": 1, "name": "Gitlab Test", "description": null, "web_url": "http://example.com/gitlabhq/gitlab-test",
    "path_with_namespace": "gitlabhq/gitlab-test", "default_branch": "master", "ci_config_path": null},
  "object_attributes": {
    "id": 99, "iid": 1, "target_branch": "master", "source_branch": "ms-viewport", "source_project_id": 14,
    "author_id": 51, "assignee_ids": [6], "title": "MS-Viewport", "created_at": "2013-12-03T17:23:34Z",
    "updated_at": "2013-12-03T17:23:34Z", "milestone_id": null, "state": "opened", "draft": false,
    "detailed_merge_status": "not_open", "target_project_id": 14, "description": null,
    "url": "http://example.com/diaspora/merge_requests/1",
    "last_commit": {"id": "da1560886d4f094c3e6c9ef40349f7d38b5d27d7", "message": "fixed readme",
      "title": "Update file README.md", "timestamp": "2012-01-03T23:36:29+02:00",
      "url": "http://example.com/awesome_space/awesome_project/commits/da15608", "author": {"name": "GitLab dev user"}},
    "labels": [{"id": 206, "title": "API", "color": "#ffffff", "project_id": 14}],
    "action": "update", "oldrev": "95790bf891e76fee5e1747ab589903a6a1f80f22"
  },
  "labels": [{"id": 206, "title": "API"}],
  "changes": {
    "updated_by_id": {"previous": null, "current": 1},
    "labels": {"previous": [{"id": 206, "title": "API"}], "current": [{"id": 205, "title": "Platform"}]}
  },
  "reviewers": [{"id": 6, "name": "User1", "username": "user1"}]
}`

const note = `{
  "object_kind": "note", "event_type": "note",
  "user": {"id": 1, "name": "Administrator", "username": "root"},
  "project_id": 5,
  "project": {"id": 5, "path_with_namespace": "gitlab-org/gitlab-test", "default_branch": "master"},
  "object_attributes": {"id": 1244, "note": "/recheck", "noteable_type": "MergeRequest", "author_id": 1,
    "project_id": 5, "attachment": null, "line_code": null, "commit_id": "", "noteable_id": 7, "system": false,
    "st_diff": null, "type": null, "action": "create", "discussion_id": "abc123",
    "url": "http://example.com/gitlab-org/gitlab-test/merge_requests/1#note_1244"},
  "merge_request": {"id": 7, "target_branch": "markdown", "source_branch": "master", "source_project_id": 5,
    "author_id": 8, "title": "Tempora et eos debitis quae laborum et.", "state": "opened", "iid": 1,
    "description": "Et voluptas corrupti assumenda temporibus.", "detailed_merge_status": "not_open",
    "last_commit": {"id": "562e173be03b8ff2efb05345d12df18815438a4b", "title": "Merge branch 'another-branch'"},
    "draft": false, "labels": []}
}`

const pipeline = `{
  "object_kind": "pipeline",
  "object_attributes": {"id": 31, "iid": 3, "name": "Pipeline for branch: master", "ref": "master", "tag": false,
    "sha": "bcbb5ec396a2c0f828686f14fac9b80b780504f2", "before_sha": "bcbb5ec396a2c0f828686f14fac9b80b780504f2",
    "source": "merge_request_event", "status": "success", "detailed_status": "passed",
    "stages": ["build", "test", "deploy"], "created_at": "2016-08-12 15:23:28 UTC",
    "finished_at": "2016-08-12 15:26:29 UTC", "duration": 63, "queued_duration": null, "variables": [],
    "url": "http://example.com/gitlab-org/gitlab-test/-/pipelines/31"},
  "merge_request": {"id": 1, "iid": 1, "title": "Test", "source_branch": "test", "source_project_id": 1,
    "target_branch": "master", "target_project_id": 1, "state": "opened", "merge_status": "can_be_merged",
    "detailed_merge_status": "mergeable", "url": "http://192.168.64.1:3005/gitlab-org/gitlab-test/merge_requests/1"},
  "user": {"id": 1, "name": "Administrator", "username": "root"},
  "project": {"id": 1, "path_with_namespace": "gitlab-org/gitlab-test", "default_branch": "master"},
  "commit": {"id": "bcbb5ec396a2c0f828686f14fac9b80b780504f2", "message": "test\n", "title": "test"},
  "builds": []
}`

const push = `{
  "object_kind": "push", "event_name": "push",
  "before": "95790bf891e76fee5e1747ab589903a6a1f80f22", "after": "da1560886d4f094c3e6c9ef40349f7d38b5d27d7",
  "ref": "refs/heads/master", "ref_protected": true, "checkout_sha": "da1560886d4f094c3e6c9ef40349f7d38b5d27d7",
  "user_id": 4, "user_name": "John Smith", "user_username": "jsmith", "user_email": "john@example.com",
  "project_id": 15, "project": {"id": 15, "path_with_namespace": "mike/diaspora", "default_branch": "master"},
  "commits": [{"id": "b6568db1bc1dcd7f8b4d5a946b0b91f9dacd7327", "message": "Update Catalan translation to e38cb41.\n\nSee https://gitlab.com/gitlab-org/gitlab for more information",
    "title": "Update Catalan translation to e38cb41.", "timestamp": "2011-12-12T14:27:31+02:00",
    "url": "http://example.com/mike/diaspora/commit/b6568db1bc1dcd7f8b4d5a946b0b91f9dacd7327",
    "author": {"name": "Jordi Mallach"}, "added": ["CHANGELOG"], "modified": ["app/controller/application.rb"], "removed": []}],
  "total_commits_count": 4
}`

func TestToken(t *testing.T) {
	rx := New("s3cret")
	body := `{"object_kind": "push"}`
	if _, err := rx.Receive(hook("s3cret", "Push Hook", body)); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		r    *http.Request
		want error
	}{
		{request(body, "X-Gitlab-Event", "Push Hook"), ErrNoToken},
		{hook("", "Push Hook", body), ErrNoToken},
		{hook("s3cres", "Push Hook", body), ErrBadToken},
		{hook("s3cret ", "Push Hook", body), ErrBadToken},
		{hook("s3cre", "Push Hook", body), ErrBadToken},
		{hook("S3CRET", "Push Hook", body), ErrBadToken},
	} {
		_, err := rx.Receive(tc.r)
		if !errors.Is(err, tc.want) || status(err) != http.StatusUnauthorized {
			t.Errorf("token %q: %v (status %d), want %v and 401", tc.r.Header.Get("X-Gitlab-Token"), err, status(err), tc.want)
		}
		if err != nil && strings.Contains(err.Error(), "s3cre") {
			t.Errorf("the error quotes the token: %v", err)
		}
	}
	// The token comes first: nothing else of a stranger's request is read.
	r := request("junk", "X-Gitlab-Token", "x")
	r.Body = failingBody{t}
	if _, err := rx.Receive(r); !errors.Is(err, ErrBadToken) {
		t.Errorf("a stranger's request: %v, want ErrBadToken", err)
	}
}

// failingBody fails the test when it is read.
type failingBody struct{ t *testing.T }

func (b failingBody) Read([]byte) (int, error) {
	b.t.Error("the body was read")
	return 0, io.EOF
}

func (failingBody) Close() error { return nil }

func TestNoSecretTakesNothing(t *testing.T) {
	for _, rx := range []*Receiver{New(""), New(), New("", ""), {}} {
		for _, r := range []*http.Request{hook("", "Push Hook", "{}"), hook("anything", "Push Hook", "{}"), request("{}")} {
			_, err := rx.Receive(r)
			if !errors.Is(err, ErrNoSecret) || status(err) != http.StatusInternalServerError {
				t.Errorf("%v (status %d), want ErrNoSecret and 500", err, status(err))
			}
		}
	}
}

func TestRotation(t *testing.T) {
	rx := New("old", "new")
	for _, tok := range []string{"old", "new"} {
		if err := rx.CheckToken(tok); err != nil {
			t.Errorf("%s: %v", tok, err)
		}
	}
	if err := rx.CheckToken("older"); !errors.Is(err, ErrBadToken) {
		t.Errorf("older: %v, want ErrBadToken", err)
	}
}

func TestSecretsFromAFileAreReadOnEveryRequest(t *testing.T) {
	path := filepath.Join(t.TempDir(), "secret")
	write := func(s string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	rx := FromFile(path)
	err := rx.CheckToken("one")
	if !errors.Is(err, ErrNoSecret) || !errors.Is(err, os.ErrNotExist) || status(err) != 500 {
		t.Errorf("no file: %v", err)
	}
	if !strings.Contains(err.Error(), "reading the secret tokens") {
		t.Errorf("no file: %v", err)
	}
	write("\n  \n")
	if err := rx.CheckToken("x"); !errors.Is(err, ErrNoSecret) {
		t.Errorf("blank file: %v", err)
	}
	write("one\n")
	if err := rx.CheckToken("one"); err != nil {
		t.Errorf("one: %v", err)
	}
	write(" one \r\ntwo\n")
	if rx.CheckToken("one") != nil || rx.CheckToken("two") != nil {
		t.Error("while rotating, both count")
	}
	write("two")
	if err := rx.CheckToken("one"); !errors.Is(err, ErrBadToken) {
		t.Errorf("after rotating: %v", err)
	}
}

func TestWhatIsNotAGitLabHook(t *testing.T) {
	rx := New("t")
	rx.MaxBody = 64
	big := strings.Repeat(" ", 65)
	_, err := rx.Receive(hook("t", "Push Hook", big))
	if !errors.Is(err, ErrTooLarge) || status(err) != http.StatusRequestEntityTooLarge {
		t.Errorf("too large: %v", err)
	}
	// A Content-Length over the limit: refused unread.
	r0 := hook("t", "Push Hook", "{}")
	r0.ContentLength, r0.Body = 65, failingBody{t}
	if _, err := rx.Receive(r0); !errors.Is(err, ErrTooLarge) {
		t.Errorf("too large by Content-Length: %v", err)
	}
	// Without Content-Length, as with chunked encoding: the read stops at
	// the limit.
	r := hook("t", "Push Hook", big)
	r.ContentLength = -1
	if _, err := rx.Receive(r); !errors.Is(err, ErrTooLarge) {
		t.Errorf("too large, chunked: %v", err)
	}
	if _, err := rx.Receive(hook("t", "Push Hook", `{"object_kind":"push"}`+strings.Repeat(" ", 64-22))); err != nil {
		t.Errorf("at the limit: %v", err)
	}
	_, err = rx.Receive(request("{}", "X-Gitlab-Token", "t"))
	if !errors.Is(err, ErrNoEvent) || status(err) != http.StatusBadRequest {
		t.Errorf("no event: %v", err)
	}
	for _, body := range []string{"not json", "[1]", "", "null", `{"a": 1} {}`, `"{}"`} {
		_, err := rx.Receive(hook("t", "Push Hook", body))
		if !errors.Is(err, ErrBadPayload) || status(err) != http.StatusBadRequest {
			t.Errorf("%q: %v", body, err)
		}
	}
	if New("t").maxBody() != MaxBody {
		t.Error("the default limit")
	}
}

func TestHeadersOfTheDelivery(t *testing.T) {
	r := request(`{"event_name": "project_create"}`,
		"X-Gitlab-Token", "t",
		"X-Gitlab-Event", "System Hook",
		"X-Gitlab-Event-UUID", "13792a34-cac6-4fda-95a8-c58e00a3954e",
		"X-Gitlab-Webhook-UUID", "4c4b0d73-5e8b-4fb6-9b61-1b5d9a0b6e6b",
		"Idempotency-Key", "f5e5f430-f57b-4e6e-9fac-d9128cd7232f",
		"X-Gitlab-Instance", "https://gitlab.example.com")
	h, err := New("t").Receive(r)
	if err != nil {
		t.Fatal(err)
	}
	want := Hook{
		Event:          "System Hook",
		Kind:           "project_create",
		EventUUID:      "13792a34-cac6-4fda-95a8-c58e00a3954e",
		WebhookUUID:    "4c4b0d73-5e8b-4fb6-9b61-1b5d9a0b6e6b",
		IdempotencyKey: "f5e5f430-f57b-4e6e-9fac-d9128cd7232f",
		Instance:       "https://gitlab.example.com",
	}
	got := *h
	got.Payload = nil
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("got %+v\nwant %+v", got, want)
	}
	ev, err := h.Parse()
	if ev != nil || err != nil {
		t.Errorf("another kind: %v, %v", ev, err)
	}
	var p struct {
		EventName string `json:"event_name"`
	}
	if err := h.Decode(&p); err != nil || p.EventName != "project_create" {
		t.Errorf("the payload: %+v, %v", p, err)
	}
}

func parse[T any](t *testing.T, event, body string) *T {
	t.Helper()
	h, err := New("t").Receive(hook("t", event, body))
	if err != nil {
		t.Fatal(err)
	}
	ev, err := h.Parse()
	if err != nil {
		t.Fatal(err)
	}
	e, ok := ev.(*T)
	if !ok {
		t.Fatalf("%s: %T", h.Kind, ev)
	}
	return e
}

func TestMergeRequestEvent(t *testing.T) {
	mr := parse[MergeRequestEvent](t, "Merge Request Hook", mergeRequest)
	a := mr.ObjectAttributes
	if a.IID != 1 || a.ID != 99 || a.Action != "update" || a.State != "opened" || a.Draft {
		t.Errorf("%+v", a)
	}
	if a.HeadSHA() != "da1560886d4f094c3e6c9ef40349f7d38b5d27d7" {
		t.Errorf("head %q", a.HeadSHA())
	}
	if a.SourceBranch != "ms-viewport" || a.TargetBranch != "master" || a.SourceProjectID != 14 || a.AuthorID != 51 {
		t.Errorf("%+v", a)
	}
	if mr.Project.PathWithNamespace != "gitlabhq/gitlab-test" || mr.User.Username != "root" || mr.Reviewers[0].Username != "user1" {
		t.Errorf("%+v", mr)
	}
	if a.Labels[0].Title != "API" || a.DetailedMergeStatus != "not_open" {
		t.Errorf("%+v", a)
	}
	if !mr.HasNewCommits() {
		t.Error("an update with oldrev")
	}
	if !mr.Changed("labels") || mr.Changed("draft") {
		t.Error("changes")
	}
	var labels []Label
	if err := json.Unmarshal(mr.Changes["labels"].Current, &labels); err != nil || labels[0].Title != "Platform" {
		t.Errorf("%v, %v", labels, err)
	}

	for _, tc := range []struct {
		action, oldrev string
		want           bool
	}{
		{"open", "", true},
		{"reopen", "", true},
		{"update", "", false},
		{"update", "95790bf", true},
		{"approved", "", false},
		{"merge", "", false},
	} {
		e := *mr
		e.ObjectAttributes.Action, e.ObjectAttributes.OldRev = tc.action, tc.oldrev
		if e.HasNewCommits() != tc.want {
			t.Errorf("%s %q: %v", tc.action, tc.oldrev, !tc.want)
		}
	}
	if (&MergeRequestAttributes{}).HeadSHA() != "" {
		t.Error("no last_commit, no head")
	}
}

func TestNoteEvent(t *testing.T) {
	n := parse[NoteEvent](t, "Note Hook", note)
	if n.ObjectAttributes.Note != "/recheck" || n.ObjectAttributes.Type != "" || n.ObjectAttributes.DiscussionID != "abc123" {
		t.Errorf("%+v", n.ObjectAttributes)
	}
	mr := n.OnMergeRequest()
	if mr == nil || mr.IID != 1 || mr.HeadSHA() != "562e173be03b8ff2efb05345d12df18815438a4b" || n.Project.ID != 5 {
		t.Fatalf("%+v", mr)
	}
	onCommit := *n
	onCommit.ObjectAttributes.NoteableType = "Commit"
	if onCommit.OnMergeRequest() != nil {
		t.Error("a note on a commit")
	}
}

func TestPipelineEvent(t *testing.T) {
	p := parse[PipelineEvent](t, "Pipeline Hook", pipeline)
	a := p.ObjectAttributes
	if a.ID != 31 || a.IID != 3 || a.Ref != "master" || a.Status != "success" || a.Source != "merge_request_event" {
		t.Errorf("%+v", a)
	}
	if p.MergeRequest.DetailedMergeStatus != "mergeable" || p.Commit.Title != "test" {
		t.Errorf("%+v %+v", p.MergeRequest, p.Commit)
	}
}

func TestPushEvent(t *testing.T) {
	p := parse[PushEvent](t, "Push Hook", push)
	branch, isBranch := p.Branch()
	_, isTag := p.Tag()
	if branch != "master" || !isBranch || isTag || p.Created() || p.Deleted() {
		t.Errorf("%+v", p)
	}
	if p.UserUsername != "jsmith" || p.TotalCommitsCount != 4 || !slices.Equal(p.Commits[0].Added, []string{"CHANGELOG"}) || p.ProjectID != 15 {
		t.Errorf("%+v", p)
	}

	p = parse[PushEvent](t, "Tag Push Hook", `{"object_kind": "tag_push", "before": "0000000000000000000000000000000000000000",
		"after": "82b3d5ae55f7080f1e6022629cdb57bfae7cccc7", "ref": "refs/tags/v1.0.0", "checkout_sha": null, "commits": []}`)
	if tag, ok := p.Tag(); tag != "v1.0.0" || !ok || !p.Created() || p.Deleted() {
		t.Errorf("a new tag: %+v", p)
	}

	p = parse[PushEvent](t, "Push Hook", `{"object_kind": "push", "before": "da1560886d4f094c3e6c9ef40349f7d38b5d27d7",
		"after": "0000000000000000000000000000000000000000", "ref": "refs/heads/feature", "commits": null}`)
	if !p.Deleted() || len(p.Commits) != 0 {
		t.Errorf("a deleted branch: %+v", p)
	}
}

// A field of another type than expected fails the event, not the request:
// the hook was GitLab's, and the payload is still there.
func TestAnEventThatDoesNotRead(t *testing.T) {
	h, err := New("t").Receive(hook("t", "Merge Request Hook", `{"object_kind": "merge_request", "object_attributes": {"iid": "seven"}}`))
	if err != nil {
		t.Fatal(err)
	}
	if ev, err := h.Parse(); err == nil || ev != nil {
		t.Errorf("%v, %v", ev, err)
	}
	if !strings.Contains(string(h.Payload), `"seven"`) {
		t.Errorf("payload %s", h.Payload)
	}
}

func TestHandler(t *testing.T) {
	var logged []string
	rx := New("t")
	rx.Logf = func(format string, args ...any) { logged = append(logged, fmt.Sprintf(format, args...)) }
	var got []string
	fail := false
	h := rx.Handler(func(h *Hook) error {
		got = append(got, h.Kind)
		if fail {
			return errors.New("queue full at 10.0.0.7")
		}
		return nil
	})
	serve := func(r *http.Request) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}

	if w := serve(hook("t", "Push Hook", push)); w.Code != http.StatusNoContent {
		t.Errorf("a hook: %d %s", w.Code, w.Body)
	}
	if w := serve(hook("nope", "Push Hook", push)); w.Code != http.StatusUnauthorized || !strings.Contains(w.Body.String(), "wrong X-Gitlab-Token") {
		t.Errorf("a wrong token: %d %s", w.Code, w.Body)
	}
	if w := serve(hook("t", "Push Hook", "[]")); w.Code != http.StatusBadRequest {
		t.Errorf("not an object: %d %s", w.Code, w.Body)
	}
	fail = true
	w := serve(hook("t", "Note Hook", note))
	if w.Code != http.StatusInternalServerError || strings.Contains(w.Body.String(), "10.0.0.7") {
		t.Errorf("a failed handler: %d %s", w.Code, w.Body)
	}
	if !slices.Equal(got, []string{"push", "note"}) {
		t.Errorf("handled %v", got)
	}
	if len(logged) != 3 || !strings.Contains(logged[0], "wrong X-Gitlab-Token") || !strings.Contains(logged[2], "10.0.0.7") {
		t.Errorf("logged %q", logged)
	}
	for _, l := range logged {
		if strings.Contains(l, "nope") {
			t.Errorf("the log quotes the token: %s", l)
		}
	}
}

func TestZeros(t *testing.T) {
	for sha, want := range map[string]bool{"": false, "0": true, "0000000000000000000000000000000000000000": true, "00a0": false} {
		if zeros(sha) != want {
			t.Errorf("%q: %v", sha, !want)
		}
	}
}
