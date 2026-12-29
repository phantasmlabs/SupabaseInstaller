package hapgprimary

import (
	"context"
	"errors"
)

// Only local sentinel errors and fixed codes cross the alert boundary.
// In particular, an RPC error must not leak its payload or turn a retryable
// observation into a terminal reconciliation decision.
type failoverFailure struct {
	reason string
	cause  error
}

func (e failoverFailure) Error() string { return e.reason + ": " + e.cause.Error() }
func (e failoverFailure) Unwrap() error { return e.cause }

// FailoverReason returns a bounded log/metric label, never a peer's error
// text. Callers must still use errors.Is for safety and retry decisions.
func FailoverReason(err error) string {
	var failure failoverFailure
	switch {
	case errors.As(err, &failure):
		return failure.reason
	case errors.Is(err, ErrReconcilePromotion):
		return "reconcile_required"
	case errors.Is(err, ErrOldWriter):
		return "isolation_unverified"
	case errors.Is(err, ErrCandidate):
		return "no_candidate"
	case errors.Is(err, ErrLeadershipUnknown):
		return "dcs_unverified"
	case errors.Is(err, ErrWriterIngress):
		return "writer_grant"
	case errors.Is(err, errReservationNotSent):
		return "reservation_changed"
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline"
	case errors.Is(err, context.Canceled):
		return "canceled"
	default:
		return "unknown"
	}
}

func observationFailure(err error) error {
	if e, ok := err.(failoverFailure); ok {
		return failoverFailure{e.reason, ErrLeadershipUnknown}
	}
	return ErrLeadershipUnknown
}
