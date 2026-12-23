package harness

import "strings"

// Shared event-kind seam for act's --json event stream.
//
// Dependency boundary: everything in this file — the ActEvent kind constants
// and ClassifyActEvent — is the exact classifier text taken from the
// parent-frozen provisional parser patch for the event-classifier review
// (729-parser11.patch,
// SHA-256 e5fe83c6ab24f5ffcf4c592148e917b54029833b5101ea695d2b6b013cf64c29).
// That patch also carries parser rewiring (ensureStep, applyStepResult and the
// ParseActOutput switch rewrite) which is NOT copied here: this branch takes
// only the pure event-kind classifier, which depends on nothing but the event
// itself. The expected-failure receipt (receipt.go) is the sole consumer on
// this branch, and both branches share this seam so every consumer reads the
// same event association from the same rules.

// Act event kinds returned by ClassifyActEvent. Fixed tokens: consumers
// switch on the kind instead of re-matching act's message text, so every
// consumer reads the same event association from the same rules.
const (
	ActEventJobStart   = "job-start"
	ActEventJobResult  = "job-result"
	ActEventStepStart  = "step-start"
	ActEventStepResult = "step-result"
	ActEventStepOutput = "step-output"
	ActEventOther      = "other"
)

// ClassifyActEvent maps one act JSON event to exactly one lifecycle kind.
// The rules are exact: a step start is the "⭐ Run " message carrying a step
// name, a job start is a Run message carrying none, and a result event is
// classified by its result field rather than by where it sits in the stream.
// Kind detection is independent of step output: a step that starts silently
// is still a start, and repeated output lines for one step are still one
// step. This function is the narrow event classifier shared with the
// expected-failure classifier work (#746); it depends on nothing but the
// event itself.
func ClassifyActEvent(event ActEvent) string {
	switch {
	case strings.Contains(event.Msg, "Job failed") || strings.Contains(event.Msg, "Job succeeded"):
		return ActEventJobResult
	case event.StepResult == "failure" || event.StepResult == "success":
		return ActEventStepResult
	case event.Step != "" && strings.HasPrefix(event.Msg, "⭐ Run "):
		return ActEventStepStart
	case event.Step == "" && (strings.Contains(event.Msg, "Run Set up job") || strings.Contains(event.Msg, "Run ")):
		return ActEventJobStart
	case event.Step != "" && !strings.HasPrefix(event.Msg, "  "):
		return ActEventStepOutput
	default:
		return ActEventOther
	}
}
