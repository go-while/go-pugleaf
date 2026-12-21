//go:build !amd64 || purego

package models

const binaryScan = false

func binaryRun([]byte, int) int { return 0 }
