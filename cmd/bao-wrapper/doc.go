// Command bao-wrapper starts and supervises the OpenBao process.
//
// It runs preflight checks, forwards termination signals and waits for
// the child to exit. If a watch file is configured, a change to that file
// triggers SIGHUP so the child can reload its configuration.
package main
