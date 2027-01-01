# Verify a Raft snapshot recovery point

From the repository root, set `OPENBAO_TEST_BINARY` to the absolute path of a trusted local OpenBao executable.
The test fails if the path is missing, relative, or unusable. It never downloads OpenBao.

```sh
OPENBAO_TEST_BINARY=/absolute/path/to/bao \
  go test -tags=component -count=1 -run '^TestSnapshotRecoveryPoint$' ./test/component/snapshot
```

The test starts one OpenBao node with integrated Raft storage in a private temporary directory. Both listeners
use IPv4 loopback. The test generates a TLS certificate for the run and initializes and unseals the node with
fresh credentials. The process receives no inherited OpenBao settings. The test has a 45-second deadline and
waits for the process to exit before removing the directory.

A pass verifies that the operator's OpenBao adapter captures a synthetic cubbyhole value and restores it after
a confirmed overwrite. The test first submits a truncated snapshot and checks that the later value remains.
OpenBao 2.7.2 reports `unexpected EOF` for that input. The test requires that response to distinguish truncation
from an unrelated failure.

After the first successful restore, the test writes a distinct value to the same node, takes a fresh
snapshot and overwrites that value. It restores the fresh snapshot and waits for the post-restore
value. An older valid snapshot would recover the wrong value.

This checks a same-node restore with the original seal. It does not exercise object storage, Kubernetes Jobs,
upgrade decisions, or multi-node recovery.
