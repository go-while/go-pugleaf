package database

import (
	"database/sql"
	"errors"
	"fmt"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-while/go-pugleaf/internal/config"
	"github.com/go-while/go-pugleaf/internal/history"
	"github.com/go-while/go-pugleaf/internal/models"
	"github.com/mattn/go-sqlite3"
)

var GroupHashMap *GHmap // Global variable for group hash map

var ENABLE_ARTICLE_CACHE = true
var NNTP_AUTH_CACHE_TIME = 15 * time.Minute
var NO_CACHE_BOOT = false // set true in fetcher/main.go

// SQLITE_cache_size is the page cache of a group DB connection; negative = KiB, so the memory
// does not depend on the page size: -8000 is the 2000 pages of 4 KiB used before 64 KiB pages.
var SQLITE_cache_size = -8000
var SQLITE_busy_timeout = 30000
var SQLITE_foreign_keys = "ON"
var SQLITE_temp_store = "MEMORY"
var SQLITE_sync_mode = "NORMAL" // FULL, OFF

var SQLITE_BACKUP_ENABLED = false
var SQLITE_BACKUP_INTERVAL = 24 * 7 * time.Hour // weekly backup

// Database represents the main database connection and per-group database pool
type Database struct {
	//proc *processor.Processor // Reference to the Processor for threading and other operations
	// Main database connection for system data
	mainDB *sql.DB

	// Per-group database connections (cached)
	groupDB    map[string]*GroupDB // map with open database pointers
	openDBsNum int                 // Total number of open group databases
	// groupDBsShutdown is set by Shutdown (guarded by MainMutex); GetGroupDB then fails
	groupDBsShutdown bool

	MainMutex sync.RWMutex

	// Database configuration
	dbconfig *DBConfig

	// Caches
	SectionsCache  *GroupSectionDBCache
	MemThreadCache *MemCachedThreads
	ArticleCache   *ArticleCache   // LRU cache for individual articles
	NNTPAuthCache  *NNTPAuthCache  // Authentication cache for NNTP users
	HierarchyCache *HierarchyCache // Fast hierarchy and group browsing cache
	ConfigCache    *ConfigCache    // Configuration values cache with 5-minute refresh
	Batch          *SQ3batch       // sqlite3 Batch operations

	committedPathHook atomic.Pointer[func(path, crosspostID string)]

	cleanfeed atomic.Pointer[cleanfeedRuntime] // initialized by an intake executable before serving

	WG       *sync.WaitGroup
	StopChan chan struct{} // Channel to signal shutdown

	// bgStop ends the background loops OpenDatabase starts outside WG (cache crons);
	// closed once by stopBackground at the start of Shutdown. nil on a bare &Database{}.
	bgStop        chan struct{}
	bgStopOnce    sync.Once
	initResetOnce sync.Once // Shutdown resets INIT at most once per Database

	// pageSizeSkip holds the group databases DBConfig.ConvertPageSize did not convert in this
	// run (convertGroupDBOnOpen): busy ones are logged once and tried again on a later open,
	// failed and too large ones are not tried again. Created on first use.
	pageSizeSkipMu sync.Mutex
	pageSizeSkip   map[string]ConvertStatus
}

// Config represents database configuration
type DBConfig struct {
	// Directory to store database files
	DataDir               string
	RequireExistingMainDB bool // open the catalog without creating it

	// Connection pool settings
	MaxOpenConns    int
	MaxIdleConns    int
	ConnMaxLifetime time.Duration

	// Performance settings
	WALMode      bool   // Write-Ahead Logging
	SyncMode     string // OFF, NORMAL, FULL
	CacheSize    int    // negative = KiB (PRAGMA cache_size), independent of the page size
	PageSize     int    // page size of new group databases (0 or invalid = DefaultSQLitePageSize; the main DB: DefaultMainDBPageSize); existing files keep theirs
	TempStore    string // MEMORY, FILE
	MaxDBbatch   int    // maximum number of DB operations in a batch
	MaxDBthreads int    // maximum number of concurrent DB batch threads
	MaxQueued    int    // maximum number of queued articles for batch processing

	// BatchWait is how long the oldest pending article of a group waits before the batch writer
	// writes the group's batch (sooner when the group alone has MaxDBbatch articles or a commit
	// barrier waits for it; see database.BatchInterval). <= 0 uses BatchInterval (3 s).
	BatchWait time.Duration

	// DisableThreading skips the batch writer's threading phase (threads, thread_cache and
	// articles.reply_count): only the web view reads them. For a standalone NNTP server
	// (nntp-server -disable-webserver-post-threads) and bulk imports (mbox-importer
	// -no-threading). recover-db -rebuild-threads builds the threads later, reply_count
	// included (RebuildThreadsFromScratch step 6); recover-db -thread-pending threads only the
	// articles without a thread (thread_lazy.go) and keeps the rest.
	DisableThreading bool

	// LazyThreadChunk > 0 makes the batch writer thread lazily (thread_lazy.go): a batch only
	// inserts, and the group's unthreaded articles above its thread mark are threaded in chunks
	// of this many articles, one transaction each, once the backlog reaches a chunk or the
	// group's queue is empty. 0 threads every batch inline. DisableThreading wins. OpenDatabase
	// sets it from the admin setting LazyThreading when it is 0 (applyLazyThreadSetting).
	LazyThreadChunk int

	// ConvertPageSize rewrites a group database whose page size differs from PageSize the first
	// time this process opens it (VACUUM on a connection of its own, only when no other
	// connection has the file open; see convertGroupDBOnOpen). ConvertPageSizeMinMB > 0 leaves
	// smaller files alone (DefaultConvertPageSizeMinMB), ConvertPageSizeMaxMB > 0 leaves
	// larger files alone.
	ConvertPageSize      bool
	ConvertPageSizeMaxMB int
	ConvertPageSizeMinMB int

	// Backup settings
	BackupEnabled  bool
	BackupInterval time.Duration
	BackupDir      string

	// Cache settings
	ArticleCacheSize   int           // Maximum number of cached articles
	ArticleCacheExpiry time.Duration // Cache expiry duration

}

// DefaultDBConfig returns default database configuration
func DefaultDBConfig() (dbconfig *DBConfig) {
	return &DBConfig{
		DataDir:              "./data",
		MaxOpenConns:         100, // Increased from 15 to support high concurrency
		MaxIdleConns:         25,  // Increased from 5 to keep connections ready
		ConnMaxLifetime:      0,   // Unlimited for SQLite - connections don't need to be recycled
		WALMode:              true,
		SyncMode:             "NORMAL",
		CacheSize:            -16384, // -16384 == 1024 KB * 16384 = 16MB cache
		PageSize:             DefaultSQLitePageSize,
		ConvertPageSizeMinMB: DefaultConvertPageSizeMinMB,
		ConvertPageSizeMaxMB: DefaultConvertPageSizeMaxMB,
		TempStore:            "MEMORY",
		BackupEnabled:        SQLITE_BACKUP_ENABLED,
		BackupInterval:       SQLITE_BACKUP_INTERVAL,
		BackupDir:            "./backups",
		ArticleCacheSize:     1000,             // Default cache size
		ArticleCacheExpiry:   15 * time.Minute, // Default cache expiry
		MaxDBbatch:           1000,             // default max DB batch size (db_batch.go -> *SQ3batch)
		MaxDBthreads:         16,               // default max DB threads (db_batch.go -> *SQ3batch)
		MaxQueued:            1280,             // default max queued articles (db_batch.go -> *SQ3batch)
	}
}

var GlobalDBMutex sync.Mutex // Mutex to protect database operations
var INIT bool                // true while a Database from OpenDatabase is open (guarded by GlobalDBMutex)

// ErrRunAsRoot is returned (wrapped) by OpenDatabase when the process runs as root or as
// a system user (UID < 1000).
var ErrRunAsRoot = errors.New("refusing to run as root")

// checkRootUser verifies we're NOT running as root or system user on Unix-like systems
func checkRootUser() error {
	// Only check on Unix-like systems (Linux, macOS, BSD, etc.)
	if runtime.GOOS == "windows" {
		return nil // Skip check on Windows
	}

	// Check if running as root or system user
	if os.Geteuid() < 1000 {
		return fmt.Errorf("FATAL: Running as root or system user (UID < 1000) is not allowed for security reasons. Please run as a regular user")
	}

	return nil
}

// OpenDatabase opens the main database, runs its migrations and starts the background
// tasks. Only one Database may be open per process; after Shutdown a new one can be
// opened. On error nothing stays open or running and INIT is unchanged.
func OpenDatabase(dbconfig *DBConfig) (*Database, error) {
	GlobalDBMutex.Lock()
	defer GlobalDBMutex.Unlock()

	// Check if running as root
	if err := checkRootUser(); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrRunAsRoot, err)
	}

	if INIT {
		return nil, fmt.Errorf("main database already initialized")
	}
	if dbconfig == nil {
		dbconfig = DefaultDBConfig()
	}

	db := &Database{
		dbconfig: dbconfig,
		groupDB:  make(map[string]*GroupDB),
		WG:       &sync.WaitGroup{}, // Initialize wait group for background tasks

	}

	// Initialize main database (closes it again on its own errors)
	if err := db.initMainDB(); err != nil {
		return nil, fmt.Errorf("failed to initialize main database: %w", err)
	}

	// closeOnErr closes the main database after a failed step and returns err.
	// Every fallible step runs before any background goroutine or global is set up.
	closeOnErr := func(err error) (*Database, error) {
		if cerr := db.mainDB.Close(); cerr != nil {
			log.Printf("[DATABASE] Failed to close main database after open error: %v", cerr)
		}
		db.mainDB = nil
		return nil, err
	}

	// Run migrations to ensure all tables exist
	if err := db.Migrate(); err != nil {
		return closeOnErr(fmt.Errorf("failed to run database migrations: %w", err))
	}

	// Load default providers on first boot
	if err := db.LoadDefaultProviders(); err != nil {
		log.Printf("Failed to add default providers to database: %v", err)
		return closeOnErr(fmt.Errorf("failed to sync config providers: %w", err))
	}

	// Initialize configuration cache
	db.ConfigCache = NewConfigCache(db)
	//log.Printf("Configuration cache initialized")
	usersalt, err := db.GetConfigValue(config.CFG_KEY_USERSALT)
	if err != nil {
		return closeOnErr(fmt.Errorf("failed to get UserSalt config: %w", err))
	}
	if usersalt == "" {
		// generate a usersalt, used for injection-info in header for posting
		usersalt = generateRandomString(42)
		if err := db.SetConfigValue(config.CFG_KEY_USERSALT, usersalt); err != nil {
			return closeOnErr(fmt.Errorf("failed to set UserSalt config: %w", err))
		}
		log.Printf("Generated new UserSalt for hashing usernames")
	}

	abuseMail, err := db.GetConfigValue(config.CFG_KEY_ABUSEMAIL)
	if err != nil {
		return closeOnErr(fmt.Errorf("failed to get AbuseMail config: %w", err))
	}
	if abuseMail == "" {
		if err := db.SetConfigValue(config.CFG_KEY_ABUSEMAIL, "abuse@invalid.invalid"); err != nil {
			return closeOnErr(fmt.Errorf("failed to set AbuseMail config: %w", err))
		}
	}

	// Before the batch writer starts: it reads LazyThreadChunk without a lock.
	if err := db.applyLazyThreadSetting(); err != nil {
		return closeOnErr(err)
	}

	// Nothing below can fail: start caches and background tasks
	db.StopChan = make(chan struct{}, 1) // Channel to signal shutdown (will get closed)
	db.bgStop = make(chan struct{})      // closed by Shutdown (stopBackground)
	//log.Printf("pugLeaf DB init config: %+v NO_CACHE_BOOT=%t", dbconfig, NO_CACHE_BOOT)
	if !NO_CACHE_BOOT {
		db.SectionsCache = newGroupSectionDBCacheStop(db.backgroundStop())
		db.MemThreadCache = NewMemCachedThreadsStop(db.backgroundStop())
		db.HierarchyCache = NewHierarchyCache() // Initialize hierarchy cache for fast browsing
		// Start hierarchy cache warming in background
		go db.HierarchyCache.WarmCache(db)
	}
	GroupHashMap = NewGHmapStop(db.backgroundStop())
	db.Batch = NewSQ3batch(db) // Initialize SQ3batch for batch operations

	// Start other DB cron tasks
	go db.CronDB()

	// Start the smart orchestrator that monitors channel thresholds and timers
	// StartOrch and the StartOrchestrator goroutine it spawns each call db.WG.Done() on exit
	db.WG.Add(2)
	go db.Batch.orchestrator.StartOrch()
	// Periodically expire idle per-group batch state (keeps memory bounded during scans)
	go db.Batch.ExpireCache()

	db.NNTPAuthCache = NewNNTPAuthCache(NNTP_AUTH_CACHE_TIME)
	//log.Printf("[WEB]: NNTP authentication cache initialized (15 minute TTL)")

	// Load IP blocking configuration
	db.loadIPBlockingConfiguration()
	// Load bot configuration from database
	db.loadBotConfiguration()

	// Start article cache cleanup routine
	if ENABLE_ARTICLE_CACHE {
		db.ArticleCache = NewArticleCache(db.dbconfig.ArticleCacheSize, db.dbconfig.ArticleCacheExpiry, db)
		//log.Printf("Article cache initialized with size %d and expiry %s", db.dbconfig.ArticleCacheSize, db.dbconfig.ArticleCacheExpiry)
	} else {
		log.Println("Article cache is disabled")
	}
	go func() {
		ticker := time.NewTicker(5 * time.Minute) // Cleanup every 5 minutes
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				if db.ArticleCache != nil {
					db.ArticleCache.Cleanup()
				}
			case <-db.StopChan:
				return
			}
		}
	}()
	go func() {
		wait := time.NewTimer(1 * time.Minute)
		defer wait.Stop()
		for {
			select {
			case <-db.StopChan:
				return
			case <-wait.C:
			}
			log.Printf("\n *** Database Statistics:\n ::: %+v", db.GetDatabaseStats())
			wait.Reset(5 * time.Minute)
		}
	}()
	//log.Printf("Database initialized: %+v", db)
	INIT = true // last step: a failed open leaves INIT false, so a later open can succeed
	return db, nil
}

// stopBackground closes bgStop once (ends the cache cron loops). No-op on a Database
// that was not created by OpenDatabase (bgStop nil).
func (db *Database) stopBackground() {
	if db.bgStop == nil {
		return
	}
	db.bgStopOnce.Do(func() { close(db.bgStop) })
}

// backgroundStop returns the channel closed by stopBackground (nil on a bare Database:
// a nil channel never fires).
func (db *Database) backgroundStop() <-chan struct{} {
	return db.bgStop
}

func (db *Database) IsDBshutdown() bool {
	if db == nil {
		return true // If db is nil, consider it shutdown
	}
	select {
	case _, ok := <-db.StopChan:
		if !ok {
			//log.Println("[DATABASE] preparing shutdown: StopChan is already closed")
		}
		return true // If StopChan is closed, database is shutdown
	default:
		return false // If StopChan is not closed, database is still running
	}
}

// initMainDB initializes the main database connection
func (db *Database) initMainDB() error {
	dbPath := filepath.Join(db.dbconfig.DataDir, "/cfg/pugleaf.sq3")
	//log.Printf("Initializing main database at: %s", dbPath)

	// Create data directory if it doesn't exist
	if err := createDirIfNotExists(db.dbconfig.DataDir + "/cfg/"); err != nil {
		return fmt.Errorf("failed to create data directory: %w", err)
	}

	// Pragmas run on every pooled connection through the driver's ConnectHook
	pragmas := db.buildMainConnPragmas()
	walBytes := int64(0)
	if db.dbconfig.WALMode {
		walBytes = mainWALAutoCheckpointBytes
	}
	mainWALCheckpointBytes.Store(walBytes)
	mainConnPragmas.Store(&pragmas)

	// Open main database
	dsn := dbPath
	if db.dbconfig.RequireExistingMainDB {
		absPath, err := filepath.Abs(dbPath)
		if err != nil {
			return fmt.Errorf("resolve main database path: %w", err)
		}
		uri := url.URL{Scheme: "file", Path: filepath.ToSlash(absPath), RawQuery: "mode=rw"}
		dsn = uri.String()
	}
	mainDB, err := sql.Open(driverNameMain, dsn)
	if err != nil {
		return fmt.Errorf("failed to open main database: %w", err)
	}

	// Configure connection pool
	mainDB.SetMaxOpenConns(db.dbconfig.MaxOpenConns)
	mainDB.SetMaxIdleConns(db.dbconfig.MaxIdleConns)
	mainDB.SetConnMaxLifetime(db.dbconfig.ConnMaxLifetime)

	// Test connection (the first connection also runs the pragmas)
	if err := mainDB.Ping(); err != nil {
		if cerr := mainDB.Close(); cerr != nil {
			return fmt.Errorf("failed to ping main database: %w; also failed to close mainDB: %v", err, cerr)
		}
		return fmt.Errorf("failed to ping main database: %w", err)
	}

	db.mainDB = mainDB
	return nil
}

// SQLite driver names used by the main DB and the group DBs. Both drivers run the
// pragma list stored in mainConnPragmas / groupConnPragmas on every new pooled
// connection (ConnectHook), so busy_timeout, foreign_keys, synchronous, ... are
// active on all connections, not only on the first one.
// progress.go, internal/nntp and cmd/* keep using the plain "sqlite3" driver.
const (
	driverNameMain  = "sqlite3_pugleaf_main"
	driverNameGroup = "sqlite3_pugleaf_group"
)

var (
	mainConnPragmas  atomic.Pointer[[]string]
	groupConnPragmas atomic.Pointer[[]string]
	// WAL size in bytes after which a connection checkpoints (0 = not in WAL mode): the
	// ConnectHook turns it into wal_autocheckpoint pages with the page size of the opened file
	mainWALCheckpointBytes  atomic.Int64
	groupWALCheckpointBytes atomic.Int64
)

// mainWALAutoCheckpointBytes is the WAL size after which the main database checkpoints: the
// former wal_autocheckpoint of 1000 pages of 4 KiB. Group databases use
// history.WALAutoCheckpointBytes.
const mainWALAutoCheckpointBytes = 1000 * 4096

func init() {
	for name, hook := range map[string]struct {
		list     *atomic.Pointer[[]string]
		walBytes *atomic.Int64
	}{
		driverNameMain:  {&mainConnPragmas, &mainWALCheckpointBytes},
		driverNameGroup: {&groupConnPragmas, &groupWALCheckpointBytes},
	} {
		sql.Register(name, &sqlite3.SQLiteDriver{
			ConnectHook: func(conn *sqlite3.SQLiteConn) error {
				pragmas := hook.list.Load()
				if pragmas == nil {
					return nil
				}
				for _, p := range *pragmas {
					if _, err := conn.Exec(p, nil); err != nil {
						return fmt.Errorf("pragma %q: %w", p, err)
					}
				}
				// after journal_mode = WAL: the file (also a new one) has its page size now
				if b := hook.walBytes.Load(); b > 0 {
					if _, err := history.SetWALAutoCheckpoint(conn, b); err != nil {
						return err
					}
				}
				return nil
			},
		})
	}
}

// buildMainConnPragmas returns the per-connection pragmas of the main database.
// busy_timeout comes first so the following pragmas already wait on locks.
func (db *Database) buildMainConnPragmas() []string {
	pragmas := []string{
		"PRAGMA busy_timeout = 30000", // 30 seconds
		"PRAGMA foreign_keys = ON",
		fmt.Sprintf("PRAGMA synchronous = %s", db.dbconfig.SyncMode),
		fmt.Sprintf("PRAGMA cache_size = %d", db.dbconfig.CacheSize),
		fmt.Sprintf("PRAGMA temp_store = %s", db.dbconfig.TempStore),
		"PRAGMA mmap_size = 0",
		// before journal_mode: a new file gets its page size when WAL mode writes page 1
		fmt.Sprintf("PRAGMA page_size = %d", DefaultMainDBPageSize),
	}

	if db.dbconfig.WALMode {
		pragmas = append(pragmas, "PRAGMA journal_mode = WAL")
		// wal_autocheckpoint: mainWALAutoCheckpointBytes / page size, set by the ConnectHook
	}
	return pragmas
}

var PragmaMutex sync.RWMutex // Mutex to protect building the group pragma list
var PragmasGroupDB []string

// groupConnPageSize is the page size the stored group pragma list was built with
var groupConnPageSize atomic.Int64

// ensureGroupConnPragmas builds the per-connection pragma list of the group databases
// (from the SQLITE_* vars and WALMode, once) plus the page size of this Database's config,
// and stores it for the group driver's ConnectHook. It runs before every group database
// open; the list is rebuilt when a Database with another page size opens a group database.
func (db *Database) ensureGroupConnPragmas() {
	pageSize := int64(effectivePageSize(db.dbconfig.PageSize))
	if groupConnPragmas.Load() != nil && groupConnPageSize.Load() == pageSize {
		return
	}
	PragmaMutex.Lock()
	defer PragmaMutex.Unlock()
	if groupConnPragmas.Load() != nil && groupConnPageSize.Load() == pageSize {
		return
	}
	if len(PragmasGroupDB) == 0 {
		PragmasGroupDB = []string{
			fmt.Sprintf("PRAGMA busy_timeout = %d", SQLITE_busy_timeout),
			fmt.Sprintf("PRAGMA foreign_keys = %s", SQLITE_foreign_keys),
			fmt.Sprintf("PRAGMA synchronous = %s", SQLITE_sync_mode),
			fmt.Sprintf("PRAGMA temp_store = %s", SQLITE_temp_store),
		}

		if db.dbconfig.WALMode {
			PragmasGroupDB = append(PragmasGroupDB, "PRAGMA journal_mode = WAL")
			// wal_autocheckpoint: history.WALAutoCheckpointBytes / page size of the file, set
			// by the ConnectHook (groupWALCheckpointBytes)
		}
	}
	// page_size goes before journal_mode: a new file gets its page size when WAL mode writes
	// page 1 (no effect on an existing file, see ConvertPageSize). cache_size goes last, after
	// journal_mode has read the file: SQLite turns a KiB cache_size into a page count with the
	// page size it knows at that moment and keeps that count when the page size changes later.
	pragmas := make([]string, 0, len(PragmasGroupDB)+2)
	added := false
	for _, p := range PragmasGroupDB {
		if !added && strings.HasPrefix(p, "PRAGMA journal_mode") {
			pragmas = append(pragmas, fmt.Sprintf("PRAGMA page_size = %d", pageSize))
			added = true
		}
		pragmas = append(pragmas, p)
	}
	if !added {
		pragmas = append(pragmas, fmt.Sprintf("PRAGMA page_size = %d", pageSize))
	}
	pragmas = append(pragmas, fmt.Sprintf("PRAGMA cache_size = %d", SQLITE_cache_size))
	walBytes := int64(0)
	if db.dbconfig.WALMode {
		walBytes = history.WALAutoCheckpointBytes
	}
	groupWALCheckpointBytes.Store(walBytes)
	groupConnPragmas.Store(&pragmas)
	groupConnPageSize.Store(pageSize)
}

// sync default config providers to database
func (db *Database) LoadDefaultProviders() error {
	for _, p := range config.DefaultProviders {
		// Check if provider already exists
		existing, err := db.GetProviderByName(p.Name)
		if err != nil && err != sql.ErrNoRows {
			return fmt.Errorf("failed to check existing provider %s: %w", p.Name, err)
		}

		// If provider doesn't exist, add it
		if existing == nil {
			provider := &models.Provider{
				Name:         p.Name,
				Enabled:      p.Enabled,
				Priority:     p.Priority,
				Grp:          p.Grp,
				Host:         p.Host,
				Port:         p.Port,
				SSL:          p.SSL,
				Username:     p.Username,
				Password:     p.Password,
				MaxConns:     p.MaxConns,
				MaxArtSize:   p.MaxArtSize,
				Posting:      p.Posting,
				Compress:     p.Compress,
				ProxyEnabled: p.ProxyEnabled,
				ProxyType:    p.ProxyType,
				ProxyHost:    p.ProxyHost,
				ProxyPort:    p.ProxyPort,
			}

			err = db.AddProvider(provider)
			if err != nil {
				return fmt.Errorf("failed to add provider %s: %w", p.Name, err)
			}

			log.Printf("Added default provider: %s (%s:%d)", provider.Name, provider.Host, provider.Port)
		}
	}

	return nil
}

// loadBotConfiguration loads bot settings from database and populates global config variables
func (db *Database) loadBotConfiguration() {
	if NO_CACHE_BOOT {
		return
	}
	// Load BlockBadBots setting and BadBots list
	blockBadBotsStr, err := db.GetConfigValue(config.CFG_KEY_BLOCKBADBOTS)
	if err != nil {
		log.Printf("Failed to get BlockBadBots config, using default (false): %v", err)
		blockBadBotsStr = "false"
	}

	// Load BadBots list
	badBotsStr, err := db.GetConfigValue(config.CFG_KEY_BADBOTS)
	if err != nil {
		log.Printf("Failed to get BadBots config err='%v'", err)
		badBotsStr = ""
	}

	// Use UpdateBadBots to safely update configuration (handles mutex internally)
	blockEnabled := blockBadBotsStr == "true"
	config.UpdateBadBots(badBotsStr, blockEnabled)
}

// loadIPBlockingConfiguration loads IP blocking settings from database and populates global config variables
func (db *Database) loadIPBlockingConfiguration() {
	if NO_CACHE_BOOT {
		return
	}
	// Load BlockBadIPs setting and BadIPs list
	blockBadIPsStr, err := db.GetConfigValue(config.CFG_KEY_BLOCKBADIPS)
	if err != nil {
		log.Printf("Failed to get BlockBadIPs config, using default (false): %v", err)
		blockBadIPsStr = "false"
	}

	// Load BadIPs list (CIDR ranges)
	badIPsStr, err := db.GetConfigValue(config.CFG_KEY_BADIPS)
	if err != nil {
		log.Printf("Failed to get BadIPs config err='%v'", err)
		badIPsStr = ""
	}

	// Use UpdateBadIPs to safely update configuration (handles mutex internally)
	blockEnabled := blockBadIPsStr == "true"
	if err := config.UpdateBadIPs(badIPsStr, blockEnabled); err != nil {
		log.Printf("Failed to update BadIPs configuration: %v", err)
	}
}
