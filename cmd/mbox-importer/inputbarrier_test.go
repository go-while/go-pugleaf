package main

import (
	"testing"

	"github.com/go-while/go-pugleaf/internal/database"
	"github.com/go-while/go-pugleaf/internal/models"
)

// TestMboxInputBarrierSameGroup: two inputs hand articles to the same group (-parallel); each
// endInput returns only after the articles of its own input are committed.
func TestMboxInputBarrierSameGroup(t *testing.T) {
	miNeedDB(t)
	miSetup(t)
	miWithDB(t, t.TempDir(), func(db *database.Database) {
		proc, err := miNewProcessor(db, 7)
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := proc.Close(); err != nil {
				t.Errorf("processor close: %v", err)
			}
		}()
		sink := newProcessorSink(db, proc, make(chan struct{}))
		const group = "t.mbox.barrier.same"
		ids := []string{"<a@barrier.test.invalid>", "<b@barrier.test.invalid>"}
		var inputs []inputSink
		for _, id := range ids {
			in := sink.beginInput()
			stored, _, err := in.Handle(id, func() (*models.Article, error) {
				return buildArticle(id, []string{
					"Path: test.invalid!not-for-mail",
					"From: Tester <tester@example.invalid>",
					"Newsgroups: " + group,
					"Subject: Input barrier test",
					"Date: Tue, 24 Jun 2003 19:30:12 +0200",
					"Message-ID: " + id,
				}, []string{"body"})
			}, group)
			if err != nil || !stored {
				t.Fatalf("handle %s: stored=%t err=%v", id, stored, err)
			}
			inputs = append(inputs, in)
		}
		// the later input first: its wait must not cover the other input's article, and the
		// other input's wait must still cover its own
		for i := len(inputs) - 1; i >= 0; i-- {
			if err := inputs[i].endInput(testWait); err != nil {
				t.Fatalf("endInput %s: %v", ids[i], err)
			}
			if !miStoredIn(t, db, group, ids[i]) {
				t.Errorf("%s not stored when its endInput returned", ids[i])
			}
		}
	})
}
