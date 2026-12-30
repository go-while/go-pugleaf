package history

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// RemoteConfig is empty for an installation with local history.
type RemoteConfig struct {
	Address    string
	Password   string `json:"-" yaml:"-"`
	Fast       bool   // interactive services never wait for reconnection on a lookup
	RejectDays int
	Stop       <-chan struct{}
}

type remoteIndex struct {
	cfg       RemoteConfig
	client    *http.Client
	ctx       context.Context
	cancel    context.CancelFunc
	retryEnd  atomic.Pointer[time.Time]
	info      atomic.Pointer[IndexInfo]
	nextProbe atomic.Int64
	lastLog   atomic.Int64
	pending   *atomic.Int64
}

var errPublic = errors.New("public history address requires HTTPS")
var errProtocol = errors.New("invalid history response")

func (cfg RemoteConfig) Validate() error {
	if cfg.Address == "" {
		return nil
	}
	u, err := url.Parse(cfg.Address)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" ||
		u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") ||
		strings.TrimSpace(cfg.Password) == "" || strings.ContainsAny(cfg.Password, "\r\n") {
		return errors.New("history needs an http(s)://host:port address and password")
	}
	return nil
}

func newRemote(cfg RemoteConfig, pending *atomic.Int64) (*remoteIndex, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	u, _ := url.Parse(cfg.Address)
	cfg.Address = u.Scheme + "://" + u.Host
	tr := &http.Transport{ResponseHeaderTimeout: 10 * time.Second, IdleConnTimeout: 90 * time.Second, MaxIdleConnsPerHost: 16, DisableCompression: true}
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		c, err := (&net.Dialer{Timeout: 10 * time.Second}).DialContext(ctx, network, addr)
		if err == nil && u.Scheme == "http" && !privatePeer(c.RemoteAddr().String()) {
			c.Close()
			return nil, errPublic
		}
		return c, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &remoteIndex{cfg: cfg, ctx: ctx, cancel: cancel, pending: pending, client: &http.Client{Transport: tr, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}, nil
}

// BeginShutdown bounds retries during an outage. Group batches can still
// produce new work long after this point, even on a normal shutdown.
func (h *History) BeginShutdown() {
	if h.IsRemote() {
		end := time.Now().Add(time.Minute)
		h.remote.retryEnd.CompareAndSwap(nil, &end)
	}
}

func (h *History) IsRemote() bool { return h != nil && h.remote != nil }

func (h *History) RemoteState() string {
	if !h.Enabled() {
		return "disabled"
	}
	if !h.IsRemote() {
		return "local"
	}
	if h.remote.lastLog.Load() != 0 {
		return "unavailable"
	}
	if i := h.remote.info.Load(); i != nil {
		return "last request succeeded on " + i.ID
	}
	return "waiting for first request"
}

func (c *remoteIndex) call(ctx context.Context, path string, b []byte, wait bool, read func(io.Reader) error) error {
	if !wait && c.retryEnd.Load() == nil && c.nextProbe.Load() > time.Now().UnixNano() {
		return errors.New("history unavailable")
	}
	const attemptLimit = 10 * time.Second
	limit := attemptLimit
	for delay := time.Second; ; delay = min(delay*2, 15*time.Second) {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		err, again := c.attempt(ctx, path, b, read, limit)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err == nil {
			if prev := c.retryEnd.Load(); prev != nil {
				end := time.Now().Add(time.Minute)
				c.retryEnd.CompareAndSwap(prev, &end)
			}
			if c.lastLog.Swap(0) != 0 {
				log.Print("[HISTORY] connection restored")
			}
			c.nextProbe.Store(0)
			return nil
		}
		now := time.Now()
		if prev := c.lastLog.Load(); now.Unix()-prev >= 60 && c.lastLog.CompareAndSwap(prev, now.Unix()) {
			log.Printf("[HISTORY] server unavailable (%d pending): %v", c.pending.Load(), err)
		}
		c.nextProbe.Store(now.Add(2 * time.Second).UnixNano())
		if !wait || !again {
			return err
		}
		// Always give a new request its first try, even after a long idle
		// period. Limit retries and recheck for progress after the backoff.
		pause := delay
		if end := c.retryEnd.Load(); end != nil {
			pause = min(pause, time.Until(*end))
			if pause <= 0 {
				return err
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(pause):
		}
		if end := c.retryEnd.Load(); end != nil {
			limit = min(attemptLimit, time.Until(*end))
			if limit <= 0 {
				return context.Canceled
			}
		}
	}
}

func (c *remoteIndex) attempt(ctx context.Context, path string, b []byte, read func(io.Reader) error, limit time.Duration) (error, bool) {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	res, err := c.request(ctx, path, b)
	if err != nil {
		return err, !errors.Is(err, errPublic)
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return fmt.Errorf("history %s: HTTP %d", path, res.StatusCode), res.StatusCode == 503 || res.StatusCode == 502 || res.StatusCode == 504
	}
	err = read(res.Body)
	if res.Trailer.Get(complete) == "0" {
		return errors.New("history server could not read a bucket"), false
	}
	return err, !errors.Is(err, errProtocol)
}

func (c *remoteIndex) request(ctx context.Context, path string, b []byte) (*http.Response, error) {
	method := "GET"
	if b != nil {
		method = "POST"
	}
	r, err := http.NewRequestWithContext(ctx, method, c.cfg.Address+"/v5/"+path, bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	r.Header.Set("Authorization", "Bearer "+c.cfg.Password)
	if c.cfg.RejectDays >= 0 {
		r.Header.Set("X-History-Reject-Days", strconv.Itoa(c.cfg.RejectDays))
	}
	return c.client.Do(r)
}

func readJSON(r io.Reader, dst any) error {
	b, err := io.ReadAll(io.LimitReader(r, 65537))
	if err != nil {
		return err
	}
	if len(b) > 65536 || json.Unmarshal(b, dst) != nil {
		return errProtocol
	}
	return nil
}

func (c *remoteIndex) identify(ctx context.Context, wait bool) (*IndexInfo, error) {
	if i := c.info.Load(); i != nil {
		return i, nil
	}
	var info IndexInfo
	err := c.call(ctx, "info", nil, wait, func(r io.Reader) error {
		if err := readJSON(r, &info); err != nil {
			return err
		}
		capacity := int64(V3NumFiles) * (1 << V4MaxLog2Buckets) * int64(V4Slots(V4MaxBucketSize))
		if info.Entries < 0 || info.Entries > capacity || info.Load < 0 || info.Load > 1 ||
			len(info.Salt) != V3SaltSize || info.ID != fmt.Sprintf("%016x", v4SaltID([V3SaltSize]byte(info.Salt))) {
			return errProtocol
		}
		for _, mask := range info.Masks {
			if mask >= 0 || (-mask)&(-mask-1) != 0 || mask < -1<<(60-1-v4MinFPBits) {
				return errProtocol
			}
		}
		if c.info.CompareAndSwap(nil, &info) {
			if info.Load > V4WarnLoad {
				log.Printf("[HISTORY] remote index %.0f%% full. Plan an offline -v4-build", info.Load*100)
			}
		} else if c.info.Load().ID != info.ID {
			return errProtocol
		}
		return nil
	})
	return c.info.Load(), err
}

func (c *remoteIndex) lookup(ctx context.Context, keys []int64) ([][]Location, error) {
	info, err := c.identify(ctx, !c.cfg.Fast)
	if err != nil {
		return nil, err
	}
	b := make([]byte, len(keys)*8)
	for j, k := range keys {
		le.PutUint64(b[j*8:], uint64(k))
	}
	out := make([][]Location, len(keys))
	err = c.call(ctx, info.ID+"/lookup", b, !c.cfg.Fast, func(r io.Reader) error {
		br := bufio.NewReader(r)
		var rec [12]byte
		for j := range keys {
			if _, err := io.ReadFull(br, rec[:2]); err != nil {
				return err
			}
			n := le.Uint16(rec[:])
			out[j] = nil
			if n == 65535 {
				continue
			}
			if int(n) > 2*V4Slots(V4MaxBucketSize) {
				return errProtocol
			}
			locs := make([]Location, n)
			for k := range locs {
				if _, err := io.ReadFull(br, rec[:]); err != nil {
					return err
				}
				gid, num := le.Uint32(rec[:]), le.Uint64(rec[4:])
				if gid == 0 || gid > V4MaxGroupID || num >= 1<<32 {
					return errProtocol
				}
				locs[k] = Location{GroupID: int64(gid), ArticleNum: int64(num)}
			}
			out[j] = locs
		}
		if _, err := br.ReadByte(); err != io.EOF {
			return errProtocol
		}
		return nil
	})
	return out, err
}

func (h *History) remoteBatch(ctx context.Context, ids []string) (map[string][]Location, error) {
	c := h.remote
	if c.cfg.Fast {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
	}
	seen := make(map[string]bool, len(ids))
	unique := make([]string, 0, len(ids))
	for _, id := range ids {
		if id != "" && !seen[id] {
			seen[id] = true
			unique = append(unique, id)
		}
	}
	if len(unique) == 0 {
		return nil, nil
	}
	info, err := c.identify(ctx, !c.cfg.Fast)
	if err != nil {
		return nil, h.v3ReadErr("remote info", err)
	}
	out := make(map[string][]Location)
	for part := range slices.Chunk(unique, 10000) {
		keys := make([]int64, len(part))
		for i, id := range part {
			keys[i] = V3Key(info.Salt, id)
		}
		h.stats.lookups.Add(int64(len(keys)))
		locs, err := c.lookup(ctx, keys)
		if err != nil {
			return nil, h.v3ReadErr("remote lookup", err)
		}
		for j, l := range locs {
			if l != nil {
				out[part[j]] = l
			}
		}
	}
	h.stats.duplicates.Add(int64(len(out)))
	return out, nil
}

func (c *remoteIndex) write(ctx context.Context, ops []v4Op, wait bool) (int, error) {
	i, err := c.identify(ctx, wait)
	if err != nil {
		return len(ops), err
	}
	b := make([]byte, recordBytes*len(ops))
	for j, o := range ops {
		o.encode(b[j*recordBytes:])
	}
	var reply *writeReply
	err = c.call(ctx, i.ID+"/write", b, wait, func(r io.Reader) error {
		if err := readJSON(r, &reply); err != nil {
			return err
		}
		if reply == nil || reply.Received != len(ops) || reply.Failed < 0 || reply.Failed > len(ops) || (reply.Failed == 0) != (reply.Reason == "") {
			return errProtocol
		}
		return nil
	})
	if err != nil {
		return len(ops), err
	}
	if reply.Failed != 0 {
		return reply.Failed, errors.New(reply.Reason)
	}
	return 0, nil
}

type Removal struct {
	MessageID           string
	GroupID, ArticleNum int64
}

// ErrRemoteRemoval distinguishes server failures from invalid local pending rows.
var ErrRemoteRemoval = errors.New("history server removal failed")

// RemoveRemote runs once, under expire-news' group lock. Its pending table owns retries.
func (h *History) RemoveRemote(batch []Removal) error {
	c := h.remote
	ctx, cancel := context.WithTimeout(c.ctx, 10*time.Second)
	defer cancel()
	i, err := c.identify(ctx, false)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrRemoteRemoval, err)
	}
	ops := make([]v4Op, len(batch))
	for j, r := range batch {
		if r.GroupID <= 0 || r.GroupID > V4MaxGroupID || r.ArticleNum < 0 || r.ArticleNum >= 1<<32 || r.MessageID == "" {
			return errors.New("invalid removal")
		}
		ops[j] = v4Op{kind: opRemove, k: V3Key(i.Salt, r.MessageID), value: uint32(r.GroupID), num: uint32(r.ArticleNum)}
	}
	n, err := c.write(ctx, ops, false)
	h.stats.removes.Add(int64(len(batch)))
	h.stats.committed.Add(int64(len(batch) - n))
	h.stats.errors.Add(int64(n))
	if err != nil {
		return fmt.Errorf("%w: %w", ErrRemoteRemoval, err)
	}
	return nil
}

// RemoteReader borrows an open History for maintenance. Close the History after draining removals.
type RemoteReader struct {
	c   *remoteIndex
	ctx context.Context
	IndexInfo
}

func (h *History) RemoteReader(ctx context.Context) (*RemoteReader, error) {
	if !h.IsRemote() {
		return nil, nil
	}
	i, err := h.remote.identify(ctx, !h.remote.cfg.Fast)
	if err != nil {
		return nil, err
	}
	reader := &RemoteReader{h.remote, ctx, *i}
	reader.Salt = slices.Clone(i.Salt)
	return reader, nil
}

func (r *RemoteReader) Close() error { return nil }

func (r *RemoteReader) KeyMask(f int) int64 { return r.Masks[f] }

func (r *RemoteReader) LookupLocations(k int64) ([]Location, bool, error) {
	out, err := r.c.lookup(r.ctx, []int64{k})
	if err != nil {
		return nil, false, err
	}
	return out[0], out[0] != nil, nil
}

// A file can take minutes. Limit idle time, and require a trailer even for an empty file.
func (r *RemoteReader) Locations(f int, fn func(k, gid, num int64) error) (int64, error) {
	ctx, cancel := context.WithCancel(r.ctx)
	defer cancel()
	idle := time.AfterFunc(30*time.Second, cancel)
	defer idle.Stop()
	res, err := r.c.request(ctx, r.ID+"/entries/"+strconv.Itoa(f), nil)
	if err != nil {
		return 0, err
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return 0, fmt.Errorf("read history file %d: HTTP %d", f, res.StatusCode)
	}
	var rejects int64
	br := bufio.NewReaderSize(res.Body, 64<<10)
	var b [recordBytes]byte
	for {
		if br.Buffered() < len(b) {
			idle.Reset(30 * time.Second)
		}
		_, err := io.ReadFull(br, b[:])
		if err == io.EOF && res.Trailer.Get(complete) == "1" {
			return rejects, nil
		}
		if err != nil {
			return 0, fmt.Errorf("incomplete history file %d: %w", f, err)
		}
		o, err := decodeOp(b[:])
		if err != nil || o.kind == opRemove || V3File(o.k) != f || o.k&r.Masks[f] != o.k {
			return 0, errProtocol
		}
		if o.kind == opReject {
			rejects++
			continue
		}
		if err := fn(o.k, int64(o.value), int64(o.num)); err != nil {
			return 0, err
		}
	}
}

// LookupListing cancels retries when the feeder stops queuing this range.
func (h *History) LookupListing(ids []string, stop <-chan struct{}) (map[string][]Location, error) {
	if !h.IsRemote() {
		return h.LookupLocationsBatch(ids)
	}
	ctx, cancel := context.WithCancel(h.remote.ctx)
	defer cancel()
	go func() {
		select {
		case <-stop:
			cancel()
		case <-ctx.Done():
		}
	}()
	return h.remoteBatch(ctx, ids)
}
