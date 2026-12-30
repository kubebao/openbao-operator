package workload

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
)

const revisionLength = 16

// OpenBaoClusterRevision derives a voter revision from the exact inputs supplied
// by the caller. The encoding and digest length are part of existing StatefulSet
// names. Callers decide whether to resolve an empty image before hashing.
func OpenBaoClusterRevision(version, image string, replicas int32) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("version=%s\nimage=%s\nreplicas=%d\n", version, image, replicas)))
	return hex.EncodeToString(sum[:])[:revisionLength]
}

// ValidVoterFingerprint checks the format of a full template fingerprint.
// A shortened Blue or Green revision cannot identify a voter publication.
func ValidVoterFingerprint(fingerprint string) bool {
	if len(fingerprint) != sha256.Size*2 {
		return false
	}
	_, err := hex.DecodeString(fingerprint)
	return err == nil
}
