// Package init confirms initialization of the first OpenBao voter.
//
// [Manager.Reconcile] verifies the voter before observing native self-init
// or submitting an operator-managed initialization request. The workload
// manager persists confirmation before scaling out. When a previous result
// exists, recovery checks the server without repeating initialization.
//
// [Manager.RecoverSelfInit] handles a failed issuer refresh. It can observe
// requests that were already published, but cannot publish new requests or
// start operator-managed initialization.
package init
