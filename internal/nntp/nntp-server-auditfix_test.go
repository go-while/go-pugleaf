package nntp

// Tests of the server fixes from the Gemini audit (2026-12-11): the crosspost cap before
// any group name is interned (H-06) and the per-peer inbound connection limit
// (peers.max_conns_in). Identifiers use the afx / TestAfx prefix.

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/go-while/go-pugleaf/internal/config"
	"github.com/go-while/go-pugleaf/internal/models"
	"github.com/go-while/nntp-testkit/client"
)

// TestAfxCrossPostCap (H-06): buildIncomingArticle refuses more newsgroups than
// MaxCrossPosts (the default here: the test database has no config cache) before it maps
// any name to a group pointer; MaxCrossPosts groups still pass.
func TestAfxCrossPostCap(t *testing.T) {
	c, _ := intkConn(t, nil, 0, "news.intk.invalid", true)
	head := func(n int) []string {
		groups := make([]string, n)
		for i := range groups {
			groups[i] = fmt.Sprintf("t7.afx.g%d", i)
		}
		return []string{
			"Path: afx.invalid!not-for-mail",
			"From: Tester <tester@test.invalid>",
			"Newsgroups: " + strings.Join(groups, ","),
			"Subject: afx crosspost",
			"Date: " + time.Now().UTC().Format(time.RFC1123Z),
			"Message-ID: <t7-afx-xpost@test.invalid>",
		}
	}
	limit := config.DefaultMaxCrossPosts
	a, err := c.buildIncomingArticle(head(limit), []string{"body"})
	if err != nil || len(a.NewsgroupsPtr) != limit {
		t.Fatalf("%d newsgroups: err=%v, want %d pointers", limit, err, limit)
	}
	if a, err := c.buildIncomingArticle(head(limit+1), []string{"body"}); err == nil {
		t.Fatalf("%d newsgroups accepted with %d pointers, want an error", limit+1, len(a.NewsgroupsPtr))
	}
}

// afxAccepted reports whether c got a service greeting (200/201).
func afxAccepted(c *client.Conn) bool {
	code, err := client.ParseCode(c.Greeting)
	return err == nil && (code == 200 || code == 201)
}

// TestAfxPeerMaxConnsByAddress: a peer matched by its address gets at most max_conns_in
// inbound connections; the next one gets a 400 greeting, and a slot is free again once a
// connection ends.
func TestAfxPeerMaxConnsByAddress(t *testing.T) {
	p := hPeerSpec("127.0.0.1", "")
	p.MaxConns = 1 // outgoing only: must not limit inbound
	p.MaxConnsIn = 2
	hs := newTestServer(t, hServerOpts{Peers: hPeers(p)})
	c1 := hs.dial(t)
	c2 := hs.dial(t)
	if !afxAccepted(c1) || !afxAccepted(c2) {
		t.Fatalf("greetings %q, %q, want 200/201", c1.Greeting, c2.Greeting)
	}
	c3, err := hs.tryDial(hDeadline)
	if err != nil {
		t.Fatalf("third connection closed without a status line: %v", err)
	}
	if code, perr := client.ParseCode(c3.Greeting); perr != nil || code != 400 {
		t.Fatalf("third connection of a peer with max_conns_in 2: greeting %q, want 400", c3.Greeting)
	}
	c3.Close()

	// After a connection ends its slot is free (poll: the server sees the close async).
	c1.Close()
	end := time.Now().Add(hDeadline)
	for {
		c, err := hs.tryDial(hDeadline)
		if err == nil && afxAccepted(c) {
			c.Close()
			return
		}
		if err == nil {
			c.Close()
		}
		if time.Now().After(end) {
			t.Fatalf("no connection accepted within %s after one ended (last err %v)", hDeadline, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestAfxPeerMaxConnsInZero: max_conns_in 0 sets no inbound limit.
func TestAfxPeerMaxConnsInZero(t *testing.T) {
	p := hPeerSpec("127.0.0.1", "")
	p.MaxConnsIn = 0
	hs := newTestServer(t, hServerOpts{Peers: hPeers(p)})
	for i := 0; i < 3; i++ {
		if c := hs.dial(t); !afxAccepted(c) {
			t.Fatalf("connection %d of a peer with max_conns_in 0: greeting %q, want 200/201", i+1, c.Greeting)
		}
	}
}

// TestAfxPeerMaxConnsByLogin: a peer login over the peer's stored max_conns_in (read by
// AuthenticatePeer) is answered with 400 and the connection is closed.
func TestAfxPeerMaxConnsByLogin(t *testing.T) {
	db := hTestDB(t)
	p := hPeerSpec("", "")
	p.InUsername = p.Name + "in"
	p.MaxConnsIn = 1
	pass := "pw-" + p.Name
	id, err := db.InsertPeer(p, pass)
	if err != nil {
		t.Fatalf("InsertPeer %s: %v", p.Name, err)
	}
	p.ID = id
	hs := newTestServer(t, hServerOpts{Peers: NewPeerRegistry(&hPeerStore{peers: []*models.Peer{p}, db: db})})

	login := func(c *client.Conn) (int, string) {
		code, line := c.Cmd("AUTHINFO USER %s", p.InUsername)
		if err := client.ExpectCode(code, line, 381); err != nil {
			t.Fatalf("AUTHINFO USER: %v", err)
		}
		return c.Cmd("AUTHINFO PASS %s", pass)
	}
	c1 := hs.dial(t)
	if code, line := login(c1); code != 281 {
		t.Fatalf("first peer login: %q, want 281", line)
	}
	c2 := hs.dial(t)
	if code, line := login(c2); code != 400 {
		t.Fatalf("second peer login with max_conns_in 1: %q, want 400", line)
	}
	if code, line, err := c2.TryCmd("MODE READER"); err == nil {
		t.Fatalf("connection still open after the 400: %d %q", code, line)
	}
}
