package mrci

import (
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"

	"github.com/gecube/glkit/gitlab"
)

// UserID is the token's user: the author of the notes and the approval.
func (c *Client) UserID() (int, error) {
	if c.me != nil {
		return *c.me, nil
	}
	var me struct {
		ID int `json:"id"`
	}
	if _, err := c.Do(http.MethodGet, "/user", nil, &me); err != nil {
		return 0, err
	}
	c.me = &me.ID
	return me.ID, nil
}

// MergeRequest is the merge request, as GitLab tells it.
type MergeRequest = gitlab.MergeRequest

// MergeRequest reads the merge request.
func (c *Client) MergeRequest() (MergeRequest, error) {
	var mr MergeRequest
	_, err := c.Do(http.MethodGet, c.mrPath(), nil, &mr)
	return mr, err
}

// Note is one MR note.
type Note = gitlab.Note

// OwnNotes are the notes the token's user wrote earlier that own says are the
// tool's, oldest first: anybody can paste the marker, nobody else can author
// as that user.
func (c *Client) OwnNotes(own func(body string) bool) ([]Note, error) {
	me, err := c.UserID()
	if err != nil {
		return nil, err
	}
	notes, err := All[Note](c, c.mrPath()+"/notes?sort=asc&order_by=created_at")
	if err != nil {
		return nil, err
	}
	var mine []Note
	for _, n := range notes {
		if !n.System && n.Author.ID == me && own(n.Body) {
			mine = append(mine, n)
		}
	}
	return mine, nil
}

// CreateNote posts a note at the bottom of the MR.
func (c *Client) CreateNote(body string) (Note, error) {
	var n Note
	_, err := c.Do(http.MethodPost, c.mrPath()+"/notes", map[string]string{"body": body}, &n)
	return n, err
}

// UpdateNote replaces the body of a note, quietly: nobody is notified.
func (c *Client) UpdateNote(id int, body string) error {
	_, err := c.Do(http.MethodPut, fmt.Sprintf("%s/notes/%d", c.mrPath(), id), map[string]string{"body": body}, nil)
	return err
}

// DeleteNotes deletes notes; one that is gone already is fine.
func (c *Client) DeleteNotes(notes []Note) error {
	for _, n := range notes {
		_, err := c.Do(http.MethodDelete, fmt.Sprintf("%s/notes/%d", c.mrPath(), n.ID), nil, nil)
		if err != nil && !IsNotFound(err) {
			return err
		}
	}
	return nil
}

// KeepNote keeps one note on the MR saying body; key gives a note's key, ok
// false for a note that is not the tool's. When the note would say the same as
// the latest one (same key) that one is edited in place, quietly, or left alone
// if nothing changed. When it says something new it is posted at the bottom, so
// the MR's people are notified and see it where they look, and the earlier ones
// are deleted.
func (c *Client) KeepNote(body string, key func(body string) (string, bool)) error {
	own, err := c.OwnNotes(func(b string) bool { _, ok := key(b); return ok })
	if err != nil {
		return err
	}
	want, _ := key(body)
	stale := own
	if n := len(own); n > 0 {
		if k, _ := key(own[n-1].Body); k == want {
			stale = own[:n-1]
			if strings.TrimSpace(own[n-1].Body) != strings.TrimSpace(body) {
				err = c.UpdateNote(own[n-1].ID, body)
			}
		} else {
			_, err = c.CreateNote(body)
		}
	} else {
		_, err = c.CreateNote(body)
	}
	if err != nil {
		return err
	}
	// Only after the new note is there: a failed post leaves the old one.
	return c.DeleteNotes(stale)
}

// SetLabel leaves the MR with want ("" for none) and none of the other labels
// in set: a scoped label makes them exclusive where GitLab enforces it, the
// explicit removal where it does not. Nothing is written when the labels are
// right already.
func (c *Client) SetLabel(want string, set []string) error {
	mr, err := c.MergeRequest()
	if err != nil {
		return err
	}
	ours := map[string]bool{}
	for _, l := range set {
		ours[l] = true
	}
	has, stale := false, []string{}
	for _, l := range mr.Labels {
		switch {
		case l == want:
			has = true
		case ours[l]:
			stale = append(stale, l)
		}
	}
	change := map[string]string{}
	if want != "" && !has {
		change["add_labels"] = want
	}
	if len(stale) > 0 {
		change["remove_labels"] = strings.Join(stale, ",")
	}
	if len(change) == 0 {
		return nil
	}
	_, err = c.Do(http.MethodPut, c.mrPath(), change, nil)
	return err
}

// Outcome says what SetApprovalOutcome did.
type Outcome string

const (
	// OutcomeGiven: the approval was given for the checked head.
	OutcomeGiven Outcome = "given"
	// OutcomeAlready: the approval was given by an earlier attempt of the
	// same request, whose answer was lost.
	OutcomeAlready Outcome = "already"
	// OutcomeRemoved: the approval was withdrawn.
	OutcomeRemoved Outcome = "removed"
	// OutcomeNothing: there was none to withdraw.
	OutcomeNothing Outcome = "nothing"
	// OutcomeFailed: it did not work; see the error and Stands.
	OutcomeFailed Outcome = "failed"
	// OutcomeStale: the merge request's head is no longer sha, so the job
	// checked an older commit; the approval was left as it was.
	OutcomeStale Outcome = "stale"
)

// Approval is the result of SetApprovalOutcome.
type Approval struct {
	// Stands says whether the bot's approval is on the MR afterwards.
	Stands  bool
	Outcome Outcome
}

// SetApproval gives the bot's approval for sha, the head it checked, or
// withdraws it, and returns whether the bot's approval stands afterwards.
func (c *Client) SetApproval(want bool, sha string) (bool, error) {
	a, err := c.SetApprovalOutcome(want, sha)
	return a.Stands, err
}

// SetApprovalOutcome is SetApproval telling what it did. GitLab refuses an
// approval for a sha that is no longer the head, so a push during the job
// cannot ride on it.
//
// A job that checked an older commit changes nothing: the merge request's
// head is read before the write, and when it is not sha any more the outcome
// is OutcomeStale. Without that, a job of an older pipeline that finishes
// late (one that is not cancelled, or one retried by hand) withdraws the
// approval the newer job gave, or withdraws it and fails to give it again
// for the old sha (409). If the head cannot be read, the job goes on as if
// it had not moved.
func (c *Client) SetApprovalOutcome(want bool, sha string) (Approval, error) {
	has, err := c.ApprovedByMe()
	if err != nil {
		return Approval{Outcome: OutcomeFailed}, err
	}
	if !want && !has {
		return Approval{Outcome: OutcomeNothing}, nil
	}
	moved, err := c.HeadMoved(sha)
	if err != nil {
		c.logf("approval: reading the merge request head: %v (going on)", err)
	}
	if moved {
		c.logf("approval: the merge request head is no longer %s, left as it is", sha)
		return Approval{Stands: has, Outcome: OutcomeStale}, nil
	}
	switch {
	case want:
		return c.approve(sha, has)
	case has:
		return c.retract()
	}
	return Approval{Outcome: OutcomeNothing}, nil
}

// approve gives the approval for sha. One the bot already holds is withdrawn
// and given again rather than trusted: with "remove all approvals when commits
// are added" GitLab deletes the previous head's approvals in a background job
// that runs ten seconds or more after the push (gitlab-org/gitlab#373846), so
// a quick job can still see the old approval that is about to go; GitLab keeps
// an approval given for the current head.
func (c *Client) approve(sha string, has bool) (Approval, error) {
	if sha == "" {
		return Approval{Stands: has, Outcome: OutcomeFailed}, errors.New("no MR head commit to approve (CI_MERGE_REQUEST_SOURCE_BRANCH_SHA)")
	}
	withdrawn, withdrawErr := true, error(nil)
	if has {
		withdrawn, withdrawErr = c.withdraw()
	}
	_, err := c.Do(http.MethodPost, c.mrPath()+"/approve", map[string]string{"sha": sha}, nil)
	if err == nil {
		return Approval{Stands: true, Outcome: OutcomeGiven}, nil
	}
	// A retried request may have given it already, its answer lost (the
	// retry gets 401): with the earlier approval gone, the one there now is
	// this one.
	if withdrawn {
		if again, aerr := c.ApprovedByMe(); aerr == nil && again {
			c.logf("approval: %v (the approval is there: an earlier attempt gave it)", err)
			return Approval{Stands: true, Outcome: OutcomeAlready}, nil
		}
	}
	if withdrawErr != nil {
		err = fmt.Errorf("%w (withdrawing the earlier approval first: %w)", err, withdrawErr)
	}
	return Approval{Outcome: OutcomeFailed}, err
}

// retract withdraws the bot's approval.
func (c *Client) retract() (Approval, error) {
	withdrawn, err := c.withdraw()
	if withdrawn {
		return Approval{Outcome: OutcomeRemoved}, nil
	}
	return Approval{Stands: true, Outcome: OutcomeFailed}, err
}

// withdraw removes the bot's approval and says whether it is gone. A failure
// may mean it is gone already: GitLab's reset got there first, or a retried
// request whose first attempt removed it got 404. Then the approvals tell. An
// approval still listed is not trusted as the checked head's: it can be the
// previous head's, which GitLab is about to remove (#373846).
func (c *Client) withdraw() (bool, error) {
	_, err := c.Do(http.MethodPost, c.mrPath()+"/unapprove", nil, nil)
	if err == nil {
		return true, nil
	}
	still, aerr := c.ApprovedByMe()
	return aerr == nil && !still, err
}

// HeadMoved says whether the merge request's head is a commit other than sha,
// that is, whether a job that checked sha is late. An empty sha, or a head
// GitLab does not report, is not taken as moved.
func (c *Client) HeadMoved(sha string) (bool, error) {
	if sha == "" {
		return false, nil
	}
	mr, err := c.MergeRequest()
	if err != nil {
		return false, err
	}
	return mr.SHA != "" && mr.SHA != sha, nil
}

// ApprovedByMe says whether the token's user approved the MR.
func (c *Client) ApprovedByMe() (bool, error) {
	me, err := c.UserID()
	if err != nil {
		return false, err
	}
	var a struct {
		ApprovedBy []struct {
			User struct {
				ID int `json:"id"`
			} `json:"user"`
		} `json:"approved_by"`
	}
	if _, err := c.Do(http.MethodGet, c.mrPath()+"/approvals", nil, &a); err != nil {
		return false, err
	}
	for _, x := range a.ApprovedBy {
		if x.User.ID == me {
			return true, nil
		}
	}
	return false, nil
}

// MarkerKey is the key function KeepNote takes for a tool whose notes end in
// a marker: re matches the end of the note, its first group is the key.
func MarkerKey(re *regexp.Regexp) func(body string) (string, bool) {
	return func(body string) (string, bool) {
		m := re.FindStringSubmatch(strings.TrimSpace(body))
		if m == nil {
			return "", false
		}
		return m[1], true
	}
}
