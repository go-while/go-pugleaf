//go:build !linux

package models

import "net"

type transitPipe struct {
	offset, size int
	finished     bool
}

func (*TransitBody) DiscardPipe()                                             {}
func NewTransitSocketBody(hint int, _ net.Conn) *TransitBody                  { return NewTransitBody(hint) }
func (*TransitBody) ReadTransitSocket(conn net.Conn, dst []byte) (int, error) { return conn.Read(dst) }

func (*TransitBody) WriteTransit(tcp *net.TCPConn, v net.Buffers) (int64, error) {
	return v.WriteTo(tcp)
}
