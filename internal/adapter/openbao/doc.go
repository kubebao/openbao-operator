// Package openbao implements the HTTP client for OpenBao cluster,
// policy, snapshot and Raft operations.
//
// [NewClient] creates a client for one configuration.
// [ClientManager.FactoryFor] shares rate limits, circuit breakers and JWT
// token caches across clients for the same cluster lifetime. Use a key
// such as the cluster UID so a replacement cluster cannot inherit that
// state. [ClientManager.Forget] releases the manager's reference when the
// cluster is deleted.
package openbao
