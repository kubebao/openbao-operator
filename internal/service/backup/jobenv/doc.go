// Package jobenv builds the environment for scheduled, manual and
// pre-upgrade snapshot Jobs.
//
// [BuildEnvVars] preserves the configured token Secret name even when JWT
// authentication takes precedence. The backup Job builder selects the
// credential to mount and sets the audience on the projected token.
package jobenv
