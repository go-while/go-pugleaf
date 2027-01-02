package main

import (
	"crypto/tls"
	"flag"
	"log"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/go-while/go-pugleaf/internal/common"
	"github.com/go-while/go-pugleaf/internal/config"
	"github.com/go-while/go-pugleaf/internal/database"
	"github.com/go-while/go-pugleaf/internal/feed"
	"github.com/go-while/go-pugleaf/internal/history"
	"github.com/go-while/go-pugleaf/internal/inpaths"
	"github.com/go-while/go-pugleaf/internal/nntp"
	"github.com/go-while/go-pugleaf/internal/peerstats"
	"github.com/go-while/go-pugleaf/internal/processor"
)

var (
	nntphostname    string
	nntpbind        string
	nntptcpport     int
	nntptlsport     int
	nntpcertFile    string
	nntpkeyFile     string
	useShortHashLen int
	maxConnections  int
	dataDir         string
	feedOut         bool
	countPaths      bool
	innLogPath      string
	innArtLogPath   string
	peerStatsDays   int
	noPostThreads   bool
	useHistory      bool
	historyInit     bool
	laxMsgID        bool

	idleTimeout         time.Duration
	articleDelay        time.Duration
	groupDelay          time.Duration
	errorDelay          time.Duration
	plaintextAuth       string
	readAuth            bool
	enforceUserMaxConns bool
	maxArtSize          int
	local430TTL         time.Duration
	xrefMode            string
	xrefBatchedLookup   bool
	postCommitWait      time.Duration
)

var appVersion = "-unset-"

func main() {
	config.AppVersion = appVersion
	log.Printf("Starting go-pugleaf dedicated NNTP Server (version: %s)", config.AppVersion)

	flag.StringVar(&nntphostname, "nntphostname", "", "Your hostname must be set!")
	flag.BoolVar(&useHistory, "history", true, "maintain and use the message-id history index (data/history)")
	flag.BoolVar(&historyInit, "history-init", false, database.HistoryInitFlagUsage)
	flag.StringVar(&nntpbind, "nntpbind", "", "IP address to bind the NNTP listeners to (default: all interfaces; e.g. 127.0.0.1 or ::1)")
	flag.IntVar(&nntptcpport, "nntptcpport", 0, "NNTP TCP port")
	flag.IntVar(&nntptlsport, "nntptlsport", 0, "NNTP TLS port")
	flag.StringVar(&nntpcertFile, "nntpcertfile", "", "NNTP TLS certificate file for the TLS port and STARTTLS (/path/to/fullchain.pem)")
	flag.StringVar(&nntpkeyFile, "nntpkeyfile", "", "NNTP TLS key file for the TLS port and STARTTLS (/path/to/privkey.pem)")
	flag.IntVar(&useShortHashLen, "useshorthashlen", 7, "short hash length for history storage (2-7, default: 7) - NOTE: cannot be changed once set!")
	flag.IntVar(&maxConnections, "maxconnections", 500, "maximum number of concurrent client connections (all clients)")
	flag.StringVar(&dataDir, "data", "./data", "Directory to store database files")
	flag.DurationVar(&idleTimeout, "idletimeout", nntp.DefaultNNTPcliconnTimeout, "close a client connection after this long without a command (RFC 3977: at least 3m)")
	flag.DurationVar(&articleDelay, "articledelay", nntp.DefaultArticleCmdDelay, "delay before each ARTICLE/HEAD/BODY/STAT reply")
	flag.DurationVar(&groupDelay, "groupdelay", nntp.DefaultGroupCmdDelay, "delay before each GROUP reply")
	flag.DurationVar(&errorDelay, "errordelay", nntp.DefaultErrorDelay, "delay before error replies (412/420/423/430/481/482/500/501), AUTHINFO only in pure transit")
	flag.StringVar(&plaintextAuth, "plaintextauth", "accept", "AUTHINFO on connections without TLS: accept (not advertised), advertise or refuse (483)")
	flag.BoolVar(&readAuth, "readauth", false, "require AUTHINFO before reader commands (GROUP, ARTICLE, XOVER, ...)")
	flag.BoolVar(&enforceUserMaxConns, "enforce-user-maxconns", false, "limit authenticated connections per NNTP user to its maxconns value")
	flag.IntVar(&maxArtSize, "maxartsize", 0, "maximum article size in bytes; 0 = 262144, or the admin setting \"Article Size Limit\" (web CFG, read live) when that is larger; a peer's own limit (in_max_size) wins for its feed")
	flag.DurationVar(&local430TTL, "local430ttl", nntp.DefaultLocal430TTL, "how long a message-id that answered 430 is answered from the negative cache without a new lookup")
	flag.StringVar(&xrefMode, "xref", "partial", "Xref: header: off (none), partial (serving group only, no lookups) or full (all groups from the history index, one lookup per served article or per range chunk, see -xref-batched-lookup)")
	flag.BoolVar(&xrefBatchedLookup, "xref-batched-lookup", true, "in -xref full, look up the Xref locations of each OVER/XOVER/HDR/XHDR range chunk (up to 1000 lines) with one history statement per shard database instead of one lookup per line")
	flag.BoolVar(&noPostThreads, "disable-webserver-post-threads", false, "do not build the threads of stored articles (threads, thread_cache, reply_count): only the web view needs them; for a standalone NNTP server (recover-db -rebuild-threads builds them later)")
	flag.BoolVar(&feedOut, "feed", true, "outgoing transit feed: queue accepted feed and POST articles for the peers with an outgoing feed (out_enabled) and send them (data/cfg/feed-queue.sq3)")
	flag.BoolVar(&countPaths, "inpaths", false, "collect committed Path statistics under <data>/logs/path (docs/inpaths.md; -pure-transit stores no articles and records none); also on when the admin setting \"Record inpaths\" is on")
	flag.StringVar(&innLogPath, "inn-log", "", "write peer statistics lines in INN's innd/innfeed log format to this file (for innreport); empty = off")
	flag.StringVar(&innArtLogPath, "inn-artlog", "", "write one line per rejected incoming feed article (437/439, with the reason) in the format of INN's news log to this file; empty = off")
	flag.IntVar(&peerStatsDays, "peer-stats-days", 90, "keep the hourly peer statistics (data/cfg/peer-stats.sq3, web /admin/peers/stats) this many days")
	flag.DurationVar(&postCommitWait, "post-commit-wait", nntp.DefaultPostCommitWait, "wait for the batch writer to commit a POSTed article before answering 240 (0 = answer at once, the article is still stored)")
	flag.BoolVar(&laxMsgID, "laxmid", false, "accept RFC 3977 message-ids without '@' (like INN's laxmid) in IHAVE, CHECK, TAKETHIS and the outgoing feed (POST stays strict; without it queued such articles wait); default: RFC 5536 msg-id only")
	var transit transitOptions
	transit.flags()
	flag.Parse()
	if err := transit.validate(feedOut); err != nil {
		log.Fatal(err)
	}
	if transit.enabled {
		useHistory = false
	}
	history.ENABLE_HISTORY = useHistory
	processor.HistoryInteractive = true
	processor.HistoryAllowInit = historyInit // read by processor.NewProcessorE
	common.SetLaxMessageID(laxMsgID)
	if laxMsgID {
		log.Printf("[NNTP]: -laxmid: message-ids without '@' are accepted (RFC 3977 syntax)")
	}

	xref, err := nntp.ParseXrefMode(xrefMode)
	if err != nil {
		log.Fatalf("[NNTP]: %v", err)
	}
	plaintextPolicy, err := nntp.ParsePlaintextAuthPolicy(plaintextAuth)
	if err != nil {
		log.Fatalf("[NNTP]: -plaintextauth: %v", err)
	}
	if articleDelay < 0 || groupDelay < 0 || errorDelay < 0 {
		log.Fatalf("[NNTP]: -articledelay, -groupdelay and -errordelay must not be negative")
	}
	if idleTimeout <= 0 {
		log.Fatalf("[NNTP]: -idletimeout must be greater than 0")
	}
	if maxArtSize < 0 {
		log.Fatalf("[NNTP]: -maxartsize must not be negative")
	}
	if local430TTL <= 0 {
		log.Fatalf("[NNTP]: -local430ttl must be greater than 0")
	}
	if postCommitWait < 0 {
		log.Fatalf("[NNTP]: -post-commit-wait must not be negative")
	}
	if nntpbind != "" && net.ParseIP(nntpbind) == nil {
		log.Fatalf("[NNTP]: invalid -nntpbind value %q (an IP address is required)", nntpbind)
	}

	mainConfig := config.NewDefaultConfig()
	mainConfig.Server.NNTP.Enabled = true
	mainConfig.Server.NNTP.Addr = nntpbind
	// Override config with command-line flags if provided
	if nntptcpport > 0 {
		mainConfig.Server.NNTP.Port = nntptcpport
		log.Printf("[NNTP]: Overriding NNTP TCP port with command-line flag: %d", mainConfig.Server.NNTP.Port)
	} else {
		mainConfig.Server.NNTP.Port = 0
		log.Printf("[NNTP]: No NNTP TCP port flag provided")
	}
	if nntptlsport > 0 {
		mainConfig.Server.NNTP.TLSPort = nntptlsport
	} else {
		mainConfig.Server.NNTP.TLSPort = 0
		log.Printf("[NNTP]: No NNTP TLS port flag provided")
	}
	// The certificate serves the TLS port and STARTTLS on the plain port (RFC 4642).
	if (nntpcertFile == "") != (nntpkeyFile == "") {
		log.Fatalf("[NNTP]: -nntpcertfile and -nntpkeyfile must be given together")
	}
	mainConfig.Server.NNTP.TLSCert = nntpcertFile
	mainConfig.Server.NNTP.TLSKey = nntpkeyFile
	if nntpcertFile != "" {
		if _, err := tls.LoadX509KeyPair(nntpcertFile, nntpkeyFile); err != nil {
			log.Fatalf("[NNTP]: cannot load TLS certificate: %v", err)
		}
		log.Printf("[NNTP]: STARTTLS enabled (certificate %s)", nntpcertFile)
	}

	// Note: hostname can be empty here since SetHostname will check database for fallback
	if maxConnections <= 0 {
		log.Fatalf("[NNTP]: Error: max connections must be greater than 0")
	}
	if maxConnections > 500 { // Default is 500, but allow higher if specified
		log.Printf("[NNTP]: WARNING! Setting max connections to %d: You may hit filedescriptor limits! rise ulimit -n to maxConnections * 2 !", maxConnections)
	}
	mainConfig.Server.NNTP.MaxConns = maxConnections
	if maxArtSize > 0 {
		mainConfig.Server.NNTP.MaxArtSize = maxArtSize
	}
	log.Printf("[NNTP]: Using NNTP configuration %#v", mainConfig.Server.NNTP)

	// Initialize database (this would normally come from your main application)
	dbConfig := database.DefaultDBConfig()
	dbConfig.DataDir = dataDir
	dbConfig.DisableThreading = noPostThreads
	if noPostThreads {
		log.Printf("[NNTP]: -disable-webserver-post-threads: stored articles get no threads (web view only; recover-db -rebuild-threads builds them later)")
	}

	db, err := database.OpenDatabase(dbConfig)
	if err != nil {
		log.Fatalf("Failed to initialize database: %v", err)
	}
	var pathRecorder *inpaths.Recorder
	if inpaths.Enabled(countPaths, db.GetConfigValue) {
		pathRecorder, err = inpaths.Open(dataDir, "server")
		if err != nil {
			log.Fatalf("[INPATHS] %v", err)
		}
		db.SetCommittedPathHook(pathRecorder.Add)
	}

	// Add waitgroup coordination for proper shutdown
	wg := &sync.WaitGroup{}

	// Set hostname in processor with database fallback support
	if err := processor.SetHostname(nntphostname, db); err != nil {
		log.Fatalf("[NNTP]: Failed to set NNTP hostname: %v", err)
	}
	// the greeting uses the resolved hostname (flag or database fallback)
	mainConfig.Server.Hostname = processor.LocalNNTPHostname

	// Validate command-line flag
	if useShortHashLen < 2 || useShortHashLen > 7 {
		log.Fatalf("Invalid UseShortHashLen: %d (must be between 2 and 7)", useShortHashLen)
	}

	// Get or set history UseShortHashLen configuration (default to 3 for standalone)
	finalUseShortHashLen, isLocked, err := db.GetHistoryUseShortHashLen(useShortHashLen)
	if err != nil {
		log.Fatalf("Failed to get history configuration: %v", err)
	}

	if !isLocked {
		// First time setup - store the default value
		if err := db.SetHistoryUseShortHashLen(useShortHashLen); err != nil {
			log.Fatalf("Failed to set history configuration: %v", err)
		}
		finalUseShortHashLen = useShortHashLen
		log.Printf("History UseShortHashLen initialized to %d", finalUseShortHashLen)
	} else {
		log.Printf("Using stored history UseShortHashLen: %d", finalUseShortHashLen)
	}

	// Initialize processor for article handling (needed for POST/IHAVE/TAKETHIS)
	// For dedicated NNTP server, we don't need NNTP backend pools for fetching,
	// but we do need a processor for handling incoming articles
	proc, err := processor.NewProcessorE(db, nil, finalUseShortHashLen) // nil NNTP pool since we're receiving, not fetching
	if err != nil {
		log.Fatalf("Failed to create processor: %v", err)
	}

	if !transit.enabled { // pure transit relays articles unfiltered
		db.StartCleanfeed(config.CleanfeedNNTP)
	}

	// Create and start NNTP server with processor support
	processorAdapter := NewProcessorAdapter(proc)
	nntpServer, err := nntp.NewNNTPServer(db, &mainConfig.Server, wg, processorAdapter)
	if err != nil {
		log.Fatalf("Failed to create NNTP server: %v", err)
	}
	nntpServer.PureTransit = transit.enabled
	nntpServer.IdleTimeout = idleTimeout
	nntpServer.ArticleCmdDelay = articleDelay
	nntpServer.GroupCmdDelay = groupDelay
	nntpServer.ErrorDelay = errorDelay
	nntpServer.PlaintextAuth = plaintextPolicy
	nntpServer.ReadRequiresAuth = readAuth
	nntpServer.EnforceUserMaxConns = enforceUserMaxConns
	nntpServer.SetLocal430TTL(local430TTL)
	nntpServer.SetXrefMode(xref)
	nntpServer.SetXrefBatchedLookup(xrefBatchedLookup)
	nntpServer.SetPostCommitWait(postCommitWait)
	if maxArtSize <= 0 {
		// No -maxartsize: follow the admin setting "Article Size Limit" above 256 KiB (config cache).
		nntpServer.SetArticleSizeSource(db.ArticleSizeLimit)
	}
	log.Printf("[NNTP]: idletimeout=%s articledelay=%s groupdelay=%s errordelay=%s plaintextauth=%s readauth=%v enforce-user-maxconns=%v maxartsize=%d local430ttl=%s xref=%s xref-batched-lookup=%v bind=%q post-commit-wait=%s",
		idleTimeout, articleDelay, groupDelay, errorDelay, plaintextAuth, readAuth, enforceUserMaxConns, nntpServer.MaxArticleBytes(), nntpServer.Local430TTL(), nntpServer.XrefMode(), nntpServer.XrefBatchedLookup(), mainConfig.Server.NNTP.Addr, nntpServer.PostCommitWait())
	// Only a peer may feed this server (plan nntp-peering): read the peers table once here,
	// so the log says at startup who that is (the registry logs the names and reads the
	// table again every 30 s, so admin edits apply without a restart).
	log.Printf("[NNTP]: peers that may feed (IHAVE/CHECK/TAKETHIS/MODE STREAM): %d", len(nntpServer.Peers.Enabled()))
	// Set up the date parser adapter to use processor's ParseNNTPDate
	database.GlobalDateParser = processor.ParseNNTPDate

	// Outgoing transit feed (plan nntp-peering): the batch writer hands every committed feed
	// or POST article to the enqueuer (database.SetFeedHook), the sender drains the queue to
	// the peers with out_enabled. Without such a peer both stay idle.
	// Peer statistics (plan peering-stats): hourly counters of what peers send us and what we
	// send them, for the web page and the optional INN-style logs (-inn-log: innd/innfeed
	// notices for innreport; -inn-artlog: the rejected incoming articles with their reason, in
	// innd's news log format, plan inn-reject-log). Started before the server and
	// the sender so their first events are counted.
	if peerStatsDays < 1 {
		log.Fatalf("[PEERSTATS] -peer-stats-days must be at least 1")
	}
	// The article log lines would be unknown lines to innreport in the -inn-log file.
	if innLogPath != "" && innArtLogPath != "" && filepath.Clean(innLogPath) == filepath.Clean(innArtLogPath) {
		log.Fatalf("[PEERSTATS] -inn-artlog must name another file than -inn-log")
	}
	peerStore, err := peerstats.Open(peerstats.Path(dataDir))
	if err != nil {
		log.Fatalf("[PEERSTATS] %v", err)
	}
	peerStats, err := peerstats.New(peerstats.Config{
		Store:      peerStore,
		INNLogPath: innLogPath,
		ArtLogPath: innArtLogPath,
		Host:       processor.LocalNNTPHostname,
		Retention:  time.Duration(peerStatsDays) * 24 * time.Hour,
	})
	if err != nil {
		log.Fatalf("[PEERSTATS] %v", err)
	}
	peerStats.Start()
	nntpServer.SetPeerStats(peerStats)
	log.Printf("[PEERSTATS] on (%s, %d days, inn-log %q, inn-artlog %q)", peerstats.Path(dataDir), peerStatsDays, innLogPath, innArtLogPath)

	var feedQueue *feed.SQLiteQueue
	var feedEnq *feed.Enqueuer
	var feedSender *feed.Sender
	var memory *feed.TransitMemory
	if transit.enabled {
		memory = feed.NewTransitMemory(transit.total, transit.peer, time.Duration(transit.minutes)*time.Minute, transit.maxIDs)
		proc.Transit = &transitRelay{q: memory, peers: feed.NewTransitSelector(db)}
		feedSender, err = feed.NewSender(feed.Config{Pipeline: transit.pipeline, Queue: memory, Peers: db, Articles: memory, Hostname: processor.LocalNNTPHostname, Stats: peerStats, PollInterval: 100 * time.Millisecond})
		if err != nil {
			log.Fatal(err)
		}
		if err := feedSender.Start(); err != nil {
			log.Fatal(err)
		}
		log.Printf("[FEED] pure transit: RAM only, IDs %d minutes, max %d IDs, total %+v, peer %+v", transit.minutes, transit.maxIDs, transit.total, transit.peer)
	} else if feedOut {
		q, err := feed.Open(feed.QueuePath(dataDir))
		if err != nil {
			log.Fatalf("[FEED] %v", err)
		}
		feedQueue = q
		feedEnq = feed.NewEnqueuer(q, db, feed.EnqueuerConfig{})
		feedEnq.Start()
		database.SetFeedHook(feedEnq.Hook())
		feedSender, err = feed.NewSender(feed.Config{Queue: q, Peers: db, Articles: db, Hostname: processor.LocalNNTPHostname, Stats: peerStats,
			// a web post a peer took is out: mark its post_queue entry, so it does not stay pending
			// when no provider posts it
			Delivered: func(ids []string) {
				n, err := db.MarkPostQueueDelivered(ids)
				if err != nil {
					log.Printf("[FEED] %v", err)
				} else if n > 0 {
					log.Printf("[FEED] %d web post(s) delivered to a peer: marked in the post queue", n)
				}
			}})
		if err != nil {
			log.Fatalf("[FEED] %v", err)
		}
		feedSender.Start()
		log.Printf("[FEED] outgoing feed on (queue %s)", q.Path())
	} else {
		log.Printf("[FEED] outgoing feed off (-feed=false)")
	}

	if err := nntpServer.Start(); err != nil {
		log.Fatalf("Failed to start NNTP server: %v", err)
	}

	log.Println("NNTP server started")

	// Wait for interrupt signal to gracefully shutdown
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, syscall.SIGINT, syscall.SIGTERM)
	<-sigChan
	proc.History.BeginShutdown()

	log.Println("Shutting down NNTP server...")
	if memory != nil {
		memory.Drain()
	}
	if err := nntpServer.Stop(); err != nil {
		log.Printf("Error shutting down NNTP server: %v", err)
	}
	wg.Wait()
	// The sender reads articles from the group DBs: stop it before the database goes.
	if memory != nil {
		drainTransit(memory, transit.drain)
	}
	if feedSender != nil {
		feedSender.Stop()
		if memory != nil {
			logTransitRemainder(memory)
		}
	}
	// Every connection that counts has ended: write the last counters and close the store.
	peerStats.Stop()
	if err := peerStore.Close(); err != nil {
		log.Printf("[PEERSTATS] closing the store: %v", err)
	}
	log.Printf("[NNTP]: Server stopped, initiating database shutdown...")

	// Signal database background workers (batch orchestrators) to stop
	close(db.StopChan)

	// Close the processor
	if err := proc.Close(); err != nil {
		log.Printf("[NNTP]: Warning: Failed to close processor: %v", err)
	} else {
		log.Printf("[NNTP]: Processor closed successfully")
	}

	log.Printf("[NNTP]: Database: waiting for background tasks to finish...")
	db.WG.Wait()
	log.Printf("[NNTP]: Database: all background tasks completed")
	if pathRecorder != nil {
		if err := pathRecorder.Close(); err != nil {
			log.Printf("[INPATHS] closing recorder: %v", err)
		}
	}
	// The last batches are committed now (they may still have queued articles): stop the
	// enqueuer after them, then close the queue file.
	if feedEnq != nil {
		database.SetFeedHook(nil)
		feedEnq.Stop()
	}
	if feedQueue != nil {
		if err := feedQueue.Close(); err != nil {
			log.Printf("[FEED] closing the queue: %v", err)
		}
	}

	if err := db.Shutdown(); err != nil {
		log.Printf("[NNTP]: Failed to shutdown database: %v", err)
	} else {
		log.Printf("[NNTP]: Database shutdown successfully")
	}
	log.Println("NNTP server stopped")
}
