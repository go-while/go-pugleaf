package web

// Reader routes of the 3-pane view (plan web-redesign): /groups/{g}/threads/{root} and
// /nav/tree. Filled by the reader-list slice; wave 0 only reserves their place in setupRoutes.

// setupReaderRoutes registers the reader routes. It runs before the section fallback mux
// ("nav" is in knownNonSectionPaths).
func (s *WebServer) setupReaderRoutes() {}
