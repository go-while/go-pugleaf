package processor

import "sync"

// captureOrder keeps the captures of one Processor in the order ProcessArticle handed them
// over (plan artnum-intake-order). The batch writer numbers a group's articles in the order
// they reach it, so the capture goroutines must not race each other there: each one waits
// until the capture handed over before it has finished. The zero value is ready to use.
type captureOrder struct {
	mu   sync.Mutex
	tail chan struct{} // closed when the newest capture has finished; nil: none so far
}

// next takes the turn of a new capture. prev is closed when the capture handed over before
// it has finished (nil: there is none); the caller closes done when its own capture finished.
func (o *captureOrder) next() (prev <-chan struct{}, done chan struct{}) {
	done = make(chan struct{})
	o.mu.Lock()
	if o.tail != nil {
		prev = o.tail
	}
	o.tail = done
	o.mu.Unlock()
	return prev, done
}

// waitCaptureTurn blocks until the previous capture has finished (prev from next).
// Not inlined: the tests find a capture parked here in a goroutine dump.
//
//go:noinline
func waitCaptureTurn(prev <-chan struct{}) {
	if prev != nil {
		<-prev
	}
}
