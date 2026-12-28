package evidence

// ListedCluster is one row of a cluster list. ValidationPath names a field that rejected the normalized evidence.
type ListedCluster struct {
	Namespace      string       `json:"namespace"`
	Name           string       `json:"name"`
	UID            string       `json:"uid"`
	ValidationPath string       `json:"validationPath,omitempty"`
	Observation    *Observation `json:"observation"`
}
