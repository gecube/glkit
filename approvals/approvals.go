// Package approvals reads the approval rules of a merge request the way a
// gate bot sees them: the bot's own CODEOWNERS section is the seal it gives
// last; every other rule must be met before the bot acts.
package approvals

import (
	"slices"
	"strings"

	"github.com/gecube/glkit/gitlab"
)

// Rules are the approval rules of a merge request, read for one bot.
type Rules struct {
	State gitlab.ApprovalState
	// Bot is the user of the bot's token, whose approval is the seal.
	Bot string
	// Section is the CODEOWNERS section of the seal. Empty: the section whose
	// only eligible approver is Bot. By name, the section may have more
	// approvers (a break-glass group) and still be the seal's.
	Section string
}

// isSeal: the rule is the seal's.
func (r Rules) isSeal(rule gitlab.ApprovalRule) bool {
	if r.Section != "" {
		return strings.EqualFold(rule.Section, r.Section)
	}
	return len(rule.EligibleApprovers) == 1 && strings.EqualFold(rule.EligibleApprovers[0].Username, r.Bot)
}

// ApprovedByBot: the bot's own seal is on the merge request, the one it can
// withdraw.
func (r Rules) ApprovedByBot() bool {
	return r.ApprovedBy(r.Bot)
}

// Sealed: the bot approved. A rule of the seal's section met by another
// approver of the section is not the seal: the bot still judges.
func (r Rules) Sealed() bool {
	return r.ApprovedByBot()
}

// ApprovedBy: the user approved a rule of the merge request.
func (r Rules) ApprovedBy(user string) bool {
	for _, rule := range r.State.Rules {
		for _, u := range rule.ApprovedBy {
			if strings.EqualFold(u.Username, user) {
				return true
			}
		}
	}
	return false
}

// WaitingFor names an approval rule other than the seal's that is not met, or "".
func (r Rules) WaitingFor() string {
	for _, rule := range r.State.Rules {
		if rule.Approved || rule.ApprovalsRequired == 0 || r.isSeal(rule) {
			continue
		}
		name := rule.Name
		if rule.Section != "" && rule.Section != "codeowners" {
			name = "[" + rule.Section + "] " + rule.Name
		}
		return "waiting for the approval rule " + name
	}
	return ""
}

// Reviewers are the people who approved a rule of any of the sections:
// approvers not in bots (the bot itself always counts as one).
func (r Rules) Reviewers(sections []string, bots []string) []string {
	isBot := func(u string) bool {
		return strings.EqualFold(u, r.Bot) || slices.ContainsFunc(bots, func(b string) bool { return strings.EqualFold(b, u) })
	}
	var people []string
	for _, rule := range r.State.Rules {
		if !slices.Contains(sections, rule.Section) {
			continue
		}
		for _, u := range rule.ApprovedBy {
			if !isBot(u.Username) && !slices.Contains(people, u.Username) {
				people = append(people, u.Username)
			}
		}
	}
	return people
}

// NotActionable says why a merge request is not to be acted on at sha, or "".
func NotActionable(mr gitlab.MergeRequest, sha string) string {
	switch {
	case mr.State != "opened":
		return "state " + mr.State
	case mr.Draft:
		return "draft"
	case mr.SHA != sha:
		return "head moved to " + mr.SHA
	}
	return ""
}
