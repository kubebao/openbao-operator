package evidence

import "time"

type Reference struct {
	APIVersion      string    `json:"apiVersion"`
	Kind            string    `json:"kind"`
	Namespace       string    `json:"namespace"`
	Name            string    `json:"name"`
	UID             string    `json:"uid"`
	ResourceVersion string    `json:"resourceVersion"`
	CollectedAt     time.Time `json:"collectedAt"`
	Field           string    `json:"field,omitempty"`
}
