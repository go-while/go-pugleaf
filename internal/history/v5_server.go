package history

import (
	"bufio"
	"crypto/subtle"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

const maxRecords = 65536
const recordBytes = 24
const complete = "X-History-Complete"

var le = binary.LittleEndian

// Check the socket peer, ignoring forwarded headers and DNS names.
func privatePeer(peer string) bool {
	p, err := netip.ParseAddrPort(peer)
	if err != nil {
		return false
	}
	a := p.Addr().Unmap()
	return a.IsPrivate() || a.IsLoopback() || netip.MustParsePrefix("100.64.0.0/10").Contains(a)
}

type IndexInfo struct {
	ID, Version string
	Salt        []byte
	Entries     int64
	Load        float64
	Masks       [V3NumFiles]int64
}
type writeReply struct {
	Received int
	Failed   int
	Reason   string
}

func (o v4Op) encode(b []byte) {
	le.PutUint32(b, uint32(o.kind))
	le.PutUint32(b[4:], o.value)
	le.PutUint64(b[8:], uint64(o.k))
	le.PutUint64(b[16:], uint64(o.num))
}

func decodeOp(b []byte) (v4Op, error) {
	kind, num := le.Uint32(b), le.Uint64(b[16:])
	o := v4Op{kind: uint8(kind), value: le.Uint32(b[4:]), k: int64(le.Uint64(b[8:])), num: uint32(num)}
	if kind < 1 || kind > 3 || num > 1<<32-1 || o.value > V4MaxGroupID || (o.kind != opReject && o.value == 0) || (o.kind == opReject && num != 0) {
		return o, errors.New("invalid history record")
	}
	return o, nil
}

// HistoryServer holds the index exclusively until all HTTP handlers have stopped.
type HistoryServer struct {
	h                     *History
	id, version, password string
	writer                chan struct{}
	days                  atomic.Int64
}

func OpenHistoryServer(dir, password, version string) (*HistoryServer, error) {
	if strings.TrimSpace(password) == "" {
		return nil, errors.New("history password required")
	}
	unlock, err := lockV3InitNoWait(filepath.Join(dir, V3InitLockFile), true)
	if err != nil {
		return nil, err
	}
	x, err := v4OpenForBuild(dir)
	if err != nil {
		unlock()
		return nil, err
	}
	x.unlockDir = unlock
	cfg := DefaultConfig()
	cfg.HistoryDir = dir
	h := &History{config: cfg, enabled: true, v4: x, closeChan: make(chan struct{}), pruneDone: make(chan struct{})}
	s := &HistoryServer{h: h, id: fmt.Sprintf("%016x", v4SaltID(x.salt)), version: version, password: password, writer: make(chan struct{}, 1)}
	h.SetRejectDaysFunc(func() int { return int(s.days.Load()) })
	go h.pruneWorker()
	return s, nil
}

func (s *HistoryServer) Close() error { return s.h.Close() }

func (s *HistoryServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	controller := http.NewResponseController(w)
	controller.SetWriteDeadline(time.Now().Add(30 * time.Second))
	if r.TLS == nil && !privatePeer(r.RemoteAddr) {
		http.Error(w, "TLS required", 403)
		return
	}
	if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+s.password)) != 1 {
		http.Error(w, "unauthorized", 401)
		return
	}
	rd := &V4Reader{s.h.v4}
	if v := r.Header.Get("X-History-Reject-Days"); v != "" {
		days, err := strconv.ParseUint(v, 10, 31)
		if err != nil {
			http.Error(w, "invalid retention", 400)
			return
		}
		s.days.Store(int64(days))
	}
	if r.Method == "GET" && r.URL.Path == "/v5/info" {
		load, err := rd.x.load()
		if err != nil {
			http.Error(w, "cannot read history", 500)
			return
		}
		info := IndexInfo{ID: s.id, Version: s.version, Salt: rd.x.salt[:], Load: load}
		for f, t := range rd.x.tables {
			info.Masks[f] = rd.KeyMask(f)
			info.Entries += int64(t.buckets()) * int64(V4Slots(rd.x.bsize))
		}
		info.Entries = int64(float64(info.Entries) * load)
		json.NewEncoder(w).Encode(info)
		return
	}
	path, ok := strings.CutPrefix(r.URL.Path, "/v5/"+s.id+"/")
	if !ok {
		http.Error(w, "history index changed", 409)
		return
	}
	if r.Method == "GET" && strings.HasPrefix(path, "entries/") {
		f, err := strconv.Atoi(strings.TrimPrefix(path, "entries/"))
		if err != nil || f < 0 || f >= V3NumFiles {
			http.Error(w, "bad file", 400)
			return
		}
		w.Header().Set("Trailer", complete)
		w.WriteHeader(200)
		bw := bufio.NewWriterSize(w, 64<<10)
		var rec [recordBytes]byte
		err = rd.walk(f, func(o v4Op) error {
			if bw.Available() < recordBytes {
				controller.SetWriteDeadline(time.Now().Add(30 * time.Second))
			}
			o.encode(rec[:])
			if _, err := bw.Write(rec[:]); err != nil {
				return err
			}
			return r.Context().Err()
		})
		if err == nil && bw.Flush() == nil {
			w.Header().Set(complete, "1")
		}
		return
	}
	if r.Method != "POST" || path != "write" && path != "lookup" {
		http.NotFound(w, r)
		return
	}
	size := 8
	if path == "write" {
		size = recordBytes
	}
	b, err := io.ReadAll(http.MaxBytesReader(w, r.Body, int64(size*maxRecords)))
	if err != nil || len(b) == 0 || len(b)%size != 0 {
		http.Error(w, "invalid or oversized history request", 400)
		return
	}
	if path == "lookup" {
		s.lookup(w, r, b)
		return
	}
	s.write(w, r, b)
}

func (s *HistoryServer) lookup(w http.ResponseWriter, r *http.Request, b []byte) {
	bw := bufio.NewWriterSize(w, 64<<10)
	var buf [12]byte
	w.Header().Set("Trailer", complete)
	w.WriteHeader(http.StatusOK)
	for len(b) > 0 {
		if r.Context().Err() != nil {
			return
		}
		locs, found, err := s.h.v4.lookupLocs(int64(le.Uint64(b)))
		if err != nil || len(locs) >= 65535 {
			// Avoid appending error text after a partially streamed reply.
			w.Header().Set(complete, "0")
			return
		}
		n := uint16(len(locs))
		if !found {
			n = 65535
		}
		le.PutUint16(buf[:], n)
		if _, err = bw.Write(buf[:2]); err != nil {
			return
		}
		for _, l := range locs {
			le.PutUint32(buf[:], uint32(l.GroupID))
			le.PutUint64(buf[4:], uint64(l.ArticleNum))
			if _, err = bw.Write(buf[:]); err != nil {
				return
			}
		}
		b = b[8:]
	}
	if bw.Flush() == nil {
		w.Header().Set(complete, "1")
	}
}

func (s *HistoryServer) write(w http.ResponseWriter, r *http.Request, b []byte) {
	ops := make([]v4Op, len(b)/recordBytes)
	for i := range ops {
		o, err := decodeOp(b[i*recordBytes:])
		if err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		if o.kind == opReject {
			o.value = uint32(unixDay(time.Now()))
		}
		ops[i] = o
	}
	select {
	case s.writer <- struct{}{}:
		defer func() { <-s.writer }()
	case <-r.Context().Done():
		return
	}
	if r.Context().Err() != nil {
		return
	}
	n, err := s.h.v4.write(ops)
	reply := writeReply{Received: len(ops), Failed: n}
	if err != nil {
		reply.Reason = err.Error()
	}
	json.NewEncoder(w).Encode(reply)
}
