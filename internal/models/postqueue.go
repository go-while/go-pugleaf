package models

import "sync"

// PostQueueChannel is the global channel for articles posted from web interface
// This channel is used to pass articles from the web interface to the processor
// for background processing and insertion into the NNTP system
var PostQueueChannel = make(chan *Article, 100)

var postQueueMu sync.Mutex
var postQueueClosed bool

// TryEnqueueWebPost queues a post only while the web worker accepts new items.
func TryEnqueueWebPost(article *Article) bool {
	postQueueMu.Lock()
	defer postQueueMu.Unlock()
	if postQueueClosed {
		return false
	}
	select {
	case PostQueueChannel <- article:
		return true
	default:
		return false
	}
}

// StopAcceptingWebPosts seals intake before the web worker drains the queue.
func StopAcceptingWebPosts() {
	postQueueMu.Lock()
	defer postQueueMu.Unlock()
	postQueueClosed = true
}
