// Package networking reconciles how clients, peers and monitoring
// systems reach an OpenBao cluster.
//
// [Manager.Reconcile] prepares the headless Service for peer discovery,
// then reconciles client and metrics Services, routes and network policies
// for the installation.
//
// A fresh restore target has a separate isolation boundary. While it has
// the restore-origin annotation, reconciliation stops after the headless
// Service and any requested external Service. Applying the usual network
// policies could grant access that the administrator has withheld.
package networking
