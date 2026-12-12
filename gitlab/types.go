package gitlab

import "time"

// User is a GitLab account.
type User struct {
	ID       int    `json:"id"`
	Username string `json:"username"`
}

// DiffRefs are the commits a merge request diff is computed from; a diff
// thread's position quotes them.
type DiffRefs struct {
	BaseSHA  string `json:"base_sha"`
	HeadSHA  string `json:"head_sha"`
	StartSHA string `json:"start_sha"`
}

// Pipeline is a CI pipeline, as a merge request or a list names it.
type Pipeline struct {
	ID     int    `json:"id"`
	SHA    string `json:"sha"`
	Status string `json:"status"`
}

// MergeRequest holds the fields of a merge request that reviewing tools check.
type MergeRequest struct {
	// ProjectID is the numeric id of the merge request's project.
	ProjectID    int64     `json:"project_id"`
	IID          int       `json:"iid"`
	State        string    `json:"state"`
	Draft        bool      `json:"draft"`
	SHA          string    `json:"sha"`
	TargetBranch string    `json:"target_branch"`
	UpdatedAt    time.Time `json:"updated_at"`
	WebURL       string    `json:"web_url"`
	DiffRefs     DiffRefs  `json:"diff_refs"`
	HeadPipeline *Pipeline `json:"head_pipeline"`
	Labels       []string  `json:"labels"`
	// DetailedMergeStatus is approvals_syncing while GitLab is still
	// resetting the approvals after a push.
	DetailedMergeStatus string `json:"detailed_merge_status"`
	// HasConflicts: the source branch conflicts with the target branch, as of
	// GitLab's last check (see Conflicts).
	HasConflicts bool `json:"has_conflicts"`
}

// Conflicts: GitLab checked the head commit and found that it conflicts with
// the target branch. While GitLab is still checking (after a push),
// has_conflicts may be the previous commit's, and does not count. A
// detailed_merge_status of conflict counts even with has_conflicts false: the
// list of merge requests shows a merge request whose target branch moved on
// (merge_status cannot_be_merged_recheck) so until GitLab checks it again,
// and only a GET of that one merge request makes it check.
func (mr MergeRequest) Conflicts() bool {
	switch mr.DetailedMergeStatus {
	case "unchecked", "checking", "preparing":
		return false
	case "conflict":
		return true
	}
	return mr.HasConflicts
}

// ApprovalRule is one rule of the approval state: a CODEOWNERS section rule
// (rule_type code_owner, section = the section name), "All Members" or a
// project rule.
type ApprovalRule struct {
	Name              string `json:"name"`
	RuleType          string `json:"rule_type"`
	Section           string `json:"section"`
	ApprovalsRequired int    `json:"approvals_required"`
	Approved          bool   `json:"approved"`
	ApprovedBy        []User `json:"approved_by"`
	EligibleApprovers []User `json:"eligible_approvers"`
}

// ApprovalState is the approval state of a merge request, rule by rule.
type ApprovalState struct {
	Rules []ApprovalRule `json:"rules"`
}

// Diff is one changed file of a merge request; Diff is its unified diff
// without the headers.
type Diff struct {
	OldPath     string `json:"old_path"`
	NewPath     string `json:"new_path"`
	Diff        string `json:"diff"`
	NewFile     bool   `json:"new_file"`
	DeletedFile bool   `json:"deleted_file"`
}

// CommitStatus is a status of a commit: a CI job or an external status. A
// read fills Status (pending, running, success, failed, canceled or
// skipped); SetCommitStatus sends State.
type CommitStatus struct {
	ID           int    `json:"id,omitempty"`
	Name         string `json:"name"`
	Status       string `json:"status,omitempty"`
	State        string `json:"state,omitempty"`
	Description  string `json:"description,omitempty"`
	TargetURL    string `json:"target_url,omitempty"`
	PipelineID   int    `json:"pipeline_id,omitempty"`
	Ref          string `json:"ref"`
	AllowFailure bool   `json:"allow_failure"`
	Author       User   `json:"author"`
}

// Note is a comment on a merge request.
type Note struct {
	ID     int    `json:"id"`
	Body   string `json:"body"`
	System bool   `json:"system"`
	Author User   `json:"author"`
}

// Position places a diff thread on one line of the new side of a merge
// request diff.
type Position struct {
	BaseSHA      string `json:"base_sha"`
	StartSHA     string `json:"start_sha"`
	HeadSHA      string `json:"head_sha"`
	PositionType string `json:"position_type"`
	OldPath      string `json:"old_path"`
	NewPath      string `json:"new_path"`
	NewLine      int    `json:"new_line"`
}

// Discussion is a thread on a merge request.
type Discussion struct {
	ID    string           `json:"id"`
	Notes []DiscussionNote `json:"notes"`
}

// DiscussionNote is one note of a thread; the first one of a diff thread
// has its Position.
type DiscussionNote struct {
	ID       int       `json:"id"`
	Body     string    `json:"body"`
	System   bool      `json:"system"`
	Author   User      `json:"author"`
	Resolved bool      `json:"resolved"`
	Position *Position `json:"position"`
}
