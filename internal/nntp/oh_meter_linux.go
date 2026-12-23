package nntp

import (
	"fmt"
	"os"
	"sync/atomic"
	"time"
)

// Diagnostics only. No IDs, headers or traffic data leave the process.
// Counters are cumulative. Assign elapsed time on completion, so a stall
// spanning two samples will be visible in the second sample.
var ohMeasure = os.Getenv("OH_METER") == "1" && os.Getenv("HIST_SOCKET") != "" && os.Getenv("PUG_SPAN_LOG") != ""

type ohMeter struct {
	n, ns, over100us, over1ms, over10ms, over100ms, tailNS atomic.Uint64
	_                                                      [72]byte
}

var ohClock [7]ohMeter

const (
	ohPipe = iota
	ohBlock
	ohWrite
	ohCommit
	ohQuery
	ohEmit
	ohSubmit
)

func ohRecord(key int, start time.Time) { ohClock[key].add(uint64(time.Since(start))) }
func (m *ohMeter) add(v uint64) {
	m.n.Add(1)
	m.ns.Add(v)
	if v >= 100000 {
		m.over100us.Add(1)
		if v >= 1000000 {
			m.over1ms.Add(1)
			m.tailNS.Add(v)
			if v >= 10000000 {
				m.over10ms.Add(1)
			}
			if v >= 100000000 {
				m.over100ms.Add(1)
			}
		}
	}
}
func init() {
	if !ohMeasure {
		return
	}
	f, err := os.OpenFile(os.Getenv("PUG_SPAN_LOG")+".time", os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		panic(err)
	}
	go func() {
		ticker := time.NewTicker(500 * time.Millisecond)
		defer ticker.Stop()
		defer f.Close()
		buf := make([]byte, 0, 1800)
		for range ticker.C {
			buf = fmt.Appendf(buf[:0], "TIMING %d", time.Now().UnixNano())
			for j := range ohClock {
				m := &ohClock[j]
				buf = fmt.Appendf(buf, " %d,%d,%d,%d,%d,%d,%d", m.n.Load(), m.ns.Load(), m.over100us.Load(), m.over1ms.Load(), m.over10ms.Load(), m.over100ms.Load(), m.tailNS.Load())
			}
			if _, err := f.Write(append(buf, '\n')); err != nil {
				panic(err)
			}
		}
	}()
}
