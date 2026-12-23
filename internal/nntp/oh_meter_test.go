package nntp

import "testing"

func TestOhioMeter(t *testing.T) {
	var m ohMeter
	for _, d := range []uint64{99999, 100000, 1000000, 10000000, 100000000} {
		m.add(d)
	}
	if m.n.Load() != 5 || m.ns.Load() != 111199999 || m.over100us.Load() != 4 || m.over1ms.Load() != 3 || m.over10ms.Load() != 2 || m.over100ms.Load() != 1 || m.tailNS.Load() != 111000000 {
		t.Fatal("wrong timing counters")
	}
}
