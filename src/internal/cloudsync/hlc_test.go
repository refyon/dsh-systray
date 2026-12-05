package cloudsync

import (
	"testing"
	"time"
)

func fixedClock(device string, ms int64) *Clock {
	return NewClock(device, func() time.Time { return time.UnixMilli(ms) })
}

func TestClockOrdersLocalEvents(t *testing.T) {
	c := fixedClock("dev-a", 1000)
	first := c.Now()
	second := c.Now()
	if first.Wall != 1000 || first.Counter != 0 {
		t.Fatalf("first = %+v", first)
	}
	if second.Wall != 1000 || second.Counter != 1 {
		t.Fatalf("second = %+v", second)
	}
	if first.Compare(second) >= 0 {
		t.Fatalf("expected first < second")
	}
}

func TestClockObserveKeepsCausality(t *testing.T) {
	c := fixedClock("dev-a", 1500)
	remote := HLC{Wall: 2000, Counter: 3, Device: "dev-b"}
	c.Observe(remote)
	next := c.Now()
	if next.Compare(remote) <= 0 {
		t.Fatalf("next %+v must be after remote %+v", next, remote)
	}
	if next.Wall != 2000 || next.Counter != 5 {
		t.Fatalf("next = %+v", next)
	}
}

func TestHLCCompareUsesDeviceAsTieBreaker(t *testing.T) {
	a := HLC{Wall: 10, Counter: 2, Device: "a"}
	b := HLC{Wall: 10, Counter: 2, Device: "b"}
	if a.Compare(b) >= 0 || b.Compare(a) <= 0 {
		t.Fatalf("device tie-break failed: %v %v", a, b)
	}
}
