package approvals

import (
	"slices"
	"testing"

	"github.com/gecube/glkit/gitlab"
)

const (
	bot        = "gate-bot" // its approval is the seal
	breakGlass = "breakglass"
)

func state(defaultBy string, botApproved bool) gitlab.ApprovalState {
	s := gitlab.ApprovalState{Rules: []gitlab.ApprovalRule{
		{Name: "All Members", RuleType: "any_approver", ApprovalsRequired: 1, Approved: true,
			ApprovedBy: []gitlab.User{{Username: "lead"}}},
		{Name: "*", RuleType: "code_owner", Section: "default", ApprovalsRequired: 1, Approved: defaultBy != ""},
		{Name: "tst/topics/", RuleType: "code_owner", Section: "gate",
			ApprovalsRequired: 1, EligibleApprovers: []gitlab.User{{Username: bot}}},
	}}
	if defaultBy != "" {
		s.Rules[1].ApprovedBy = []gitlab.User{{Username: defaultBy}}
	}
	if botApproved {
		s.Rules[2].Approved = true
		s.Rules[2].ApprovedBy = []gitlab.User{{Username: bot}}
	}
	return s
}

// withBreakGlass gives the seal's section a second approver.
func withBreakGlass(s gitlab.ApprovalState) gitlab.ApprovalState {
	s.Rules[2].EligibleApprovers = append(s.Rules[2].EligibleApprovers, gitlab.User{Username: breakGlass})
	return s
}

func TestRules(t *testing.T) {
	r := Rules{State: state("", false), Bot: bot}
	if r.WaitingFor() != "waiting for the approval rule [default] *" || r.ApprovedByBot() || r.Sealed() {
		t.Errorf("nothing approved: %q, %v", r.WaitingFor(), r.ApprovedByBot())
	}
	r = Rules{State: state("linter-bot", false), Bot: bot}
	if r.WaitingFor() != "" {
		t.Errorf("all but the bot: waiting for %q", r.WaitingFor())
	}
	if got := r.Reviewers([]string{"default"}, []string{"linter-bot"}); len(got) != 0 {
		t.Errorf("the linter is no reviewer: %v", got)
	}
	r = Rules{State: state("alice", true), Bot: bot}
	if !r.ApprovedByBot() || !r.Sealed() || !slices.Equal(r.Reviewers([]string{"default"}, nil), []string{"alice"}) {
		t.Errorf("reviewed and sealed: %v, %v", r.ApprovedByBot(), r.Reviewers([]string{"default"}, nil))
	}
	if !r.ApprovedBy("Alice") || r.ApprovedBy("bob") {
		t.Errorf("approved by alice %v, by bob %v", r.ApprovedBy("Alice"), r.ApprovedBy("bob"))
	}
}

func TestReviewersOfSeveralSections(t *testing.T) {
	s := state("", false)
	s.Rules = append(s.Rules,
		gitlab.ApprovalRule{Name: "tst/topics/*.tf.yaml", RuleType: "code_owner", Section: "topics_bot",
			ApprovalsRequired: 1, Approved: true, ApprovedBy: []gitlab.User{{Username: "alice"}}},
		gitlab.ApprovalRule{Name: "tst/topics/pg.tf.yaml", RuleType: "code_owner", Section: "topics_team",
			ApprovalsRequired: 1, Approved: true, ApprovedBy: []gitlab.User{{Username: "lead"}}})
	r := Rules{State: s, Bot: bot}
	if got := r.Reviewers([]string{"default", "topics_bot"}, nil); !slices.Equal(got, []string{"alice"}) {
		t.Errorf("reviewers %v, want the approval in topics_bot, not the lead's in topics_team", got)
	}
}

func TestTheSealBySection(t *testing.T) {
	r := Rules{State: withBreakGlass(state("linter-bot", false)), Bot: bot, Section: "gate"}
	if r.WaitingFor() != "" || r.Sealed() {
		t.Errorf("the seal's section with two approvers, by name: waiting for %q, sealed %v; want neither", r.WaitingFor(), r.Sealed())
	}
	r = Rules{State: withBreakGlass(state("linter-bot", false)), Bot: bot}
	if r.WaitingFor() != "waiting for the approval rule [gate] tst/topics/" {
		t.Errorf("by its only approver, a second one hides the seal: waiting for %q", r.WaitingFor())
	}
	s := withBreakGlass(state("linter-bot", false))
	s.Rules[2].Approved = true
	s.Rules[2].ApprovedBy = []gitlab.User{{Username: breakGlass}}
	if r := (Rules{State: s, Bot: bot, Section: "Gate"}); r.Sealed() || r.WaitingFor() != "" {
		t.Errorf("another approver met the seal's section: sealed %v, waiting for %q; want neither, the bot's to judge",
			r.Sealed(), r.WaitingFor())
	}
	if r := (Rules{State: state("linter-bot", false), Bot: bot, Section: "default"}); r.WaitingFor() == "" {
		t.Error("another section named the seal's: want the real seal waited for")
	}
}

// A rule of the plain CODEOWNERS section is named without it.
func TestWaitingForWithoutASection(t *testing.T) {
	s := gitlab.ApprovalState{Rules: []gitlab.ApprovalRule{
		{Name: "*", RuleType: "code_owner", Section: "codeowners", ApprovalsRequired: 1},
	}}
	if got := (Rules{State: s, Bot: bot}).WaitingFor(); got != "waiting for the approval rule *" {
		t.Errorf("waiting for %q", got)
	}
}

func TestNotActionable(t *testing.T) {
	mr := gitlab.MergeRequest{State: "opened", SHA: "a"}
	for want, m := range map[string]gitlab.MergeRequest{
		"":                mr,
		"state merged":    {State: "merged", SHA: "a"},
		"draft":           {State: "opened", Draft: true, SHA: "a"},
		"head moved to b": {State: "opened", SHA: "b"},
	} {
		if got := NotActionable(m, "a"); got != want {
			t.Errorf("NotActionable(%+v) = %q, want %q", m, got, want)
		}
	}
	// Conflicts are the caller's to weigh.
	if got := NotActionable(gitlab.MergeRequest{State: "opened", SHA: "a", HasConflicts: true, DetailedMergeStatus: "conflict"}, "a"); got != "" {
		t.Errorf("with conflicts: %q", got)
	}
}
