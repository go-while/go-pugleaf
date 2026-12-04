package processor

import (
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/go-while/go-pugleaf/internal/common"
	"github.com/go-while/go-pugleaf/internal/database"
	"github.com/go-while/go-pugleaf/internal/models"
	"github.com/go-while/go-pugleaf/internal/nntp"
)

const fetchRetryBatch = 16

// retryOutcome is what one due retry came to before its row is finished.
type retryOutcome struct {
	retry   database.FetchRetry
	reason  string          // failure text (attempt+1); "" and not queued: the row is done
	article *models.Article // fetched, not yet handed to intake
	queued  bool            // handed to the batch writer: settled by the barrier, then looked up
}

// RetryFetchArticles services a small batch of due Message-IDs even when the
// group's forward cursor is already caught up.
//
// The due articles (at most fetchRetryBatch) are fetched first, then handed to the batch
// writer together and settled by one commit barrier, so the batch writer writes them in one
// batch instead of one batch per article. Only then is each row finished: a stored article
// deletes its row (never before it is committed), a failed one counts an attempt and waits
// database.FetchRetryBackoff, one refused by intake is dropped, one the provider does not
// have (430/451) is dropped.
//
// No connection to the provider (nntp.ErrNoConnection) or an expired login (480) ends the
// fetching: the row that hit it and the rows not tried yet stay as they are (no attempt is
// counted: nothing was asked for), what was fetched before is still stored and finished, and
// the error is returned.
func (proc *Processor) RetryFetchArticles(group string, progress *database.ProgressDB, stop <-chan struct{}) error {
	provider := proc.Pool.Backend.Provider.Name
	due, err := progress.DueFetchRetries(provider, group, time.Now(), fetchRetryBatch)
	if err != nil || len(due) == 0 {
		return err
	}
	groupDB, err := proc.DB.GetGroupDB(group)
	if err != nil {
		return err
	}
	defer groupDB.Return()

	// 1. fetch every due article; intake comes after, for all of them at once
	outcomes := make([]retryOutcome, 0, len(due))
	var stopErr error // no connection or an expired login: the rest is not tried
	for _, retry := range due {
		if fetchRetryStopped(stop) {
			return fmt.Errorf("fetch retry interrupted")
		}
		article, err := proc.fetchRetryArticle(groupDB, retry.MessageID)
		if fetchRetryStopped(stop) {
			return fmt.Errorf("fetch retry interrupted")
		}
		if errors.Is(err, nntp.ErrAuthRequired) || errors.Is(err, nntp.ErrNoConnection) {
			stopErr = err // affects the whole group; this row stays untouched
			log.Printf("[FETCHER] %s/%s retries stopped at %s: %v", provider, group, retry.MessageID, err)
			break
		}
		o := retryOutcome{retry: retry, article: article}
		if err != nil {
			o.reason = err.Error()
		}
		outcomes = append(outcomes, o)
	}

	// 2. hand the fetched articles to the batch writer together, behind one mark
	mark := proc.DB.Batch.CommitMark(group)
	queued := 0
	for i := range outcomes {
		o := &outcomes[i]
		if o.article == nil {
			continue
		}
		_, err := proc.ProcessArticle(o.article, group, true)
		o.article = nil
		switch {
		case errors.Is(err, common.ErrIntakeRejected):
			// downloaded but refused by intake: it would be refused again on every run, so
			// the row is dropped, as the forward path skips a rejected article
			log.Printf("[FETCHER] %s/%s retry of %s rejected by intake, dropped from the retry list: %v", provider, group, o.retry.MessageID, err)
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
				o.reason = werr.Error()
				continue
			}
			stored, err := groupDB.LookupMsgIdInArticlesDB(o.retry.MessageID)
			switch {
			case err != nil:
				o.reason = err.Error()
			case !stored:
				o.reason = fmt.Sprintf("article %s was not stored in %s", o.retry.MessageID, group)
			}
		}
	}

	// 4. finish every row that was tried
	for _, o := range outcomes {
		if o.reason != "" {
			log.Printf("[FETCHER] %s/%s retry of %s failed (attempt %d), tried again in %v: %s", provider, group, o.retry.MessageID, o.retry.Attempts+1, database.FetchRetryBackoff(o.retry.Attempts+1), o.reason)
		}
		if err := progress.FinishFetchRetry(provider, group, o.retry, o.reason, time.Now()); err != nil {
			return err
		}
	}
	return stopErr
}

func fetchRetryStopped(stop <-chan struct{}) bool {
	select {
	case <-stop:
		return true
	default:
		return common.WantShutdown()
	}
}

// fetchRetryArticle fetches one retry article. It returns (nil, nil) when nothing is left to
// do (already stored, or the provider answers 430/451) and the article when it must go to
// intake.
func (proc *Processor) fetchRetryArticle(groupDB *database.GroupDB, id string) (*models.Article, error) {
	stored, err := groupDB.LookupMsgIdInArticlesDB(id)
	if err != nil || stored {
		return nil, err
	}
	article, err := proc.Pool.GetArticle(&id, true)
	if errors.Is(err, nntp.ErrArticleNotFound) || errors.Is(err, nntp.ErrArticleRemoved) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if article == nil || article.MessageID != id {
		return nil, fmt.Errorf("upstream did not return article %s", id)
	}
	if mid := fetchedMsgIDHeader(article.HeadersJSON); mid != "" && mid != id {
		return nil, fmt.Errorf("upstream returned Message-ID %s for %s", mid, id)
	}
	return article, nil
}
