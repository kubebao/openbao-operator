// Package reconcile carries requeue timing from services and
// applications to controllers without depending on controller-runtime.
// A zero delay in [Result] requests no timed requeue.
package reconcile
