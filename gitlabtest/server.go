package gitlabtest

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/gecube/glkit/gitlab"
)

// The state of the fake: what GitLab keeps, and the requests.

type noteRec struct {
	id, author       int
	body             string
	system           bool
	created, updated time.Time
	// discussion is the thread the note is in; "" for a plain note.
	discussion string
	// position is the line of the diff, for a note on one.
	position json.RawMessage
	resolved bool
}

// approval is who approved, and the head they approved.
type approval struct {
	user int
	sha  string
}

type mrRec struct {
	// mr holds what the API shows but detailed_merge_status, which is
	// worked out.
	mr                  gitlab.MergeRequest
	id, author          int
	title, sourceBranch string
	// mergeStatus is a detailed_merge_status the test set.
	mergeStatus string
	// notes are every note, in threads or not, oldest first.
	notes     []noteRec
	approvals []approval
	rules     []gitlab.ApprovalRule
	diffs     []gitlab.Diff
}

type statusRec struct {
	sha string
	st  gitlab.CommitStatus
}

type pipelineRec struct {
	ref string
	p   gitlab.Pipeline
}

type artifactKey struct{ ref, job, path string }

type projectRec struct {
	id                   int64
	path, defaultBranch  string
	branches             map[string]string
	resetApprovalsOnPush bool
	mrs                  []*mrRec
	statuses             []statusRec
	pipelines            []pipelineRec
	artifacts            map[artifactKey][]byte
}

type state struct {
	url          string
	users        []Account
	projects     []*projectRec
	nextID       int
	clock        int
	scopedLabels bool
	maxPerPage   int
	log          []Request
	faults       []*Fault
	handlers     []func(*Request) *Response
}

func (s *state) id() int {
	s.nextID++
	return s.nextID
}

// epoch is where the fake's clock starts.
var epoch = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

// now is the fake's clock: a second further on every change.
func (s *state) now() time.Time {
	s.clock++
	return epoch.Add(time.Duration(s.clock) * time.Second)
}

func (s *state) user(id int) gitlab.User {
	for _, u := range s.users {
		if u.ID == id {
			return gitlab.User{ID: u.ID, Username: u.Username}
		}
	}
	return gitlab.User{}
}

func (s *state) userByName(username string) Account {
	for _, u := range s.users {
		if u.Username == username {
			return u
		}
	}
	panic("gitlabtest: no user " + username)
}

// findProject finds a project by its full path or its id.
func (s *state) findProject(project string) *projectRec {
	for _, p := range s.projects {
		if p.path == project || strconv.FormatInt(p.id, 10) == project {
			return p
		}
	}
	return nil
}

func (s *state) project(project string) *projectRec {
	if p := s.findProject(project); p != nil {
		return p
	}
	panic("gitlabtest: no project " + project)
}

func (p *projectRec) mr(iid int) *mrRec {
	for _, m := range p.mrs {
		if m.mr.IID == iid {
			return m
		}
	}
	return nil
}

func (s *state) mr(project string, iid int) *mrRec {
	if m := s.project(project).mr(iid); m != nil {
		return m
	}
	panic(fmt.Sprintf("gitlabtest: no merge request %s!%d", project, iid))
}

func (s *state) addNote(m *mrRec, uid int, body string, system bool) int {
	now, id := s.now(), s.id()
	m.notes = append(m.notes, noteRec{id: id, author: uid, body: body, system: system, created: now, updated: now})
	m.mr.UpdatedAt = now
	return id
}

// resetApprovals removes the approvals given for an earlier head.
func (s *state) resetApprovals(m *mrRec) {
	m.approvals = slices.DeleteFunc(m.approvals, func(a approval) bool { return a.sha != m.mr.SHA })
}

// ruleState is rule with who approved by it, and whether that is enough.
func (s *state) ruleState(m *mrRec, rule gitlab.ApprovalRule) gitlab.ApprovalRule {
	by := []gitlab.User{}
	for _, a := range m.approvals {
		u := s.user(a.user)
		eligible := rule.RuleType == "any_approver" || slices.ContainsFunc(rule.EligibleApprovers, func(e gitlab.User) bool {
			return e.Username == u.Username || (e.ID != 0 && e.ID == u.ID)
		})
		if eligible {
			by = append(by, u)
		}
	}
	rule.ApprovedBy = by
	rule.Approved = len(by) >= rule.ApprovalsRequired
	return rule
}

func (s *state) rulesMet(m *mrRec) bool {
	for _, r := range m.rules {
		if !s.ruleState(m, r).Approved {
			return false
		}
	}
	return true
}

// mergeStatus is detailed_merge_status: what the test set, else worked out
// as GitLab does, first reason first.
func (s *state) mergeStatus(m *mrRec) string {
	if m.mergeStatus != "" {
		return m.mergeStatus
	}
	unresolved := slices.ContainsFunc(m.notes, func(n noteRec) bool { return n.discussion != "" && !n.system && !n.resolved })
	switch {
	case m.mr.State != "opened":
		return "not_open"
	case m.mr.Draft:
		return "draft_status"
	case m.mr.HasConflicts:
		return "conflict"
	case !s.rulesMet(m):
		return "not_approved"
	case unresolved:
		return "discussions_not_resolved"
	}
	return "mergeable"
}

// The HTTP side: requests in, GitLab's answers out.

func (g *GitLab) serve(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	path, query, _ := strings.Cut(r.RequestURI, "?")
	req := &Request{Method: strings.ToUpper(r.Method), Path: path, Query: query, Header: r.Header.Clone(), Body: body}
	resp := g.answer(req)
	maps.Copy(w.Header(), resp.Header)
	status := resp.Status
	if status == 0 {
		status = http.StatusOK
	}
	w.WriteHeader(status)
	_, _ = w.Write(resp.Body)
}

func (g *GitLab) answer(req *Request) *Response {
	s := g.lock()
	token := req.Header.Get("PRIVATE-TOKEN")
	if token == "" {
		token, _ = strings.CutPrefix(req.Header.Get("Authorization"), "Bearer ")
	}
	for _, u := range s.users {
		if token != "" && u.Token == token {
			req.User = u.Username
		}
	}
	s.log = append(s.log, *req)
	var fault *Fault
	for _, f := range s.faults {
		if f.matches(req.Method, req.Path) {
			if f.Times > 0 {
				f.Times--
			}
			c := *f
			fault = &c
			break
		}
	}
	handlers := slices.Clone(s.handlers)
	g.unlock()

	if fault != nil {
		time.Sleep(fault.Delay)
		if !fault.Slow && !fault.LoseAnswer {
			return failure(fault)
		}
	}
	resp := g.respond(req, handlers)
	if fault != nil && fault.LoseAnswer {
		return failure(fault)
	}
	return resp
}

// respond is the answer of the first handler that has one, else the fake's.
// A panic, a bug in the fake or a handler, is a 500 saying what went wrong,
// not a dropped connection the client would retry.
func (g *GitLab) respond(req *Request, handlers []func(*Request) *Response) (resp *Response) {
	defer func() {
		if p := recover(); p != nil {
			resp = message(http.StatusInternalServerError, fmt.Sprintf("gitlabtest: %v", p))
		}
	}()
	for _, h := range handlers {
		if r := h(req); r != nil {
			return r
		}
	}
	s := g.lock()
	defer g.unlock()
	return s.route(req)
}

func failure(f *Fault) *Response {
	r := &Response{Status: f.status(), Header: http.Header{}, Body: fmt.Appendf(nil, "%d (gitlabtest fault)", f.status())}
	if f.RetryAfter != "" {
		r.Header.Set("Retry-After", f.RetryAfter)
	}
	return r
}

func equalFold(a, b string) bool { return strings.EqualFold(a, b) }

func hasSuffix(s, suffix string) bool { return strings.HasSuffix(s, suffix) }

func ok(v any) *Response { return JSON(http.StatusOK, v) }

func created(v any) *Response { return JSON(http.StatusCreated, v) }

func message(status int, msg string) *Response {
	return JSON(status, map[string]string{"message": msg})
}

func notFound(what string) *Response {
	if what != "" {
		what += " "
	}
	return message(http.StatusNotFound, "404 "+what+"Not Found")
}

func missing(param string) *Response {
	return JSON(http.StatusBadRequest, map[string]string{"error": param + " is missing"})
}

// params are the parameters of a request: the JSON body, a form body, and
// the query, as GitLab takes them all.
type params struct {
	json map[string]any
	form url.Values
}

func newParams(req *Request) params {
	p := params{form: url.Values{}}
	d := json.NewDecoder(bytes.NewReader(req.Body))
	d.UseNumber()
	_ = d.Decode(&p.json)
	if strings.HasPrefix(req.Header.Get("Content-Type"), "application/x-www-form-urlencoded") {
		f, _ := url.ParseQuery(string(req.Body))
		for k, v := range f {
			p.form[k] = append(p.form[k], v...)
		}
	}
	q, _ := url.ParseQuery(req.Query)
	for k, v := range q {
		p.form[k] = append(p.form[k], v...)
	}
	return p
}

func (p params) get(name string) (any, bool) {
	if v, ok := p.json[name]; ok && v != nil {
		return v, true
	}
	if v := p.form[name]; len(v) > 0 {
		return v[0], true
	}
	return nil, false
}

func (p params) str(name string) (string, bool) {
	v, ok := p.get(name)
	if !ok {
		return "", false
	}
	switch x := v.(type) {
	case string:
		return x, true
	case json.Number:
		return x.String(), true
	}
	b, _ := json.Marshal(v)
	return string(b), true
}

// list is a list given as "a,b" or as an array.
func (p params) list(name string) ([]string, bool) {
	v, ok := p.get(name)
	if !ok {
		return nil, false
	}
	out := []string{}
	switch x := v.(type) {
	case []any:
		for _, e := range x {
			if s, ok := e.(string); ok {
				out = append(out, s)
			}
		}
	case string:
		for l := range strings.SplitSeq(x, ",") {
			if l = strings.TrimSpace(l); l != "" {
				out = append(out, l)
			}
		}
	}
	return out, true
}

// page is one page of items, with GitLab's paging headers.
func (s *state) page(req *Request, items []any) *Response {
	perPage, err := strconv.Atoi(req.Param("per_page"))
	if err != nil {
		perPage = 20
	}
	perPage = min(max(perPage, 1), min(s.maxPerPage, 100))
	page, err := strconv.Atoi(req.Param("page"))
	if err != nil || page < 1 {
		page = 1
	}
	total := len(items)
	pages := max((total+perPage-1)/perPage, 1)
	from := min((page-1)*perPage, total)
	body := items[from:min(from+perPage, total)]
	if body == nil {
		body = []any{}
	}
	r := ok(body)
	next, prev := "", ""
	if page < pages {
		next = strconv.Itoa(page + 1)
	}
	if page > 1 {
		prev = strconv.Itoa(page - 1)
	}
	r.Header.Set("X-Page", strconv.Itoa(page))
	r.Header.Set("X-Per-Page", strconv.Itoa(perPage))
	r.Header.Set("X-Total", strconv.Itoa(total))
	r.Header.Set("X-Total-Pages", strconv.Itoa(pages))
	r.Header.Set("X-Next-Page", next)
	r.Header.Set("X-Prev-Page", prev)
	return r
}

// at says whether segs are pattern, "*" standing for any one segment.
func at(segs []string, pattern ...string) bool {
	if len(segs) != len(pattern) {
		return false
	}
	for i, p := range pattern {
		if p != "*" && p != segs[i] {
			return false
		}
	}
	return true
}

func (s *state) userValue(id int) map[string]any {
	u := s.user(id)
	return map[string]any{"id": u.ID, "username": u.Username, "name": u.Username, "state": "active", "web_url": s.url + "/" + u.Username}
}

func (s *state) route(req *Request) *Response {
	rest, isAPI := strings.CutPrefix(req.Path, "/api/v4/")
	if !isAPI {
		return notFound("")
	}
	if req.User == "" {
		return message(http.StatusUnauthorized, "401 Unauthorized")
	}
	uid := s.userByName(req.User).ID
	segs := strings.Split(rest, "/")
	for i, seg := range segs {
		if d, err := url.PathUnescape(seg); err == nil {
			segs[i] = d
		}
	}
	switch {
	case req.Method == http.MethodGet && at(segs, "user"):
		return ok(s.userValue(uid))
	case len(segs) >= 2 && segs[0] == "projects":
		p := s.findProject(segs[1])
		if p == nil {
			return notFound("Project")
		}
		return s.projectRoute(req, newParams(req), uid, p, segs[2:])
	}
	return notFound("")
}

func (s *state) projectRoute(req *Request, ps params, uid int, p *projectRec, rest []string) *Response {
	get := req.Method == http.MethodGet
	switch {
	case get && at(rest):
		return ok(map[string]any{"id": p.id, "path_with_namespace": p.path, "name": p.path[strings.LastIndex(p.path, "/")+1:],
			"default_branch": p.defaultBranch, "web_url": s.url + "/" + p.path})
	case get && at(rest, "approvals"):
		return ok(map[string]any{"reset_approvals_on_push": p.resetApprovalsOnPush, "approvals_before_merge": 0})
	case get && at(rest, "repository", "branches", "*"):
		sha, found := p.branches[rest[2]]
		if !found {
			return notFound("Branch")
		}
		return ok(map[string]any{"name": rest[2], "commit": map[string]any{"id": sha}, "default": rest[2] == p.defaultBranch})
	case get && at(rest, "repository", "commits", "*", "statuses"):
		return s.statuses(req, ps, p, rest[2])
	case req.Method == http.MethodPost && at(rest, "statuses", "*"):
		return s.setStatus(ps, uid, p, rest[1])
	case get && at(rest, "pipelines"):
		ref, hasRef := ps.str("ref")
		sha, hasSHA := ps.str("sha")
		status, hasStatus := ps.str("status")
		var items []any
		for _, pl := range p.pipelines {
			if (!hasRef || ref == pl.ref) && (!hasSHA || sha == pl.p.SHA) && (!hasStatus || status == pl.p.Status) {
				items = append(items, map[string]any{"id": pl.p.ID, "sha": pl.p.SHA, "status": pl.p.Status, "ref": pl.ref})
			}
		}
		if req.Param("sort") != "asc" {
			slices.Reverse(items)
		}
		return s.page(req, items)
	case get && len(rest) >= 5 && rest[0] == "jobs" && rest[1] == "artifacts" && rest[3] == "raw":
		job, hasJob := ps.str("job")
		if !hasJob {
			return missing("job")
		}
		data, found := p.artifacts[artifactKey{rest[2], job, strings.Join(rest[4:], "/")}]
		if !found {
			return notFound("")
		}
		return &Response{Status: http.StatusOK, Header: http.Header{"Content-Type": {"application/octet-stream"}}, Body: data}
	case get && at(rest, "merge_requests"):
		st, _ := ps.str("state")
		source, hasSource := ps.str("source_branch")
		target, hasTarget := ps.str("target_branch")
		var items []any
		for _, m := range p.mrs {
			if (st == "" || st == "all" || st == m.mr.State) && (!hasSource || source == m.sourceBranch) && (!hasTarget || target == m.mr.TargetBranch) {
				items = append(items, s.mrValue(p, m))
			}
		}
		if req.Param("sort") != "asc" {
			slices.Reverse(items)
		}
		return s.page(req, items)
	case len(rest) >= 2 && rest[0] == "merge_requests":
		iid, err := strconv.Atoi(rest[1])
		m := p.mr(iid)
		if err != nil || m == nil {
			return notFound("")
		}
		return s.mrRoute(req, ps, uid, p, m, rest[2:])
	}
	return notFound("")
}

func (s *state) statuses(req *Request, ps params, p *projectRec, sha string) *Response {
	ref, hasRef := ps.str("ref")
	name, hasName := ps.str("name")
	latest := map[string]int{}
	for _, st := range p.statuses {
		if st.sha == sha {
			latest[st.st.Name] = max(latest[st.st.Name], st.st.ID)
		}
	}
	all := req.Param("all") == "true"
	var items []any
	for _, st := range p.statuses {
		if st.sha == sha && (!hasRef || ref == st.st.Ref) && (!hasName || name == st.st.Name) && (all || latest[st.st.Name] == st.st.ID) {
			items = append(items, s.statusValue(sha, st.st))
		}
	}
	return s.page(req, items)
}

// statusEvents are GitLab's state machine events for each state.
var statusEvents = map[string]string{
	"pending": "enqueue", "running": "run", "success": "success", "failed": "drop", "canceled": "cancel", "skipped": "skip",
}

// setStatus sets an external status. A status of that name still pending or
// running moves to the new state, and cannot "move" to the state it is in;
// a finished one stays, and a new one is added.
func (s *state) setStatus(ps params, uid int, p *projectRec, sha string) *Response {
	st, hasState := ps.str("state")
	if !hasState {
		return missing("state")
	}
	event, valid := statusEvents[st]
	if !valid {
		return JSON(http.StatusBadRequest, map[string]string{"error": "state does not have a valid value"})
	}
	name, hasName := ps.str("name")
	if !hasName {
		name, hasName = ps.str("context")
	}
	if !hasName {
		name = "default"
	}
	ref, hasRef := ps.str("ref")
	if !hasRef {
		ref = p.defaultBranch
		for _, b := range slices.Sorted(maps.Keys(p.branches)) {
			if p.branches[b] == sha {
				ref = b
				break
			}
		}
	}
	open := -1
	for i, x := range p.statuses {
		if x.sha == sha && x.st.Ref == ref && x.st.Name == name && (x.st.Status == "pending" || x.st.Status == "running") {
			open = i
		}
	}
	if open >= 0 && p.statuses[open].st.Status == st {
		return message(http.StatusBadRequest, fmt.Sprintf("Cannot transition status via :%s from :%s", event, st))
	}
	desc, _ := ps.str("description")
	target, _ := ps.str("target_url")
	pipeline := 0
	if v, has := ps.str("pipeline_id"); has {
		pipeline, _ = strconv.Atoi(v)
	}
	cs := gitlab.CommitStatus{Name: name, Status: st, Description: desc, TargetURL: target, PipelineID: pipeline, Ref: ref, Author: s.user(uid)}
	if open >= 0 {
		cs.ID = p.statuses[open].st.ID
		p.statuses[open].st = cs
	} else {
		cs.ID = s.id()
		p.statuses = append(p.statuses, statusRec{sha: sha, st: cs})
	}
	return created(s.statusValue(sha, cs))
}

func (s *state) statusValue(sha string, st gitlab.CommitStatus) map[string]any {
	v := map[string]any{
		"id": st.ID, "sha": sha, "ref": st.Ref, "status": st.Status, "name": st.Name,
		"description": st.Description, "target_url": st.TargetURL, "allow_failure": st.AllowFailure,
		"author": s.userValue(st.Author.ID),
	}
	if st.PipelineID != 0 {
		v["pipeline_id"] = st.PipelineID
	}
	return v
}

func (s *state) mrValue(p *projectRec, m *mrRec) map[string]any {
	v := roundTrip[map[string]any](m.mr)
	v["id"] = m.id
	v["title"] = m.title
	v["source_branch"] = m.sourceBranch
	v["source_project_id"] = p.id
	v["target_project_id"] = p.id
	v["author"] = s.userValue(m.author)
	v["detailed_merge_status"] = s.mergeStatus(m)
	v["references"] = map[string]any{"full": fmt.Sprintf("%s!%d", p.path, m.mr.IID)}
	return v
}

func (s *state) noteValue(iid int, n noteRec) map[string]any {
	var typ any
	switch {
	case n.discussion != "" && n.position != nil:
		typ = "DiffNote"
	case n.discussion != "":
		typ = "DiscussionNote"
	}
	resolvable := n.discussion != "" && !n.system
	v := map[string]any{
		"id": n.id, "body": n.body, "author": s.userValue(n.author), "system": n.system,
		"created_at": n.created, "updated_at": n.updated, "noteable_type": "MergeRequest", "noteable_iid": iid,
		"type": typ, "resolvable": resolvable, "resolved": resolvable && n.resolved,
	}
	if n.position != nil {
		v["position"] = n.position
	}
	return v
}

// discussions are the threads: those opened as threads, and a thread of its
// own for each plain note, as GitLab lists them.
func (s *state) discussions(m *mrRec) []any {
	type thread struct {
		id         string
		individual bool
		notes      []any
	}
	var ts []*thread
	for _, n := range m.notes {
		nv := s.noteValue(m.mr.IID, n)
		if n.discussion == "" {
			ts = append(ts, &thread{fmt.Sprintf("%040x", n.id), true, []any{nv}})
			continue
		}
		i := slices.IndexFunc(ts, func(t *thread) bool { return t.id == n.discussion })
		if i < 0 {
			ts = append(ts, &thread{n.discussion, false, nil})
			i = len(ts) - 1
		}
		ts[i].notes = append(ts[i].notes, nv)
	}
	out := []any{}
	for _, t := range ts {
		out = append(out, map[string]any{"id": t.id, "individual_note": t.individual, "notes": t.notes})
	}
	return out
}

func (s *state) approvalsValue(m *mrRec) map[string]any {
	required := 0
	for _, r := range m.rules {
		required += r.ApprovalsRequired
	}
	approved := len(m.approvals) > 0
	if len(m.rules) > 0 {
		approved = s.rulesMet(m)
	}
	by := []any{}
	for _, a := range m.approvals {
		by = append(by, map[string]any{"user": s.userValue(a.user)})
	}
	return map[string]any{
		"id": m.id, "iid": m.mr.IID, "project_id": m.mr.ProjectID, "approved": approved,
		"approvals_required": required, "approvals_left": max(required-len(m.approvals), 0), "approved_by": by,
	}
}

func addLabel(labels []string, l string, scoped bool) []string {
	if slices.Contains(labels, l) {
		return labels
	}
	if i := strings.LastIndex(l, "::"); scoped && i >= 0 {
		scope := l[:i]
		labels = slices.DeleteFunc(labels, func(x string) bool {
			j := strings.LastIndex(x, "::")
			return j >= 0 && x[:j] == scope
		})
	}
	return append(labels, l)
}

func (s *state) mrRoute(req *Request, ps params, uid int, p *projectRec, m *mrRec, rest []string) *Response {
	iid := m.mr.IID
	switch req.Method + " " + strings.Join(rest, "/") {
	case "GET ":
		return ok(s.mrValue(p, m))
	case "PUT ":
		labels, has := ps.list("labels")
		if !has {
			labels = slices.Clone(m.mr.Labels)
		}
		add, _ := ps.list("add_labels")
		for _, l := range add {
			labels = addLabel(labels, l, s.scopedLabels)
		}
		remove, _ := ps.list("remove_labels")
		m.mr.Labels = slices.DeleteFunc(labels, func(l string) bool { return slices.Contains(remove, l) })
		if t, has := ps.str("title"); has {
			m.mr.Draft = strings.HasPrefix(t, "Draft:") || strings.HasPrefix(t, "[Draft]") || strings.HasPrefix(t, "(Draft)")
			m.title = t
		}
		if b, has := ps.str("target_branch"); has {
			m.mr.TargetBranch = b
		}
		switch e, _ := ps.str("state_event"); {
		case e == "close" && m.mr.State == "opened":
			m.mr.State = "closed"
		case e == "reopen" && m.mr.State == "closed":
			m.mr.State = "opened"
		}
		m.mr.UpdatedAt = s.now()
		return ok(s.mrValue(p, m))
	case "GET notes":
		var notes []any
		for _, n := range m.notes {
			notes = append(notes, s.noteValue(iid, n))
		}
		if req.Param("sort") != "asc" {
			slices.Reverse(notes)
		}
		return s.page(req, notes)
	case "POST notes":
		body, _ := ps.str("body")
		if body == "" {
			return missing("body")
		}
		id := s.addNote(m, uid, body, false)
		return created(s.noteValue(iid, m.notes[slices.IndexFunc(m.notes, func(n noteRec) bool { return n.id == id })]))
	case "GET approvals":
		return ok(s.approvalsValue(m))
	case "GET approval_state":
		rules := []gitlab.ApprovalRule{}
		for _, r := range m.rules {
			rules = append(rules, s.ruleState(m, r))
		}
		return ok(map[string]any{"approval_rules_overwritten": false, "rules": rules})
	case "POST approve":
		if sha, has := ps.str("sha"); has && sha != m.mr.SHA {
			return message(http.StatusConflict, "SHA does not match HEAD of source branch: "+m.mr.SHA)
		}
		if m.mr.State != "opened" || slices.ContainsFunc(m.approvals, func(a approval) bool { return a.user == uid }) {
			return message(http.StatusUnauthorized, "401 Unauthorized")
		}
		m.approvals = append(m.approvals, approval{user: uid, sha: m.mr.SHA})
		s.addNote(m, uid, "approved this merge request", true)
		return created(s.approvalsValue(m))
	case "POST unapprove":
		i := slices.IndexFunc(m.approvals, func(a approval) bool { return a.user == uid })
		if i < 0 {
			return notFound("")
		}
		m.approvals = slices.Delete(m.approvals, i, i+1)
		s.addNote(m, uid, "unapproved this merge request", true)
		return created(s.approvalsValue(m))
	case "GET diffs":
		var diffs []any
		for _, d := range m.diffs {
			diffs = append(diffs, d)
		}
		return s.page(req, diffs)
	case "GET discussions":
		return s.page(req, s.discussions(m))
	case "POST discussions":
		body, _ := ps.str("body")
		if body == "" {
			return missing("body")
		}
		now, id, d := s.now(), s.id(), fmt.Sprintf("%040x", s.id())
		n := noteRec{id: id, author: uid, body: body, created: now, updated: now, discussion: d}
		if pos, has := ps.get("position"); has {
			if _, isObject := pos.(map[string]any); isObject {
				n.position, _ = json.Marshal(pos)
			}
		}
		m.notes = append(m.notes, n)
		m.mr.UpdatedAt = now
		return s.discussion(m, d, http.StatusCreated)
	}
	switch {
	case len(rest) == 2 && rest[0] == "notes":
		return s.noteRoute(req, ps, uid, m, rest[1])
	case req.Method == http.MethodGet && at(rest, "discussions", "*"):
		return s.discussion(m, rest[1], http.StatusOK)
	case req.Method == http.MethodPut && at(rest, "discussions", "*"):
		resolved, has := ps.str("resolved")
		if !has {
			return missing("resolved")
		}
		found := false
		for i := range m.notes {
			if m.notes[i].discussion == rest[1] {
				m.notes[i].resolved = resolved == "true"
				found = true
			}
		}
		if !found {
			return notFound("")
		}
		return s.discussion(m, rest[1], http.StatusOK)
	case req.Method == http.MethodPost && at(rest, "discussions", "*", "notes"):
		body, _ := ps.str("body")
		if body == "" {
			return missing("body")
		}
		if !slices.ContainsFunc(m.notes, func(n noteRec) bool { return n.discussion == rest[1] }) {
			return notFound("")
		}
		now := s.now()
		n := noteRec{id: s.id(), author: uid, body: body, created: now, updated: now, discussion: rest[1]}
		m.notes = append(m.notes, n)
		m.mr.UpdatedAt = now
		return created(s.noteValue(iid, n))
	}
	return notFound("")
}

func (s *state) noteRoute(req *Request, ps params, uid int, m *mrRec, id string) *Response {
	i := slices.IndexFunc(m.notes, func(n noteRec) bool { return strconv.Itoa(n.id) == id })
	if i < 0 {
		return notFound("Note")
	}
	if req.Method == http.MethodGet {
		return ok(s.noteValue(m.mr.IID, m.notes[i]))
	}
	if m.notes[i].author != uid || m.notes[i].system {
		return message(http.StatusForbidden, "403 Forbidden")
	}
	switch req.Method {
	case http.MethodPut:
		body, _ := ps.str("body")
		if body == "" {
			return missing("body")
		}
		m.notes[i].body = body
		m.notes[i].updated = s.now()
		return ok(s.noteValue(m.mr.IID, m.notes[i]))
	case http.MethodDelete:
		m.notes = slices.Delete(m.notes, i, i+1)
		return &Response{Status: http.StatusNoContent}
	}
	return notFound("")
}

func (s *state) discussion(m *mrRec, id string, status int) *Response {
	for _, d := range s.discussions(m) {
		if d.(map[string]any)["id"] == id {
			return JSON(status, d)
		}
	}
	return notFound("")
}
