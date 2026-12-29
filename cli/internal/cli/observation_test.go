package cli

import (
	"github.com/kubebao/openbao-operator/cli/internal/evidence"
)

// The JSON types decode the observation that a command wrote, not the typed facts it was projected from.
type statusJSON struct {
	statusReport
	Observation *evidence.ObservationReport `json:"observation"`
}

type checkJSON struct {
	checkReport
	Observation *evidence.ObservationReport `json:"observation"`
}

type listJSON struct {
	listReport
	Clusters []struct {
		evidence.ListedCluster
		Observation *evidence.ObservationReport `json:"observation"`
	} `json:"clusters"`
}
