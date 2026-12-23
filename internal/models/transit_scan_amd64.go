//go:build amd64 && !purego

package models

import (
	"golang.org/x/sys/cpu"
	"os"
	"strings"
)

var binaryScan = cpu.X86.HasAVX2

//go:noescape
func binaryRunAVX2(p []byte) int

func binaryRun(raw []byte, limit int) int {
	if !binaryScan || limit <= 0 || len(raw) < 130 || raw[128] != '\r' {
		return 0
	}
	return binaryRunAVX2(raw[:130*min(len(raw)/130, limit)])
}

var wideScan = binaryScan && cpu.X86.HasAVX512BW && strings.Contains(os.Getenv("OH_OPT"), "s")

//go:noescape
func runBW(p []byte, limit int) (used, lines, width int)

var varScan = binaryScan && strings.Contains(os.Getenv("OH_OPT"), "v")

//go:noescape
func runVar(p []byte, limit int) (used, lines, width int)

var pairScan = binaryScan && strings.Contains(os.Getenv("OH_OPT"), "t")

//go:noescape
func runPair(p []byte, limit int) (used, lines, width int)

//go:noescape
func runAhead(p []byte, limit int) (used, lines, width int)

//go:noescape
func runTwinBW(p []byte, limit int) (used, lines, width int)

var aheadScan = strings.Contains(os.Getenv("OH_FAST"), "a")
var twinScan = cpu.X86.HasAVX512BW && strings.Contains(os.Getenv("OH_FAST"), "z")
