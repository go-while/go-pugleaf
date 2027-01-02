package web

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
)

func TestV5AdminSettings(t *testing.T) {
	db := w0DB(t)
	prev, err := db.HistoryRemote()
	if err != nil {
		t.Fatal(err)
	}
	defer db.SetHistoryRemote(prev.Address, prev.Password)
	_, cookie := w0NewUser(t, true)
	const addr = "http://127.0.0.1:49119"
	const pass = "test-password-hidden"
	save := func(u, p string) {
		rec := w0Do(t, w0Req{Method: "POST", Path: "/admin/settings", Form: url.Values{"setting": {"history_server"}, "history_server": {u}, "history_password": {p}}, Cookies: []*http.Cookie{cookie}})
		if rec.Code != 303 {
			t.Fatal(rec.Code)
		}
	}
	save(addr, pass)
	save("invalid", pass)
	save("https://another.invalid", "")
	got, err := db.HistoryRemote()
	if err != nil || got.Address != addr || got.Password != pass {
		t.Fatal("settings changed on invalid update", err)
	}
	rec := w0Do(t, w0Req{Method: "GET", Path: "/admin?tab=settings", Cookies: []*http.Cookie{cookie}})
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), addr) || strings.Contains(rec.Body.String(), pass) {
		t.Fatalf("history status or password handling, HTTP %d", rec.Code)
	}
	save("", "")
	if got, err = db.HistoryRemote(); err != nil || got.Address != "" || got.Password != "" {
		t.Fatal("did not clear remote settings", err)
	}
}
