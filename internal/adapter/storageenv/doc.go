// Package storageenv translates snapshot destinations and credentials
// into environment variables for backup and restore Jobs.
//
// [ResolveDestination] interprets the API target. [SelectAzureIdentity]
// checks the authentication method and destination of a Hardened Azure
// Job during preparation and execution. This check can detect a changed
// destination without storing the credential in the Job.
package storageenv
