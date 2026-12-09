package sonarr

func (s *Server) registerRoutes() {
	s.mux.HandleFunc("GET /ping", s.handlePing)
	s.mux.HandleFunc("HEAD /ping", s.handlePing)
	s.mux.HandleFunc("GET /api", s.handleAPIInfo)

	s.registerSystemRoutes()
	s.registerSeriesRoutes()
	s.registerEpisodeRoutes()
	s.registerReleaseRoutes()
	s.registerQueueHistoryRoutes()
	s.registerProfileRoutes()
	s.registerProviderRoutes()
	s.registerConfigRoutes()

	s.mux.HandleFunc("/", s.handleFallback)
}
