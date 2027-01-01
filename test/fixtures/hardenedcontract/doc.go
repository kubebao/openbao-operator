// Package hardenedfixtures pairs Hardened profile test inputs with the
// rules that admission and runtime checks are expected to enforce.
//
// [NewValidCluster] supplies the accepted baseline. [Fixtures] includes
// violations that only admission checks, so a runtime rule is optional.
package hardenedfixtures
