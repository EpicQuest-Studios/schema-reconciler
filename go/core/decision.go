package reconciler

import (
	"strconv"

	"github.com/EpicQuest-Studios/schema-reconciler/go/core/model"
)

// ErrInvalidArgument is re-exported from the model package: argument-contract
// violations (the Java IllegalArgumentException analog) satisfy
// errors.Is(err, ErrInvalidArgument) throughout this module.
var ErrInvalidArgument = model.ErrInvalidArgument

// Decision is the policy decision for one safety class or unsupported
// difference category (spec 3.3). The zero value is no decision: a policy that
// holds one is rejected, so nothing is applied because a decision was left out.
type Decision int

const (
	// DecisionApply executes the change.
	DecisionApply Decision = iota + 1
	// DecisionReport collects the change or difference in the report without
	// executing it (logged at WARNING).
	DecisionReport
	// DecisionFail aborts the run with a PolicyViolationError before
	// anything executes.
	DecisionFail
)

var decisionNames = [...]string{
	DecisionApply:  "APPLY",
	DecisionReport: "REPORT",
	DecisionFail:   "FAIL",
}

func (d Decision) valid() bool { return d >= DecisionApply && d <= DecisionFail }

func (d Decision) String() string {
	switch {
	case d == 0:
		return "UNSET"
	case !d.valid():
		return "Decision(" + strconv.Itoa(int(d)) + ")"
	}
	return decisionNames[d]
}

// ParseDecision maps a constant name back to its decision.
func ParseDecision(name string) (Decision, error) {
	for d := DecisionApply; d.valid(); d++ {
		if decisionNames[d] == name {
			return d, nil
		}
	}
	return 0, model.InvalidArgumentErrorf("unknown Decision %q", name)
}

func (d Decision) MarshalText() ([]byte, error) {
	if err := requireDecision("decision", d); err != nil {
		return nil, err
	}
	return []byte(d.String()), nil
}

// requireDecision rejects a decision that was never set, or is none of the
// three (ErrInvalidArgument).
func requireDecision(name string, d Decision) error {
	if !d.valid() {
		return model.InvalidArgumentErrorf("%s must be APPLY, REPORT or FAIL, not %s", name, d)
	}
	return nil
}

func (d *Decision) UnmarshalText(text []byte) error {
	parsed, err := ParseDecision(string(text))
	if err != nil {
		return err
	}
	*d = parsed
	return nil
}
