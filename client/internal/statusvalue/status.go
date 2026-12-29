// Package statusvalue checks the same structured fields on initial projection and replay.
package statusvalue

import "regexp"

var identifier = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]{0,127}$`)

// This is the public spec.version pattern from the pinned v1alpha1 API source.
var versionIdentifier = regexp.MustCompile(
	`^v?(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)` +
		`(-(0|[1-9][0-9]*|[0-9]*[A-Za-z-][0-9A-Za-z-]*)(\.(0|[1-9][0-9]*|[0-9]*[A-Za-z-][0-9A-Za-z-]*))*)?` +
		`(\+[0-9A-Za-z-]+(\.[0-9A-Za-z-]+)*)?$`,
)

// Identifier accepts bounded public names, condition types and execution IDs.
func Identifier(v string) bool { return identifier.MatchString(v) }

// Version accepts a version in the operator API.
func Version(v string) bool { return versionIdentifier.MatchString(v) }
