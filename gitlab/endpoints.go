package gitlab

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

func projectPath(project string) string { return "/projects/" + url.PathEscape(project) }

// MergeRequestPath is the API path of merge request iid of project.
func MergeRequestPath(project string, iid int) string {
	return projectPath(project) + "/merge_requests/" + strconv.Itoa(iid)
}

// CurrentUser returns the account of the token.
func (c *Client) CurrentUser(ctx context.Context) (User, error) {
	var u User
	_, err := c.Do(ctx, http.MethodGet, "/user", nil, nil, &u)
	return u, err
}

// DefaultBranch returns the default branch of project.
func (c *Client) DefaultBranch(ctx context.Context, project string) (string, error) {
	var p struct {
		DefaultBranch string `json:"default_branch"`
	}
	_, err := c.Do(ctx, http.MethodGet, projectPath(project), nil, nil, &p)
	return p.DefaultBranch, err
}

// ResetApprovalsOnPush says whether project removes the approvals of a merge
// request when commits are added to it.
func (c *Client) ResetApprovalsOnPush(ctx context.Context, project string) (bool, error) {
	var a struct {
		ResetApprovalsOnPush bool `json:"reset_approvals_on_push"`
	}
	_, err := c.Do(ctx, http.MethodGet, projectPath(project)+"/approvals", nil, nil, &a)
	return a.ResetApprovalsOnPush, err
}

// BranchHead returns the commit branch of project points at.
func (c *Client) BranchHead(ctx context.Context, project, branch string) (string, error) {
	var b struct {
		Commit struct {
			ID string `json:"id"`
		} `json:"commit"`
	}
	_, err := c.Do(ctx, http.MethodGet, projectPath(project)+"/repository/branches/"+url.PathEscape(branch), nil, nil, &b)
	return b.Commit.ID, err
}

// MergeRequest returns merge request iid of project.
func (c *Client) MergeRequest(ctx context.Context, project string, iid int) (MergeRequest, error) {
	var mr MergeRequest
	_, err := c.Do(ctx, http.MethodGet, MergeRequestPath(project, iid), nil, nil, &mr)
	return mr, err
}

// OpenMergeRequests returns the open merge requests of project, all pages.
func (c *Client) OpenMergeRequests(ctx context.Context, project string) ([]MergeRequest, error) {
	return c.MergeRequests(ctx, project, url.Values{"state": {"opened"}})
}

// MergeRequests returns the merge requests of project the query selects
// (state, wip, order_by...), all pages.
func (c *Client) MergeRequests(ctx context.Context, project string, query url.Values) ([]MergeRequest, error) {
	return List[MergeRequest](ctx, c, projectPath(project)+"/merge_requests", query)
}

// UpdateMergeRequest changes the fields of merge request iid (add_labels,
// remove_labels...).
func (c *Client) UpdateMergeRequest(ctx context.Context, project string, iid int, fields map[string]any) error {
	_, err := c.Do(ctx, http.MethodPut, MergeRequestPath(project, iid), nil, fields, nil)
	return err
}

// AddLabel adds a label to merge request iid; GitLab creates a missing
// project label, and a scoped one ("scope::value") replaces its siblings.
func (c *Client) AddLabel(ctx context.Context, project string, iid int, label string) error {
	return c.UpdateMergeRequest(ctx, project, iid, map[string]any{"add_labels": label})
}

// Notes returns the notes of merge request iid, oldest first, all pages.
func (c *Client) Notes(ctx context.Context, project string, iid int) ([]Note, error) {
	return List[Note](ctx, c, MergeRequestPath(project, iid)+"/notes", url.Values{"sort": {"asc"}, "order_by": {"created_at"}})
}

// CreateNote posts a comment at the bottom of merge request iid.
func (c *Client) CreateNote(ctx context.Context, project string, iid int, body string) error {
	_, err := c.Do(ctx, http.MethodPost, MergeRequestPath(project, iid)+"/notes", nil, map[string]string{"body": body}, nil)
	return err
}

// UpdateNote replaces the body of a note, quietly: nobody is notified.
func (c *Client) UpdateNote(ctx context.Context, project string, iid, note int, body string) error {
	_, err := c.Do(ctx, http.MethodPut, fmt.Sprintf("%s/notes/%d", MergeRequestPath(project, iid), note), nil, map[string]string{"body": body}, nil)
	return err
}

// DeleteNote deletes a note of merge request iid.
func (c *Client) DeleteNote(ctx context.Context, project string, iid, note int) error {
	_, err := c.Do(ctx, http.MethodDelete, fmt.Sprintf("%s/notes/%d", MergeRequestPath(project, iid), note), nil, nil, nil)
	return err
}

// ApprovedBy returns the users who approved merge request iid.
func (c *Client) ApprovedBy(ctx context.Context, project string, iid int) ([]User, error) {
	var a struct {
		ApprovedBy []struct {
			User User `json:"user"`
		} `json:"approved_by"`
	}
	if _, err := c.Do(ctx, http.MethodGet, MergeRequestPath(project, iid)+"/approvals", nil, nil, &a); err != nil {
		return nil, err
	}
	users := []User{}
	for _, x := range a.ApprovedBy {
		users = append(users, x.User)
	}
	return users, nil
}

// ApprovalState returns the approval rules of merge request iid and who
// approved each.
func (c *Client) ApprovalState(ctx context.Context, project string, iid int) (ApprovalState, error) {
	var a ApprovalState
	_, err := c.Do(ctx, http.MethodGet, MergeRequestPath(project, iid)+"/approval_state", nil, nil, &a)
	return a, err
}

// Approve approves merge request iid as the token's user, only while its head
// is sha: GitLab refuses with 409 when a push moved it.
func (c *Client) Approve(ctx context.Context, project string, iid int, sha string) error {
	_, err := c.Do(ctx, http.MethodPost, MergeRequestPath(project, iid)+"/approve", nil, map[string]string{"sha": sha}, nil)
	return err
}

// Unapprove withdraws the token user's approval of merge request iid. A
// merge request it has not approved (GitLab already removed the approval on
// push) is not an error: GitLab answers that with 404, some versions 401.
func (c *Client) Unapprove(ctx context.Context, project string, iid int) error {
	_, err := c.Do(ctx, http.MethodPost, MergeRequestPath(project, iid)+"/unapprove", nil, nil, nil)
	if HasStatus(err, http.StatusNotFound, http.StatusUnauthorized) {
		return nil
	}
	return err
}

// Diffs returns the changed files of merge request iid, all pages.
func (c *Client) Diffs(ctx context.Context, project string, iid int) ([]Diff, error) {
	return List[Diff](ctx, c, MergeRequestPath(project, iid)+"/diffs", nil)
}

// Discussions returns the threads of merge request iid, all pages.
func (c *Client) Discussions(ctx context.Context, project string, iid int) ([]Discussion, error) {
	return List[Discussion](ctx, c, MergeRequestPath(project, iid)+"/discussions", nil)
}

// CreateDiscussion opens a thread on one line of the diff of merge request
// iid and returns it.
func (c *Client) CreateDiscussion(ctx context.Context, project string, iid int, body string, pos Position) (Discussion, error) {
	var d Discussion
	_, err := c.Do(ctx, http.MethodPost, MergeRequestPath(project, iid)+"/discussions", nil, map[string]any{"body": body, "position": pos}, &d)
	return d, err
}

// ReplyDiscussion adds a note to a thread of merge request iid.
func (c *Client) ReplyDiscussion(ctx context.Context, project string, iid int, discussion, body string) error {
	_, err := c.Do(ctx, http.MethodPost, MergeRequestPath(project, iid)+"/discussions/"+url.PathEscape(discussion)+"/notes", nil, map[string]string{"body": body}, nil)
	return err
}

// ResolveDiscussion resolves a thread of merge request iid.
func (c *Client) ResolveDiscussion(ctx context.Context, project string, iid int, discussion string) error {
	_, err := c.Do(ctx, http.MethodPut, MergeRequestPath(project, iid)+"/discussions/"+url.PathEscape(discussion), url.Values{"resolved": {"true"}}, nil, nil)
	return err
}

// CommitStatuses returns the latest status of each name on commit sha of
// project, all pages.
func (c *Client) CommitStatuses(ctx context.Context, project, sha string) ([]CommitStatus, error) {
	return List[CommitStatus](ctx, c, projectPath(project)+"/repository/commits/"+url.PathEscape(sha)+"/statuses", nil)
}

// AllCommitStatuses returns every status on commit sha of project, older
// ones of a name included, all pages.
func (c *Client) AllCommitStatuses(ctx context.Context, project, sha string) ([]CommitStatus, error) {
	return List[CommitStatus](ctx, c, projectPath(project)+"/repository/commits/"+url.PathEscape(sha)+"/statuses", url.Values{"all": {"true"}})
}

// SetCommitStatus sets an external status on commit sha of project: st's
// State, Name, Description, TargetURL and, when set, PipelineID.
func (c *Client) SetCommitStatus(ctx context.Context, project, sha string, st CommitStatus) error {
	body := map[string]any{"state": st.State, "name": st.Name, "description": st.Description, "target_url": st.TargetURL}
	if st.PipelineID != 0 {
		body["pipeline_id"] = st.PipelineID
	}
	_, err := c.Do(ctx, http.MethodPost, projectPath(project)+"/statuses/"+url.PathEscape(sha), nil, body, nil)
	return err
}

// JobArtifact reads one file of the artifacts of the latest successful job
// of that name on ref.
func (c *Client) JobArtifact(ctx context.Context, project, ref, job, path string) ([]byte, error) {
	segs := strings.Split(path, "/")
	for i, s := range segs {
		segs[i] = url.PathEscape(s)
	}
	var data []byte
	_, err := c.Do(ctx, http.MethodGet, projectPath(project)+"/jobs/artifacts/"+url.PathEscape(ref)+"/raw/"+strings.Join(segs, "/"),
		url.Values{"job": {job}}, nil, &data)
	return data, err
}

// Pipelines returns one page of the pipelines of project the query selects
// (ref, order_by, sort, per_page...): a project has many, and a caller
// rarely wants more than the newest.
func (c *Client) Pipelines(ctx context.Context, project string, query url.Values) ([]Pipeline, error) {
	var ps []Pipeline
	_, err := c.Do(ctx, http.MethodGet, projectPath(project)+"/pipelines", query, nil, &ps)
	return ps, err
}
