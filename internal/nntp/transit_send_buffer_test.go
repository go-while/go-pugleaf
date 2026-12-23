package nntp

import (
	"crypto/tls"
	"net"
	"testing"
)

func TestTransitTCPWriteBuffer(t *testing.T) {
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	c, err := net.Dial("tcp4", l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	peer, err := l.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	for _, conn := range []net.Conn{c, tls.Client(c, &tls.Config{ServerName: "localhost"})} {
		if err := setTCPWriteBuffer(conn, 128<<10); err != nil {
			t.Fatal(err)
		}
	}
	if err := setTCPWriteBuffer(c, -1); err == nil {
		t.Fatal("negative buffer accepted")
	}
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	if err := setTCPWriteBuffer(a, 1); err == nil {
		t.Fatal("non-TCP transport accepted")
	}
}
