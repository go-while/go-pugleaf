package database

import (
	"database/sql"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/go-while/go-pugleaf/internal/config"
	"github.com/go-while/go-pugleaf/internal/models"
)

// TestPeersCRUD: insert fills defaults, update keeps the passwords, the in-password is a bcrypt
// hash checked by AuthenticatePeer, a disabled peer cannot log in, delete removes the row.
func TestPeersCRUD(t *testing.T) {
	db := w0DB(t)
	name := w0Name("peer")
	p := &models.Peer{Name: name, PathToken: "news.example.org", Hosts: " 127.0.0.1, 10.0.0.0/8 news.example.org ",
		InUsername: name + "-login", OutPassword: "out-secret", Enabled: true}
	id, err := db.InsertPeer(p, "in-secret")
	if err != nil {
		t.Fatal(err)
	}
	got, err := db.GetPeerByID(id)
	if err != nil {
		t.Fatal(err)
	}
	if got.Hosts != "127.0.0.1,10.0.0.0/8,news.example.org" || got.InPatterns != "*" || got.OutPatterns != "*,!control*,!junk" ||
		got.OutPort != 119 || got.MaxConns != 4 || got.OutPassword != "out-secret" || got.InPasswordHash == "in-secret" || got.InPasswordHash == "" {
		t.Fatalf("stored peer = %+v", got)
	}
	if _, err := db.AuthenticatePeer(name+"-login", "in-secret"); err != nil {
		t.Fatalf("right password: %v", err)
	}
	for _, c := range [][2]string{{name + "-login", "wrong"}, {"nobody-" + name, "in-secret"}, {"", ""}} {
		if _, err := db.AuthenticatePeer(c[0], c[1]); !errors.Is(err, ErrPeerAuth) {
			t.Errorf("AuthenticatePeer(%q, %q) = %v, want ErrPeerAuth", c[0], c[1], err)
		}
	}

	got.Notes = "edited"
	got.Enabled = false
	if err := db.UpdatePeer(got); err != nil {
		t.Fatal(err)
	}
	again, err := db.GetPeerByName(name)
	if err != nil {
		t.Fatal(err)
	}
	if again.Notes != "edited" || again.Enabled || again.InPasswordHash != got.InPasswordHash || again.OutPassword != "out-secret" {
		t.Fatalf("after update = %+v", again)
	}
	if _, err := db.AuthenticatePeer(name+"-login", "in-secret"); !errors.Is(err, ErrPeerAuth) {
		t.Errorf("disabled peer login = %v, want ErrPeerAuth", err)
	}
	if err := db.SetPeerInPassword(id, ""); err != nil {
		t.Fatal(err)
	}
	if err := db.SetPeerOutPassword(id, "new-out"); err != nil {
		t.Fatal(err)
	}
	if err := db.DeletePeer(id); err != nil {
		t.Fatal(err)
	}
	if _, err := db.GetPeerByID(id); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("after delete: %v, want sql.ErrNoRows", err)
	}
	if err := db.DeletePeer(id); err == nil {
		t.Error("second delete: want an error")
	}
}

func TestPeersValidate(t *testing.T) {
	for _, p := range []models.Peer{
		{Name: "", PathToken: "a"},
		{Name: "x", PathToken: ""},
		{Name: "x", PathToken: "a!b"},
		{Name: "x", PathToken: "a b"},
		{Name: "x", PathToken: "a", Hosts: "bad_host!"},
		{Name: "x", PathToken: "a", Hosts: "h", OutPort: 70000},
		{Name: "x", PathToken: "a", Hosts: "h", MaxConns: 65},
		{Name: "x", PathToken: "a", Hosts: "h", MaxConnsIn: 65},
		{Name: "x", PathToken: "a", Hosts: "h", MaxConnsIn: -1},
		{Name: "x", PathToken: "a", Hosts: "h", OutEnabled: true},
		{Name: "x", PathToken: "a", Hosts: "h", InMaxSize: 512},
		{Name: "x", PathToken: "a", Hosts: "h", InMaxSize: MaxPeerInMaxSize + 1},
		{Name: "x", PathToken: "a", Hosts: "h", InMaxSize: -1},
		{Name: "x", PathToken: "a"},
		{Name: "x", PathToken: "a", Hosts: "h", OutExcludes: "b!c"},
		{Name: "x", PathToken: "a", Hosts: "h", OutExcludes: "b c"},
	} {
		if err := ValidatePeer(&p); err == nil {
			t.Errorf("ValidatePeer(%+v) = nil, want an error", p)
		}
	}
	ok := models.Peer{Name: "x", PathToken: "a", Hosts: "::1,fe80::/10,host-1.example.org.", OutEnabled: true, OutHost: "b"}
	if err := ValidatePeer(&ok); err != nil {
		t.Errorf("ValidatePeer(ok) = %v", err)
	}
	loginOnly := models.Peer{Name: "x", PathToken: "a", InUsername: "feeder"}
	if err := ValidatePeer(&loginOnly); err != nil {
		t.Errorf("ValidatePeer(login only) = %v", err)
	}
	if _, err := w0DB(t).InsertPeer(&models.Peer{Name: w0Name("pw"), PathToken: "a", Hosts: "127.0.0.1"}, "secret-password"); err == nil {
		t.Error("InsertPeer with a password and no login: want an error")
	}
}

// TestPeersHeaderCheck: the header_check column (migration 0037, plan e2e-gap-tests D1/D4):
// the default is "relay", "strict" round-trips through insert and update, the value is
// normalized (case, white space) and anything else is refused.
func TestPeersHeaderCheck(t *testing.T) {
	db := w0DB(t)
	name := w0Name("peerhc")
	p := &models.Peer{Name: name, PathToken: "hc.example.org", Hosts: "127.0.0.2", Enabled: true}
	id, err := db.InsertPeer(p, "")
	if err != nil {
		t.Fatal(err)
	}
	got, err := db.GetPeerByID(id)
	if err != nil {
		t.Fatal(err)
	}
	if got.HeaderCheck != PeerHeaderCheckRelay {
		t.Errorf("stored header_check = %q, want %q (the column default)", got.HeaderCheck, PeerHeaderCheckRelay)
	}
	got.HeaderCheck = " STRICT "
	if err := db.UpdatePeer(got); err != nil {
		t.Fatal(err)
	}
	again, err := db.GetPeerByID(id)
	if err != nil {
		t.Fatal(err)
	}
	if again.HeaderCheck != PeerHeaderCheckStrict {
		t.Errorf("header_check after the update = %q, want %q", again.HeaderCheck, PeerHeaderCheckStrict)
	}
	// an unknown value never reaches the table
	again.HeaderCheck = "lax"
	if err := db.UpdatePeer(again); err == nil {
		t.Error("UpdatePeer with header_check \"lax\": want an error")
	}
	stillStrict, err := db.GetPeerByID(id)
	if err != nil {
		t.Fatal(err)
	}
	if stillStrict.HeaderCheck != PeerHeaderCheckStrict {
		t.Errorf("header_check after the refused update = %q, want %q", stillStrict.HeaderCheck, PeerHeaderCheckStrict)
	}
	insert := &models.Peer{Name: w0Name("peerhc2"), PathToken: "hc2.example.org", Hosts: "127.0.0.3", HeaderCheck: "nonsense"}
	if _, err := db.InsertPeer(insert, ""); err == nil {
		t.Error("InsertPeer with an unknown header_check: want an error")
	}
	if err := db.DeletePeer(id); err != nil {
		t.Fatal(err)
	}
}

// TestPeersStandbyFor: standby_for (migration 0043, plan peer-fallback-feed) round-trips, and
// only 0 or another existing peer is accepted, never the peer itself.
func TestPeersStandbyFor(t *testing.T) {
	db := w0DB(t)
	primary := &models.Peer{Name: w0Name("sbprim"), PathToken: "sbp.example.org", Hosts: "127.0.0.4"}
	pid, err := db.InsertPeer(primary, "")
	if err != nil {
		t.Fatal(err)
	}
	standby := &models.Peer{Name: w0Name("sbstand"), PathToken: "sbs.example.org", Hosts: "127.0.0.5", StandbyFor: pid}
	sid, err := db.InsertPeer(standby, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.DeletePeer(sid); _ = db.DeletePeer(pid) })
	got, err := db.GetPeerByID(sid)
	if err != nil {
		t.Fatal(err)
	}
	if got.StandbyFor != pid {
		t.Fatalf("stored standby_for = %d, want %d", got.StandbyFor, pid)
	}
	for _, bad := range []int64{sid, -1, pid + sid + 1000000} {
		got.StandbyFor = bad
		if err := db.UpdatePeer(got); err == nil {
			t.Errorf("UpdatePeer with standby_for %d: want an error", bad)
		}
	}
	if _, err := db.InsertPeer(&models.Peer{Name: w0Name("sbbad"), PathToken: "x", Hosts: "127.0.0.6", StandbyFor: pid + sid + 1000000}, ""); err == nil {
		t.Error("InsertPeer with a standby_for that names no peer: want an error")
	}
	got.StandbyFor = 0
	if err := db.UpdatePeer(got); err != nil {
		t.Fatalf("UpdatePeer with standby_for 0: %v", err)
	}
	if again, err := db.GetPeerByID(sid); err != nil || again.StandbyFor != 0 {
		t.Fatalf("after clearing: standby_for = %v (%v), want 0", again, err)
	}
}

// TestPeersDateLimits: the two peer Date limits (migration 0037) default to 240 h (INN's
// artcutoff default of 10 days) and 24 h,
// follow the config value and read 0 as "limit off"; invalid and out-of-range values read as
// the default.
func TestPeersDateLimits(t *testing.T) {
	db := w0DB(t)
	for _, c := range []struct {
		key  string
		def  time.Duration
		read func() time.Duration
	}{
		{config.CFG_KEY_PEERDATEMAXAGE, 240 * time.Hour, db.PeerDateMaxAge},
		{config.CFG_KEY_PEERDATEMAXFUTURE, 24 * time.Hour, db.PeerDateMaxFuture},
	} {
		old, err := db.GetConfigValue(c.key)
		if err != nil {
			t.Fatal(err)
		}
		if want := fmt.Sprintf("%d", int(c.def/time.Hour)); old != want {
			t.Errorf("seeded %s = %q, want %q (migration 0037)", c.key, old, want)
		}
		t.Cleanup(func() { _ = db.SetConfigValue(c.key, old) })
		for _, tc := range []struct {
			v    string
			want time.Duration
		}{
			{"0", 0},
			{" 48 ", 48 * time.Hour},
			{"-1", c.def},
			{"x", c.def},
			{"", c.def},
			{fmt.Sprintf("%d", config.PeerDateHoursLimit), time.Duration(config.PeerDateHoursLimit) * time.Hour},
			{fmt.Sprintf("%d", config.PeerDateHoursLimit+1), c.def},
		} {
			if err := db.SetConfigValue(c.key, tc.v); err != nil {
				t.Fatal(err)
			}
			if got := c.read(); got != tc.want {
				t.Errorf("%s = %q: read %v, want %v", c.key, tc.v, got, tc.want)
			}
		}
	}
	// a nil database reads the defaults (tests without a main DB)
	var none *Database
	if got := none.PeerDateMaxAge(); got != 240*time.Hour {
		t.Errorf("(*Database)(nil).PeerDateMaxAge() = %v, want 240h", got)
	}
	if got := none.PeerDateMaxFuture(); got != 24*time.Hour {
		t.Errorf("(*Database)(nil).PeerDateMaxFuture() = %v, want 24h", got)
	}
}

func TestPeersHistoryRejectDays(t *testing.T) {
	db := w0DB(t)
	old, err := db.GetConfigValue(config.CFG_KEY_HISTORY_REJECT_DAYS)
	if err != nil {
		t.Fatal(err)
	}
	if old != "30" {
		t.Errorf("seeded %s = %q, want 30 (migration 0034)", config.CFG_KEY_HISTORY_REJECT_DAYS, old)
	}
	t.Cleanup(func() { _ = db.SetConfigValue(config.CFG_KEY_HISTORY_REJECT_DAYS, old) })
	for _, c := range []struct {
		v    string
		want int
	}{{"0", 0}, {" 7 ", 7}, {"-1", 30}, {"x", 30}, {"", 30}} {
		if err := db.SetConfigValue(config.CFG_KEY_HISTORY_REJECT_DAYS, c.v); err != nil {
			t.Fatal(err)
		}
		if got := db.HistoryRejectDays(); got != c.want {
			t.Errorf("HistoryRejectDays with %q = %d, want %d", c.v, got, c.want)
		}
	}
}

// TestPeersInMaxSize: in_max_size is stored, read back and updated (0 = the server limit).
func TestPeersInMaxSize(t *testing.T) {
	db := w0DB(t)
	p := &models.Peer{Name: w0Name("max"), PathToken: "a", Hosts: "127.0.0.1", InMaxSize: 262144}
	id, err := db.InsertPeer(p, "")
	if err != nil {
		t.Fatalf("InsertPeer: %v", err)
	}
	got, err := db.GetPeerByID(id)
	if err != nil || got.InMaxSize != 262144 {
		t.Fatalf("GetPeerByID: InMaxSize=%v err=%v, want 262144", got, err)
	}
	got.InMaxSize = 0
	if err := db.UpdatePeer(got); err != nil {
		t.Fatalf("UpdatePeer: %v", err)
	}
	if again, err := db.GetPeerByID(id); err != nil || again.InMaxSize != 0 {
		t.Fatalf("after the update: %+v err=%v, want InMaxSize 0", again, err)
	}
}

// TestPeersMaxConnsIn: max_conns_in (migration 0042) is stored, read back and updated
// (0 = unlimited), and a row written without it gets the column default.
func TestPeersMaxConnsIn(t *testing.T) {
	db := w0DB(t)
	p := &models.Peer{Name: w0Name("maxin"), PathToken: "a", Hosts: "127.0.0.1", MaxConnsIn: 64}
	id, err := db.InsertPeer(p, "")
	if err != nil {
		t.Fatalf("InsertPeer: %v", err)
	}
	got, err := db.GetPeerByID(id)
	if err != nil || got.MaxConnsIn != 64 {
		t.Fatalf("GetPeerByID: %+v err=%v, want MaxConnsIn 64", got, err)
	}
	got.MaxConnsIn = 0
	if err := db.UpdatePeer(got); err != nil {
		t.Fatalf("UpdatePeer: %v", err)
	}
	if again, err := db.GetPeerByID(id); err != nil || again.MaxConnsIn != 0 {
		t.Fatalf("after the update: %+v err=%v, want MaxConnsIn 0", again, err)
	}

	name := w0Name("maxindef")
	if _, err := RetryableExec(db.mainDB, `INSERT INTO peers (name, path_token, hosts) VALUES (?, 'a', '127.0.0.1')`, name); err != nil {
		t.Fatalf("raw insert: %v", err)
	}
	if def, err := db.GetPeerByName(name); err != nil || def.MaxConnsIn != DefaultPeerMaxConnsIn {
		t.Fatalf("row without max_conns_in: %+v err=%v, want MaxConnsIn %d", def, err, DefaultPeerMaxConnsIn)
	}
}

// TestArticleSizeLimit: the admin setting "Article Size Limit" is read with its bounds;
// for nntp-server it counts only above 256 KiB.
func TestArticleSizeLimit(t *testing.T) {
	db := w0DB(t)
	old, _ := db.GetConfigValue(config.CFG_KEY_WEBPOSTSIZE)
	t.Cleanup(func() { _ = db.SetConfigValue(config.CFG_KEY_WEBPOSTSIZE, old) })
	for _, tc := range []struct {
		v    string
		want int64
		ok   bool
	}{{"262144", 262144, true}, {"32768", 262144, true}, {"1048576", 1048576, true}, {"999", 0, false}, {"x", 0, false}, {"", 0, false}, {"16777217", 0, false}} {
		if err := db.SetConfigValue(config.CFG_KEY_WEBPOSTSIZE, tc.v); err != nil {
			t.Fatalf("SetConfigValue: %v", err)
		}
		if n, ok := db.ArticleSizeLimit(); n != tc.want || ok != tc.ok {
			t.Errorf("ArticleSizeLimit with %q = %d, %v; want %d, %v", tc.v, n, ok, tc.want, tc.ok)
		}
	}
}

// TestPeersOutExcludes: out_excludes (migration 0044) is normalized to a comma list and
// round-trips through insert and update.
func TestPeersOutExcludes(t *testing.T) {
	db := w0DB(t)
	p := &models.Peer{Name: w0Name("peerex"), PathToken: "ex.example.org", Hosts: "127.0.0.3", OutExcludes: " cl.example , b.example,"}
	id, err := db.InsertPeer(p, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.DeletePeer(id) })
	got, err := db.GetPeerByID(id)
	if err != nil {
		t.Fatal(err)
	}
	if got.OutExcludes != "cl.example,b.example" {
		t.Errorf("stored out_excludes = %q", got.OutExcludes)
	}
	got.OutExcludes = ""
	if err := db.UpdatePeer(got); err != nil {
		t.Fatal(err)
	}
	if again, err := db.GetPeerByID(id); err != nil || again.OutExcludes != "" {
		t.Errorf("after clearing: %q, %v", again.OutExcludes, err)
	}
}

// TestPathClusterSetting: the PathCluster config key reads trimmed; empty, missing or not one
// Path element reads as off.
func TestPathClusterSetting(t *testing.T) {
	db := w0DB(t)
	old, err := db.GetConfigValue(config.CFG_KEY_PATHCLUSTER)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.SetConfigValue(config.CFG_KEY_PATHCLUSTER, old); err != nil {
			t.Errorf("restoring %s: %v", config.CFG_KEY_PATHCLUSTER, err)
		}
	})
	for v, want := range map[string]string{"cl.example": "cl.example", " cl.example ": "cl.example", "": "", "a!b": "", "a b": ""} {
		if err := db.SetConfigValue(config.CFG_KEY_PATHCLUSTER, v); err != nil {
			t.Fatal(err)
		}
		if got := db.PathCluster(); got != want {
			t.Errorf("PathCluster with %q = %q, want %q", v, got, want)
		}
	}
	if got := (*Database)(nil).PathCluster(); got != "" {
		t.Errorf("nil database: %q", got)
	}
}

// TestValidHost: an IP address or a host name, nothing else.
func TestValidHost(t *testing.T) {
	for h, want := range map[string]bool{"news.example.org": true, "localhost": true, "192.0.2.1": true, "2001:db8::1": true, "abc.onion": true,
		"": false, "..": false, "../x": false, `a\b`: false, "192.0.2.0/24": false, "nntp://news.example.org": false, "news.example.org:119": false, "[::1]": false, "a b": false} {
		if got := ValidHost(h); got != want {
			t.Errorf("ValidHost(%q) = %t, want %t", h, got, want)
		}
	}
}
