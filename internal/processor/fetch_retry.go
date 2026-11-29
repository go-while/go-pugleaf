package processor

import (
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/go-while/go-pugleaf/internal/common"
	"github.com/go-while/go-pugleaf/internal/database"
	"github.com/go-while/go-pugleaf/internal/nntp"
)

const fetchRetryBatch = 16

// RetryFetchArticles services a small batch of due Message-IDs even when the
// group's forward cursor is already caught up.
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
	for _, retry := range due {
		if fetchRetryStopped(stop) {
			return fmt.Errorf("fetch retry interrupted")
		}
		err := proc.retryFetchArticle(group, groupDB, retry.MessageID, stop)
		if fetchRetryStopped(stop) {
			return fmt.Errorf("fetch retry interrupted")
		}
		if errors.Is(err, nntp.ErrAuthRequired) {
			return err // an expired login affects the whole group
		}
		var reason string
		switch {
		case errors.Is(err, common.ErrIntakeRejected):
			// downloaded but refused by intake: it would be refused again on every run, so
			// the row is dropped, as the forward path skips a rejected article
			log.Printf("[FETCHER] %s/%s retry of %s rejected by intake, dropped from the retry list: %v", provider, group, retry.MessageID, err)
		case err != nil:
			reason = err.Error()
			log.Printf("[FETCHER] %s/%s retry of %s failed (attempt %d), tried again next run: %s", provider, group, retry.MessageID, retry.Attempts+1, reason)
		}
		if err := progress.FinishFetchRetry(provider, group, retry, reason, time.Now()); err != nil {
			return err
		}
	}
	return nil
}

func fetchRetryStopped(stop <-chan struct{}) bool {
	select {
	case <-stop:
		return true
	default:
		return common.WantShutdown()
	}
}

func (proc *Processor) retryFetchArticle(group string, groupDB *database.GroupDB, id string, stop <-chan struct{}) error {
	stored, err := groupDB.LookupMsgIdInArticlesDB(id)
	if err != nil || stored {
		return err
	}
	article, err := proc.Pool.GetArticle(&id, true)
	if errors.Is(err, nntp.ErrArticleNotFound) || errors.Is(err, nntp.ErrArticleRemoved) {
		return nil
	}
	if err != nil {
		return err
	}
	if article == nil || article.MessageID != id {
		return fmt.Errorf("upstream did not return article %s", id)
	}
	if mid := fetchedMsgIDHeader(article.HeadersJSON); mid != "" && mid != id {
		return fmt.Errorf("upstream returned Message-ID %s for %s", mid, id)
	}
	mark := proc.DB.Batch.CommitMark(group)
	if _, err := proc.ProcessArticle(article, group, true); err != nil {
		return err
	}
	if err := downloadWaitCommitted(proc.DB.Batch, mark, stop, CommitWaitTimeout); err != nil {
		return err
	}
	stored, err = groupDB.LookupMsgIdInArticlesDB(id)
	if err != nil {
		return err
	}
	if !stored {
		return fmt.Errorf("article %s was not stored in %s", id, group)
	}
	return nil
}
