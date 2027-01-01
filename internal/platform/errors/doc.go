// Package errors classifies reconciliation failures and carries
// stable reason strings through wrapped errors.
//
// [IsTransient] and [TransientDelay] let callers schedule another attempt.
// [IsPermanent] identifies failures that need a change to the configuration
// or prerequisites. Use [WithReason] and [Reason] to report a bounded set
// of reasons in metrics.
package errors
