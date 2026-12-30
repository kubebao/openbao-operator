package workload

import "strconv"

// ServingPool describes a stable observation of one rolling installation
// with a fixed image and a single editable Pod template annotation.
// Generation identifies the request. Publication identifies the request
// that supplied the serving template. Neither is a StatefulSet revision.
type ServingPool struct {
	ClusterUID, SetOwnerUID, SetUID string
	SetName                         string
	SetGeneration, SetObserved      int64
	Generation, Publication         int64
	Desired, Replicas, SetReplicas  int32
	SetReady                        int32
	RequestedEdit, PublishedEdit    string
	Revision                        string
	Pods                            []ServingPod
}

type ServingPod struct {
	Name, UID, SetUID, Revision, Edit string
	Ready                             *bool // nil means the observer could not establish readiness.
}

// Counts separates the population that serves from adoption of new intent.
// Unknown readiness does not erase an independently established revision.
func (v ServingPool) Counts() (ready, updated *int32) {
	if v.SetName == "" || v.SetUID == "" || v.ClusterUID == "" || v.SetOwnerUID != v.ClusterUID ||
		v.SetGeneration < 1 || v.SetObserved != v.SetGeneration || v.SetReplicas != v.Replicas ||
		v.Replicas < 1 || len(v.Pods) != int(v.Replicas) {
		return nil, nil
	}
	adoption := v.Publication == v.Generation && v.Generation > 0 &&
		v.RequestedEdit == v.PublishedEdit && v.Replicas == v.Desired && v.Revision != ""
	known := true
	seen := map[string]bool{}
	expected := map[string]bool{}
	for i := range v.Replicas {
		expected[v.SetName+"-"+strconv.Itoa(int(i))] = true
	}
	var available, current int32
	for _, p := range v.Pods {
		if !expected[p.Name] || p.UID == "" || p.SetUID != v.SetUID || seen[p.UID] {
			return nil, nil
		}
		seen[p.UID] = true
		delete(expected, p.Name)
		if p.Ready == nil {
			known = false
		} else if *p.Ready {
			available++
		}
		if p.Revision == "" {
			adoption = false
		} else if p.Revision == v.Revision && p.Edit == v.PublishedEdit {
			current++
		}
	}
	if known && v.SetReady == available {
		ready = &available
	}
	if adoption {
		updated = &current
	}
	return ready, updated
}
