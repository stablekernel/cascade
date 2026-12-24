// Package branchprotection prints a static ownership note so a repository
// owner is reminded that protection policy is theirs to choose and apply.
// cascade never recommends, requires, clears or applies protection policy and
// does not report which checks the generated workflows run: the emitted
// "protection" key is always null, and the repository owner owns every
// protection decision.
//
// The emitted artifact is a small wrapper with two top-level keys:
//
//	{
//	  "protection":    null,    // always null: owners choose policy themselves
//	  "operator_todo": { ... }  // companion guidance, not an API body
//	}
//
// There is deliberately no recipe for applying a protection body: no body is
// emitted, and any pipeline that piped the old ".protection" object to the
// GitHub API must be retired. Configure protection rules in GitHub directly.
package branchprotection

import (
	"encoding/json"
	"fmt"

	"github.com/stablekernel/cascade/internal/config"
)

// Payload is the full emitted artifact. "protection" is always null — cascade
// does not recommend a protection body — and "operator_todo" is sibling
// guidance that must never be sent to GitHub.
type Payload struct {
	Protection   any          `json:"protection"`
	OperatorTodo OperatorTodo `json:"operator_todo"`
}

// OperatorTodo is companion guidance emitted alongside the null protection
// body. It is not part of any API body.
type OperatorTodo struct {
	Note string `json:"note"`
}

// Build assembles the advisory Payload from a resolved manifest. The manifest
// is validated by the caller; the payload itself carries no policy: protection
// stays null for every manifest shape, and the note only states the boundary.
func Build(cfg *config.TrunkConfig, branch string) Payload {
	return Payload{
		Protection: nil,
		OperatorTodo: OperatorTodo{
			Note: operatorNote(branch),
		},
	}
}

// operatorNote returns the human guidance string for the given branch. It
// states the ownership boundary without prescribing any protection setting.
func operatorNote(branch string) string {
	return fmt.Sprintf(
		"Branch protection for %s is the repository owner's decision: cascade does "+
			"not recommend, require, clear or apply protection rules. Choose the "+
			"required checks, review requirements and push rules yourself, apply them "+
			"directly in GitHub, and reconcile any existing rules that reference the "+
			"workflows cascade generates. The protection key is always null because no "+
			"protection body is emitted.",
		branch,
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
