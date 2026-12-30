package simulation

import "errors"

// ErrResponseLost models a successful write whose reply never arrived.
var ErrResponseLost = errors.New("response lost")

// View holds the last observation delivered to one reader.
type View[T any] struct {
	snapshot T
	present  bool
	clone    func(T) T
}

// NewView creates an empty view. clone must deep-copy all mutable fields.
func NewView[T any](clone func(T) T) *View[T] {
	return &View[T]{clone: clone}
}

// Deliver replaces the observation, including when a delayed sample is stale.
func (v *View[T]) Deliver(snapshot T) {
	v.snapshot = v.clone(snapshot)
	v.present = true
}

// Read returns a copy and reports whether a sample has been delivered.
func (v *View[T]) Read() (T, bool) {
	if !v.present {
		var zero T
		return zero, false
	}
	return v.clone(v.snapshot), true
}
