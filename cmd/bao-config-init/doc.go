// Command bao-config-init renders the OpenBao configuration in a Pod's
// init container.
//
// It substitutes the Pod hostname and IP address in the template and
// appends any supplied self-init configuration only for ordinal zero.
// It can also copy the wrapper and probe executables into the shared
// utilities volume.
package main
