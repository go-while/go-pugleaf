package processor

import (
	"fmt"
	"log"
	"maps"
	"strings"
	"sync"
	"time"

	"github.com/go-while/go-pugleaf/internal/database"
	"github.com/go-while/go-pugleaf/internal/models"
)

// postQueueSourceWait bounds how long the post queue waits for the newsgroups that took a
// web post to commit it before it records the newsgroup to post it from (storedSource; a
// var for tests).
var postQueueSourceWait = 10 * time.Second

// PostQueueWorker processes articles from the web posting queue
type PostQueueWorker struct {
	processor *Processor
	stopCh    chan struct{}
	done      chan struct{}
	startOnce sync.Once
	stopOnce  sync.Once
}

// NewPostQueueWorker creates a new post queue worker
func (processor *Processor) NewPostQueueWorker() *PostQueueWorker {
	return &PostQueueWorker{
		processor: processor,
		stopCh:    make(chan struct{}),
		done:      make(chan struct{}),
	}
}

// Start begins processing articles from the post queue
func (w *PostQueueWorker) Start() {
	log.Printf("PostQueueWorker: Starting worker")
	w.startOnce.Do(func() { go w.processLoop() })
}

// Stop gracefully stops the worker
func (w *PostQueueWorker) Stop() {
	log.Printf("PostQueueWorker: Stopping worker")
	w.stopOnce.Do(func() { close(w.stopCh) })
	w.Start()
	<-w.done
}

// processLoop is the main processing loop that reads from the queue
func (w *PostQueueWorker) processLoop() {
	defer close(w.done)
	for {
		select {
		case <-w.stopCh:
			for {
				select {
				case article := <-models.PostQueueChannel:
					w.processQueuedArticle(article)
				default:
					return
				}
			}
		case article := <-models.PostQueueChannel:
			w.processQueuedArticle(article)
		}
	}
}

func (w *PostQueueWorker) processQueuedArticle(article *models.Article) {
	if article == nil {
		return
	}
	log.Printf("PostQueueWorker: Processing article %s", article.MessageID)
	if err := w.pre_processArticle(article); err != nil {
		log.Printf("PostQueueWorker: Error processing article %s: %v", article.MessageID, err)
	} else {
		log.Printf("PostQueueWorker: Successfully processed article %s", article.MessageID)
	}
}

// ProcessArticle processes a single article from the queue
func (w *PostQueueWorker) pre_processArticle(article *models.Article) error {
	// Get newsgroups from the article's headers
	newsgroupsHeader, exists := article.Headers["newsgroups"]
	if !exists || len(newsgroupsHeader) == 0 {
		log.Printf("PostQueueWorker: Article %s has no newsgroups header", article.MessageID)
		return nil
	}

	// Parse newsgroups (comma-separated)
	newsgroups := parseNewsgroups(newsgroupsHeader[0])
	if len(newsgroups) == 0 {
		log.Printf("PostQueueWorker: Article %s has no valid newsgroups", article.MessageID)
		return nil
	}

	log.Printf("PostQueueWorker: Processing article %s for newsgroups: %v", article.MessageID, newsgroups)
	// commit marks before the captures, which ProcessArticle counts (storedSource waits)
	marks := make(map[string]database.CommitMark, len(newsgroups))
	for _, newsgroup := range newsgroups {
		marks[newsgroup] = w.processor.DB.Batch.CommitMark(newsgroup)
	}
	errs := 0
	var took []string // the newsgroups that took the post, in order
	// Process the article for each newsgroup
	for _, newsgroup := range newsgroups {
		// copy article; each copy gets its own Headers map: ProcessArticle drops its
		// reference, and a shared map must stay intact for the next copy (A-intake-5)
		copiedArticle := &models.Article{
			MessageID:   article.MessageID,
			Subject:     article.Subject,
			FromHeader:  article.FromHeader,
			DateSent:    article.DateSent,
			DateString:  article.DateString,
			References:  article.References,
			Bytes:       article.Bytes,
			Lines:       article.Lines,
			HeadersJSON: article.HeadersJSON,
			BodyText:    article.BodyText,
			Path:        article.Path,
			Headers:     maps.Clone(article.Headers),
			IsThrRoot:   article.IsThrRoot,
			IsReply:     article.IsReply,
			RefSlice:    article.RefSlice,
			// injected here, like a POST: a refusal of this copy is never remembered as a
			// reject (plan nntp-peering, rememberBulkReject). The bulk path of ProcessArticle
			// applies no POST-only group policy, so nothing else changes.
			Posted: true,
		}
		ok, err := w.processArticleForNewsgroup(copiedArticle, newsgroup)
		if err != nil {
			errs++
			log.Printf("PostQueueWorker: Error processing article %s for newsgroup %s: %v",
				article.MessageID, newsgroup, err)
			// Continue with other newsgroups even if one fails
		} else if ok {
			took = append(took, newsgroup)
		}
	}
	if errs == len(newsgroups) {
		return fmt.Errorf("failed to process article %s for all newsgroups", article.MessageID)
	}
	if len(took) == 0 {
		log.Printf("PostQueueWorker: Article %s was taken by no newsgroup (all inactive), not queued for posting", article.MessageID)
		return nil
	}
	// the post queue reads the post from this newsgroup only
	source := w.storedSource(took, marks, article.MessageID)
	// Record in post_queue table for tracking
	// Get newsgroup ID
	newsgroupModel, err := w.processor.DB.GetNewsgroupByName(source)
	if err != nil {
		log.Printf("Warning: Failed to get newsgroup %s for post queue recording: %v", source, err)
		return fmt.Errorf("failed to get newsgroup %s: %v", source, err)
	}

	// Insert into post_queue table
	err = w.processor.DB.InsertPostQueueEntry(newsgroupModel.ID, article.MessageID)
	if err != nil {
		log.Printf("Warning: Failed to insert post_queue entry for newsgroup %s, message_id %s: %v",
			source, article.MessageID, err)
	}
	return nil
}

// storedSource returns the first newsgroup of took whose database holds the post once its
// write committed; the waits share postQueueSourceWait and, as in ProcessPostedArticle, the
// row decides. A newsgroup whose write is delayed or dropped is passed over when another one
// stored the post. With no copy confirmed in time it returns took[0], whose write may still
// commit: the post queue gives fresh posts time to appear.
func (w *PostQueueWorker) storedSource(took []string, marks map[string]database.CommitMark, messageID string) string {
	deadline := time.Now().Add(postQueueSourceWait)
	// all in one tick of the batch writer: a group whose write waits for its database (a long
	// maintenance write) must not keep the others from being written while it is waited for
	w.processor.DB.Batch.RequestFlush(took...)
	for _, group := range took {
		if remaining := time.Until(deadline); remaining > 0 {
			// a timeout, stop or drop answers nothing here: the row does
			_ = postWaitCommitted(w.processor.DB.Batch, marks[group], w.stopCh, remaining)
		}
		if stored, err := postArticleStored(w.processor, group, messageID); err == nil && stored {
			return group
		}
	}
	log.Printf("PostQueueWorker: no newsgroup confirmed article %s within %v, queued from %s", messageID, postQueueSourceWait, took[0])
	return took[0]
}

// processArticleForNewsgroup processes an article for a specific newsgroup; took is false
// when the newsgroup is not active (skipped).
func (w *PostQueueWorker) processArticleForNewsgroup(article *models.Article, newsgroup string) (took bool, err error) {
	// Get newsgroup from database
	ng, err := w.processor.DB.GetNewsgroupByName(newsgroup)
	if err != nil {
		return false, err
	}

	if !ng.Active {
		log.Printf("PostQueueWorker: Newsgroup %s is not active, skipping", newsgroup)
		return false, nil
	}

	// Get group database connection
	groupDB, err := w.processor.DB.GetGroupDB(newsgroup)
	if err != nil {
		return false, err
	}
	defer groupDB.Return()

	// Use the existing threading function to process the article
	// This will handle all the threading logic, database insertion, etc.
	//log.Printf("PostQueueWorker: Threading article %s in newsgroup %s", article.MessageID, newsgroup)

	// Process through the threading system using the processor's method
	_, err = w.processor.ProcessArticle(article, newsgroup, true)
	if err != nil {
		return false, err
	}

	log.Printf("PostQueueWorker: sent article %s in newsgroup %s to ProcessArticle", article.MessageID, newsgroup)
	return true, nil
}

// parseNewsgroups parses a comma-separated list of newsgroups.
// It stays a split-only parser (comma + trim) on purpose: the web validated the names
// before queueing, and a strict parser must never drop a web post silently. The NNTP
// intake splitters (processor non-bulk path and nntp) both use common.ParseNewsgroups
// (INT-3); this queue keeps its documented split.
func parseNewsgroups(newsgroupsStr string) []string {
	if newsgroupsStr == "" {
		return nil
	}

	// Split by comma and clean up
	parts := strings.Split(newsgroupsStr, ",")
	var newsgroups []string
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part != "" {
			newsgroups = append(newsgroups, part)
		}
	}
	return newsgroups
}
