package v3

func (s *Server) registerRoutes() {
	s.mux.HandleFunc("GET /ping", s.handlePing)
	s.mux.HandleFunc("HEAD /ping", s.handlePing)
	s.mux.HandleFunc("GET /api", s.handleAPIInfo)
	s.mux.HandleFunc("GET /api/v3/events", s.handleEvents)

	s.registerSystemRoutes()
	s.registerAuthRoutes()
	s.registerCommandRoutes()
	s.registerConfigRoutes()
	s.registerMovieRoutes()
	s.registerProfileRoutes()
	s.registerIndexerRoutes()
	s.registerDownloadRoutes()
	s.registerQueueHistoryRoutes()
	s.registerNotificationRoutes()
	s.registerWantedRoutes()
	s.registerMigrationRoutes()
	s.registerSubtitleRoutes()

	s.mux.HandleFunc("/", s.handleFallback)
}
