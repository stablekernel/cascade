// Package branchprotection emits the JSON body an operator applies to GitHub's
// branch-protection API for a cascade-managed trunk. By default cascade EMITS
// the wrapper for review only — "protection": null until the operator
// reconciles a complete set — so the default emission is not applicable and
// never touches the network. Only a reviewed, non-null body is applicable;
// with --apply cascade PUTs that reviewed body itself.
//
// The emitted artifact is a small wrapper with two top-level keys:
//
//	{
//	  "protection":    { ... } | null,  // the body to PUT, or null (see below)
//	  "operator_todo": { ... }          // companion guidance, NOT part of the PUT body
//	}
//
// cascade CANNOT know which check-run contexts report on pull requests: the
// orchestrate workflow runs on push (when the topology enables it) and
// workflow_dispatch, not on pull_request,
// so its jobs (Setup, and Finalize gated on setup's success) never report on a
// pull request, and the reusable-workflow caller jobs' inner names live in
// workflows cascade does not author. Requiring a context that does not report
// on pull requests could block every pull request (an unrelated producer
// reporting the same name would keep one green — a matching name alone proves
// neither the producer's identity nor its success). The default payload
// therefore emits "protection": null and refuses to guess. An operator who has
// reconciled the complete set of checks that actually report on their pull
// requests passes it with --required-check (one flag per context, a complete
// replacement set); only then does cascade emit — or, with --apply, send — a
// real body.
package branchprotection

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/stablekernel/cascade/internal/config"
)

// Default protection settings. These mirror the hotfix branch-protection
// advisory (required_pull_request_reviews.required_approving_review_count=1,
// enforce_admins=true) so cascade never emits two contradictory recommendations.
const (
	defaultRequiredApprovingReviewCount = 1
	defaultStrictStatusChecks           = true
	defaultDismissStaleReviews          = true
	defaultRequireCodeOwnerReviews      = false
	defaultEnforceAdmins                = true
	defaultRequiredLinearHistory        = true
	defaultAllowForcePushes             = false
	defaultAllowDeletions               = false
	defaultRequiredConversationResolve  = true
)

// innerJobPlaceholder is the placeholder token cascade no longer emits: the
// default payload recommends no body at all instead of guessing inner names,
// and BuildReviewed refuses a supplied context that still carries the token (a
// reviewed set must name the real check-run context). GitHub forms the real
// check-run context as "<DisplayName> / <inner-job-name>", and cascade does not
// author the reusable workflow, so it cannot know the inner job name.
const innerJobPlaceholder = "<inner-job>"

// Payload is the full emitted artifact. Without an operator-reviewed
// required-check set, Protection is nil and marshals to null — there is no
// applicable body. "operator_todo" is sibling guidance that must never be sent
// to GitHub.
type Payload struct {
	Protection   *Protection  `json:"protection"`
	OperatorTodo OperatorTodo `json:"operator_todo"`
}

// Protection is the body an operator PUTs to
// /repos/{owner}/{repo}/branches/{branch}/protection. Every field is explicit so
// the marshaled output is byte-stable for a given manifest.
type Protection struct {
	RequiredStatusChecks           RequiredStatusChecks       `json:"required_status_checks"`
	EnforceAdmins                  bool                       `json:"enforce_admins"`
	RequiredPullRequestReviews     RequiredPullRequestReviews `json:"required_pull_request_reviews"`
	Restrictions                   *Restrictions              `json:"restrictions"`
	RequiredLinearHistory          bool                       `json:"required_linear_history"`
	AllowForcePushes               bool                       `json:"allow_force_pushes"`
	AllowDeletions                 bool                       `json:"allow_deletions"`
	RequiredConversationResolution bool                       `json:"required_conversation_resolution"`
}

// RequiredStatusChecks lists the checks GitHub requires before merge. contexts
// is the operator-reviewed complete replacement set, kept sorted for
// deterministic output; the default payload has no body at all.
type RequiredStatusChecks struct {
	Strict   bool     `json:"strict"`
	Contexts []string `json:"contexts"`
}

// RequiredPullRequestReviews mirrors the GitHub API review-protection block.
type RequiredPullRequestReviews struct {
	RequiredApprovingReviewCount int  `json:"required_approving_review_count"`
	DismissStaleReviews          bool `json:"dismiss_stale_reviews"`
	RequireCodeOwnerReviews      bool `json:"require_code_owner_reviews"`
}

// Restrictions models the push-restriction block. GitHub requires the key to be
// present; a nil *Restrictions marshals to null, meaning no push restriction.
type Restrictions struct {
	Users []string `json:"users"`
	Teams []string `json:"teams"`
	Apps  []string `json:"apps"`
}

// OperatorTodo is companion guidance emitted alongside the PUT body. It is NOT
// part of the body GitHub accepts, so it is carried as a sibling key the operator
// strips off (jq .protection) before applying.
type OperatorTodo struct {
	Note                  string   `json:"note"`
	CompleteTheseContexts []string `json:"complete_these_contexts"`
}

// Build assembles the default Payload from a resolved manifest. cascade cannot
// know which check-run contexts report on pull requests — the orchestrate jobs
// run on push/workflow_dispatch, and reusable-caller inner names are unknown —
// so the default payload emits "protection": null, an empty
// complete_these_contexts, and guidance naming the target branch, the
// reconciliation requirement, and the no-apply condition. Use BuildReviewed
// once the operator has reconciled a complete replacement set.
func Build(cfg *config.TrunkConfig, branch string) Payload {
	return Payload{
		Protection: nil,
		OperatorTodo: OperatorTodo{
			Note:                  operatorNote(branch),
			CompleteTheseContexts: []string{},
		},
	}
}

// BuildReviewed assembles the Payload for an operator-reviewed COMPLETE
// replacement set of required status checks. The contexts are applied exactly
// as supplied: blank or placeholder entries are refused, exact duplicates
// collapse, and the emitted order is sorted. The retained protection defaults
// (one approval, enforce admins, strict, linear history, conversation
// resolution) ride along only in this reviewed body — the default payload
// never recommends them. The PUT this body backs replaces the branch's entire
// protection configuration, so anything not expressible here (rulesets,
// app-bound checks, nondefault restrictions) must be reconciled externally
// before applying.
func BuildReviewed(cfg *config.TrunkConfig, branch string, contexts []string) (Payload, error) {
	if len(contexts) == 0 {
		return Payload{}, fmt.Errorf("no required checks supplied: pass --required-check once per context " +
			"to supply the complete operator-reviewed replacement set")
	}

	cleaned := make([]string, 0, len(contexts))
	seen := make(map[string]bool, len(contexts))
	for _, c := range contexts {
		if strings.TrimSpace(c) == "" {
			return Payload{}, fmt.Errorf("required checks must not be blank: pass --required-check once per context for the complete operator-reviewed replacement set")
		}
		if !utf8.ValidString(c) {
			return Payload{}, fmt.Errorf("required check context %q is not valid UTF-8: contexts are applied exactly as supplied, and a later JSON encode would silently rewrite invalid bytes (U+FFFD), so the applied name would not match the reviewed name", c)
		}
		if strings.Contains(c, innerJobPlaceholder) {
			return Payload{}, fmt.Errorf("required checks must not contain the %s placeholder: pass --required-check with the real check-run context", innerJobPlaceholder)
		}
		if seen[c] {
			continue
		}
		seen[c] = true
		cleaned = append(cleaned, c)
	}
	sort.Strings(cleaned)

	p := Build(cfg, branch)
	p.Protection = &Protection{
		RequiredStatusChecks: RequiredStatusChecks{
			Strict:   defaultStrictStatusChecks,
			Contexts: cleaned,
		},
		EnforceAdmins: defaultEnforceAdmins,
		RequiredPullRequestReviews: RequiredPullRequestReviews{
			RequiredApprovingReviewCount: defaultRequiredApprovingReviewCount,
			DismissStaleReviews:          defaultDismissStaleReviews,
			RequireCodeOwnerReviews:      defaultRequireCodeOwnerReviews,
		},
		Restrictions:                   nil,
		RequiredLinearHistory:          defaultRequiredLinearHistory,
		AllowForcePushes:               defaultAllowForcePushes,
		AllowDeletions:                 defaultAllowDeletions,
		RequiredConversationResolution: defaultRequiredConversationResolve,
	}
	p.OperatorTodo.Note = reviewedNote(branch, cleaned)
	return p, nil
}

// operatorNote returns the human guidance for the default payload: why no body
// is recommended, what the operator must reconcile, and that apply refuses
// until they do.
func operatorNote(branch string) string {
	return fmt.Sprintf(
		"No protection body is recommended for repos/{owner}/{repo}/branches/%s/protection. "+
			"cascade cannot know which check-run contexts report on your pull requests: the "+
			"orchestration jobs run on push (when the topology enables it) and workflow_dispatch, "+
			"not pull_request, and the "+
			"reusable-workflow caller jobs' inner names live in workflows cascade does not author. "+
			"Requiring a context that never reports on pull requests could block every pull "+
			"request (an unrelated producer reporting the same name would keep it green). "+
			"Reconcile the complete set of checks that actually report on your pull requests "+
			"yourself, then pass it with --required-check (one flag per context) for an "+
			"applicable body; until then --apply refuses to change protection.",
		branch,
	)
}

// reviewedNote returns the human guidance for a reviewed payload: what was
// applied and that the PUT replaces the branch's entire protection.
func reviewedNote(branch string, contexts []string) string {
	return fmt.Sprintf(
		"Reviewed protection body for repos/{owner}/{repo}/branches/%s/protection with "+
			"the operator-supplied complete replacement set: %s. This PUT replaces the "+
			"branch's entire protection configuration; export the current settings first, "+
			"and reconcile anything this simplified PUT cannot express (rulesets, app-bound "+
			"checks, nondefault restrictions) externally before applying.",
		branch, strings.Join(contexts, ", "),
	)
}

// Marshal renders the payload as indented JSON with exactly one trailing newline.
// The same manifest always produces byte-identical output.
func Marshal(p Payload) ([]byte, error) {
	out, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("marshaling branch-protection payload: %w", err)
	}
	out = append(out, '\n')
	return out, nil
}
