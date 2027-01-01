// Command bao-backup executes a backup, retention or restore Job.
//
// Backup mode streams a Raft snapshot to object storage. Retention mode
// removes snapshots selected by the retention policy. Restore mode stages
// the snapshot on disk and claims the submission with its digest and size
// before sending the data to OpenBao.
//
// The controller observes the Job result. A successful submission alone
// does not establish the final state of the restored cluster.
package main
