package webhook

import (
	"encoding/json"
	"strings"
)

// The events of GitLab's webhooks that tools on merge requests read, with
// the fields they use; everything else is in Hook.Payload. A field GitLab
// leaves out or sends as null reads as the zero value.

// User is who did it.
type User struct {
	ID       int    `json:"id"`
	Username string `json:"username"`
	Name     string `json:"name"`
}

// Project is the project of the event.
type Project struct {
	ID int64 `json:"id"`
	// PathWithNamespace is the full path, such as group/project.
	PathWithNamespace string `json:"path_with_namespace"`
	WebURL            string `json:"web_url"`
	DefaultBranch     string `json:"default_branch"`
}

// Label is a label on a merge request.
type Label struct {
	ID    int    `json:"id"`
	Title string `json:"title"`
}

// Commit is a commit as hooks quote it.
type Commit struct {
	ID string `json:"id"`
	// Title is the first line of the message.
	Title   string `json:"title"`
	Message string `json:"message"`
	URL     string `json:"url"`
}

// MergeRequestAttributes is a merge request as hooks describe it: the
// object_attributes of a merge request event, the merge_request of a note or
// pipeline event (with fewer fields).
type MergeRequestAttributes struct {
	// ID is the id across the instance; IID the number in the project, as
	// in !7.
	ID    int    `json:"id"`
	IID   int    `json:"iid"`
	Title string `json:"title"`
	// State is opened, closed, merged or locked.
	State string `json:"state"`
	// Action is what happened, in a merge request event: open, close,
	// reopen, update, approval, approved, unapproval, unapproved, merge.
	Action       string `json:"action"`
	SourceBranch string `json:"source_branch"`
	TargetBranch string `json:"target_branch"`
	// SourceProjectID is another project than TargetProjectID for a fork.
	SourceProjectID int64 `json:"source_project_id"`
	TargetProjectID int64 `json:"target_project_id"`
	AuthorID        int   `json:"author_id"`
	Draft           bool  `json:"draft"`
	// DetailedMergeStatus is why it cannot be merged, or mergeable.
	DetailedMergeStatus string `json:"detailed_merge_status"`
	URL                 string `json:"url"`
	// OldRev is the head before the push, in an update that added commits;
	// empty in any other.
	OldRev     string  `json:"oldrev"`
	LastCommit *Commit `json:"last_commit"`
	Labels     []Label `json:"labels"`
	// UpdatedAt is as GitLab writes it: the format differs between events.
	UpdatedAt string `json:"updated_at"`
}

// HeadSHA is the head commit's sha, or "" when the hook does not say it.
func (a *MergeRequestAttributes) HeadSHA() string {
	if a.LastCommit == nil {
		return ""
	}
	return a.LastCommit.ID
}

// Change is a field's value before and after, in MergeRequestEvent.Changes.
type Change struct {
	Previous json.RawMessage `json:"previous"`
	Current  json.RawMessage `json:"current"`
}

// MergeRequestEvent is a merge request event (Merge Request Hook): opened,
// changed, approved, merged...
type MergeRequestEvent struct {
	User    User    `json:"user"`
	Project Project `json:"project"`
	// ObjectAttributes is the merge request and what happened to it.
	ObjectAttributes MergeRequestAttributes `json:"object_attributes"`
	Labels           []Label                `json:"labels"`
	// Changes are the fields an update changed, by name: labels, draft,
	// title...
	Changes   map[string]Change `json:"changes"`
	Reviewers []User            `json:"reviewers"`
}

// HasNewCommits says the head may be a commit the tool has not checked: the
// merge request was opened, reopened, or commits were pushed to it.
func (e *MergeRequestEvent) HasNewCommits() bool {
	a := e.ObjectAttributes
	switch a.Action {
	case "open", "reopen":
		return true
	case "update":
		return a.OldRev != ""
	}
	return false
}

// Changed says the update changed field.
func (e *MergeRequestEvent) Changed(field string) bool {
	_, ok := e.Changes[field]
	return ok
}

// NoteAttributes is the note of a note event.
type NoteAttributes struct {
	ID   int    `json:"id"`
	Note string `json:"note"`
	// NoteableType is what it is on: MergeRequest, Commit, Issue, Snippet.
	NoteableType string `json:"noteable_type"`
	AuthorID     int    `json:"author_id"`
	// System: GitLab wrote it.
	System bool `json:"system"`
	// Action is create or update.
	Action       string `json:"action"`
	DiscussionID string `json:"discussion_id"`
	// Type is DiffNote on a line of the diff, DiscussionNote in a thread,
	// empty for a plain comment.
	Type string `json:"type"`
	URL  string `json:"url"`
}

// NoteEvent is a comment (Note Hook).
type NoteEvent struct {
	User             User           `json:"user"`
	Project          Project        `json:"project"`
	ObjectAttributes NoteAttributes `json:"object_attributes"`
	// MergeRequest is the merge request of a note on one.
	MergeRequest *MergeRequestAttributes `json:"merge_request"`
}

// OnMergeRequest is the merge request the note is on, or nil.
func (e *NoteEvent) OnMergeRequest() *MergeRequestAttributes {
	if e.ObjectAttributes.NoteableType != "MergeRequest" {
		return nil
	}
	return e.MergeRequest
}

// PipelineAttributes is the pipeline of a pipeline event.
type PipelineAttributes struct {
	ID  int `json:"id"`
	IID int `json:"iid"`
	// Ref is the branch or tag; refs/merge-requests/7/head and the like for
	// a merge request pipeline.
	Ref string `json:"ref"`
	// Tag: Ref is a tag.
	Tag bool   `json:"tag"`
	SHA string `json:"sha"`
	// Source is push, merge_request_event, schedule, web...
	Source string `json:"source"`
	// Status is created, pending, running, success, failed, canceled,
	// skipped, manual...
	Status string `json:"status"`
	URL    string `json:"url"`
}

// PipelineEvent is a pipeline that changed status (Pipeline Hook).
type PipelineEvent struct {
	User             User               `json:"user"`
	Project          Project            `json:"project"`
	ObjectAttributes PipelineAttributes `json:"object_attributes"`
	// MergeRequest is the merge request of a merge request pipeline.
	MergeRequest *MergeRequestAttributes `json:"merge_request"`
	Commit       *Commit                 `json:"commit"`
}

// PushCommit is a commit of a push, with the files it touched.
type PushCommit struct {
	ID       string   `json:"id"`
	Title    string   `json:"title"`
	Message  string   `json:"message"`
	URL      string   `json:"url"`
	Added    []string `json:"added"`
	Modified []string `json:"modified"`
	Removed  []string `json:"removed"`
}

// PushEvent is a push of a branch or a tag (Push Hook, Tag Push Hook).
type PushEvent struct {
	// ObjectKind is push or tag_push.
	ObjectKind string `json:"object_kind"`
	// Before is zeros for a new ref; After is zeros for a deleted one.
	Before string `json:"before"`
	After  string `json:"after"`
	// Ref is refs/heads/... or refs/tags/....
	Ref          string  `json:"ref"`
	UserID       int     `json:"user_id"`
	UserUsername string  `json:"user_username"`
	ProjectID    int64   `json:"project_id"`
	Project      Project `json:"project"`
	// Commits are the newest commits, up to 20.
	Commits []PushCommit `json:"commits"`
	// TotalCommitsCount is how many commits the push brought, all of them.
	TotalCommitsCount int `json:"total_commits_count"`
}

// Branch is the branch pushed; ok is false for a tag.
func (e *PushEvent) Branch() (string, bool) {
	return strings.CutPrefix(e.Ref, "refs/heads/")
}

// Tag is the tag pushed; ok is false for a branch.
func (e *PushEvent) Tag() (string, bool) {
	return strings.CutPrefix(e.Ref, "refs/tags/")
}

// Created says the push created the ref.
func (e *PushEvent) Created() bool { return zeros(e.Before) }

// Deleted says the push deleted the ref.
func (e *PushEvent) Deleted() bool { return zeros(e.After) }

func zeros(sha string) bool {
	return sha != "" && strings.Trim(sha, "0") == ""
}
