package nntp

import (
	"time"
)

// A delayed reply stalls every subsequent command in a pipelined feed.
func (c *ClientConnection) rateLimitOnError() {
	if c.server != nil && !c.server.PureTransit {
		c.delayErrorReply()
	}
}

// AUTHINFO uses this directly so login failures still pay the configured delay.
func (c *ClientConnection) delayErrorReply() {
	if c.server == nil {
		return
	}
	c.server.errorDelays.Add(1)
	if c.server.ErrorDelay > 0 {
		time.Sleep(c.server.ErrorDelay)
	}
}
