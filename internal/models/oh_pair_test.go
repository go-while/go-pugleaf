package models

import (
	"bytes"
	"golang.org/x/sys/cpu"
	"testing"
)

func makeOhioLines(n, extra int) []byte {
	var data []byte
	for i := 0; i < n; i++ {
		w := 128
		if extra > 0 && i%extra == 0 {
			w += i%8 + 1
		}
		data = append(data, bytes.Repeat([]byte{byte('a' + (i % 20))}, w)...)
		data = append(data, '\r', '\n')
	}
	return data
}
func TestOhioPair(t *testing.T) {
	if !cpu.X86.HasAVX2 {
		t.Skip("no AVX2")
	}
	check := func(s []byte, limit int) {
		u, n, w := runVar(s, limit)
		a, b, c := runAhead(s, limit)
		if u != a || n != b || w != c {
			t.Fatal("ahead mismatch", len(s), limit)
		}
		if cpu.X86.HasAVX512BW {
			a, b, c = runTwinBW(s, limit)
			if u != a || n != b || w != c {
				t.Fatal("twin mismatch", len(s), limit)
			}
		}
		a, b, c = runPair(s, limit)
		if u != a || n != b || w != c {
			t.Fatalf("input len=%d limit=%d ref %d/%d/%d pair %d/%d/%d", len(s), limit, u, n, w, a, b, c)
		}
	}
	for _, ex := range []int{0, 1, 3, 7} {
		raw := makeOhioLines(10, ex)
		for n := 0; n <= len(raw); n++ {
			for k := 0; k <= 11; k++ {
				check(raw[:n], k)
			}
		}
		for i := range raw {
			saved := raw[i]
			for b := 0; b < 256; b++ {
				raw[i] = byte(b)
				check(raw, 10)
			}
			raw[i] = saved
		}
	}
}
func BenchmarkOhioScanLines(b *testing.B) {
	if !cpu.X86.HasAVX2 {
		b.Skip("no AVX2")
	}
	for _, p := range []struct {
		name  string
		every int
	}{{"fixed", 0}, {"sparse", 50}, {"dense", 3}} {
		data := makeOhioLines(6000, p.every)
		for _, scanner := range []struct {
			name string
			fn   func([]byte, int) (int, int, int)
		}{{"base", runVar}, {"pair", runPair}, {"ahead", runAhead}, {"twin", runTwinBW}} {
			if scanner.name == "twin" && !cpu.X86.HasAVX512BW {
				continue
			}
			b.Run(p.name+"/"+scanner.name, func(b *testing.B) {
				b.SetBytes(int64(len(data)))
				for i := 0; i < b.N; i++ {
					if n, k, _ := scanner.fn(data, 6000); n != len(data) || k != 6000 {
						b.Fatal(n, k)
					}
				}
			})
		}
	}
}
