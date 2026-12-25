package openbao

import "errors"

// ErrStaticUnsealSourceUnverified indicates that the operator cannot confirm which
// Secret holds the original static unseal key. A different key cannot unseal
// existing data, so callers must wait instead of publishing a workload.
var ErrStaticUnsealSourceUnverified = errors.New("static unseal source is not verified")
