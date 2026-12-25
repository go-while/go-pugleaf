package nntp

import (
	"errors"
	"net/textproto"
	"testing"
	"time"
)

// A GROUP, XOVER, XHDR or LIST reply that drips and never ends is cut at the total deadline
// of one exchange, like an ARTICLE reply. The server sends one byte of the reply and then
// waits as long as the hang guard; the idle read timeout is far above the guard. So only the
// total deadline can end the call: without it the call stays blocked until the guard.
func TestRRListingTotalDeadline(t *testing.T) {
	calls := []struct {
		cmd string
		run func(c *BackendConn) error
	}{
		{"GROUP", func(c *BackendConn) error { _, _, err := c.SelectGroup(cliHostileGroup); return err }},
		{"XOVER", func(c *BackendConn) error { _, err := c.XOver(cliHostileGroup, 1, 3, false); return err }},
		{"XHDR", func(c *BackendConn) error {
			return c.XHdrStreamedBatch(cliHostileGroup, "Message-ID", 1, 3, make(chan HeaderLine, 8), nil)
		}},
		{"LIST", func(c *BackendConn) error { _, err := c.ListGroups(); return err }},
	}
	for _, call := range calls {
		t.Run(call.cmd, func(t *testing.T) {
			s := cliStoreServer(t, cliHostileStore(3, nil), cliFakeStoreOpts{},
				cliFakeFaults{Drip: map[string]time.Duration{call.cmd: cliWait}})
			c := cliCmdDial(t, s, func(cfg *BackendConfig) {
				cfg.ReadTimeout = 10 * cliWait
				cfg.ArticleTimeout = 500 * time.Millisecond
			})
			_, err := cliCmdRun(t, func() error { return call.run(c) })
			var cut textproto.ProtocolError // the one byte read until then: a "short response"
			if !cliConnIsTimeout(err) && !errors.As(err, &cut) {
				t.Fatalf("%s on a reply that never ends: err = %v, want a timeout or a cut reply", call.cmd, err)
			}
		})
	}
}
