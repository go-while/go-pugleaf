package processor

import (
	"errors"
	"fmt"
	"log"
	"slices"
	"time"

	"github.com/go-while/go-pugleaf/internal/common"
	"github.com/go-while/go-pugleaf/internal/database"
	"github.com/go-while/go-pugleaf/internal/models"
	"github.com/go-while/go-pugleaf/internal/nntp"
)

// fetchRetryBatch is how many retries are fetched and then stored together (retryFetchBatch).
const fetchRetryBatch = 16

// retryOutcome is what one due retry came to before its row is finished.
type retryOutcome struct {
	retry   database.FetchRetry
	reason  string          // failure text (attempt+1); "" and not queued: the row is done
	article *models.Article // fetched, not yet handed to intake
	id      string          // the message-id it is stored under (fetchListed)
	queued  bool            // handed to the batch writer: settled by the barrier, then looked up
	local   bool            // a local failure (lookup, commit barrier): the row stays as it is
}

// errRetryLocal marks a retry failure of this side (a group DB lookup), not of the article:
// it counts no attempt.
var errRetryLocal = errors.New("local failure")

// RetryFetchArticles tries every due Message-ID of the group once, even when the group's
// forward cursor is already caught up, fetchRetryBatch at a time (retryFetchBatch). An error of
// one batch ends the pass: the rest stays due.
func (proc *Processor) RetryFetchArticles(group string, progress *database.ProgressDB, stop <-chan struct{}) error {
	provider := proc.Pool.Backend.Provider.Name
	due, err := progress.DueFetchRetries(provider, group, time.Now(), -1) // no LIMIT
	if err != nil || len(due) == 0 {
		return err
	}
	groupDB, err := proc.DB.GetGroupDB(group)
	if err != nil {
		return err
	}
	defer groupDB.Return()
	log.Printf("[FETCHER] %s/%s: trying %d waiting article(s) again", provider, group, len(due))
	for batch := range slices.Chunk(due, fetchRetryBatch) {
		if err := proc.retryFetchBatch(groupDB, provider, group, batch, progress, stop); err != nil {
			return err
		}
	}
	return nil
}

// retryFetchBatch tries the retries due once.
//
// The due articles are fetched first, then handed to the batch
// writer together and settled by one commit barrier, so the batch writer writes them in one
// batch instead of one batch per article. Only then is each row finished: a stored article
// deletes its row (never before it is committed), a failed one counts an attempt and waits
// database.FetchRetryBackoff, one refused by intake is dropped, one the provider does not
// have (430/451) is dropped.
//
// No connection to the provider (nntp.ErrNoConnection), all pool slots busy
// (nntp.ErrPoolWaitTimeout) or an expired login (480) ends the fetching: the row that hit it
// and the rows not tried yet stay as they are (no attempt is counted: nothing was asked for),
// what was fetched before is still stored and finished, and the error is returned. So do
// downloadConsecutiveLimit(1) (the pass fetches one article at a time: 3) ARTICLE timeouts in a
// row with no answer in between. Note: each of those timed-out rows counts its attempt before
// the stop (it was a real ARTICLE exchange that failed), so against a provider that hangs on
// everything every pass moves up to 3 rows one backoff step further; the untried rows stay
// as they are. A local failure (a message-id lookup, a temporary intake or database failure,
// common.ErrIntakeTemporary, or the commit barrier) counts no attempt either: the row stays
// due. stop (closed on shutdown) also closes the connection of a running ARTICLE or of one
// being set up, so the pass returns at once.
func (proc *Processor) retryFetchBatch(groupDB *database.GroupDB, provider, group string, due []database.FetchRetry, progress *database.ProgressDB, stop <-chan struct{}) error {
	// 1. fetch every due article; intake comes after, for all of them at once
	outcomes := make([]retryOutcome, 0, len(due))
	var stopErr error  // the rest is not tried
	var timeoutRun int // ARTICLE timeouts since the last answered one
	for _, retry := range due {
		if fetchRetryStopped(stop) {
			return fmt.Errorf("fetch retry interrupted")
		}
		article, answered, err := proc.fetchRetryArticle(groupDB, group, retry, stop)
		if fetchRetryStopped(stop) || errors.Is(err, nntp.ErrArticleStopped) {
			return fmt.Errorf("fetch retry interrupted")
		}
		if errors.Is(err, nntp.ErrAuthRequired) || errors.Is(err, nntp.ErrNoConnection) || errors.Is(err, nntp.ErrPoolWaitTimeout) {
			stopErr = err // affects the whole group; this row stays untouched
			log.Printf("[FETCHER] %s/%s retries stopped at %s: %v", provider, group, retry.MessageID, err)
			break
		}
		o := retryOutcome{retry: retry, article: article}
		switch {
		case errors.Is(err, errRetryLocal):
			o.local = true
		case err != nil:
			o.reason = err.Error()
		}
		outcomes = append(outcomes, o)
		if errors.Is(err, nntp.ErrArticleTimeout) {
			timeoutRun++
			if timeoutRun >= downloadConsecutiveLimit(1) { // one ARTICLE at a time: 3
				stopErr = err
				log.Printf("[FETCHER] %s/%s retries stopped after %d ARTICLE timeouts in a row: %v", provider, group, timeoutRun, err)
				break
			}
		} else if answered {
			timeoutRun = 0 // only a real upstream answer, not an already stored row
		}
	}

	// 2. hand the fetched articles to the batch writer together, behind one mark
	mark := proc.DB.Batch.CommitMark(group)
	queued := 0
	for i := range outcomes {
		o := &outcomes[i]
		if o.article == nil {
			continue
		}
		o.id = o.article.MessageID
		_, err := proc.ProcessArticle(o.article, group, true)
		o.article = nil
		switch {
		case errors.Is(err, common.ErrIntakeRejected):
			// downloaded but refused by intake: it would be refused again on every run, so
			// the row is dropped, as the forward path skips a rejected article
			log.Printf("[FETCHER] %s/%s retry of %s rejected by intake, dropped from the retry list: %v", provider, group, o.retry.MessageID, err)
		case retryIntakeLocal(err):
			o.local = true // history or database trouble here: no attempt, the row stays due
			log.Printf("[FETCHER] %s/%s retry of %s: temporary intake failure, tried again next run: %v", provider, group, o.retry.MessageID, err)
		case err != nil:
			o.reason = err.Error()
		default:
			o.queued = true
			queued++
		}
	}

	// 3. one commit barrier for the whole set, then one lookup per queued article
	if queued > 0 {
		werr := downloadWaitCommitted(proc.DB.Batch, mark, stop, CommitWaitTimeout)
		if fetchRetryStopped(stop) {
			return fmt.Errorf("fetch retry interrupted")
		}
		for i := range outcomes {
			o := &outcomes[i]
			if !o.queued {
				continue
			}
			if werr != nil {
				o.local = true // the batch writer, not the article: no attempt, still due
				log.Printf("[FETCHER] %s/%s retry of %s not committed, tried again next run: %v", provider, group, o.retry.MessageID, werr)
				continue
			}
			stored, err := groupDB.LookupMsgIdInArticlesDB(o.id)
			switch {
			case err != nil:
				o.local = true
				log.Printf("[FETCHER] %s/%s retry of %s: message-id lookup failed, tried again next run: %v", provider, group, o.retry.MessageID, err)
			case !stored:
				o.reason = fmt.Sprintf("article %s was not stored in %s", o.retry.MessageID, group)
			}
		}
	}

	// 4. finish every row that was tried
	for _, o := range outcomes {
		if o.local {
			continue // a local failure: the row stays as it is, still due
		}
		if o.reason != "" {
			log.Printf("[FETCHER] %s/%s retry of %s failed (attempt %d), tried again in %v: %s", provider, group, o.retry.MessageID, o.retry.Attempts+1, database.FetchRetryBackoff(o.retry.Attempts+1), o.reason)
		}
		if err := progress.FinishFetchRetry(provider, group, o.retry, o.reason, time.Now()); err != nil {
			return err
		}
	}
	return stopErr
}

// retryIntakeLocal reports whether a ProcessArticle error of the retry pass is a failure of
// this side (common.ErrIntakeTemporary: a history or database error), which counts no attempt.
func retryIntakeLocal(err error) bool {
	return errors.Is(err, common.ErrIntakeTemporary)
}

func fetchRetryStopped(stop <-chan struct{}) bool {
	select {
	case <-stop:
		return true
	default:
		return common.WantShutdown()
	}
}

// fetchRetryArticle fetches one retry article. It returns no article and no error when
// nothing is left to do (already stored, or the provider answers 430/451) and the article
// when it must go to intake. answered reports a real upstream ARTICLE answer (an article, or
// 430/451), not an already stored row. A failed lookup wraps errRetryLocal; stop closes a
// running ARTICLE's connection.
func (proc *Processor) fetchRetryArticle(groupDB *database.GroupDB, group string, retry database.FetchRetry, stop <-chan struct{}) (article *models.Article, answered bool, err error) {
	id := retry.MessageID
	stored, err := groupDB.LookupMsgIdInArticlesDB(id)
	if err != nil {
		return nil, false, fmt.Errorf("%w: message-id lookup of %s: %v", errRetryLocal, id, err)
	}
	if stored {
		return nil, false, nil // no upstream contact
	}
	article, err = fetchListed(proc.Pool, &id, group, retry.Num, stop)
	if errors.Is(err, nntp.ErrArticleNotFound) || errors.Is(err, nntp.ErrArticleRemoved) {
		return nil, true, nil
	}
	if err != nil {
		return nil, false, err
	}
	if article == nil {
		return nil, true, fmt.Errorf("upstream did not return article %s", id)
	}
	if mid := fetchedMsgIDHeader(article.HeadersJSON); mid != "" && !sameMessageID(mid, article.MessageID) {
		return nil, true, fmt.Errorf("upstream returned Message-ID %s for %s", mid, id)
	}
	return article, true, nil
}
