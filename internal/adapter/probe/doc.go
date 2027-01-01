// Package probe implements the startup, liveness and readiness checks
// used by bao-probe.
//
// [HTTPProber.CheckStartup] accepts a sealed or uninitialized server once
// its HTTP health endpoint responds. [HTTPProber.CheckLiveness] can fall
// back to a TCP connection when the HTTP request fails. Readiness checks
// the HTTP response before the Pod receives traffic.
package probe
