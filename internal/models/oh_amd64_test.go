package models

import (
	"bytes"
	"golang.org/x/sys/cpu"
	"testing"
)

func TestOhioScan(t *testing.T) {
	if !cpu.X86.HasAVX512BW {
		t.Skip("no BW")
	}
	var input []byte
	for i := 128; i <= 136; i++ {
		input = append(input, bytes.Repeat([]byte{'a'}, i)...)
		input = append(input, '\r', '\n')
	}
	check := func(raw []byte, limit int) {
		u, n, w := runBW(raw, limit)
		if m, x, y := runVar(raw, limit); m != u || x != n || w != y {
			t.Fatalf("variable AVX2 mismatch %d/%d/%d %d/%d/%d", m, x, y, u, n, w)
		}
		pos, lines, width := 0, 0, 0
		for pos < len(raw) && lines < limit {
			line := raw[pos:]
			lf := bytes.IndexByte(line, '\n')
			if lf < 129 || lf > 137 || line[lf-1] != '\r' || line[lf-2] == '\r' || line[0] == '.' || bytes.IndexByte(line[:lf], 0) >= 0 {
				break
			}
			pos += lf + 1
			lines++
			width = max(width, lf-1)
		}
		if u != pos || n != lines || w != width {
			t.Fatalf("used=%d/%d lines=%d/%d max=%d/%d len=%d", u, pos, n, lines, w, width, len(raw))
		}
	}
	for i := 0; i <= len(input); i++ {
		check(input[:i], 9)
	}
	for i := range input {
		saved := input[i]
		for _, b := range []byte{0, '\n', '\r', '.', 0xff} {
			input[i] = b
			check(input, 10)
		}
		input[i] = saved
	}
	for i := 0; i < 12; i++ {
		check(input, i)
	}
}

func TestOhioEveryByte(t *testing.T) {
	if !cpu.X86.HasAVX2 {
		t.Skip("no AVX2")
	}
	for width := 128; width <= 136; width++ {
		line := append(bytes.Repeat([]byte{'a'}, width), '\r', '\n')
		for i := range line {
			saved := line[i]
			for b := 0; b < 256; b++ {
				line[i] = byte(b)
				used, n, w := runVar(line, 1)
				lf := bytes.IndexByte(line, '\n')
				good := lf >= 129 && line[lf-1] == '\r' && line[lf-2] != '\r' && line[0] != '.' && bytes.IndexByte(line[:lf], 0) < 0
				if good && (used != lf+1 || n != 1 || w != lf-1) || !good && (used != 0 || n != 0 || w != 0) {
					t.Fatalf("width=%d pos=%d byte=%d used=%d n=%d w=%d", width, i, b, used, n, w)
				}
			}
			line[i] = saved
		}
	}
}
