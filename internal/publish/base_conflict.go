package publish

import "errors"

// BaseConflict reports whether err is a refusal because the task's branch conflicts with the
// base branch: moving it onto the base's current tip, resolving the conflict, lets it publish.
// what names the branch, the base and the files, without advice. An own change that conflicts
// with the commit it goes on is refused by the same rule but is not one: a restack settles it.
func BaseConflict(err error) (what string, ok bool) {
	var re *RefusedError
	if errors.As(err, &re) && re.Rule == ruleConflict && re.BaseConflict != "" {
		return re.BaseConflict, true
	}
	return "", false
}

// RedGate reports whether err is a refusal because the gate failed at the task's head. A
// flaky gate is not one (see FlakyHeld).
func RedGate(err error) bool {
	var re *RefusedError
	return errors.As(err, &re) && re.Rule == ruleGate && re.Held == nil
}
