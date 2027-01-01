// Package robustness lets tests control time and inject Kubernetes
// client failures. Advance a [StaticClock] to cross a deadline and use
// [Injector.InterceptorFuncs] to fail selected operations once or repeatedly.
package robustness
