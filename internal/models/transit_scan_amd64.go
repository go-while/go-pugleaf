//go:build amd64 && !purego

package models

import "golang.org/x/sys/cpu"

var binaryScan = cpu.X86.HasAVX2

//go:noescape
func binaryRunAVX2(p []byte) int

func binaryRun(raw []byte, limit int) int {
	if !binaryScan || limit <= 0 || len(raw) < 130 || raw[128] != '\r' {
		return 0
	}
	return binaryRunAVX2(raw[:130*min(len(raw)/130, limit)])
}
