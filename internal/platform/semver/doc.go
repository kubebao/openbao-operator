// Package semver parses and compares OpenBao versions and image tags.
//
// [Parse] accepts a leading lowercase v and otherwise requires a semantic
// version. [Version.Compare] orders versions by precedence. [SameVersion]
// compares the names after removing the prefix, so build metadata matters.
package semver
