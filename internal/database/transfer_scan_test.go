package database

import (
	"context"
	"testing"

	"github.com/go-while/go-pugleaf/internal/models"
)

func TestTransferScanClosesOnGroupOpenFailure(t *testing.T) {
	d := &Database{}
	out := make(chan []*string)
	err := d.GetMessageIDsWithDateFilter(context.Background(), &models.Newsgroup{Name: "test.transfer"}, nil, nil, 1, out)
	if err == nil {
		t.Fatal("expected group open failure")
	}
	select {
	case _, ok := <-out:
		if ok {
			t.Fatal("group scan returned a result after open failure")
		}
	default:
		t.Fatal("scan returned and left the results channel open")
	}
}
