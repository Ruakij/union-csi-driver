package mergerfs

import (
	"testing"
	"time"
)

func TestRepairBackoff(t *testing.T) {
	b := repairBackoff{}
	now := time.Now()
	for i, delay := range []time.Duration{0, 30 * time.Second, time.Minute, 2 * time.Minute, 4 * time.Minute, 5 * time.Minute, 5 * time.Minute} {
		b.failed("vol", now)
		if delay > 0 && b.ready("vol", now.Add(delay-time.Second)) {
			t.Fatalf("failure %d: ready before %v", i+1, delay)
		}
		if !b.ready("vol", now.Add(delay)) {
			t.Fatalf("failure %d: not ready after %v", i+1, delay)
		}
	}
	if !b.ready("other", now) {
		t.Fatal("the failures of one volume delay another")
	}
	b.reset("vol")
	if !b.ready("vol", now) {
		t.Fatal("not ready after reset")
	}
}
