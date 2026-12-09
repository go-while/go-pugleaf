package web

// Reader routes of the 3-pane view (plan web-redesign): /groups/{g}/threads/{root} and
// /nav/tree. /groups/{g} itself (groupPage) and the legacy /groups/{g}/threads and
// /groups/{g}/tree/{root} routes stay registered in setupRoutes; their handlers serve the
// reader or redirect to it.

// setupReaderRoutes registers the reader routes. It runs before the section fallback mux
// ("nav" is in knownNonSectionPaths).
func (s *WebServer) setupReaderRoutes() {
	s.Router.GET("/groups/{group}/threads/{threadRoot}", s.readerThreadPage) // thread view (canonical thread URL)
	s.Router.GET("/nav/tree", s.navTreeFragment)                             // sidebar tree level (fragment)
}
