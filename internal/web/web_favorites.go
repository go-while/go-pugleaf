package web

// Favorite newsgroups (plan web-redesign): GET /favorites and the POST /favorites/* forms.
// Filled by the favorites-ui slice; wave 0 only reserves the routes' place in setupRoutes.

// setupFavoritesRoutes registers the favorites routes. It runs before the section fallback
// mux ("favorites" is in knownNonSectionPaths).
func (s *WebServer) setupFavoritesRoutes() {}
