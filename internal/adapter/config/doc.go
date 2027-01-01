// Package config renders OpenBao configuration as HCL.
//
// [RenderHCL] combines the cluster spec with the network and Raft settings
// of one workload pool. [RenderSelfInitHCL] renders the requests OpenBao
// executes during self-initialization.
//
// [PublishedSealFiles] reads the seal paths from an existing configuration
// when checking a replacement Pod. The configuration can contain private
// values. Keep its source and parser diagnostics out of status and events.
package config
