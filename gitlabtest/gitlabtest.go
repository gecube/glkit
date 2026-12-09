// Package gitlabtest is a fake GitLab for tests: the REST API v4 endpoints
// that packages gitlab and mrci call, served from memory on a local port,
// with the state a test sets up and reads back. Standard library only.
//
// It keeps what GitLab keeps and answers as GitLab answers where tools trip:
// an approval for a sha that is not the head (an empty one included) is
// refused with 409, a second approval with 401, withdrawing one that is not
// there with 404; only a note's author may edit or delete it; a scoped label
// replaces its siblings; lists come in pages with X-Next-Page; a commit
// status cannot go from running to running. A Fault makes it fail the way
// GitLab does on a bad day, including the worst one: doing the write and
// losing the answer.
//
// The test-side methods panic on a project, merge request or user that does
// not exist: that is a mistake in the test.
package gitlabtest

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/gecube/glkit/gitlab"
)

// Account is a user of the fake GitLab, with the token that authenticates as
// them.
type Account struct {
	ID       int
	Username string
	// Token goes into PRIVATE-TOKEN (or Authorization: Bearer).
	Token string
}

// NewMergeRequest is a merge request for AddMergeRequest. Empty fields get
// defaults: the first user as the author, feature-<iid> into the project's
// default branch, a head made up from the iid, the default branch's head as
// the base.
type NewMergeRequest struct {
	Author       string
	Title        string
	SourceBranch string
	TargetBranch string
	// SHA is the head commit; BaseSHA the commit the diff is taken from.
	SHA     string
	BaseSHA string
	Draft   bool
	Labels  []string
	// Diffs are the changed files, for /diffs.
	Diffs []gitlab.Diff
}

// Request is a request the fake GitLab got.
type Request struct {
	Method string
	// Path is as sent, escapes kept, such as
	// /api/v4/projects/group%2Fapp/merge_requests/7/notes.
	Path string
	// Query is as sent.
	Query  string
	Header http.Header
	Body   []byte
	// User is the username the token is, "" when it is nobody's.
	User string
}

// Route is "METHOD /path", as in POST /api/v4/projects/1/merge_requests/7/notes.
func (r *Request) Route() string { return r.Method + " " + r.Path }

// Param is the decoded value of a query parameter.
func (r *Request) Param(name string) string {
	q, _ := url.ParseQuery(r.Query)
	return q.Get(name)
}

// Decode reads the JSON body into v.
func (r *Request) Decode(v any) error { return json.Unmarshal(r.Body, v) }

// Response is an answer of a Handle function.
type Response struct {
	Status int
	Header http.Header
	Body   []byte
}

// JSON is an answer with v as JSON.
func JSON(status int, v any) *Response {
	b, err := json.Marshal(v)
	if err != nil {
		panic(fmt.Sprintf("gitlabtest: %v", err))
	}
	return &Response{Status: status, Header: http.Header{"Content-Type": {"application/json"}}, Body: b}
}

// Fault makes requests fail: those of Method whose path ends with Path (""
// matches every path), the next Times of them.
type Fault struct {
	Method string
	// Path is a suffix of the request's path, escapes kept, such as
	// /approve or /merge_requests/1.
	Path string
	// Status is the failure's status; 0 means 502.
	Status int
	// Times is how many requests fail: 0 means one, a negative number all.
	Times int
	// LoseAnswer does the request, then answers with the failure: GitLab
	// wrote it, the answer got lost on the way.
	LoseAnswer bool
	// RetryAfter, if set, goes with the failure as Retry-After.
	RetryAfter string
	// Delay is waited before answering.
	Delay time.Duration
	// Slow answers as usual after Delay: GitLab slow, not failing, for a
	// client's timeout.
	Slow bool
}

func (f *Fault) matches(method, path string) bool {
	return f.Times != 0 && (f.Method == "" || equalFold(f.Method, method)) && hasSuffix(path, f.Path)
}

func (f *Fault) status() int {
	if f.Status == 0 {
		return http.StatusBadGateway
	}
	return f.Status
}

// GitLab is a fake GitLab on a local port.
type GitLab struct {
	srv *httptest.Server
	mu  sync.Mutex
	st  state
}

// New starts a fake GitLab that stops when the test ends.
func New(tb testing.TB) *GitLab {
	tb.Helper()
	g := NewServer()
	tb.Cleanup(g.Close)
	return g
}

// NewServer starts a fake GitLab on a free port of 127.0.0.1; Close stops it.
func NewServer() *GitLab {
	g := &GitLab{st: state{scopedLabels: true, maxPerPage: 100}}
	g.srv = httptest.NewServer(http.HandlerFunc(g.serve))
	g.st.url = g.srv.URL
	return g
}

// Close stops the server, waiting for the requests it is answering.
func (g *GitLab) Close() { g.srv.Close() }

// URL is the instance's URL, such as http://127.0.0.1:41235: for gitlab.New.
func (g *GitLab) URL() string { return g.srv.URL }

// API is the root of the REST API, URL and /api/v4: for gitlab.Client.API
// and mrci.Client.API.
func (g *GitLab) API() string { return g.srv.URL + "/api/v4" }

func (g *GitLab) lock() *state {
	g.mu.Lock()
	return &g.st
}

func (g *GitLab) unlock() { g.mu.Unlock() }

// AddUser adds a user and returns it with its token.
func (g *GitLab) AddUser(username string) Account {
	s := g.lock()
	defer g.unlock()
	id := s.id()
	a := Account{ID: id, Username: username, Token: fmt.Sprintf("glpat-test-%d-%s", id, username)}
	s.users = append(s.users, a)
	return a
}

// AddProject adds a project at its full path, such as group/app, with the
// default branch main, and returns its id.
func (g *GitLab) AddProject(path string) int64 {
	s := g.lock()
	defer g.unlock()
	id := int64(s.id())
	s.projects = append(s.projects, &projectRec{
		id:                   id,
		path:                 path,
		defaultBranch:        "main",
		branches:             map[string]string{"main": fmt.Sprintf("%040x", id)},
		resetApprovalsOnPush: true,
		artifacts:            map[artifactKey][]byte{},
	})
	return id
}

// SetDefaultBranch sets the project's default branch.
func (g *GitLab) SetDefaultBranch(project, branch string) {
	s := g.lock()
	defer g.unlock()
	s.project(project).defaultBranch = branch
}

// SetBranch points a branch at a commit, adding the branch if it is new.
func (g *GitLab) SetBranch(project, branch, sha string) {
	s := g.lock()
	defer g.unlock()
	s.project(project).branches[branch] = sha
}

// SetResetApprovalsOnPush says whether a push removes the approvals of a
// merge request; on by default, as GitLab's "Remove all approvals when
// commits are added".
func (g *GitLab) SetResetApprovalsOnPush(project string, on bool) {
	s := g.lock()
	defer g.unlock()
	s.project(project).resetApprovalsOnPush = on
}

// SetScopedLabels says whether a scoped label (scope::value) replaces the
// others of its scope, as in GitLab Premium; on by default.
func (g *GitLab) SetScopedLabels(on bool) {
	s := g.lock()
	defer g.unlock()
	s.scopedLabels = on
}

// SetMaxPerPage sets the largest page the fake serves, 100 by default: a
// small one makes a test go through the pages.
func (g *GitLab) SetMaxPerPage(n int) {
	s := g.lock()
	defer g.unlock()
	s.maxPerPage = max(n, 1)
}

// AddMergeRequest opens a merge request and returns its iid.
func (g *GitLab) AddMergeRequest(project string, nm NewMergeRequest) int {
	s := g.lock()
	defer g.unlock()
	var author int
	switch {
	case nm.Author != "":
		author = s.userByName(nm.Author).ID
	case len(s.users) > 0:
		author = s.users[0].ID
	default:
		panic("gitlabtest: add a user first")
	}
	now := s.now()
	id := s.id()
	p := s.project(project)
	iid := 1
	for _, m := range p.mrs {
		iid = max(iid, m.mr.IID+1)
	}
	sha := or(nm.SHA, fmt.Sprintf("%040x", 0xa0000+iid))
	base := or(nm.BaseSHA, p.branches[p.defaultBranch])
	source := or(nm.SourceBranch, fmt.Sprintf("feature-%d", iid))
	p.branches[source] = sha
	labels := slices.Clone(nm.Labels)
	if labels == nil {
		labels = []string{}
	}
	p.mrs = append(p.mrs, &mrRec{
		mr: gitlab.MergeRequest{
			ProjectID:    p.id,
			IID:          iid,
			State:        "opened",
			Draft:        nm.Draft,
			SHA:          sha,
			TargetBranch: or(nm.TargetBranch, p.defaultBranch),
			UpdatedAt:    now,
			WebURL:       fmt.Sprintf("%s/%s/-/merge_requests/%d", s.url, p.path, iid),
			DiffRefs:     gitlab.DiffRefs{BaseSHA: base, HeadSHA: sha, StartSHA: base},
			Labels:       labels,
		},
		id:           id,
		author:       author,
		title:        or(nm.Title, fmt.Sprintf("Merge request %d", iid)),
		sourceBranch: source,
		diffs:        slices.Clone(nm.Diffs),
	})
	return iid
}

// UpdateMergeRequest changes the merge request as GitLab shows it: state,
// draft, labels, conflicts, detailed_merge_status, the head pipeline...
// UpdatedAt moves on unless f sets it. Use Push for the head.
func (g *GitLab) UpdateMergeRequest(project string, iid int, f func(*gitlab.MergeRequest)) {
	s := g.lock()
	defer g.unlock()
	m := s.mr(project, iid)
	before := s.mergeStatus(m)
	mr := m.mr
	mr.Labels = slices.Clone(mr.Labels)
	mr.DetailedMergeStatus = before
	f(&mr)
	if mr.DetailedMergeStatus != before {
		m.mergeStatus = mr.DetailedMergeStatus
	}
	mr.DetailedMergeStatus = ""
	if mr.UpdatedAt.Equal(m.mr.UpdatedAt) {
		mr.UpdatedAt = s.now()
	}
	if mr.Labels == nil {
		mr.Labels = []string{}
	}
	m.mr = mr
}

// Push pushes sha to the merge request's source branch. With approvals
// reset on push (the default) the earlier approvals go at once.
func (g *GitLab) Push(project string, iid int, sha string) {
	g.PushResetLater(project, iid, sha)
	s := g.lock()
	defer g.unlock()
	if s.project(project).resetApprovalsOnPush {
		s.resetApprovals(s.mr(project, iid))
	}
}

// PushResetLater pushes sha and leaves the earlier approvals for
// ResetApprovals: GitLab removes them in a background job some seconds after
// the push (gitlab-org/gitlab#373846), and a quick tool sees them meanwhile.
func (g *GitLab) PushResetLater(project string, iid int, sha string) {
	s := g.lock()
	defer g.unlock()
	m := s.mr(project, iid)
	m.mr.SHA = sha
	m.mr.DiffRefs.HeadSHA = sha
	m.mr.UpdatedAt = s.now()
	s.project(project).branches[m.sourceBranch] = sha
}

// ResetApprovals removes the approvals given for an earlier head, as
// GitLab's reset job does.
func (g *GitLab) ResetApprovals(project string, iid int) {
	s := g.lock()
	defer g.unlock()
	s.resetApprovals(s.mr(project, iid))
}

// SetApprovalRules sets the approval rules of the merge request. The fake
// works out who approved each from the approvals: anybody for rule type
// any_approver, else those of EligibleApprovers (by username, or by ID when
// set).
func (g *GitLab) SetApprovalRules(project string, iid int, rules []gitlab.ApprovalRule) {
	s := g.lock()
	defer g.unlock()
	s.mr(project, iid).rules = slices.Clone(rules)
}

// Approve approves the merge request's head as username.
func (g *GitLab) Approve(project string, iid int, username string) {
	s := g.lock()
	defer g.unlock()
	uid := s.userByName(username).ID
	m := s.mr(project, iid)
	m.approvals = slices.DeleteFunc(m.approvals, func(a approval) bool { return a.user == uid })
	m.approvals = append(m.approvals, approval{user: uid, sha: m.mr.SHA})
}

// AddNote writes a note as username, such as a person pasting a tool's
// marker, and returns its id.
func (g *GitLab) AddNote(project string, iid int, username, body string) int {
	s := g.lock()
	defer g.unlock()
	return s.addNote(s.mr(project, iid), s.userByName(username).ID, body, false)
}

// MergeRequest is the merge request as the API shows it.
func (g *GitLab) MergeRequest(project string, iid int) gitlab.MergeRequest {
	s := g.lock()
	defer g.unlock()
	m := s.mr(project, iid)
	mr := m.mr
	mr.Labels = slices.Clone(mr.Labels)
	mr.DetailedMergeStatus = s.mergeStatus(m)
	return mr
}

// Labels are the labels of the merge request.
func (g *GitLab) Labels(project string, iid int) []string {
	s := g.lock()
	defer g.unlock()
	return slices.Clone(s.mr(project, iid).mr.Labels)
}

// Notes are the notes of the merge request, oldest first, GitLab's own and
// those of threads included.
func (g *GitLab) Notes(project string, iid int) []gitlab.Note {
	s := g.lock()
	defer g.unlock()
	var out []gitlab.Note
	for _, n := range s.mr(project, iid).notes {
		out = append(out, gitlab.Note{ID: n.id, Body: n.body, System: n.system, Author: s.user(n.author)})
	}
	return out
}

// ApprovedBy are the users who approved the merge request, in the order
// they did.
func (g *GitLab) ApprovedBy(project string, iid int) []string {
	s := g.lock()
	defer g.unlock()
	var out []string
	for _, a := range s.mr(project, iid).approvals {
		out = append(out, s.user(a.user).Username)
	}
	return out
}

// Discussions are the threads of the merge request as the API lists them: a
// thread of its own for each plain note.
func (g *GitLab) Discussions(project string, iid int) []gitlab.Discussion {
	s := g.lock()
	defer g.unlock()
	var out []gitlab.Discussion
	for _, d := range s.discussions(s.mr(project, iid)) {
		out = append(out, roundTrip[gitlab.Discussion](d))
	}
	return out
}

// CommitStatuses are the statuses set on commit sha, oldest first.
func (g *GitLab) CommitStatuses(project, sha string) []gitlab.CommitStatus {
	s := g.lock()
	defer g.unlock()
	var out []gitlab.CommitStatus
	for _, st := range s.project(project).statuses {
		if st.sha == sha {
			out = append(out, st.st)
		}
	}
	return out
}

// AddPipeline adds a pipeline on ref and returns its id.
func (g *GitLab) AddPipeline(project, ref, sha, status string) int {
	s := g.lock()
	defer g.unlock()
	id := s.id()
	p := s.project(project)
	p.pipelines = append(p.pipelines, pipelineRec{ref: ref, p: gitlab.Pipeline{ID: id, SHA: sha, Status: status}})
	return id
}

// SetArtifact stores a file of the artifacts of the latest successful job
// named job on ref.
func (g *GitLab) SetArtifact(project, ref, job, path string, data []byte) {
	s := g.lock()
	defer g.unlock()
	s.project(project).artifacts[artifactKey{ref, job, path}] = slices.Clone(data)
}

// CIEnv are the CI/CD variables of a merge request pipeline of the merge
// request, as mrci.FromEnv and mrci.Head read them. The token variable is
// the test's to add.
func (g *GitLab) CIEnv(project string, iid int) map[string]string {
	s := g.lock()
	defer g.unlock()
	p := s.project(project)
	m := s.mr(project, iid)
	return map[string]string{
		"CI_SERVER_URL":                       s.url,
		"CI_API_V4_URL":                       s.url + "/api/v4",
		"CI_PROJECT_ID":                       strconv.FormatInt(p.id, 10),
		"CI_PROJECT_PATH":                     p.path,
		"CI_DEFAULT_BRANCH":                   p.defaultBranch,
		"CI_PIPELINE_SOURCE":                  "merge_request_event",
		"CI_MERGE_REQUEST_IID":                strconv.Itoa(iid),
		"CI_MERGE_REQUEST_SOURCE_BRANCH_NAME": m.sourceBranch,
		"CI_MERGE_REQUEST_TARGET_BRANCH_NAME": m.mr.TargetBranch,
		"CI_MERGE_REQUEST_DIFF_BASE_SHA":      m.mr.DiffRefs.BaseSHA,
		"CI_MERGE_REQUEST_SOURCE_BRANCH_SHA":  m.mr.SHA,
		"CI_COMMIT_SHA":                       m.mr.SHA,
	}
}

// SetCIEnv sets CIEnv's variables for the rest of the test, with tb.Setenv.
func (g *GitLab) SetCIEnv(tb testing.TB, project string, iid int) {
	tb.Helper()
	for k, v := range g.CIEnv(project, iid) {
		tb.Setenv(k, v)
	}
}

// Requests are the requests so far, oldest first.
func (g *GitLab) Requests() []Request {
	s := g.lock()
	defer g.unlock()
	return slices.Clone(s.log)
}

// ClearRequests forgets the requests so far.
func (g *GitLab) ClearRequests() {
	s := g.lock()
	defer g.unlock()
	s.log = nil
}

// Count says how many requests of method had a path ending with pathSuffix.
func (g *GitLab) Count(method, pathSuffix string) int {
	s := g.lock()
	defer g.unlock()
	n := 0
	for _, r := range s.log {
		if equalFold(r.Method, method) && hasSuffix(r.Path, pathSuffix) {
			n++
		}
	}
	return n
}

// AddFault adds a fault; faults are tried in the order they were added.
func (g *GitLab) AddFault(f Fault) {
	if f.Times == 0 {
		f.Times = 1
	}
	s := g.lock()
	defer g.unlock()
	s.faults = append(s.faults, &f)
}

// Handle answers requests the fake does not serve, or serves differently:
// f sees each request first, and its answer, unless nil, is the answer.
func (g *GitLab) Handle(f func(*Request) *Response) {
	s := g.lock()
	defer g.unlock()
	s.handlers = append(s.handlers, f)
}

func or(s, otherwise string) string {
	if s == "" {
		return otherwise
	}
	return s
}

// roundTrip converts v to T through JSON, as a client would read it.
func roundTrip[T any](v any) T {
	var out T
	b, err := json.Marshal(v)
	if err == nil {
		err = json.Unmarshal(b, &out)
	}
	if err != nil {
		panic(fmt.Sprintf("gitlabtest: %v", err))
	}
	return out
}
