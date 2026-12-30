//go:build !linux

package models

import "net"

type transitPipe struct {
	offset, size int
	finished     bool
}

func (*transitPipe) close()                                                   {}
func NewTransitSocketBody(hint int, _ net.Conn) *TransitBody                  { return NewTransitBody(hint) }
func (*TransitBody) ReadTransitSocket(conn net.Conn, dst []byte) (int, error) { return conn.Read(dst) }
