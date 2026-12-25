package nntp

// An admin's change to a peer or an NNTP account also counts for a connection that is open
// already, not only for the next one.

import (
	"strings"
	"testing"

	"github.com/go-while/go-pugleaf/internal/models"
	"github.com/go-while/nntp-testkit/client"
)

// TestRROpenPeerConnection: one open peer connection while its row stays as it is, gets
// narrower in_patterns and is disabled. The feed commands follow the current row.
func TestRROpenPeerConnection(t *testing.T) {
	for _, pure := range []bool{false, true} {
		g := hGroup(t, "rr12.peer", 0, nil)
		row := *hPeerSpec("127.0.0.1", "*")
		other := hPeerSpec("192.0.2.1", "*")
		store := &peerTestStore{peers: []*models.Peer{other, &row}}
		reg := NewPeerRegistry(store)
		proc := iwPass()
		hs := newTestServer(t, hServerOpts{Proc: proc, Peers: reg, Hostname: peerFeedHost, PureTransit: pure})
		c := hs.dial(t)
		takeThis := func(want int) string {
			t.Helper()
			id := iwID(g)
			code, line := peerTakeThis(t, c, id, "upstream.invalid!not-for-mail", g)
			if code != want || !strings.Contains(line, id) {
				t.Errorf("pure=%t TAKETHIS %s: %q, want %d", pure, id, line, want)
			}
			return line
		}

		// the list is read again and the row is the same: the peer goes on
		same := row
		store.setPeers([]*models.Peer{other, &same})
		reg.Invalidate()
		aoExpect(t, c, 238, "CHECK %s", iwID(g))
		takeThis(239)

		narrow := row
		narrow.InPatterns = "elsewhere.*"
		store.setPeers([]*models.Peer{other, &narrow})
		reg.Invalidate()
		if line := takeThis(439); !strings.Contains(line, "no newsgroup accepted") {
			t.Errorf("pure=%t TAKETHIS after the change of in_patterns: %q", pure, line)
		}

		store.setPeers([]*models.Peer{other})
		reg.Invalidate()
		takeThis(502)
		id := iwID(g)
		if line := aoExpect(t, c, 502, "CHECK %s", id); !strings.Contains(line, id) {
			t.Errorf("pure=%t the stream is out of step: CHECK %s got %q", pure, id, line)
		}
		aoExpect(t, c, 502, "MODE STREAM")
		aoExpect(t, c, 502, "IHAVE %s", iwID(g))
		if n := len(proc.processedArticles()); n != 1 {
			t.Errorf("pure=%t %d articles taken, want only the one sent before the changes", pure, n)
		}
	}
}

// TestRROpenPeerConnectionHosts: a connection admitted by its address stops feeding when the
// peer's hosts no longer hold it or the peer now needs a login, not when hosts are added.
func TestRROpenPeerConnectionHosts(t *testing.T) {
	for name, tc := range map[string]struct {
		hosts, login string
		want         int
	}{
		"host added":   {"127.0.0.1, 192.0.2.7", "", 238},
		"host removed": {"192.0.2.7", "", 502},
		"no hosts":     {"", "", 502},
		"login needed": {"127.0.0.1", "feeder", 480},
	} {
		g := hGroup(t, "rr12.hosts", 0, nil)
		row := *hPeerSpec("127.0.0.1", "*")
		store := &peerTestStore{peers: []*models.Peer{&row}}
		reg := NewPeerRegistry(store)
		hs := newTestServer(t, hServerOpts{Proc: iwPass(), Peers: reg, Hostname: peerFeedHost})
		c := hs.dial(t)
		aoExpect(t, c, 238, "CHECK %s", iwID(g))
		changed := row
		changed.Hosts, changed.InUsername = tc.hosts, tc.login
		store.setPeers([]*models.Peer{&changed})
		reg.Invalidate()
		if code, line := c.Cmd("CHECK %s", iwID(g)); code != tc.want {
			t.Errorf("%s: CHECK: %q, want %d", name, line, tc.want)
		}
	}
}

// TestRRPeerReplacedThenLogin: a peer that was replaced by a new row with the same login may
// feed at once after its login, although the peer list was read before the change.
func TestRRPeerReplacedThenLogin(t *testing.T) {
	g := hGroup(t, "rr12.replaced", 0, nil)
	row := *hPeerSpec("127.0.0.1", "*")
	row.InUsername = "rr12feeder"
	store := &peerTestStore{peers: []*models.Peer{&row}, logins: map[string]string{row.InUsername: "rr12secret"}}
	reg := NewPeerRegistry(store)
	hs := newTestServer(t, hServerOpts{Proc: iwPass(), Peers: reg, Hostname: peerFeedHost})
	reg.Enabled() // the list is cached with the old row
	replaced := row
	replaced.ID = row.ID + 100
	store.setPeers([]*models.Peer{&replaced})
	c := hs.dial(t)
	aoExpect(t, c, 381, "AUTHINFO USER %s", row.InUsername)
	aoExpect(t, c, 281, "AUTHINFO PASS rr12secret")
	aoExpect(t, c, 238, "CHECK %s", iwID(g))
}

// TestRROpenUserSession: POST on an open session after the admin changed the account.
func TestRROpenUserSession(t *testing.T) {
	db := hTestDB(t)
	g := hGroup(t, "rr12.user", 0, nil)
	hs := newTestServer(t, hServerOpts{Proc: iwPass(), Hostname: peerFeedHost})
	for name, change := range map[string]func(id int) error{
		"posting removed": func(id int) error { return db.UpdateNNTPUserPermissions(id, 10, false) },
		"deactivated":     db.DeactivateNNTPUser,
		"deleted":         db.DeleteNNTPUser,
		"web account disabled": func(id int) error {
			web := hGroupName("rr12web")
			if err := db.InsertUser(&models.User{Username: web, Email: web, PasswordHash: "x", DisplayName: web, Disabled: 1}); err != nil {
				return err
			}
			u, err := db.GetUserByUsername(web)
			if err != nil {
				return err
			}
			return db.UpdateNNTPUserWebUserID(id, u.ID)
		},
	} {
		t.Run(name, func(t *testing.T) {
			user, pass, id := authNewUser(t, true, true, 10, "")
			c := hs.dial(t)
			authMustLogin(t, c, user, pass)
			code, line, _ := c.Post(iwWire(iwHead(iwID(g), g, "before"), []string{"body"}))
			if err := client.ExpectCode(code, line, 240); err != nil {
				t.Fatalf("POST before the change: %v", err)
			}
			if err := change(id); err != nil {
				t.Fatalf("change the account: %v", err)
			}
			aoExpect(t, c, 440, "POST")
		})
	}
}
