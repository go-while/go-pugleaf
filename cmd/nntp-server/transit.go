package main

import (
	"flag"
	"fmt"
	"log"
	"time"

	"github.com/go-while/go-pugleaf/internal/common"
	"github.com/go-while/go-pugleaf/internal/database"
	"github.com/go-while/go-pugleaf/internal/feed"
	"github.com/go-while/go-pugleaf/internal/history"
	"github.com/go-while/go-pugleaf/internal/models"
)

type transitOptions struct {
	pipeline        feed.TransitPipeline
	enabled         bool
	minutes, maxIDs int
	total, peer     feed.TransitLimit
	drain           time.Duration
}

func (o *transitOptions) flags() {
	flag.BoolVar(&o.enabled, "pure-transit", false, "relay peer articles entirely in RAM, without reader access, POST, disk history or disk queue")
	flag.IntVar(&o.minutes, "transit-id-minutes", 2, "minutes to remember Message-IDs in RAM")
	flag.IntVar(&o.maxIDs, "transit-max-ids", 4000000, "maximum recent Message-IDs before backpressure")
	flag.IntVar(&o.total.Articles, "transit-max-articles", 40000, "total queued article limit")
	flag.Int64Var(&o.total.Bytes, "transit-max-bytes", 256<<20, "total queued payload byte limit")
	flag.IntVar(&o.peer.Articles, "transit-peer-articles", 10000, "queued article limit per peer")
	flag.Int64Var(&o.peer.Bytes, "transit-peer-bytes", 64<<20, "queued payload byte limit per peer")
	flag.IntVar(&o.pipeline.Takes, "transit-takethis-window", 0, fmt.Sprintf("rolling TAKETHIS slots per streaming connection (1..%d, 0 keeps batch delivery)", feed.MaxTransitWindow))
	flag.IntVar(&o.pipeline.Checks, "transit-check-window", 500, fmt.Sprintf("CHECK slots per rolling connection, including wanted articles waiting to send (1..%d)", feed.MaxTransitWindow))
	flag.Int64Var(&o.pipeline.Bytes, "transit-window-bytes", 8<<20, "estimated article bytes per rolling connection across both stages")
	flag.IntVar(&o.pipeline.SendBufferBytes, "transit-send-buffer", 0, "requested TCP send buffer bytes per rolling feed socket (0 keeps OS autotuning, requires -transit-takethis-window)")
	flag.BoolVar(&o.pipeline.Direct, "transit-direct", false, "skip CHECK on rolling connections, requires -transit-takethis-window")
	flag.DurationVar(&o.drain, "transit-drain", 30*time.Second, "time to drain outstanding peer deliveries on shutdown")
}

func (o transitOptions) validate(feedOut bool) error {
	if !o.enabled {
		return nil
	}
	if !feedOut {
		return fmt.Errorf("-pure-transit requires -feed")
	}
	if o.minutes <= 0 || int64(o.minutes) > int64((1<<63-1)/time.Minute) || o.maxIDs <= 0 || o.total.Articles <= 0 || o.total.Bytes <= 0 || o.peer.Articles <= 0 || o.peer.Bytes <= 0 || o.drain < 0 {
		return fmt.Errorf("pure transit limits and ID minutes must be positive, drain must be non-negative")
	}
	return o.pipeline.Validate()
}

type transitRelay struct {
	q     *feed.TransitMemory
	peers *feed.Enqueuer
}

func (r *transitRelay) CheckMessageID(id string) int {
	switch r.q.Check(id, time.Now()) {
	case nil:
		return history.CasePass
	case feed.ErrTransitDuplicate:
		return history.CaseDupes
	default:
		return history.CaseRetry // 431 / 436 / temporary 400 for TAKETHIS
	}
}

func (r *transitRelay) RememberReject(id string) { r.q.RememberReject(id, time.Now()) }

func (r *transitRelay) Accept(a *models.Article, groups []string, policy []*database.IntakeGroup) (int, error) {
	items, ready := r.peers.SelectTransit(feed.Snapshot{MessageID: a.MessageID, Path: a.Path,
		Newsgroups: groups, Newsgroup: policy[0].Name, Bytes: a.Bytes, Lines: a.Lines}, policy...)
	if !ready {
		return history.CaseRetry, common.ErrIntakeTemporary
	}
	switch r.q.Offer(a, items, time.Now()) {
	case nil:
		return history.CasePass, nil
	case feed.ErrTransitDuplicate:
		return history.CaseDupes, nil
	default:
		return history.CaseRetry, common.ErrIntakeTemporary
	}
}

func drainTransit(q *feed.TransitMemory, wait time.Duration) {
	deadline := time.Now().Add(wait)
	for {
		used, _ := q.Usage(0)
		if used.Articles == 0 || !time.Now().Before(deadline) {
			return
		}
		time.Sleep(min(10*time.Millisecond, time.Until(deadline)))
	}
}

func logTransitRemainder(q *feed.TransitMemory) {
	stats, err := q.ReadStats()
	if err != nil {
		log.Printf("[FEED] transit stats: %v", err)
		return
	}
	for peer, s := range stats {
		if s.QueueDepth != 0 {
			log.Printf("[FEED] pure transit shutdown: peer %d dropping %d pending deliveries", peer, s.QueueDepth)
		}
	}
}
