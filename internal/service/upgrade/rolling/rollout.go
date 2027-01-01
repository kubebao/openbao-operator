package rolling

import (
	"errors"

	operatorerrors "github.com/kubebao/openbao-operator/internal/platform/errors"
)

var errRolloutRetry = errors.New("retry after observing the rolling upgrade")

// A brief API error or a lost reply does not fail an upgrade. The next pass
// reads the voters again before it repeats a write, because the write can have
// committed. The readiness deadline limits the retries.
func retryUpgradeStep(err error) bool {
	return errors.Is(err, errRolloutRetry) || operatorerrors.IsTransientKubernetesAPI(err) ||
		operatorerrors.IsInterruptedResponse(err)
}
