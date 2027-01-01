// Package observability records Prometheus metrics for reconciliation,
// cluster health, restores and Kubernetes API requests.
//
// [ReconcileMetrics] measures a controller pass. [WrapKubernetesTransport]
// counts individual HTTP attempts, including retries within a single pass.
// [ClusterMetrics.Clear] removes the series for a deleted cluster.
package observability
