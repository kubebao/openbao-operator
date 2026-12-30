// Package recovery checks what a snapshot covers after data replacement.
package recovery

// Data uses a positive, installation-local epoch to represent proven data
// continuity. The recorder can assign it from verified capture and restore
// order. It is not a status field. Neither Job completion order nor the
// OpenBao version establishes this fact.
type Data struct {
	ClusterUID string
	Epoch      uint64
	Pending    bool // A restore can still change the data or overlaps this capture.
}

// Observations separates the latest authoritative installation read from
// evidence of the data at each capture. Request cleanup changes neither.
type Observations struct {
	Current   Data
	CurrentID int
	Captures  []Capture
	latest    uint64
	latestID  int
}

func (o *Observations) advance(id int, epoch uint64) bool {
	if epoch <= o.latest {
		return false
	}
	o.latest, o.latestID = epoch, id
	return true
}

// Observe retains prior invalidations across restarts. A fresh read can
// resolve an earlier stale read before the decision.
func (o *Observations) Observe(id int, data Data) {
	o.advance(id, data.Epoch)
	o.Current, o.CurrentID = data, id
}

// Restored records the actual replacement once, in effect order. It
// invalidates older data without supplying a read to any manager. A late
// notification of an earlier restore cannot establish a new replacement.
func (o *Observations) Restored(id int, data Data) bool {
	return !data.Pending && o.advance(id, data.Epoch)
}

// ObserveCapture retains the lower bound on the installation's data
// epoch even if a different snapshot is selected later.
func (o *Observations) ObserveCapture(c Capture) {
	o.advance(c.Event, c.Data.Epoch)
	o.Captures = append(o.Captures, c)
}

type Capture struct {
	Event     int
	CaptureID string
	Data      Data
}

// Superseded returns the events that prove a named capture predates a
// known data replacement. This contradiction survives a gap in the reads.
func (o Observations) Superseded(clusterUID, captureID string) (int, int) {
	if captureID == "" {
		return 0, 0
	}
	for _, c := range o.Captures {
		if c.CaptureID == captureID && c.Data.ClusterUID == clusterUID &&
			c.Data.Epoch != 0 && c.Data.Epoch < o.latest && !c.Data.Pending {
			return c.Event, o.latestID
		}
	}
	return 0, 0
}

// Relation compares one specific artifact with the current installation.
// Missing order evidence and a known replacement have different causes.
func (o Observations) Relation(clusterUID, captureID string, since int) (int, string) {
	if o.CurrentID < since || o.Current.ClusterUID != clusterUID || o.Current.Epoch == 0 {
		return 0, "missing current data identity"
	}
	if o.Current.Epoch < o.latest {
		return 0, "current data observation predates a known restore"
	}
	if o.Current.Pending {
		return 0, "restore can still change the data"
	}
	var evidence int
	for _, c := range o.Captures {
		if c.CaptureID != captureID || c.Data.ClusterUID != clusterUID {
			continue
		}
		switch {
		case c.Data.Pending || c.Data.Epoch == 0:
			return c.Event, "capture order relative to restore is unresolved"
		case c.Data.Epoch != o.Current.Epoch:
			return c.Event, "capture does not cover the current data"
		case evidence == 0 && c.Event >= since:
			evidence = c.Event
		}
	}
	if evidence == 0 {
		return 0, "missing capture order evidence"
	}
	return evidence, ""
}
