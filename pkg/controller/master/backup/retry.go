package backup

import (
	"errors"

	"github.com/harvester/harvester/pkg/util/datamover"
)

// onlyRetry requires every cause to be transient or an expected pending state.
// Inspect joined errors through wrappers before matching so a retry signal cannot
// hide a failure, while preserving typed errors such as net.OpError.
func onlyRetry(err error, pending ...error) bool {
	var joined interface{ Unwrap() []error }
	if errors.As(err, &joined) {
		causes := joined.Unwrap()
		for _, cause := range causes {
			if !onlyRetry(cause, pending...) {
				return false
			}
		}
		return len(causes) > 0
	}
	if errors.Is(err, datamover.ErrPending) || datamover.IsTransient(err) {
		return true
	}
	for _, state := range pending {
		if errors.Is(err, state) {
			return true
		}
	}
	return false
}
