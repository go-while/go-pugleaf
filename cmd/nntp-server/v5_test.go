package main

import (
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/go-while/go-pugleaf/internal/config"
	"github.com/go-while/go-pugleaf/internal/history"
	"github.com/go-while/go-pugleaf/internal/history/historytest"
	"github.com/go-while/go-pugleaf/internal/nntp"
	"github.com/go-while/go-pugleaf/internal/processor"
)

func TestV5OfflineNNTP(t *testing.T) {
	e2eNeedDB(t)
	group := e2eGroup(t, "offline")
	own := e2eMsgID("own")
	num := e2eArticleSQL(t, group, own, "stored", "body")
	offline := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(503) }))
	defer offline.Close()
	h := historytest.Client(t, history.RemoteConfig{Address: offline.URL, Password: "test", Fast: true})
	proc := &processor.Processor{DB: e2eDB, History: h, MsgIdCache: history.NewMsgIdItemCache()}
	cfg := &config.ServerConfig{Hostname: e2eHostname}
	cfg.NNTP.MaxConns = 10
	cfg.NNTP.MaxArtSize = e2eMaxArtSize
	var wg sync.WaitGroup
	srv, err := nntp.NewNNTPServer(e2eDB, cfg, &wg, NewProcessorAdapter(proc))
	if err != nil {
		t.Fatal(err)
	}
	srv.ArticleCmdDelay, srv.GroupCmdDelay, srv.ErrorDelay = 0, 0, 0
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	if err = srv.Serve(l, false); err != nil {
		t.Fatal(err)
	}
	defer func() { srv.Stop(); wg.Wait() }()
	raw, err := e2eDialAddr(l.Addr().String(), testWait)
	if err != nil {
		t.Fatal(err)
	}
	c := raw.WithTB(t)
	defer c.Close()
	u, p := e2eUser(t, true)
	e2eAuth(t, c, u, p)
	for _, cmd := range []struct {
		name string
		want int
	}{{"CHECK", 431}, {"IHAVE", 436}, {"ARTICLE", 403}} {
		if code, line := c.Cmd("%s %s", cmd.name, e2eMsgID("away")); code != cmd.want {
			t.Fatalf("%s: %s", cmd.name, line)
		}
	}
	if code, line := c.Cmd("GROUP %s", group); code != 211 {
		t.Fatal(line)
	}
	if code, line := c.Cmd("ARTICLE %d", num); code != 220 {
		t.Fatal(line)
	}
	c.ReadDotLines()
	id := e2eMsgID("offline")
	if err := c.Send("TAKETHIS " + id + "\r\n" + e2eWire(e2eHead(id, group, "offline", e2eNow()), []string{"body"})); err != nil {
		t.Fatal(err)
	}
	if code, line, err := c.ReadStatus(); err != nil || code != 400 {
		t.Fatal(code, line, err)
	}
	if _, _, err := c.ReadStatus(); err == nil {
		t.Fatal("TAKETHIS did not close")
	}
}
