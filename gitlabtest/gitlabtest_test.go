package gitlabtest_test

// The fake GitLab, through the clients that will talk to it.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gecube/glkit/approvals"
	"github.com/gecube/glkit/gitlab"
	"github.com/gecube/glkit/gitlabtest"
	"github.com/gecube/glkit/mrci"
)

const P = "group/app"

var ctx = context.Background()

type world struct {
	gl         *gitlabtest.GitLab
	bot, alice gitlabtest.Account
	iid        int
}

func newWorld(t *testing.T) world {
	gl := gitlabtest.New(t)
	bot := gl.AddUser("lint-bot")
	alice := gl.AddUser("alice")
	gl.AddProject(P)
	iid := gl.AddMergeRequest(P, gitlabtest.NewMergeRequest{
		Author:       "alice",
		Title:        "Add topics",
		SourceBranch: "topics",
		SHA:          "aaa1",
		BaseSHA:      "b45e",
		Labels:       []string{"team::infra"},
		Diffs: []gitlab.Diff{
			{OldPath: "a.tf", NewPath: "a.tf"},
			{OldPath: "b.tf", NewPath: "b.tf", NewFile: true},
		},
	})
	return world{gl, bot, alice, iid}
}

// client is a gitlab client of who, retrying without the pauses.
func client(gl *gitlabtest.GitLab, who gitlabtest.Account) *gitlab.Client {
	c := gitlab.New(gl.URL(), gitlab.StaticToken(who.Token))
	c.Sleep = func(context.Context, time.Duration) error { return nil }
	return c
}

func status(err error) int {
	var e *gitlab.APIError
	if errors.As(err, &e) {
		return e.Status
	}
	return -1
}

func TestReadsWhatTheTestSetUp(t *testing.T) {
	w := newWorld(t)
	c := client(w.gl, w.bot)
	if u, err := c.CurrentUser(ctx); err != nil || u.Username != "lint-bot" || u.ID != w.bot.ID {
		t.Errorf("user %+v, %v", u, err)
	}
	if b, err := c.DefaultBranch(ctx, P); b != "main" || err != nil {
		t.Errorf("default branch %q, %v", b, err)
	}
	if on, err := c.ResetApprovalsOnPush(ctx, P); !on || err != nil {
		t.Errorf("reset approvals on push %v, %v", on, err)
	}
	if h, err := c.BranchHead(ctx, P, "topics"); h != "aaa1" || err != nil {
		t.Errorf("branch head %q, %v", h, err)
	}
	mr, err := c.MergeRequest(ctx, P, w.iid)
	if err != nil {
		t.Fatal(err)
	}
	if mr.IID != 1 || mr.SHA != "aaa1" || mr.State != "opened" || mr.DiffRefs.BaseSHA != "b45e" || mr.TargetBranch != "main" {
		t.Errorf("%+v", mr)
	}
	if !slices.Equal(mr.Labels, []string{"team::infra"}) || mr.DetailedMergeStatus != "mergeable" || mr.UpdatedAt.IsZero() {
		t.Errorf("%+v", mr)
	}
	if !strings.HasSuffix(mr.WebURL, "/group/app/-/merge_requests/1") {
		t.Errorf("web url %s", mr.WebURL)
	}
	if want := w.gl.MergeRequest(P, w.iid); !reflect.DeepEqual(mr, want) {
		t.Errorf("the API and the test see different merge requests:\n%+v\n%+v", mr, want)
	}

	// By id as well as by path.
	if byID, err := c.MergeRequest(ctx, fmt.Sprint(mr.ProjectID), w.iid); err != nil || byID.SHA != "aaa1" {
		t.Errorf("by id: %+v, %v", byID, err)
	}

	diffs, err := c.Diffs(ctx, P, w.iid)
	if err != nil || len(diffs) != 2 || !diffs[1].NewFile {
		t.Errorf("diffs %+v, %v", diffs, err)
	}
	if open, err := c.OpenMergeRequests(ctx, P); len(open) != 1 || err != nil {
		t.Errorf("open %+v, %v", open, err)
	}
	w.gl.UpdateMergeRequest(P, w.iid, func(mr *gitlab.MergeRequest) { mr.State = "merged" })
	if open, err := c.OpenMergeRequests(ctx, P); len(open) != 0 || err != nil {
		t.Errorf("open after the merge %+v, %v", open, err)
	}
	merged, err := c.MergeRequests(ctx, P, url.Values{"state": {"merged"}})
	if err != nil || len(merged) != 1 || merged[0].DetailedMergeStatus != "not_open" {
		t.Errorf("merged %+v, %v", merged, err)
	}

	if _, err := c.MergeRequest(ctx, P, 99); !gitlab.IsNotFound(err) {
		t.Errorf("no such merge request: %v", err)
	}
	if _, err := c.MergeRequest(ctx, "group/none", 1); !gitlab.IsNotFound(err) || !strings.Contains(err.Error(), "404 Project Not Found") {
		t.Errorf("no such project: %v", err)
	}
	if _, err := gitlab.New(w.gl.URL(), gitlab.StaticToken("glpat-nobody")).CurrentUser(ctx); status(err) != 401 {
		t.Errorf("a token of nobody: %v", err)
	}
	reqs := w.gl.Requests()
	if last := reqs[len(reqs)-1]; last.User != "" || last.Route() != "GET /api/v4/user" {
		t.Errorf("the last request: %+v", last)
	}
}

func TestNotesBelongToTheirAuthor(t *testing.T) {
	w := newWorld(t)
	bot, alice := client(w.gl, w.bot), client(w.gl, w.alice)
	if err := bot.CreateNote(ctx, P, w.iid, "from the bot"); err != nil {
		t.Fatal(err)
	}
	notes, err := bot.Notes(ctx, P, w.iid)
	if err != nil || len(notes) != 1 || notes[0].Author.Username != "lint-bot" {
		t.Fatalf("%+v, %v", notes, err)
	}
	id := notes[0].ID
	if err := alice.UpdateNote(ctx, P, w.iid, id, "hijacked"); status(err) != 403 {
		t.Errorf("alice edits the bot's note: %v", err)
	}
	if err := alice.DeleteNote(ctx, P, w.iid, id); status(err) != 403 {
		t.Errorf("alice deletes the bot's note: %v", err)
	}
	if err := bot.UpdateNote(ctx, P, w.iid, id, "edited"); err != nil || w.gl.Notes(P, w.iid)[0].Body != "edited" {
		t.Errorf("edit: %v, %+v", err, w.gl.Notes(P, w.iid))
	}
	if err := bot.DeleteNote(ctx, P, w.iid, id); err != nil || len(w.gl.Notes(P, w.iid)) != 0 {
		t.Errorf("delete: %v", err)
	}
	if err := bot.DeleteNote(ctx, P, w.iid, id); !gitlab.IsNotFound(err) {
		t.Errorf("delete again: %v", err)
	}
	if err := bot.CreateNote(ctx, P, w.iid, ""); status(err) != 400 {
		t.Errorf("an empty note: %v", err)
	}
}

func TestApprovalsAsGitLabGivesThem(t *testing.T) {
	w := newWorld(t)
	c := client(w.gl, w.bot)
	if err := c.Approve(ctx, P, w.iid, "old"); status(err) != 409 || !strings.Contains(err.Error(), "SHA does not match HEAD") {
		t.Errorf("a stale sha: %v", err)
	}
	if err := c.Approve(ctx, P, w.iid, "aaa1"); err != nil {
		t.Fatal(err)
	}
	if err := c.Approve(ctx, P, w.iid, "aaa1"); status(err) != 401 {
		t.Errorf("approved already: %v", err)
	}
	if by, err := c.ApprovedBy(ctx, P, w.iid); err != nil || !reflect.DeepEqual(by, []gitlab.User{{ID: w.bot.ID, Username: "lint-bot"}}) {
		t.Errorf("approved by %+v, %v", by, err)
	}
	var system []string
	for _, n := range w.gl.Notes(P, w.iid) {
		if n.System {
			system = append(system, n.Body)
		}
	}
	if !slices.Equal(system, []string{"approved this merge request"}) {
		t.Errorf("system notes %q", system)
	}

	if err := c.Unapprove(ctx, P, w.iid); err != nil || len(w.gl.ApprovedBy(P, w.iid)) != 0 {
		t.Errorf("unapprove: %v, %v", err, w.gl.ApprovedBy(P, w.iid))
	}
	if err := c.Unapprove(ctx, P, w.iid); err != nil {
		t.Errorf("none to withdraw, GitLab's 404 is fine: %v", err)
	}
	if n := w.gl.Count("POST", "/unapprove"); n != 2 {
		t.Errorf("%d unapprovals", n)
	}

	// An empty sha is a sha that does not match, as in GitLab.
	if err := c.Approve(ctx, P, w.iid, ""); status(err) != 409 {
		t.Errorf("an empty sha: %v", err)
	}
	// Without one, whatever the head is.
	if _, err := c.Do(ctx, "POST", gitlab.MergeRequestPath(P, w.iid)+"/approve", nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	w.gl.SetResetApprovalsOnPush(P, false)
	w.gl.Push(P, w.iid, "aaa2")
	if by := w.gl.ApprovedBy(P, w.iid); !slices.Equal(by, []string{"lint-bot"}) {
		t.Errorf("approvals stay when the project says so: %v", by)
	}
	w.gl.UpdateMergeRequest(P, w.iid, func(mr *gitlab.MergeRequest) { mr.State = "closed" })
	if err := client(w.gl, w.alice).Approve(ctx, P, w.iid, "aaa2"); status(err) != 401 {
		t.Errorf("a closed merge request: %v", err)
	}
}

func TestApprovalRules(t *testing.T) {
	w := newWorld(t)
	w.gl.AddUser("owner")
	rule := func(name, typ, section string, eligible ...string) gitlab.ApprovalRule {
		r := gitlab.ApprovalRule{Name: name, RuleType: typ, Section: section, ApprovalsRequired: 1}
		for _, u := range eligible {
			r.EligibleApprovers = append(r.EligibleApprovers, gitlab.User{Username: u})
		}
		return r
	}
	w.gl.SetApprovalRules(P, w.iid, []gitlab.ApprovalRule{
		rule("All Members", "any_approver", ""),
		rule("*.tf", "code_owner", "infra", "owner"),
		rule("topics/", "code_owner", "gate", "lint-bot"),
	})
	c := client(w.gl, w.bot)
	rules := func() approvals.Rules {
		t.Helper()
		st, err := c.ApprovalState(ctx, P, w.iid)
		if err != nil {
			t.Fatal(err)
		}
		return approvals.Rules{State: st, Bot: "lint-bot"}
	}
	if got := rules().WaitingFor(); got != "waiting for the approval rule All Members" {
		t.Errorf("waiting for %q", got)
	}
	if st := w.gl.MergeRequest(P, w.iid).DetailedMergeStatus; st != "not_approved" {
		t.Errorf("merge status %s", st)
	}

	w.gl.Approve(P, w.iid, "alice")
	if got := rules().WaitingFor(); got != "waiting for the approval rule [infra] *.tf" {
		t.Errorf("waiting for %q", got)
	}
	w.gl.Approve(P, w.iid, "owner")
	if got := rules().WaitingFor(); got != "" || rules().Sealed() {
		t.Errorf("the seal is the bot's to give: %q", got)
	}
	if err := c.Approve(ctx, P, w.iid, "aaa1"); err != nil {
		t.Fatal(err)
	}
	r := rules()
	if !r.Sealed() || slices.ContainsFunc(r.State.Rules, func(r gitlab.ApprovalRule) bool { return !r.Approved }) {
		t.Errorf("%+v", r.State)
	}
	if st := w.gl.MergeRequest(P, w.iid).DetailedMergeStatus; st != "mergeable" {
		t.Errorf("merge status %s", st)
	}
	var a struct {
		Approved   bool  `json:"approved"`
		ApprovedBy []any `json:"approved_by"`
	}
	if _, err := c.Do(ctx, "GET", gitlab.MergeRequestPath(P, w.iid)+"/approvals", nil, nil, &a); err != nil || !a.Approved || len(a.ApprovedBy) != 3 {
		t.Errorf("approvals %+v, %v", a, err)
	}
}

func TestMergeStatusFollowsTheMergeRequest(t *testing.T) {
	w := newWorld(t)
	status := func() string { return w.gl.MergeRequest(P, w.iid).DetailedMergeStatus }
	w.gl.UpdateMergeRequest(P, w.iid, func(mr *gitlab.MergeRequest) { mr.Draft = true })
	if s := status(); s != "draft_status" {
		t.Errorf("draft: %s", s)
	}
	w.gl.UpdateMergeRequest(P, w.iid, func(mr *gitlab.MergeRequest) { mr.Draft, mr.HasConflicts = false, true })
	if s := status(); s != "conflict" || !w.gl.MergeRequest(P, w.iid).Conflicts() {
		t.Errorf("conflict: %s", s)
	}
	w.gl.UpdateMergeRequest(P, w.iid, func(mr *gitlab.MergeRequest) { mr.DetailedMergeStatus = "checking" })
	if s := status(); s != "checking" || w.gl.MergeRequest(P, w.iid).Conflicts() {
		t.Errorf("set by the test, it stays; GitLab is still checking: %s", s)
	}

	// UpdatedAt moves on, unless the test sets it.
	before := w.gl.MergeRequest(P, w.iid).UpdatedAt
	w.gl.UpdateMergeRequest(P, w.iid, func(mr *gitlab.MergeRequest) { mr.Labels = append(mr.Labels, "x") })
	if after := w.gl.MergeRequest(P, w.iid).UpdatedAt; !after.After(before) {
		t.Errorf("updated_at %v, then %v", before, after)
	}
	long := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	w.gl.UpdateMergeRequest(P, w.iid, func(mr *gitlab.MergeRequest) { mr.UpdatedAt = long })
	if got, err := client(w.gl, w.bot).MergeRequest(ctx, P, w.iid); err != nil || !got.UpdatedAt.Equal(long) {
		t.Errorf("updated_at %v, %v", got.UpdatedAt, err)
	}
}

func TestThreads(t *testing.T) {
	w := newWorld(t)
	c := client(w.gl, w.bot)
	if err := c.CreateNote(ctx, P, w.iid, "plain"); err != nil {
		t.Fatal(err)
	}
	pos := gitlab.Position{BaseSHA: "b45e", StartSHA: "b45e", HeadSHA: "aaa1", PositionType: "text", OldPath: "a.tf", NewPath: "a.tf", NewLine: 4}
	d, err := c.CreateDiscussion(ctx, P, w.iid, "line 4 is wrong", pos)
	if err != nil || d.ID == "" || d.Notes[0].Position == nil || *d.Notes[0].Position != pos {
		t.Fatalf("%+v, %v", d, err)
	}
	if s := w.gl.MergeRequest(P, w.iid).DetailedMergeStatus; s != "discussions_not_resolved" {
		t.Errorf("merge status %s", s)
	}
	if err := c.ReplyDiscussion(ctx, P, w.iid, d.ID, "fixed?"); err != nil {
		t.Fatal(err)
	}
	if err := c.ResolveDiscussion(ctx, P, w.iid, d.ID); err != nil {
		t.Fatal(err)
	}
	ds, err := c.Discussions(ctx, P, w.iid)
	if err != nil || len(ds) != 2 {
		t.Fatalf("the plain note is a thread of its own: %+v, %v", ds, err)
	}
	i := slices.IndexFunc(ds, func(x gitlab.Discussion) bool { return x.ID == d.ID })
	if i < 0 || len(ds[i].Notes) != 2 || !ds[i].Notes[0].Resolved || !ds[i].Notes[1].Resolved || ds[i].Notes[1].Body != "fixed?" {
		t.Errorf("%+v", ds)
	}
	if !reflect.DeepEqual(w.gl.Discussions(P, w.iid), ds) {
		t.Errorf("the API and the test see different threads")
	}
	if notes, err := c.Notes(ctx, P, w.iid); err != nil || len(notes) != 3 {
		t.Errorf("notes of threads are notes: %+v, %v", notes, err)
	}
	if s := w.gl.MergeRequest(P, w.iid).DetailedMergeStatus; s != "mergeable" {
		t.Errorf("merge status %s", s)
	}
	if err := c.ReplyDiscussion(ctx, P, w.iid, "nope", "x"); !gitlab.IsNotFound(err) {
		t.Errorf("no such thread: %v", err)
	}
}

func TestCommitStatuses(t *testing.T) {
	w := newWorld(t)
	c := client(w.gl, w.bot)
	st := func(state string) gitlab.CommitStatus { return gitlab.CommitStatus{Name: "lint", State: state} }
	if err := c.SetCommitStatus(ctx, P, "aaa1", st("running")); err != nil {
		t.Fatal(err)
	}
	err := c.SetCommitStatus(ctx, P, "aaa1", st("running"))
	if status(err) != 400 || !strings.Contains(err.Error(), "Cannot transition status via :run from :running") {
		t.Errorf("running → running: %v", err)
	}
	if err := c.SetCommitStatus(ctx, P, "aaa1", st("success")); err != nil {
		t.Fatal(err)
	}
	if n := len(w.gl.CommitStatuses(P, "aaa1")); n != 1 {
		t.Errorf("running → success is the same job: %d statuses", n)
	}
	if err := c.SetCommitStatus(ctx, P, "aaa1", st("running")); err != nil {
		t.Fatal(err)
	}
	all, err := c.AllCommitStatuses(ctx, P, "aaa1")
	if err != nil || len(all) != 2 || all[0].Status != "success" || all[1].Status != "running" {
		t.Errorf("all %+v, %v", all, err)
	}
	latest, err := c.CommitStatuses(ctx, P, "aaa1")
	if err != nil || len(latest) != 1 || latest[0].Status != "running" || latest[0].Ref != "topics" || latest[0].Author.Username != "lint-bot" {
		t.Errorf("latest %+v, %v", latest, err)
	}
	if !reflect.DeepEqual(w.gl.CommitStatuses(P, "aaa1"), all) {
		t.Errorf("the API and the test see different statuses:\n%+v\n%+v", all, w.gl.CommitStatuses(P, "aaa1"))
	}
	if err := c.SetCommitStatus(ctx, P, "aaa1", st("done")); status(err) != 400 {
		t.Errorf("no such state: %v", err)
	}
	withPipeline := gitlab.CommitStatus{Name: "other", State: "pending", PipelineID: 77, TargetURL: "https://ci/1"}
	if err := c.SetCommitStatus(ctx, P, "c0de", withPipeline); err != nil {
		t.Fatal(err)
	}
	if got := w.gl.CommitStatuses(P, "c0de"); len(got) != 1 || got[0].PipelineID != 77 || got[0].Ref != "main" || got[0].TargetURL != "https://ci/1" {
		t.Errorf("%+v", got)
	}
}

func TestPipelinesAndArtifacts(t *testing.T) {
	w := newWorld(t)
	c := client(w.gl, w.bot)
	w.gl.AddPipeline(P, "main", "m1", "success")
	newest := w.gl.AddPipeline(P, "main", "m2", "running")
	w.gl.AddPipeline(P, "topics", "aaa1", "failed")
	ps, err := c.Pipelines(ctx, P, url.Values{"ref": {"main"}, "per_page": {"1"}})
	if err != nil || len(ps) != 1 || ps[0].ID != newest || ps[0].Status != "running" {
		t.Errorf("%+v, %v", ps, err)
	}

	w.gl.SetArtifact(P, "main", "lint job", "out/state.json", []byte(`{"seen": 3}`))
	if data, err := c.JobArtifact(ctx, P, "main", "lint job", "out/state.json"); err != nil || string(data) != `{"seen": 3}` {
		t.Errorf("%s, %v", data, err)
	}
	if _, err := c.JobArtifact(ctx, P, "main", "other", "out/state.json"); !gitlab.IsNotFound(err) {
		t.Errorf("another job: %v", err)
	}
}

// KeepNote, SetLabel and SetApproval of a linter job, against the fake.
func TestMrciInAPipeline(t *testing.T) {
	w := newWorld(t)
	w.gl.SetCIEnv(t, P, w.iid)
	t.Setenv("MY_LINT_TOKEN", w.bot.Token)
	c, err := mrci.FromEnv("my-lint", "MY_LINT_TOKEN")
	if err != nil {
		t.Fatal(err)
	}
	c.Sleep = func(time.Duration) {}
	head := mrci.Head()
	if head != "aaa1" {
		t.Fatalf("head %q", head)
	}
	key := mrci.MarkerKey(regexp.MustCompile(`<!-- my-lint key=(\w+) -->$`))
	note := func(text, k string) string { return text + "\n\n<!-- my-lint key=" + k + " -->" }
	mine := func() (bodies []string, ids []int) {
		for _, n := range w.gl.Notes(P, w.iid) {
			if n.Author.Username == "lint-bot" && !n.System {
				bodies, ids = append(bodies, n.Body), append(ids, n.ID)
			}
		}
		return bodies, ids
	}

	// Somebody quoting the marker does not make it the tool's note.
	w.gl.AddNote(P, w.iid, "alice", note("pasted", "k1"))
	if err := c.KeepNote(note("2 problems", "k1"), key); err != nil {
		t.Fatal(err)
	}
	bodies, ids := mine()
	if !slices.Equal(bodies, []string{note("2 problems", "k1")}) {
		t.Fatalf("%q", bodies)
	}
	first := ids[0]

	w.gl.ClearRequests()
	if err := c.KeepNote(note("2 problems", "k1"), key); err != nil {
		t.Fatal(err)
	}
	if n := w.gl.Count("POST", "/notes") + w.gl.Count("PUT", "") + w.gl.Count("DELETE", ""); n != 0 {
		t.Errorf("the same note: %d writes", n)
	}

	if err := c.KeepNote(note("2 problems, line 4", "k1"), key); err != nil {
		t.Fatal(err)
	}
	if bodies, ids := mine(); ids[0] != first || !slices.Equal(bodies, []string{note("2 problems, line 4", "k1")}) {
		t.Errorf("the same key: edited in place: %q %v", bodies, ids)
	}

	if err := c.KeepNote(note("all good", "k2"), key); err != nil {
		t.Fatal(err)
	}
	if bodies, ids := mine(); ids[0] == first || !slices.Equal(bodies, []string{note("all good", "k2")}) {
		t.Errorf("a new verdict is posted, the old one goes: %q %v", bodies, ids)
	}
	if n := w.gl.Notes(P, w.iid)[0]; n.Body != note("pasted", "k1") {
		t.Errorf("alice's note goes: %+v", n)
	}

	// Labels: a scoped label replaces its siblings where GitLab does that...
	set := []string{"my-lint::passed", "my-lint::blocked"}
	labels := func(want ...string) {
		t.Helper()
		if got := w.gl.Labels(P, w.iid); !slices.Equal(got, want) {
			t.Errorf("labels %q, want %q", got, want)
		}
	}
	if err := errors.Join(c.SetLabel("my-lint::blocked", set), c.SetLabel("my-lint::passed", set)); err != nil {
		t.Fatal(err)
	}
	labels("team::infra", "my-lint::passed")
	// ...and where it does not, the explicit removal does it.
	w.gl.SetScopedLabels(false)
	if err := c.SetLabel("my-lint::blocked", set); err != nil {
		t.Fatal(err)
	}
	labels("team::infra", "my-lint::blocked")
	w.gl.ClearRequests()
	if err := c.SetLabel("my-lint::blocked", set); err != nil || w.gl.Count("PUT", "") != 0 {
		t.Errorf("right already, nothing written: %v", err)
	}
	if err := c.SetLabel("", set); err != nil {
		t.Fatal(err)
	}
	labels("team::infra")

	// GitLab's scoped labels, without mrci's removal.
	w.gl.SetScopedLabels(true)
	bot := client(w.gl, w.bot)
	if err := errors.Join(bot.AddLabel(ctx, P, w.iid, "team::platform"), bot.AddLabel(ctx, P, w.iid, "plain")); err != nil {
		t.Fatal(err)
	}
	labels("team::platform", "plain")
	w.gl.SetScopedLabels(false)
	if err := bot.AddLabel(ctx, P, w.iid, "team::infra"); err != nil {
		t.Fatal(err)
	}
	labels("team::platform", "plain", "team::infra")

	// The approval.
	outcome := func(want bool, sha string) mrci.Outcome {
		t.Helper()
		a, err := c.SetApprovalOutcome(want, sha)
		if err != nil {
			t.Fatalf("%v %s: %v", want, sha, err)
		}
		return a.Outcome
	}
	if o := outcome(true, head); o != mrci.OutcomeGiven || !slices.Equal(w.gl.ApprovedBy(P, w.iid), []string{"lint-bot"}) {
		t.Errorf("approve: %s", o)
	}
	if o := outcome(false, head); o != mrci.OutcomeRemoved {
		t.Errorf("withdraw: %s", o)
	}
	if o := outcome(false, head); o != mrci.OutcomeNothing {
		t.Errorf("withdraw again: %s", o)
	}

	// GitLab approved and the answer got lost: the retry gets 401, the
	// approval is there.
	w.gl.AddFault(gitlabtest.Fault{Method: "POST", Path: "/approve", LoseAnswer: true})
	if o := outcome(true, head); o != mrci.OutcomeAlready || w.gl.Count("POST", "/approve") != 3 {
		t.Errorf("a lost answer: %s after %d approvals", o, w.gl.Count("POST", "/approve"))
	}

	// A push during the job: the approvals go, and the job that checked the
	// previous head leaves the merge request alone.
	w.gl.Push(P, w.iid, "aaa2")
	if by := w.gl.ApprovedBy(P, w.iid); len(by) != 0 {
		t.Errorf("approvals after a push: %v", by)
	}
	if a, err := c.SetApprovalOutcome(true, head); a != (mrci.Approval{Outcome: mrci.OutcomeStale}) || err != nil || w.gl.Count("POST", "/approve") != 3 {
		t.Errorf("a push during the job: %+v, %v", a, err)
	}

	// The approval of the previous head is still there until GitLab's
	// reset job runs: it is withdrawn and given again for the new head.
	if _, err := c.SetApproval(true, "aaa2"); err != nil {
		t.Fatal(err)
	}
	w.gl.PushResetLater(P, w.iid, "aaa3")
	if by := w.gl.ApprovedBy(P, w.iid); !slices.Equal(by, []string{"lint-bot"}) {
		t.Errorf("the stale approval: %v", by)
	}
	w.gl.ClearRequests()
	if o := outcome(true, "aaa3"); o != mrci.OutcomeGiven || w.gl.Count("POST", "/unapprove") != 1 {
		t.Errorf("a stale approval: %s", o)
	}
	w.gl.ResetApprovals(P, w.iid)
	if by := w.gl.ApprovedBy(P, w.iid); !slices.Equal(by, []string{"lint-bot"}) {
		t.Errorf("given for the head, the reset keeps it: %v", by)
	}
}

func TestPages(t *testing.T) {
	w := newWorld(t)
	w.gl.SetMaxPerPage(2)
	for i := range 5 {
		w.gl.AddNote(P, w.iid, "alice", fmt.Sprintf("note %d", i))
	}
	notes, err := client(w.gl, w.bot).Notes(ctx, P, w.iid)
	if err != nil {
		t.Fatal(err)
	}
	var bodies []string
	for _, n := range notes {
		bodies = append(bodies, n.Body)
	}
	if !slices.Equal(bodies, []string{"note 0", "note 1", "note 2", "note 3", "note 4"}) {
		t.Errorf("%q", bodies)
	}
	if n := w.gl.Count("GET", "/notes"); n != 3 {
		t.Errorf("five notes, pages of two: %d requests", n)
	}
	reqs := w.gl.Requests()
	if r := reqs[len(reqs)-1]; r.Param("page") != "3" || r.Param("per_page") != "100" {
		t.Errorf("the last page: %s", r.Query)
	}
}

func TestFaults(t *testing.T) {
	w := newWorld(t)
	c := client(w.gl, w.bot)
	var mu sync.Mutex
	var slept []time.Duration
	c.Sleep = func(_ context.Context, d time.Duration) error {
		mu.Lock()
		defer mu.Unlock()
		slept = append(slept, d)
		return nil
	}
	c.Retry.MaxRetryAfter = time.Minute

	w.gl.AddFault(gitlabtest.Fault{Method: "GET", Path: "/merge_requests/1", Status: 503, Times: 2, RetryAfter: "9"})
	if mr, err := c.MergeRequest(ctx, P, w.iid); err != nil || mr.IID != 1 {
		t.Errorf("%+v, %v", mr, err)
	}
	if !slices.Equal(slept, []time.Duration{9 * time.Second, 9 * time.Second}) || w.gl.Count("GET", "/merge_requests/1") != 3 {
		t.Errorf("slept %v", slept)
	}

	// A write is not retried; the fault did not do it.
	w.gl.AddFault(gitlabtest.Fault{Method: "POST", Path: "/notes"})
	if err := c.CreateNote(ctx, P, w.iid, "x"); status(err) != 502 || len(w.gl.Notes(P, w.iid)) != 0 {
		t.Errorf("%v, %+v", err, w.gl.Notes(P, w.iid))
	}

	// A lost answer: it is done all the same.
	w.gl.AddFault(gitlabtest.Fault{Method: "POST", Path: "/notes", LoseAnswer: true})
	if err := c.CreateNote(ctx, P, w.iid, "x"); err == nil || len(w.gl.Notes(P, w.iid)) != 1 {
		t.Errorf("%v, %+v", err, w.gl.Notes(P, w.iid))
	}

	// Every time.
	w.gl.AddFault(gitlabtest.Fault{Path: "/diffs", Times: -1})
	for range 3 {
		if _, err := c.Diffs(ctx, P, w.iid); status(err) != 502 {
			t.Errorf("diffs: %v", err)
		}
	}

	// Slow, and answered.
	w.gl.AddFault(gitlabtest.Fault{Method: "GET", Path: "/user", Delay: 10 * time.Millisecond, Slow: true})
	before := w.gl.Count("GET", "/user")
	if u, err := c.CurrentUser(ctx); err != nil || u.Username != "lint-bot" || w.gl.Count("GET", "/user") != before+1 {
		t.Errorf("a slow answer, the first: %+v, %v", u, err)
	}

	// Slow: the client's timeout.
	w.gl.AddFault(gitlabtest.Fault{Method: "GET", Path: "/user", Delay: 300 * time.Millisecond, Slow: true})
	c.HTTP = &http.Client{Timeout: 50 * time.Millisecond}
	c.Retry = gitlab.Retry{}
	if _, err := c.CurrentUser(ctx); err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Errorf("a slow GitLab: %v", err)
	}
	c.HTTP = nil
	if u, err := c.CurrentUser(ctx); err != nil || u.Username != "lint-bot" {
		t.Errorf("one fault, one request: %+v, %v", u, err)
	}
}

func TestHandlersComeFirst(t *testing.T) {
	w := newWorld(t)
	w.gl.Handle(func(r *gitlabtest.Request) *gitlabtest.Response {
		if r.Path == "/api/v4/version" {
			return gitlabtest.JSON(200, map[string]string{"version": "18.6.0"})
		}
		return nil
	})
	w.gl.Handle(func(r *gitlabtest.Request) *gitlabtest.Response {
		if r.Method == "GET" && strings.HasSuffix(r.Path, "/merge_requests/1") && r.User == "alice" {
			return &gitlabtest.Response{Status: 403, Body: []byte(`{"message":"403 Forbidden"}`)}
		}
		return nil
	})
	w.gl.Handle(func(r *gitlabtest.Request) *gitlabtest.Response {
		if strings.HasSuffix(r.Path, "/boom") {
			panic("a handler's bug")
		}
		return nil
	})
	c := client(w.gl, w.bot)
	var v struct {
		Version string `json:"version"`
	}
	if _, err := c.Do(ctx, "GET", "/version", nil, nil, &v); err != nil || v.Version != "18.6.0" {
		t.Errorf("%+v, %v", v, err)
	}
	if _, err := c.MergeRequest(ctx, P, w.iid); err != nil {
		t.Error(err)
	}
	if _, err := client(w.gl, w.alice).MergeRequest(ctx, P, w.iid); status(err) != 403 {
		t.Errorf("alice: %v", err)
	}
	c.Retry = gitlab.Retry{}
	if _, err := c.Do(ctx, "GET", "/boom", nil, nil, nil); status(err) != 500 || !strings.Contains(err.Error(), "a handler's bug") {
		t.Errorf("a panic: %v", err)
	}
}

func TestCIEnv(t *testing.T) {
	w := newWorld(t)
	env := w.gl.CIEnv(P, w.iid)
	for k, want := range map[string]string{
		"CI_API_V4_URL":                       w.gl.API(),
		"CI_PROJECT_PATH":                     P,
		"CI_MERGE_REQUEST_IID":                "1",
		"CI_MERGE_REQUEST_SOURCE_BRANCH_NAME": "topics",
		"CI_MERGE_REQUEST_TARGET_BRANCH_NAME": "main",
		"CI_MERGE_REQUEST_DIFF_BASE_SHA":      "b45e",
		"CI_MERGE_REQUEST_SOURCE_BRANCH_SHA":  "aaa1",
	} {
		if env[k] != want {
			t.Errorf("%s=%q, want %q", k, env[k], want)
		}
	}
	w.gl.SetCIEnv(t, P, w.iid)
	if _, err := mrci.FromEnv("my-lint", "NOPE"); err == nil || err.Error() != "NOPE is not set" {
		t.Errorf("no token: %v", err)
	}
}

func TestAddMergeRequestDefaults(t *testing.T) {
	gl := gitlabtest.New(t)
	gl.AddUser("first")
	gl.AddUser("second")
	gl.AddProject(P)
	gl.SetDefaultBranch(P, "trunk")
	gl.SetBranch(P, "trunk", "t0")
	one := gl.AddMergeRequest(P, gitlabtest.NewMergeRequest{})
	two := gl.AddMergeRequest(P, gitlabtest.NewMergeRequest{Author: "second", Draft: true})
	if one != 1 || two != 2 {
		t.Fatalf("iids %d %d", one, two)
	}
	mr := gl.MergeRequest(P, one)
	if mr.TargetBranch != "trunk" || mr.DiffRefs.BaseSHA != "t0" || mr.SHA == "" || mr.Labels == nil {
		t.Errorf("%+v", mr)
	}
	if env := gl.CIEnv(P, two); env["CI_MERGE_REQUEST_SOURCE_BRANCH_NAME"] != "feature-2" {
		t.Errorf("%v", env)
	}
	if s := gl.MergeRequest(P, two).DetailedMergeStatus; s != "draft_status" {
		t.Errorf("draft: %s", s)
	}
	var mrs []struct {
		IID    int `json:"iid"`
		Author struct {
			Username string `json:"username"`
		} `json:"author"`
	}
	c := gitlab.New(gl.URL(), gitlab.StaticToken(gl.AddUser("bot").Token))
	if _, err := c.Do(ctx, "GET", "/projects/group%2Fapp/merge_requests", url.Values{"sort": {"asc"}}, nil, &mrs); err != nil {
		t.Fatal(err)
	}
	if len(mrs) != 2 || mrs[0].Author.Username != "first" || mrs[1].Author.Username != "second" {
		t.Errorf("%+v", mrs)
	}
	// Changing the title moves it out of draft, as in GitLab.
	if err := c.UpdateMergeRequest(ctx, P, two, map[string]any{"title": "Ready", "state_event": "close"}); err != nil {
		t.Fatal(err)
	}
	if mr := gl.MergeRequest(P, two); mr.Draft || mr.State != "closed" {
		t.Errorf("%+v", mr)
	}
}

func TestTestMistakesPanic(t *testing.T) {
	gl := gitlabtest.New(t)
	for _, tc := range []struct {
		want string
		f    func()
	}{
		{"gitlabtest: no project nope", func() { gl.Labels("nope", 1) }},
		{"gitlabtest: add a user first", func() { gl.AddProject(P); gl.AddMergeRequest(P, gitlabtest.NewMergeRequest{}) }},
		{"gitlabtest: no merge request group/app!1", func() { gl.Labels(P, 1) }},
		{"gitlabtest: no user ghost", func() { gl.AddMergeRequest(P, gitlabtest.NewMergeRequest{Author: "ghost"}) }},
		{"gitlabtest: no project nope", func() { gl.Push("nope", 1, "x") }},
	} {
		func() {
			defer func() {
				if p := recover(); fmt.Sprint(p) != tc.want {
					t.Errorf("%v, want %s", p, tc.want)
				}
			}()
			tc.f()
		}()
	}
	// The fake still answers after the test's mistakes.
	if _, err := gitlab.New(gl.URL(), gitlab.StaticToken(gl.AddUser("bot").Token)).CurrentUser(ctx); err != nil {
		t.Error(err)
	}
}
