package mergerfs

import (
	"maps"
	"slices"
	"time"
)

const (
	backoffBase = 30 * time.Second
	backoffCap  = 5 * time.Minute
)

// repairBackoff spaces out the repairs of a volume that keeps failing them. A
// daemon that never mounts takes the whole mount timeout on each attempt and holds
// up the other volumes, and one that exits at once can wake the reconcile loop for
// the next attempt about a second later. It has no lock: only the repair pass uses
// it.
type repairBackoff map[string]repairFailures

type repairFailures struct {
	count int
	next  time.Time
}

// ready reports whether the volume is due for a repair.
func (r repairBackoff) ready(id string, now time.Time) bool {
	return !now.Before(r[id].next)
}

// failed records a failed repair. The first one does not delay the next attempt,
// and each further one doubles the delay.
func (r repairBackoff) failed(id string, now time.Time) {
	f := r[id]
	f.count++
	if f.count > 1 {
		f.next = now.Add(min(backoffBase<<min(f.count-2, 4), backoffCap))
	}
	r[id] = f
}

// reset forgets the failures of a volume.
func (r repairBackoff) reset(id string) {
	delete(r, id)
}

// retain drops the failures of every volume not in ids.
func (r repairBackoff) retain(ids []string) {
	maps.DeleteFunc(r, func(id string, _ repairFailures) bool { return !slices.Contains(ids, id) })
}
