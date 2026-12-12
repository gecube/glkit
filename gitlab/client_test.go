package gitlab

import (
	"context"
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
	"sync"
	"testing"
	"time"
)

func TestClient(t *testing.T) {
	var noteBody map[string]string
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v4/projects/42/merge_requests/7", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, `{"iid": 7, "state": "opened", "draft": false, "sha": "abc",
			"detailed_merge_status": "approvals_syncing",
			"diff_refs": {"base_sha": "b45e", "head_sha": "abc", "start_sha": "s7a7"}}`)
	})
	mux.HandleFunc("GET /api/v4/projects/42/merge_requests/7/approval_state", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, `{"approval_rules_overwritten": false, "rules": [
			{"name": "All Members", "rule_type": "any_approver", "section": null, "approvals_required": 1,
			 "approved": true, "approved_by": [{"username": "alice"}], "eligible_approvers": []},
			{"name": "tst/topics/", "rule_type": "code_owner", "section": "gate",
			 "approvals_required": 1, "approved": false, "approved_by": [],
			 "eligible_approvers": [{"username": "gate-bot"}]}]}`)
	})
	mux.HandleFunc("GET /api/v4/projects/42/merge_requests/7/diffs", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("per_page") != "100" {
			t.Errorf("diffs: per_page %q", r.URL.Query().Get("per_page"))
		}
		switch r.URL.Query().Get("page") {
		case "1":
			w.Header().Set("X-Next-Page", "2")
			_, _ = fmt.Fprint(w, `[{"old_path": "a.tf", "new_path": "a.tf"}]`)
		case "2":
			w.Header().Set("X-Next-Page", "")
			_, _ = fmt.Fprint(w, `[{"old_path": "t/x.tf.yaml", "new_path": "t/x.tf.yaml", "new_file": true, "diff": "@@ -0,0 +1 @@\n+x\n"}]`)
		default:
			t.Errorf("diffs: page %q", r.URL.Query().Get("page"))
		}
	})
	mux.HandleFunc("GET /api/v4/projects/42/merge_requests", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("state") != "opened" || r.URL.Query().Get("per_page") != "100" {
			t.Errorf("merge requests: query %q", r.URL.RawQuery)
		}
		_, _ = fmt.Fprint(w, `[{"project_id": 42, "iid": 7, "state": "opened", "draft": true, "sha": "abc"},
			{"project_id": 42, "iid": 9, "state": "opened", "draft": false, "sha": "def"}]`)
	})
	mux.HandleFunc("GET /api/v4/projects/42/repository/commits/abc/statuses", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Has("all") {
			t.Errorf("statuses: query %q, want the latest of each name", r.URL.RawQuery)
		}
		_, _ = fmt.Fprint(w, `[{"name": "atlantis/plan", "status": "success", "description": "0/0 projects planned successfully."},
			{"name": "atlantis/plan: topics-and-acl", "status": "failed", "description": "Plan failed.", "allow_failure": true}]`)
	})
	mux.HandleFunc("POST /api/v4/projects/42/merge_requests/7/notes", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Content-Type") != "application/json" {
			t.Errorf("notes: Content-Type %q", r.Header.Get("Content-Type"))
		}
		if err := json.NewDecoder(r.Body).Decode(&noteBody); err != nil {
			t.Errorf("notes: %v", err)
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = fmt.Fprint(w, `{"id": 1}`)
	})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("PRIVATE-TOKEN") != "tok" {
			http.Error(w, `{"message":"401 Unauthorized"}`, http.StatusUnauthorized)
			return
		}
		mux.ServeHTTP(w, r)
	}))
	defer srv.Close()

	ctx := context.Background()
	c := New(srv.URL+"/", StaticToken("tok"))

	mr, err := c.MergeRequest(ctx, "42", 7)
	if err != nil {
		t.Fatal(err)
	}
	if mr.SHA != "abc" || mr.DiffRefs.BaseSHA != "b45e" || mr.DiffRefs.StartSHA != "s7a7" || mr.DetailedMergeStatus != "approvals_syncing" {
		t.Errorf("merge request: %+v", mr)
	}

	state, err := c.ApprovalState(ctx, "42", 7)
	if err != nil {
		t.Fatal(err)
	}
	if len(state.Rules) != 2 || state.Rules[1].Section != "gate" ||
		state.Rules[1].EligibleApprovers[0].Username != "gate-bot" || !state.Rules[0].Approved {
		t.Errorf("approval state: %+v", state)
	}

	diffs, err := c.Diffs(ctx, "42", 7)
	if err != nil {
		t.Fatal(err)
	}
	if len(diffs) != 2 || !diffs[1].NewFile || diffs[1].Diff != "@@ -0,0 +1 @@\n+x\n" {
		t.Errorf("diffs over two pages: %+v", diffs)
	}

	open, err := c.OpenMergeRequests(ctx, "42")
	if err != nil {
		t.Fatal(err)
	}
	if len(open) != 2 || open[0].ProjectID != 42 || !open[0].Draft || open[1].IID != 9 || open[1].SHA != "def" {
		t.Errorf("open merge requests: %+v", open)
	}

	statuses, err := c.CommitStatuses(ctx, "42", "abc")
	if err != nil {
		t.Fatal(err)
	}
	if len(statuses) != 2 || statuses[1].Name != "atlantis/plan: topics-and-acl" || statuses[1].Status != "failed" || !statuses[1].AllowFailure {
		t.Errorf("commit statuses: %+v", statuses)
	}

	if err := c.CreateNote(ctx, "42", 7, "atlantis plan -p topics-and-acl"); err != nil {
		t.Fatal(err)
	}
	if noteBody["body"] != "atlantis plan -p topics-and-acl" {
		t.Errorf("note body: %v", noteBody)
	}

	var apiErr *APIError
	if _, err := c.MergeRequest(ctx, "42", 8); !errors.As(err, &apiErr) || apiErr.Status != http.StatusNotFound || !IsNotFound(err) {
		t.Errorf("unknown merge request: %v, want a 404 APIError", err)
	}
	if _, err := New(srv.URL, StaticToken("wrong")).CurrentUser(ctx); !errors.As(err, &apiErr) || apiErr.Status != http.StatusUnauthorized {
		t.Errorf("wrong token: %v, want a 401 APIError", err)
	}
}

// The endpoints of a review bot: threads on the diff, statuses it sets,
// labels, approvals, its state in a job artifact.
func TestReviewBotEndpoints(t *testing.T) {
	type call struct {
		method, path, query string
		body                map[string]any
	}
	var mu sync.Mutex
	var calls []call
	answers := map[string]string{
		"GET /api/v4/projects/g%2Fp":                                        `{"default_branch": "main"}`,
		"GET /api/v4/projects/g%2Fp/approvals":                              `{"reset_approvals_on_push": true}`,
		"GET /api/v4/projects/g%2Fp/repository/branches/feature%2Fx":        `{"commit": {"id": "c0ffee"}}`,
		"GET /api/v4/projects/g%2Fp/merge_requests":                         `[{"iid": 3, "labels": ["a"], "head_pipeline": {"id": 5, "sha": "abc"}, "web_url": "https://g/p/-/merge_requests/3", "updated_at": "2026-12-04T10:00:00Z"}]`,
		"GET /api/v4/projects/g%2Fp/merge_requests/3/notes":                 `[{"id": 1, "body": "hi", "author": {"id": 7, "username": "bob"}}]`,
		"GET /api/v4/projects/g%2Fp/merge_requests/3/approvals":             `{"approved_by": [{"user": {"id": 7, "username": "bob"}}]}`,
		"GET /api/v4/projects/g%2Fp/merge_requests/3/discussions":           `[{"id": "d1", "notes": [{"id": 9, "body": "x", "position": {"new_path": "a.yaml", "new_line": 4}}]}]`,
		"POST /api/v4/projects/g%2Fp/merge_requests/3/discussions":          `{"id": "d2", "notes": [{"id": 10}]}`,
		"GET /api/v4/projects/g%2Fp/repository/commits/abc/statuses":        `[{"id": 1, "name": "review", "status": "success", "author": {"id": 7}}]`,
		"GET /api/v4/projects/g%2Fp/jobs/artifacts/main/raw/out/state.json": `{"raw": true}`,
		"GET /api/v4/projects/g%2Fp/pipelines":                              `[{"id": 12, "status": "pending"}]`,
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		calls = append(calls, call{r.Method, r.URL.EscapedPath(), r.URL.RawQuery, body})
		mu.Unlock()
		if a, ok := answers[r.Method+" "+r.URL.EscapedPath()]; ok {
			_, _ = io.WriteString(w, a)
			return
		}
		w.WriteHeader(http.StatusCreated)
	}))
	defer srv.Close()
	ctx := context.Background()
	c := &Client{API: srv.URL + "/api/v4", Token: StaticToken("tok")}
	last := func() call {
		mu.Lock()
		defer mu.Unlock()
		return calls[len(calls)-1]
	}

	if b, err := c.DefaultBranch(ctx, "g/p"); b != "main" || err != nil {
		t.Errorf("default branch %q %v", b, err)
	}
	if r, err := c.ResetApprovalsOnPush(ctx, "g/p"); !r || err != nil {
		t.Errorf("reset approvals %v %v", r, err)
	}
	if h, err := c.BranchHead(ctx, "g/p", "feature/x"); h != "c0ffee" || err != nil {
		t.Errorf("branch head %q %v", h, err)
	}
	mrs, err := c.MergeRequests(ctx, "g/p", map[string][]string{"state": {"opened"}, "wip": {"no"}})
	if err != nil || len(mrs) != 1 || mrs[0].HeadPipeline.ID != 5 || mrs[0].UpdatedAt.IsZero() || mrs[0].Labels[0] != "a" {
		t.Errorf("merge requests %+v %v", mrs, err)
	}
	if q := last().query; !strings.Contains(q, "wip=no") || !strings.Contains(q, "state=opened") {
		t.Errorf("merge requests query %q", q)
	}
	notes, err := c.Notes(ctx, "g/p", 3)
	if err != nil || len(notes) != 1 || notes[0].Author.Username != "bob" {
		t.Errorf("notes %+v %v", notes, err)
	}
	if q := last().query; !strings.Contains(q, "sort=asc") || !strings.Contains(q, "order_by=created_at") {
		t.Errorf("notes query %q", q)
	}
	if by, err := c.ApprovedBy(ctx, "g/p", 3); err != nil || len(by) != 1 || by[0].ID != 7 {
		t.Errorf("approved by %+v %v", by, err)
	}
	ds, err := c.Discussions(ctx, "g/p", 3)
	if err != nil || len(ds) != 1 || ds[0].Notes[0].Position.NewLine != 4 {
		t.Errorf("discussions %+v %v", ds, err)
	}
	pos := Position{BaseSHA: "b", StartSHA: "s", HeadSHA: "h", PositionType: "text", OldPath: "a.yaml", NewPath: "a.yaml", NewLine: 4}
	d, err := c.CreateDiscussion(ctx, "g/p", 3, "thread", pos)
	if err != nil || d.ID != "d2" {
		t.Errorf("create discussion %+v %v", d, err)
	}
	if b := last().body; b["body"] != "thread" || b["position"].(map[string]any)["new_line"] != 4.0 {
		t.Errorf("create discussion body %v", b)
	}
	if err := c.ReplyDiscussion(ctx, "g/p", 3, "d1", "reply"); err != nil || last().path != "/api/v4/projects/g%2Fp/merge_requests/3/discussions/d1/notes" {
		t.Errorf("reply %v %+v", err, last())
	}
	if err := c.ResolveDiscussion(ctx, "g/p", 3, "d1"); err != nil || last().method != http.MethodPut || last().query != "resolved=true" {
		t.Errorf("resolve %v %+v", err, last())
	}
	sts, err := c.AllCommitStatuses(ctx, "g/p", "abc")
	if err != nil || len(sts) != 1 || sts[0].Author.ID != 7 || !strings.Contains(last().query, "all=true") {
		t.Errorf("all statuses %+v %v %q", sts, err, last().query)
	}
	if err := c.SetCommitStatus(ctx, "g/p", "abc", CommitStatus{Name: "review", State: "success", Description: "ok", PipelineID: 5}); err != nil {
		t.Fatal(err)
	}
	if l := last(); l.path != "/api/v4/projects/g%2Fp/statuses/abc" || l.body["state"] != "success" || l.body["pipeline_id"] != 5.0 {
		t.Errorf("set status %+v", l)
	}
	if err := c.SetCommitStatus(ctx, "g/p", "abc", CommitStatus{Name: "review", State: "running"}); err != nil {
		t.Fatal(err)
	}
	if _, ok := last().body["pipeline_id"]; ok {
		t.Errorf("no pipeline, no pipeline_id: %+v", last())
	}
	if err := c.AddLabel(ctx, "g/p", 3, "review::passed"); err != nil || last().body["add_labels"] != "review::passed" {
		t.Errorf("add label %v %+v", err, last())
	}
	if err := c.Approve(ctx, "g/p", 3, "abc"); err != nil || last().body["sha"] != "abc" {
		t.Errorf("approve %v %+v", err, last())
	}
	if err := c.UpdateNote(ctx, "g/p", 3, 1, "edited"); err != nil || last().path != "/api/v4/projects/g%2Fp/merge_requests/3/notes/1" || last().method != http.MethodPut {
		t.Errorf("update note %v %+v", err, last())
	}
	if err := c.DeleteNote(ctx, "g/p", 3, 1); err != nil || last().method != http.MethodDelete {
		t.Errorf("delete note %v %+v", err, last())
	}
	data, err := c.JobArtifact(ctx, "g/p", "main", "review bot", "out/state.json")
	if err != nil || string(data) != `{"raw": true}` || last().query != "job=review+bot" {
		t.Errorf("artifact %q %v %+v", data, err, last())
	}
	ps, err := c.Pipelines(ctx, "g/p", map[string][]string{"ref": {"main"}})
	if err != nil || len(ps) != 1 || ps[0].Status != "pending" || last().query != "ref=main" {
		t.Errorf("pipelines %+v %v %+v", ps, err, last())
	}
}

func TestRetries(t *testing.T) {
	var gets, posts int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v4/projects/42/merge_requests/7/diffs":
			gets++
			if gets < 3 {
				http.Error(w, "bad gateway", http.StatusBadGateway)
				return
			}
			_, _ = fmt.Fprint(w, `[{"old_path": "t/x.tf.yaml", "new_path": "t/x.tf.yaml"}]`)
		case r.Method == http.MethodGet:
			gets++
			http.Error(w, `{"message":"404 Not Found"}`, http.StatusNotFound)
		default:
			posts++
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
		}
	}))
	defer srv.Close()
	c := New(srv.URL, StaticToken("tok"))
	var slept []time.Duration
	c.Sleep = func(_ context.Context, d time.Duration) error { slept = append(slept, d); return nil }
	ctx := context.Background()

	diffs, err := c.Diffs(ctx, "42", 7)
	if err != nil {
		t.Fatal(err)
	}
	if gets != 3 || len(diffs) != 1 || diffs[0].NewPath != "t/x.tf.yaml" {
		t.Errorf("after two 502: %d GETs, %+v", gets, diffs)
	}
	if !slices.Equal(slept, DefaultRetry.Delays) {
		t.Errorf("pauses %v, want %v", slept, DefaultRetry.Delays)
	}

	gets = 0
	if _, err := c.MergeRequest(ctx, "42", 1); err == nil || gets != 1 {
		t.Errorf("404: %d GETs, %v; want one try", gets, err)
	}

	if err := c.CreateNote(ctx, "42", 7, "x"); err == nil || posts != 1 {
		t.Errorf("POST on 503: %d tries, %v; want one try, an error", posts, err)
	}

	// Writes too, when the client says so.
	posts = 0
	c.Retry.Writes = true
	if err := c.CreateNote(ctx, "42", 7, "x"); err == nil || posts != 3 || !strings.Contains(err.Error(), "after 3 attempts") {
		t.Errorf("POST on 503 with Writes: %d tries, %v", posts, err)
	}

	// No delays, no retries.
	gets = 0
	c.Retry = Retry{}
	if _, err := c.Diffs(ctx, "42", 7); err == nil || gets != 1 {
		t.Errorf("no retries: %d GETs, %v", gets, err)
	}
}

// Retry-After counts only when the client honours it, and up to its cap.
func TestRetryAfter(t *testing.T) {
	var n int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n++
		if n%2 == 1 {
			w.Header().Set("Retry-After", "7")
			http.Error(w, "slow down", http.StatusTooManyRequests)
			return
		}
		_, _ = fmt.Fprint(w, `{}`)
	}))
	defer srv.Close()
	var slept []time.Duration
	c := &Client{API: srv.URL, Token: StaticToken("tok"), Retry: Retry{Delays: []time.Duration{time.Second}},
		Sleep: func(_ context.Context, d time.Duration) error { slept = append(slept, d); return nil }}
	ctx := context.Background()
	for _, limit := range []time.Duration{0, time.Minute, 3 * time.Second} {
		c.Retry.MaxRetryAfter = limit
		if _, err := c.CurrentUser(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if want := []time.Duration{time.Second, 7 * time.Second, 3 * time.Second}; !slices.Equal(slept, want) {
		t.Errorf("pauses %v, want %v", slept, want)
	}
}

// A context that ends stops the waiting, and no more attempts are made.
func TestRetryStopsWithTheContext(t *testing.T) {
	var n int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n++
		http.Error(w, "down", http.StatusBadGateway)
	}))
	defer srv.Close()
	c := &Client{API: srv.URL, Token: StaticToken("tok"), Retry: Retry{Delays: []time.Duration{time.Hour}}}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := c.CurrentUser(ctx); !errors.Is(err, context.DeadlineExceeded) || n != 1 || time.Since(start) > 10*time.Second {
		t.Errorf("err %v, %d requests, %s", err, n, time.Since(start))
	}
}

// A network error is an APIError without a status that still says what
// happened underneath.
func TestNetworkError(t *testing.T) {
	dead := httptest.NewServer(http.NotFoundHandler())
	dead.Close()
	c := &Client{API: dead.URL + "/tok3n", Token: StaticToken("tok3n"), Retry: Retry{Delays: []time.Duration{0}}}
	_, err := c.CurrentUser(context.Background())
	var api *APIError
	if !errors.As(err, &api) || api.Status != 0 || api.Attempts != 2 || api.Err == nil || strings.Contains(err.Error(), "tok3n") {
		t.Errorf("error %v", err)
	}
}

// The token never shows in an error, whichever way it came.
func TestErrorsNeverCarryTheToken(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "bad header PRIVATE-TOKEN: "+r.Header.Get("PRIVATE-TOKEN"), http.StatusBadRequest)
	}))
	defer srv.Close()
	path := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(path, []byte("from-file\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, c := range []*Client{
		{API: srv.URL, Token: StaticToken("s3cret")},
		{API: srv.URL, Token: FileToken(path)},
		{API: "http://bad host/s3cret", Token: StaticToken("s3cret")},
	} {
		_, err := c.CurrentUser(context.Background())
		if err == nil || strings.Contains(err.Error(), "s3cret") || strings.Contains(err.Error(), "from-file") {
			t.Errorf("error %v", err)
		}
	}
}

func TestFileToken(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("PRIVATE-TOKEN") != "rotated" {
			http.Error(w, `{"message":"401 Unauthorized"}`, http.StatusUnauthorized)
			return
		}
		_, _ = fmt.Fprint(w, `{"username": "planner-bot"}`)
	}))
	defer srv.Close()
	path := filepath.Join(t.TempDir(), "token")
	c := New(srv.URL, FileToken(path))
	ctx := context.Background()
	if _, err := c.CurrentUser(ctx); err == nil {
		t.Error("no token file yet: no error")
	}
	if err := os.WriteFile(path, []byte("  \n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := c.CurrentUser(ctx); err == nil || !strings.Contains(err.Error(), "is empty") {
		t.Errorf("empty token file: %v", err)
	}
	if err := os.WriteFile(path, []byte("rotated\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	u, err := c.CurrentUser(ctx)
	if err != nil || u.Username != "planner-bot" {
		t.Errorf("after the secret appeared: %+v, %v", u, err)
	}
}

func TestProjectByPath(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The API takes the full path of a project, escaped, in place of its id.
		if r.URL.EscapedPath() != "/api/v4/projects/group%2Fsub%2Frepo/merge_requests/7/notes" {
			t.Errorf("path %s", r.URL.EscapedPath())
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = fmt.Fprint(w, `{}`)
	}))
	defer srv.Close()
	c := New(srv.URL, StaticToken("tok"))
	if err := c.CreateNote(context.Background(), "group/sub/repo", 7, "atlantis plan -p topics-and-acl"); err != nil {
		t.Errorf("note: %v", err)
	}
}

func TestUnapprove(t *testing.T) {
	var unapproves int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.EscapedPath() != "/api/v4/projects/group%2Frepo/merge_requests/7/unapprove" {
			t.Errorf("path %s", r.URL.EscapedPath())
		}
		unapproves++
		switch unapproves {
		case 2:
			// Not approved by this user any more (GitLab removed it on push).
			http.Error(w, `{"message":"404 Not Found"}`, http.StatusNotFound)
		case 3:
			http.Error(w, `{"message":"401 Unauthorized"}`, http.StatusUnauthorized)
		case 4:
			http.Error(w, `{"message":"403 Forbidden"}`, http.StatusForbidden)
		default:
			w.WriteHeader(http.StatusCreated)
			_, _ = fmt.Fprint(w, `{}`)
		}
	}))
	defer srv.Close()
	c := New(srv.URL, StaticToken("tok"))
	for range 3 {
		if err := c.Unapprove(context.Background(), "group/repo", 7); err != nil {
			t.Errorf("unapprove: %v", err)
		}
	}
	if err := c.Unapprove(context.Background(), "group/repo", 7); !HasStatus(err, http.StatusForbidden) {
		t.Errorf("403: %v", err)
	}
}

func TestListRejectsABadNextPage(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Next-Page", "two")
		_, _ = fmt.Fprint(w, `[]`)
	}))
	defer srv.Close()
	c := &Client{API: srv.URL, Token: StaticToken("tok")}
	if _, err := c.Diffs(context.Background(), "1", 1); err == nil || !strings.Contains(err.Error(), `X-Next-Page "two"`) {
		t.Errorf("error %v", err)
	}
}

func TestConflicts(t *testing.T) {
	tests := []struct {
		body string
		want bool
	}{
		{`{"has_conflicts": true, "detailed_merge_status": "conflict"}`, true},
		{`{"has_conflicts": false, "detailed_merge_status": "not_approved"}`, false},
		// After a push GitLab checks again: has_conflicts may be the old commit's.
		{`{"has_conflicts": true, "detailed_merge_status": "unchecked"}`, false},
		{`{"has_conflicts": true, "detailed_merge_status": "checking"}`, false},
		{`{"has_conflicts": true, "detailed_merge_status": "preparing"}`, false},
		// Another check fails first (GitLab names one), the conflict stands.
		{`{"has_conflicts": true, "detailed_merge_status": "not_approved"}`, true},
		// The list of merge requests, after the target branch moved on
		// (merge_status cannot_be_merged_recheck): has_conflicts false, the
		// status still conflict.
		{`{"has_conflicts": false, "detailed_merge_status": "conflict", "merge_status": "cannot_be_merged_recheck"}`, true},
	}
	for _, tt := range tests {
		var mr MergeRequest
		if err := json.Unmarshal([]byte(tt.body), &mr); err != nil {
			t.Fatal(err)
		}
		if got := mr.Conflicts(); got != tt.want {
			t.Errorf("%s: Conflicts() = %v, want %v", tt.body, got, tt.want)
		}
	}
}
