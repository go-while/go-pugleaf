package nntp

// RFC 5322 §2.1.1 on output: an article with a header line (the Path line excepted) or a
// body line over 998 octets is never sent by IHAVE or TAKETHIS (transferHeaders refuses it
// with common.ErrRelayHeadersInvalid before anything is written); 998 octets are sent.

import (
	"errors"
	"strings"
	"testing"

	"github.com/go-while/go-pugleaf/internal/common"
	"github.com/go-while/go-pugleaf/internal/models"
)

// TestCliLineLimitTransferHeaders: the output check of transferHeaders, for a relayed stored
// block and for one rebuilt by ReconstructHeaders (no headers_json).
func TestCliLineLimitTransferHeaders(t *testing.T) {
	for _, tc := range []struct {
		name  string
		build func() *models.Article
		ok    bool
	}{
		{"body-998", func() *models.Article {
			a := cliIHRelayArticle("<ll-1@test.invalid>")
			a.BodyText = "a\r\n" + strings.Repeat("b", 998) + "\r\n"
			return a
		}, true},
		{"body-999", func() *models.Article {
			a := cliIHRelayArticle("<ll-2@test.invalid>")
			a.BodyText = "a\n" + strings.Repeat("b", 999) + "\n"
			return a
		}, false},
		{"header-999", func() *models.Article {
			a := cliIHRelayArticle("<ll-3@test.invalid>")
			a.HeadersJSON += "\nX-Long: " + strings.Repeat("h", 991)
			return a
		}, false},
		{"path-1200", func() *models.Article {
			a := cliIHRelayArticle("<ll-4@test.invalid>")
			a.HeadersJSON = strings.Replace(a.HeadersJSON, "Path: up.invalid!", "Path: up.invalid!"+strings.Repeat("p", 1200)+"!", 1)
			return a
		}, true},
		{"reconstructed-body-999", func() *models.Article {
			a := cliCmdArticle("<ll-5@test.invalid>", "", strings.Repeat("b", 999))
			return a
		}, false},
		{"reconstructed-subject-999", func() *models.Article {
			a := cliCmdArticle("<ll-6@test.invalid>", "", "body\n")
			a.Subject = strings.Repeat("s", 999)
			return a
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := transferHeaders(tc.build(), ptrOfString(cliIHHost), cliIHGroup)
			if tc.ok && err != nil {
				t.Fatalf("transferHeaders = %v, want nil", err)
			}
			if !tc.ok && (!errors.Is(err, common.ErrRelayHeadersInvalid) || !strings.Contains(err.Error(), "line longer than 998 octets")) {
				t.Fatalf("transferHeaders = %v, want ErrRelayHeadersInvalid: line longer than 998 octets", err)
			}
		})
	}
}

// TestCliLineLimitIHave: over the wire, a 999-octet body line is skipped before the IHAVE
// command (nothing written, the connection stays) and a 998-octet one is transferred.
func TestCliLineLimitIHave(t *testing.T) {
	s := cliIHPeer(t, &cliPeerOpts{})
	c := cliCmdDial(t, s, nil)

	long := cliIHRelayArticle("<ll-long@test.invalid>")
	long.BodyText = "a\n" + strings.Repeat("b", 999) + "\n"
	code, txBytes, err := cliIHSend(t, c, long)
	if !errors.Is(err, common.ErrRelayHeadersInvalid) || code != 0 || txBytes != 0 {
		t.Fatalf("IHave of a 999-octet body line = (%d, %d, %v), want (0, 0, ErrRelayHeadersInvalid)", code, txBytes, err)
	}
	if !c.IsConnected() {
		t.Fatal("connection closed although nothing was written")
	}

	ok := cliIHRelayArticle("<ll-998@test.invalid>")
	ok.BodyText = "a\n" + strings.Repeat("b", 998) + "\n"
	if code, _, err := cliIHSend(t, c, ok); err != nil || code != 235 {
		t.Fatalf("IHave of a 998-octet body line = (%d, %v), want (235, nil)", code, err)
	}
	if lines := s.Lines(); len(lines) != 1 || lines[0] != "IHAVE <ll-998@test.invalid>" {
		t.Fatalf("peer read %q, want only the IHAVE of the 998-octet article", lines)
	}
}
