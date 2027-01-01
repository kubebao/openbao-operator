package upgrade

import (
	"crypto/sha256"
	"math"
	"strconv"
	"strings"
	"time"

	api "github.com/kubebao/openbao-operator/api/v1alpha1"
)

// Older snapshot jobs carry a vp1 execution identity.
const rollingExecutionPrefix = "vp1."

// MaxRollingReadinessSeconds leaves room for the final health check.
const MaxRollingReadinessSeconds = int64((time.Duration(math.MaxInt64) - DefaultHealthCheckTimeout) / time.Second)

// RollingStartedInGeneration reports whether the accepted publication
// identifies this exact generation. Older IDs have no generation proof.
func RollingStartedInGeneration(progress *api.UpgradeProgress, generation int64) bool {
	attempt, ok := parseRollingAttempt(progress.ExecutionID)
	return ok && attempt.Generation == generation
}

// RollingReadinessBudget returns the timeout recorded when the upgrade started.
func RollingReadinessBudget(id string) (time.Duration, bool) {
	attempt, ok := parseRollingAttempt(id)
	return time.Duration(attempt.ReadinessSeconds) * time.Second, ok
}

type rollingAttemptV1 struct {
	Generation, ReadinessSeconds int64
	Attempt                      string
}

func parseRollingAttempt(id string) (rollingAttemptV1, bool) {
	suffix, ok := strings.CutPrefix(id, rollingExecutionPrefix)
	fields := strings.Split(suffix, ".")
	if !ok || len(fields) != 4 || fields[2] == "" || len(fields[3]) != sha256.Size*2 {
		return rollingAttemptV1{}, false
	}
	generation, err := strconv.ParseInt(fields[0], 10, 64)
	if err != nil || generation < 1 {
		return rollingAttemptV1{}, false
	}
	seconds, err := strconv.ParseInt(fields[1], 10, 64)
	if err != nil || seconds < 1 || seconds > MaxRollingReadinessSeconds {
		return rollingAttemptV1{}, false
	}
	return rollingAttemptV1{Generation: generation, ReadinessSeconds: seconds, Attempt: fields[2]}, true
}
