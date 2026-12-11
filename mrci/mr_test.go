package mrci

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	botID    = 100
	otherID  = 7
	headSHA  = "abc123"
	mrPrefix = "/projects/7/merge_requests/3"
)

// reply is a scripted answer for the next request to a route. With apply the
// request still does what it asks first, so the answer is the only thing
// lost: GitLab wrote, the pipeline never heard.
type reply struct {
	status int
	header http.Header
	body   string
	apply  bool
}

// fakeGitLab is the part of GitLab's API the client talks to, with the state
// of one merge request, and a script of failures per route ("POST /approve",
// the path counted from the MR's).
type fakeGitLab struct {
	t *testing.T
	// mu guards everything below.
	mu         sync.Mutex
	approvedBy map[int]bool
	notes      []Note
	labels     []string
	calls      []string
	queries    []string
	script     map[string][]reply
	nextID     int
	pageSize   int
	// head is the merge request's head commit, headSHA unless a test pushes.
	head string
	// headers go with the answer being written, and only with it.
	headers http.Header
}

func newFake(t *testing.T) (*fakeGitLab, *Client, *[]time.Duration) {
	t.Helper()
	f := &fakeGitLab{t: t, approvedBy: map[int]bool{}, script: map[string][]reply{}, nextID: 1, pageSize: 100, head: headSHA}
	srv := httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(srv.Close)
	slept := &[]time.Duration{}
	c := &Client{
		API: srv.URL, Token: "s3cret", Project: "7", IID: "3", Prog: "test", HTTP: srv.Client(),
		Sleep: func(d time.Duration) { *slept = append(*slept, d) },
	}
	return f, c, slept
}

func (f *fakeGitLab) on(route string, replies ...reply) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.script[route] = append(f.script[route], replies...)
}

func (f *fakeGitLab) called() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls)
}

// count says how many requests went to the route.
func (f *fakeGitLab) count(route string) int {
	n := 0
	for _, c := range f.called() {
		if c == route {
			n++
		}
	}
	return n
}

func (f *fakeGitLab) addNote(author int, system bool, body string) Note {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := Note{ID: f.nextID, Body: body, System: system}
	n.Author.ID = author
	f.nextID++
	f.notes = append(f.notes, n)
	return n
}

func (f *fakeGitLab) noteBodies() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, n := range f.notes {
		out = append(out, n.Body)
	}
	return out
}

func (f *fakeGitLab) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	path := strings.TrimPrefix(r.URL.Path, mrPrefix)
	if path == "" {
		path = "/"
	}
	route := r.Method + " " + path
	f.calls = append(f.calls, route)
	f.queries = append(f.queries, r.URL.RawQuery)
	f.headers = nil
	if r.Header.Get("PRIVATE-TOKEN") != "s3cret" {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	var next *reply
	if q := f.script[route]; len(q) > 0 {
		next = &q[0]
		f.script[route] = q[1:]
	}
	if next != nil && !next.apply {
		next.write(w)
		return
	}
	status, body := f.natural(r, route)
	if next != nil {
		next.write(w)
		return
	}
	for k, v := range f.headers {
		w.Header()[k] = v
	}
	w.WriteHeader(status)
	if body != nil {
		_ = json.NewEncoder(w).Encode(body)
	}
}

func (r reply) write(w http.ResponseWriter) {
	for k, v := range r.header {
		w.Header()[k] = v
	}
	w.WriteHeader(r.status)
	_, _ = fmt.Fprint(w, r.body)
}

// natural does what the request asks and returns GitLab's answer to it.
func (f *fakeGitLab) natural(r *http.Request, route string) (int, any) {
	var in map[string]string
	_ = json.NewDecoder(r.Body).Decode(&in)
	switch {
	case route == "GET /user":
		return 200, map[string]int{"id": botID}
	case route == "GET /approvals":
		var by []map[string]any
		for id, ok := range f.approvedBy {
			if ok {
				by = append(by, map[string]any{"user": map[string]int{"id": id}})
			}
		}
		return 200, map[string]any{"approved_by": by}
	case route == "POST /approve":
		if f.approvedBy[botID] {
			return 401, nil
		}
		if in["sha"] != f.head {
			return 409, nil
		}
		f.approvedBy[botID] = true
		return 201, map[string]any{}
	case route == "POST /unapprove":
		if !f.approvedBy[botID] {
			return 404, nil
		}
		delete(f.approvedBy, botID)
		return 201, map[string]any{}
	case route == "GET /notes":
		return f.page(r)
	case route == "POST /notes":
		n := Note{ID: f.nextID, Body: in["body"]}
		n.Author.ID = botID
		f.nextID++
		f.notes = append(f.notes, n)
		return 201, n
	case strings.HasPrefix(route, "PUT /notes/"), strings.HasPrefix(route, "DELETE /notes/"):
		return f.noteByID(route, in)
	case route == "GET /":
		return 200, map[string]any{"iid": 3, "labels": f.labels, "sha": f.head}
	case route == "PUT /":
		f.relabel(in)
		return 200, map[string]any{"iid": 3}
	}
	f.t.Errorf("fake GitLab: no route %s", route)
	return 404, nil
}

func (f *fakeGitLab) page(r *http.Request) (int, any) {
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	page = max(page, 1)
	lo := min((page-1)*f.pageSize, len(f.notes))
	hi := min(lo+f.pageSize, len(f.notes))
	if hi < len(f.notes) {
		f.headers = http.Header{"X-Next-Page": {strconv.Itoa(page + 1)}}
	}
	return 200, f.notes[lo:hi]
}

func (f *fakeGitLab) noteByID(route string, in map[string]string) (int, any) {
	i := strings.LastIndex(route, "/")
	id, _ := strconv.Atoi(route[i+1:])
	at := slices.IndexFunc(f.notes, func(n Note) bool { return n.ID == id })
	if at < 0 {
		return 404, nil
	}
	if strings.HasPrefix(route, "PUT") {
		f.notes[at].Body = in["body"]
		return 200, f.notes[at]
	}
	f.notes = slices.Delete(f.notes, at, at+1)
	return 204, nil
}

func (f *fakeGitLab) relabel(in map[string]string) {
	for _, l := range strings.Split(in["remove_labels"], ",") {
		f.labels = slices.DeleteFunc(f.labels, func(x string) bool { return x == l })
	}
	if l := in["add_labels"]; l != "" {
		f.labels = append(f.labels, l)
	}
}

// --- retry -------------------------------------------------------------------

func TestDoRetriesServerErrorsThenSucceeds(t *testing.T) {
	f, c, slept := newFake(t)
	f.on("GET /user", reply{status: 503}, reply{status: 502})
	var me struct{ ID int }
	if _, err := c.Do(http.MethodGet, "/user", nil, &me); err != nil || me.ID != botID {
		t.Fatalf("id %d err %v", me.ID, err)
	}
	if want := []time.Duration{2 * time.Second, 5 * time.Second}; !slices.Equal(*slept, want) {
		t.Fatalf("pauses %v, want %v", *slept, want)
	}
	if n := f.count("GET /user"); n != 3 {
		t.Fatalf("%d requests", n)
	}
}

// A client's own delays replace the package's: five retries doubling, say,
// or none at all.
func TestDoUsesTheClientsRetryDelays(t *testing.T) {
	f, c, slept := newFake(t)
	c.RetryDelays = []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second}
	for range 10 {
		f.on("GET /user", reply{status: 500})
	}
	if _, err := c.Do(http.MethodGet, "/user", nil, nil); err == nil || f.count("GET /user") != 6 {
		t.Fatalf("requests %d err %v", f.count("GET /user"), err)
	}
	if want := c.RetryDelays; !slices.Equal(*slept, want) {
		t.Fatalf("pauses %v, want %v", *slept, want)
	}
	c.RetryDelays = []time.Duration{}
	before := f.count("GET /user")
	f.on("GET /user", reply{status: 503})
	if _, err := c.Do(http.MethodGet, "/user", nil, nil); err == nil || f.count("GET /user")-before != 1 {
		t.Fatalf("an empty slice means no retries: %d requests", f.count("GET /user")-before)
	}
}

func TestUserIDIsAskedOnce(t *testing.T) {
	f, c, _ := newFake(t)
	for range 3 {
		if id, err := c.UserID(); err != nil || id != botID {
			t.Fatalf("id %d err %v", id, err)
		}
	}
	if n := f.count("GET /user"); n != 1 {
		t.Fatalf("%d requests", n)
	}
}

func TestApprovedByMe(t *testing.T) {
	f, c, _ := newFake(t)
	f.approvedBy[otherID] = true
	if got, err := c.ApprovedByMe(); got || err != nil {
		t.Fatalf("got %v err %v", got, err)
	}
	f.approvedBy[botID] = true
	if got, err := c.ApprovedByMe(); !got || err != nil {
		t.Fatalf("got %v err %v", got, err)
	}
}

func TestDoGivesUpAfterTheLastDelay(t *testing.T) {
	f, c, slept := newFake(t)
	for range 10 {
		f.on("GET /user", reply{status: 500, body: "boom"})
	}
	_, err := c.Do(http.MethodGet, "/user", nil, nil)
	var api *APIError
	if !asAPI(err, &api) || api.Status != 500 || api.Attempts != 4 {
		t.Fatalf("error %#v", err)
	}
	if len(*slept) != 3 || f.count("GET /user") != 4 {
		t.Fatalf("pauses %v, requests %d", *slept, f.count("GET /user"))
	}
	if !strings.Contains(err.Error(), "HTTP 500: boom") || !strings.Contains(err.Error(), "after 4 attempts") {
		t.Fatalf("message %q", err)
	}
}

func TestDoDoesNotRetryClientErrors(t *testing.T) {
	f, c, slept := newFake(t)
	f.on("GET /user", reply{status: 403, body: "no"})
	if _, err := c.Do(http.MethodGet, "/user", nil, nil); err == nil || !strings.Contains(err.Error(), "HTTP 403") {
		t.Fatalf("error %v", err)
	}
	if len(*slept) != 0 || f.count("GET /user") != 1 {
		t.Fatalf("pauses %v, requests %d", *slept, f.count("GET /user"))
	}
}

func TestDoHonoursRetryAfterUpToTheCap(t *testing.T) {
	f, c, slept := newFake(t)
	f.on("GET /user",
		reply{status: 429, header: http.Header{"Retry-After": {"7"}}},
		reply{status: 429, header: http.Header{"Retry-After": {"3600"}}},
		reply{status: 429, header: http.Header{"Retry-After": {"soon"}}},
	)
	if _, err := c.Do(http.MethodGet, "/user", nil, nil); err != nil {
		t.Fatal(err)
	}
	if want := []time.Duration{7 * time.Second, MaxRetryAfter, 10 * time.Second}; !slices.Equal(*slept, want) {
		t.Fatalf("pauses %v, want %v", *slept, want)
	}
}

// deadURL is the address of a server that is gone: nothing listens there.
func deadURL(t *testing.T) string {
	t.Helper()
	srv := httptest.NewServer(http.NotFoundHandler())
	srv.Close()
	return srv.URL
}

func TestDoRetriesNetworkErrors(t *testing.T) {
	_, c, slept := newFake(t)
	c.API = deadURL(t)
	_, err := c.Do(http.MethodGet, "/user", nil, nil)
	var api *APIError
	if !asAPI(err, &api) || api.Status != 0 || api.Attempts != 4 || len(*slept) != 3 {
		t.Fatalf("error %#v, pauses %v", err, *slept)
	}
}

func TestErrorsNeverCarryTheToken(t *testing.T) {
	f, c, _ := newFake(t)
	f.on("GET /user", reply{status: 400, body: "bad header PRIVATE-TOKEN: s3cret"})
	_, err := c.Do(http.MethodGet, "/user", nil, nil)
	if err == nil || strings.Contains(err.Error(), "s3cret") || !strings.Contains(err.Error(), "***") {
		t.Fatalf("error %v", err)
	}
	c.API = deadURL(t) + "/s3cret"
	if _, err = c.Do(http.MethodGet, "/user", nil, nil); err == nil || strings.Contains(err.Error(), "s3cret") {
		t.Fatalf("network error %v", err)
	}
	// A URL the request cannot even be built from.
	c.API = "http://bad host/s3cret"
	if _, err = c.Do(http.MethodGet, "/user", nil, nil); err == nil || strings.Contains(err.Error(), "s3cret") {
		t.Fatalf("request error %v", err)
	}
}

func TestIsNotFound(t *testing.T) {
	_, c, _ := newFake(t)
	_, err := c.Do(http.MethodPost, mrPrefix+"/unapprove", nil, nil)
	if !IsNotFound(err) || IsNotFound(nil) || IsNotFound(fmt.Errorf("x")) {
		t.Fatalf("error %v", err)
	}
}

func TestAllFollowsPages(t *testing.T) {
	f, c, _ := newFake(t)
	f.pageSize = 2
	for i := range 5 {
		f.addNote(botID, false, fmt.Sprint("n", i))
	}
	got, err := All[Note](c, mrPrefix+"/notes")
	if err != nil || len(got) != 5 || got[4].Body != "n4" {
		t.Fatalf("%d notes, err %v", len(got), err)
	}
	if n := f.count("GET /notes"); n != 3 {
		t.Fatalf("%d pages", n)
	}
}

// A path with a query of its own keeps it on every page.
func TestAllKeepsThePathsQuery(t *testing.T) {
	f, c, _ := newFake(t)
	f.pageSize = 2
	for i := range 3 {
		f.addNote(botID, false, fmt.Sprint("n", i))
	}
	got, err := All[Note](c, mrPrefix+"/notes?sort=asc")
	if err != nil || len(got) != 3 {
		t.Fatalf("%d notes, err %v", len(got), err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.queries) != 2 {
		t.Fatalf("queries %q", f.queries)
	}
	for i, raw := range f.queries {
		q, err := url.ParseQuery(raw)
		if err != nil || q.Get("sort") != "asc" || q.Get("per_page") != "100" || q.Get("page") != strconv.Itoa(i+1) {
			t.Fatalf("query %d: %q", i+1, raw)
		}
	}
}

// A retried write sends its body again, whole.
func TestDoResendsTheBodyOnRetry(t *testing.T) {
	f, c, _ := newFake(t)
	f.on("POST /notes", reply{status: 502})
	if _, err := c.CreateNote("hello"); err != nil {
		t.Fatal(err)
	}
	if got := f.noteBodies(); !slices.Equal(got, []string{"hello"}) || f.count("POST /notes") != 2 {
		t.Fatalf("notes %q calls %v", got, f.called())
	}
}

// Retry-After may be a date: one in the past is no pause, one far ahead is
// the cap.
func TestDoHonoursRetryAfterAsADate(t *testing.T) {
	f, c, slept := newFake(t)
	past := time.Now().Add(-time.Hour).UTC().Format(http.TimeFormat)
	ahead := time.Now().Add(time.Hour).UTC().Format(http.TimeFormat)
	f.on("GET /user",
		reply{status: 503, header: http.Header{"Retry-After": {past}}},
		reply{status: 503, header: http.Header{"Retry-After": {ahead}}},
	)
	if _, err := c.Do(http.MethodGet, "/user", nil, nil); err != nil {
		t.Fatal(err)
	}
	if want := []time.Duration{0, MaxRetryAfter}; !slices.Equal(*slept, want) {
		t.Fatalf("pauses %v, want %v", *slept, want)
	}
}

// An answer that is not JSON will not be any better next time.
func TestDoDoesNotRetryAnAnswerItCannotRead(t *testing.T) {
	f, c, slept := newFake(t)
	f.on("GET /user", reply{status: 200, body: "<html>"})
	var me struct{ ID int }
	_, err := c.Do(http.MethodGet, "/user", nil, &me)
	if err == nil || !strings.Contains(err.Error(), "GET /user") || len(*slept) != 0 || f.count("GET /user") != 1 {
		t.Fatalf("err %v pauses %v calls %v", err, *slept, f.called())
	}
}

// An empty answer, as to a DELETE, leaves out alone.
func TestDoTakesAnEmptyAnswer(t *testing.T) {
	f, c, _ := newFake(t)
	f.on("GET /user", reply{status: 204})
	me := struct{ ID int }{ID: 1}
	if _, err := c.Do(http.MethodGet, "/user", nil, &me); err != nil || me.ID != 1 {
		t.Fatalf("id %d err %v", me.ID, err)
	}
}

// GitLab's answer goes into the error cut to 300 characters, not bytes.
func TestDoCutsTheDetail(t *testing.T) {
	f, c, _ := newFake(t)
	f.on("GET /user", reply{status: 400, body: strings.Repeat("é", 1000)})
	_, err := c.Do(http.MethodGet, "/user", nil, nil)
	var api *APIError
	if !asAPI(err, &api) || api.Detail != strings.Repeat("é", 300) {
		t.Fatalf("error %v", err)
	}
}

// A request that runs out of time says so.
func TestDoSaysATimeoutIsOne(t *testing.T) {
	stop := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-stop }))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(stop) })
	c := &Client{API: srv.URL, Token: "s3cret", Prog: "test", HTTP: &http.Client{Timeout: 50 * time.Millisecond}, RetryDelays: []time.Duration{}}
	_, err := c.Do(http.MethodGet, "/user", nil, nil)
	var api *APIError
	if !asAPI(err, &api) || api.Status != 0 || !strings.HasPrefix(api.Detail, "timed out: ") {
		t.Fatalf("error %v", err)
	}
}

func asAPI(err error, target **APIError) bool {
	for err != nil {
		if e, ok := err.(*APIError); ok {
			*target = e
			return true
		}
		u, ok := err.(interface{ Unwrap() error })
		if !ok {
			return false
		}
		err = u.Unwrap()
	}
	return false
}

// --- approval ----------------------------------------------------------------

func TestSetApprovalGivesItForTheHead(t *testing.T) {
	f, c, _ := newFake(t)
	got, err := c.SetApproval(true, headSHA)
	if !got || err != nil || !f.approvedBy[botID] {
		t.Fatalf("got %v err %v", got, err)
	}
	if want := []string{"GET /user", "GET /approvals", "GET /", "POST /approve"}; !slices.Equal(f.called(), want) {
		t.Fatalf("calls %v", f.called())
	}
}

// An approval the bot holds may be the previous head's, still to be removed by
// GitLab: it is withdrawn and given again, in that order.
func TestSetApprovalRenewsOneItHolds(t *testing.T) {
	f, c, _ := newFake(t)
	f.approvedBy[botID] = true
	got, err := c.SetApproval(true, headSHA)
	if !got || err != nil || !f.approvedBy[botID] {
		t.Fatalf("got %v err %v", got, err)
	}
	if want := []string{"GET /user", "GET /approvals", "GET /", "POST /unapprove", "POST /approve"}; !slices.Equal(f.called(), want) {
		t.Fatalf("calls %v", f.called())
	}
}

func TestSetApprovalWithoutHead(t *testing.T) {
	f, c, _ := newFake(t)
	f.approvedBy[botID] = true
	got, err := c.SetApproval(true, "")
	if !got || err == nil || !strings.Contains(err.Error(), "no MR head commit") {
		t.Fatalf("got %v err %v", got, err)
	}
	if f.count("POST /unapprove")+f.count("POST /approve") != 0 {
		t.Fatalf("calls %v", f.called())
	}
}

// The head moves between the check and the approve: GitLab refuses an
// approval for a sha that is not the head any more.
func TestSetApprovalForAStaleHeadFails(t *testing.T) {
	f, c, _ := newFake(t)
	f.on("GET /", reply{status: 200, body: `{"iid": 3, "sha": "old"}`})
	got, err := c.SetApproval(true, "old")
	if got || err == nil || !strings.Contains(err.Error(), "HTTP 409") || f.approvedBy[botID] {
		t.Fatalf("got %v err %v", got, err)
	}
}

// A job of an older commit that finishes after the newer one approved leaves
// the newer approval alone: no withdraw, no approve for the old sha.
func TestSetApprovalLateJobKeepsTheNewerApproval(t *testing.T) {
	f, c, _ := newFake(t)
	f.approvedBy[botID] = true
	a, err := c.SetApprovalOutcome(true, "old")
	if err != nil || a != (Approval{Stands: true, Outcome: OutcomeStale}) || !f.approvedBy[botID] {
		t.Fatalf("got %+v err %v", a, err)
	}
	if want := []string{"GET /user", "GET /approvals", "GET /"}; !slices.Equal(f.called(), want) {
		t.Fatalf("calls %v", f.called())
	}
}

// A late job whose commit failed does not take back the approval the newer
// commit got.
func TestSetApprovalLateJobDoesNotWithdraw(t *testing.T) {
	f, c, _ := newFake(t)
	f.approvedBy[botID] = true
	a, err := c.SetApprovalOutcome(false, "old")
	if err != nil || a != (Approval{Stands: true, Outcome: OutcomeStale}) || !f.approvedBy[botID] {
		t.Fatalf("got %+v err %v", a, err)
	}
	if f.count("POST /unapprove") != 0 {
		t.Fatalf("calls %v", f.called())
	}
}

// A late job with nothing to withdraw does not even read the head.
func TestSetApprovalLateJobNothingToWithdraw(t *testing.T) {
	f, c, _ := newFake(t)
	a, err := c.SetApprovalOutcome(false, "old")
	if err != nil || a.Outcome != OutcomeNothing || f.count("GET /") != 0 {
		t.Fatalf("got %+v err %v calls %v", a, err, f.called())
	}
}

// When the head cannot be read the job goes on as before; GitLab still
// refuses an approval for a stale sha.
func TestSetApprovalHeadUnreadable(t *testing.T) {
	f, c, _ := newFake(t)
	f.on("GET /", reply{status: 403, body: "nope"})
	got, err := c.SetApproval(true, headSHA)
	if !got || err != nil || !f.approvedBy[botID] {
		t.Fatalf("got %v err %v", got, err)
	}
}

func TestHeadMoved(t *testing.T) {
	f, c, _ := newFake(t)
	for _, tc := range []struct {
		sha  string
		want bool
	}{{headSHA, false}, {"old", true}, {"", false}} {
		got, err := c.HeadMoved(tc.sha)
		if err != nil || got != tc.want {
			t.Fatalf("HeadMoved(%q) = %v, %v", tc.sha, got, err)
		}
	}
	if f.count("GET /") != 2 {
		t.Fatalf("calls %v", f.called())
	}
	// A merge request GitLab reports without a head is not taken as moved.
	f.head = ""
	if got, err := c.HeadMoved("old"); got || err != nil {
		t.Fatalf("no head: %v, %v", got, err)
	}
}

// Both answers are lost: the unapprove worked and its retry would get 404, the
// approve worked and its retry gets 401. The approval there is this head's.
func TestSetApprovalAnswersLost(t *testing.T) {
	f, c, slept := newFake(t)
	f.approvedBy[botID] = true
	f.on("POST /unapprove", reply{status: 503, apply: true})
	f.on("POST /approve", reply{status: 502, apply: true})
	got, err := c.SetApproval(true, headSHA)
	if !got || err != nil || !f.approvedBy[botID] {
		t.Fatalf("got %v err %v", got, err)
	}
	if len(*slept) != 2 {
		t.Fatalf("pauses %v", *slept)
	}
}

// The approve worked but its answer is lost and the retries fail on end: the
// approvals say it stands.
func TestSetApprovalAnswerLostEveryTime(t *testing.T) {
	f, c, _ := newFake(t)
	f.on("POST /approve", reply{status: 503, apply: true}, reply{status: 503}, reply{status: 503}, reply{status: 503})
	got, err := c.SetApproval(true, headSHA)
	if !got || err != nil {
		t.Fatalf("got %v err %v", got, err)
	}
}

// Withdrawing the earlier approval failed and the approve fails as well: the
// error says both, and the bot does not claim an approval.
func TestSetApprovalWithdrawFailsThenApproveFails(t *testing.T) {
	f, c, _ := newFake(t)
	f.approvedBy[botID] = true
	f.on("POST /unapprove", reply{status: 403, body: "nope"})
	got, err := c.SetApproval(true, headSHA)
	if got || err == nil || !strings.Contains(err.Error(), "HTTP 401") || !strings.Contains(err.Error(), "withdrawing the earlier approval first") {
		t.Fatalf("got %v err %v", got, err)
	}
}

func TestSetApprovalWithdraws(t *testing.T) {
	f, c, _ := newFake(t)
	f.approvedBy[botID] = true
	got, err := c.SetApproval(false, headSHA)
	if got || err != nil || f.approvedBy[botID] {
		t.Fatalf("got %v err %v", got, err)
	}
	if want := []string{"GET /user", "GET /approvals", "GET /", "POST /unapprove"}; !slices.Equal(f.called(), want) {
		t.Fatalf("calls %v", f.called())
	}
}

// Nothing to withdraw: no write at all.
func TestSetApprovalNothingToWithdraw(t *testing.T) {
	f, c, _ := newFake(t)
	f.approvedBy[otherID] = true
	got, err := c.SetApproval(false, headSHA)
	if got || err != nil || f.count("POST /unapprove") != 0 {
		t.Fatalf("got %v err %v calls %v", got, err, f.called())
	}
}

// The unapprove worked and its answer is lost: the retry gets 404, the
// approvals show it gone.
func TestSetApprovalWithdrawAnswerLost(t *testing.T) {
	f, c, _ := newFake(t)
	f.approvedBy[botID] = true
	f.on("POST /unapprove", reply{status: 503, apply: true})
	got, err := c.SetApproval(false, headSHA)
	if got || err != nil || f.approvedBy[botID] {
		t.Fatalf("got %v err %v", got, err)
	}
}

// The unapprove fails and the approval is still there: the bot says so, with
// the error.
func TestSetApprovalWithdrawFails(t *testing.T) {
	f, c, _ := newFake(t)
	f.approvedBy[botID] = true
	f.on("POST /unapprove", reply{status: 403, body: "nope"})
	got, err := c.SetApproval(false, headSHA)
	if !got || err == nil || !strings.Contains(err.Error(), "HTTP 403") {
		t.Fatalf("got %v err %v", got, err)
	}
}

func TestSetApprovalOnlyCountsTheBotsOwn(t *testing.T) {
	f, c, _ := newFake(t)
	f.approvedBy[otherID] = true
	got, err := c.SetApproval(true, headSHA)
	if !got || err != nil || f.count("POST /unapprove") != 0 {
		t.Fatalf("got %v err %v calls %v", got, err, f.called())
	}
}

// --- notes -------------------------------------------------------------------

func key(body string) (string, bool) {
	i := strings.Index(body, "<!-- key=")
	if i < 0 {
		return "", false
	}
	return strings.TrimSuffix(strings.TrimSpace(body[i+len("<!-- key="):]), " -->"), true
}

func note(k, text string) string { return text + "\n<!-- key=" + k + " -->" }

func TestKeepNotePostsTheFirstOne(t *testing.T) {
	f, c, _ := newFake(t)
	if err := c.KeepNote(note("a", "one"), key); err != nil {
		t.Fatal(err)
	}
	if got := f.noteBodies(); !slices.Equal(got, []string{note("a", "one")}) {
		t.Fatalf("notes %q", got)
	}
}

func TestKeepNoteEditsTheSameKeyInPlace(t *testing.T) {
	f, c, _ := newFake(t)
	f.addNote(botID, false, note("a", "one"))
	if err := c.KeepNote(note("a", "two"), key); err != nil {
		t.Fatal(err)
	}
	if got := f.noteBodies(); !slices.Equal(got, []string{note("a", "two")}) || f.count("POST /notes") != 0 {
		t.Fatalf("notes %q calls %v", got, f.called())
	}
}

func TestKeepNoteLeavesAnUnchangedOneAlone(t *testing.T) {
	f, c, _ := newFake(t)
	f.addNote(botID, false, note("a", "one"))
	if err := c.KeepNote(note("a", "one")+"\n", key); err != nil {
		t.Fatal(err)
	}
	if f.count("PUT /notes/1")+f.count("POST /notes") != 0 {
		t.Fatalf("calls %v", f.called())
	}
}

// A new verdict is a new note at the bottom, the old ones go after it.
func TestKeepNotePostsANewKeyAndDeletesTheOld(t *testing.T) {
	f, c, _ := newFake(t)
	f.addNote(botID, false, note("a", "one"))
	f.addNote(botID, false, note("a", "one again"))
	if err := c.KeepNote(note("b", "two"), key); err != nil {
		t.Fatal(err)
	}
	if got := f.noteBodies(); !slices.Equal(got, []string{note("b", "two")}) {
		t.Fatalf("notes %q", got)
	}
	calls := f.called()
	post := slices.Index(calls, "POST /notes")
	for _, del := range []string{"DELETE /notes/1", "DELETE /notes/2"} {
		if i := slices.Index(calls, del); i < 0 || i < post {
			t.Fatalf("an old note went before the new one came: %v", calls)
		}
	}
}

// The verdict is the latest note's: that one is edited, older ones of other
// verdicts go, and nobody is notified.
func TestKeepNoteEditsTheLatestAndDeletesTheOlder(t *testing.T) {
	f, c, _ := newFake(t)
	f.addNote(botID, false, note("a", "one"))
	f.addNote(botID, false, note("b", "two"))
	if err := c.KeepNote(note("b", "two, reworded"), key); err != nil {
		t.Fatal(err)
	}
	if got := f.noteBodies(); !slices.Equal(got, []string{note("b", "two, reworded")}) {
		t.Fatalf("notes %q", got)
	}
	if f.count("POST /notes") != 0 || f.count("PUT /notes/2") != 1 || f.count("DELETE /notes/1") != 1 {
		t.Fatalf("calls %v", f.called())
	}
}

// A failed edit deletes nothing.
func TestKeepNoteKeepsTheOldWhenTheEditFails(t *testing.T) {
	f, c, _ := newFake(t)
	f.addNote(botID, false, note("a", "one"))
	f.addNote(botID, false, note("b", "two"))
	f.on("PUT /notes/2", reply{status: 403})
	if err := c.KeepNote(note("b", "two, reworded"), key); err == nil {
		t.Fatal("no error")
	}
	if got := f.noteBodies(); !slices.Equal(got, []string{note("a", "one"), note("b", "two")}) {
		t.Fatalf("notes %q", got)
	}
}

// A failed post leaves the old note.
func TestKeepNoteKeepsTheOldWhenThePostFails(t *testing.T) {
	f, c, _ := newFake(t)
	f.addNote(botID, false, note("a", "one"))
	f.on("POST /notes", reply{status: 403})
	if err := c.KeepNote(note("b", "two"), key); err == nil {
		t.Fatal("no error")
	}
	if got := f.noteBodies(); !slices.Equal(got, []string{note("a", "one")}) {
		t.Fatalf("notes %q", got)
	}
}

// Only the bot's own, human-written, marked notes are the tool's.
func TestKeepNoteIgnoresOtherPeoplesNotes(t *testing.T) {
	f, c, _ := newFake(t)
	f.addNote(otherID, false, note("a", "pasted marker"))
	f.addNote(botID, true, note("a", "system"))
	f.addNote(botID, false, "no marker")
	if err := c.KeepNote(note("a", "one"), key); err != nil {
		t.Fatal(err)
	}
	if got := f.noteBodies(); len(got) != 4 || got[3] != note("a", "one") {
		t.Fatalf("notes %q", got)
	}
}

func TestDeleteNotesIgnoresOneThatIsGone(t *testing.T) {
	f, c, _ := newFake(t)
	n := f.addNote(botID, false, "x")
	if err := c.DeleteNotes([]Note{{ID: 99}, n}); err != nil || len(f.noteBodies()) != 0 {
		t.Fatalf("err %v notes %q", err, f.noteBodies())
	}
	f.on("DELETE /notes/5", reply{status: 403})
	if err := c.DeleteNotes([]Note{{ID: 5}}); err == nil {
		t.Fatal("a 403 is an error")
	}
}

// --- labels ------------------------------------------------------------------

func TestSetLabelSwapsWithinTheScope(t *testing.T) {
	f, c, _ := newFake(t)
	f.labels = []string{"bug", "x::blocked"}
	if err := c.SetLabel("x::passed", []string{"x::passed", "x::blocked", "x::error"}); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(f.labels, []string{"bug", "x::passed"}) {
		t.Fatalf("labels %v", f.labels)
	}
}

func TestSetLabelWritesNothingWhenRight(t *testing.T) {
	f, c, _ := newFake(t)
	f.labels = []string{"x::passed"}
	if err := c.SetLabel("x::passed", []string{"x::passed", "x::blocked"}); err != nil || f.count("PUT /") != 0 {
		t.Fatalf("err %v calls %v", err, f.called())
	}
}

func TestSetLabelOnlyAdds(t *testing.T) {
	f, c, _ := newFake(t)
	f.labels = []string{"bug"}
	if err := c.SetLabel("x::passed", []string{"x::passed", "x::blocked"}); err != nil || !slices.Equal(f.labels, []string{"bug", "x::passed"}) {
		t.Fatalf("err %v labels %v", err, f.labels)
	}
}

// The wanted label is there already, a sibling with it: only the sibling goes.
func TestSetLabelOnlyRemoves(t *testing.T) {
	f, c, _ := newFake(t)
	f.labels = []string{"x::blocked", "x::passed"}
	if err := c.SetLabel("x::passed", []string{"x::passed", "x::blocked"}); err != nil || !slices.Equal(f.labels, []string{"x::passed"}) {
		t.Fatalf("err %v labels %v", err, f.labels)
	}
}

func TestSetLabelClears(t *testing.T) {
	f, c, _ := newFake(t)
	f.labels = []string{"x::blocked", "bug"}
	if err := c.SetLabel("", []string{"x::passed", "x::blocked"}); err != nil || !slices.Equal(f.labels, []string{"bug"}) {
		t.Fatalf("err %v labels %v", err, f.labels)
	}
}

// --- environment -------------------------------------------------------------

func TestFromEnv(t *testing.T) {
	// A merge request pipeline sets these itself: start from none.
	for _, v := range []string{"T_TOKEN", "CI_API_V4_URL", "CI_PROJECT_ID", "CI_MERGE_REQUEST_IID"} {
		t.Setenv(v, "")
	}
	if _, err := FromEnv("tool", "T_TOKEN"); err == nil || !strings.Contains(err.Error(), "T_TOKEN is not set") {
		t.Fatalf("error %v", err)
	}
	t.Setenv("T_TOKEN", "s3cret")
	if _, err := FromEnv("tool", "T_TOKEN"); err == nil || !strings.Contains(err.Error(), "not a merge request pipeline") {
		t.Fatalf("error %v", err)
	}
	t.Setenv("CI_API_V4_URL", "https://gitlab.example/api/v4/")
	t.Setenv("CI_PROJECT_ID", "7")
	t.Setenv("CI_MERGE_REQUEST_IID", "3")
	c, err := FromEnv("tool", "T_TOKEN")
	if err != nil || c.API != "https://gitlab.example/api/v4" || c.Token != "s3cret" || c.Prog != "tool" {
		t.Fatalf("client %+v err %v", c, err)
	}
}

func TestHeadPrefersTheSourceBranchSHA(t *testing.T) {
	t.Setenv("CI_MERGE_REQUEST_SOURCE_BRANCH_SHA", "")
	t.Setenv("CI_COMMIT_SHA", "merge")
	if Head() != "merge" {
		t.Fatalf("head %q", Head())
	}
	t.Setenv("CI_MERGE_REQUEST_SOURCE_BRANCH_SHA", "source")
	if Head() != "source" {
		t.Fatalf("head %q", Head())
	}
}

// --- approval outcomes ---------------------------------------------------------

func TestSetApprovalOutcome(t *testing.T) {
	tests := []struct {
		name    string
		held    bool
		want    bool
		script  func(f *fakeGitLab)
		outcome Outcome
		stands  bool
		fails   bool
	}{
		{name: "given", want: true, outcome: OutcomeGiven, stands: true},
		{name: "renewed", held: true, want: true, outcome: OutcomeGiven, stands: true},
		{name: "answer lost", want: true, outcome: OutcomeAlready, stands: true,
			script: func(f *fakeGitLab) {
				f.on("POST /approve", reply{status: 503, apply: true})
			}},
		{name: "approve refused", want: true, outcome: OutcomeFailed, fails: true,
			script: func(f *fakeGitLab) { f.on("POST /approve", reply{status: 403}) }},
		{name: "removed", held: true, outcome: OutcomeRemoved},
		{name: "nothing to remove", outcome: OutcomeNothing},
		{name: "removal fails", held: true, outcome: OutcomeFailed, stands: true, fails: true,
			script: func(f *fakeGitLab) { f.on("POST /unapprove", reply{status: 403}) }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f, c, _ := newFake(t)
			f.approvedBy[botID] = tt.held
			if tt.script != nil {
				tt.script(f)
			}
			got, err := c.SetApprovalOutcome(tt.want, headSHA)
			if got.Outcome != tt.outcome || got.Stands != tt.stands || (err != nil) != tt.fails {
				t.Fatalf("got %+v err %v", got, err)
			}
			// SetApproval is the same call without the outcome.
			f2, c2, _ := newFake(t)
			f2.approvedBy[botID] = tt.held
			if tt.script != nil {
				tt.script(f2)
			}
			if stands, _ := c2.SetApproval(tt.want, headSHA); stands != tt.stands {
				t.Fatalf("SetApproval stands %v, want %v", stands, tt.stands)
			}
		})
	}
}

func TestSetApprovalOutcomeWhenTheApprovalsCannotBeRead(t *testing.T) {
	f, c, _ := newFake(t)
	f.on("GET /approvals", reply{status: 403})
	got, err := c.SetApprovalOutcome(true, headSHA)
	if err == nil || got.Outcome != OutcomeFailed || got.Stands {
		t.Fatalf("got %+v err %v", got, err)
	}
}

func TestMarkerKey(t *testing.T) {
	k := MarkerKey(regexp.MustCompile(`<!-- tool(?: key=([0-9a-f]{4}))? -->$`))
	for body, want := range map[string]struct {
		key string
		ok  bool
	}{
		"verdict\n<!-- tool key=beef -->\n": {"beef", true},
		"old note\n<!-- tool -->":           {"", true},
		"<!-- tool key=beef --> and then":   {"", false},
		"no marker":                         {"", false},
	} {
		if key, ok := k(body); key != want.key || ok != want.ok {
			t.Errorf("%q: %q %v, want %q %v", body, key, ok, want.key, want.ok)
		}
	}
}
