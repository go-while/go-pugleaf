package models

import (
	"strings"
	"testing"
)

// TestRRCharsetWithoutDecoder: a body or header in a charset the library has no decoder for is
// shown as its 7-bit text, not as one replacement character.
func TestRRCharsetWithoutDecoder(t *testing.T) {
	const body = "Hello ~{<:Ky2;~}, plain ASCII text follows.\nSecond line.\n"
	for _, cs := range []string{"hz-gb-2312", "iso-2022-kr", "iso-2022-cn"} {
		if got := DecodeBodyText(body, "From: a@b.invalid\nContent-Type: text/plain; charset="+cs+"\n"); !strings.Contains(got, "plain ASCII text follows.\nSecond line.") {
			t.Errorf("%s body = %q", cs, got)
		}
		if got := decodeHeaderText("=?" + cs + "?Q?Hello_World?="); got != "Hello World" {
			t.Errorf("%s header = %q, want %q", cs, got, "Hello World")
		}
	}
}
