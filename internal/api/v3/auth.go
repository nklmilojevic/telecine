package v3

import (
	"crypto/subtle"
	"errors"
	"mime"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/nklmilojevic/telecine/internal/config"
)

const (
	sessionDurationDefault  = 7 * 24 * time.Hour
	sessionDurationRemember = 30 * 24 * time.Hour
	minPasswordLength       = 4
	maxUsernameLength       = 128
	maxLoginFailures        = 10
	loginFailureWindow      = time.Minute
)

// AuthState captures a snapshot of live authentication configuration.
type AuthState struct {
	Method       string
	Username     string
	PasswordHash string
}

type authStatusResponse struct {
	Authenticated  bool   `json:"authenticated"`
	HasCredentials bool   `json:"hasCredentials"`
	AuthMethod     string `json:"authMethod"`
	Username       string `json:"username"`
}

type authSetupRequest struct {
	Username   string `json:"username"`
	Password   string `json:"password"`
	RememberMe bool   `json:"rememberMe"`
}

type authLoginRequest struct {
	Username   string `json:"username"`
	Password   string `json:"password"`
	RememberMe bool   `json:"rememberMe"`
}

type authCredentialsRequest struct {
	Username   *string `json:"username"`
	Password   *string `json:"password"`
	AuthMethod *string `json:"authMethod"`
}

func (s *Server) registerAuthRoutes() {
	s.mux.HandleFunc("GET /api/v3/auth/status", s.handleAuthStatus)
	s.mux.HandleFunc("POST /api/v3/auth/setup", s.handleAuthSetup)
	s.mux.HandleFunc("POST /api/v3/auth/login", s.handleAuthLogin)
	s.mux.HandleFunc("POST /api/v3/auth/logout", s.handleAuthLogout)
	s.mux.HandleFunc("PUT /api/v3/auth/credentials", s.handleUpdateAuthCredentials)
}

// CurrentAuthState returns the live authentication configuration in a concurrency-safe manner.
func (s *Server) CurrentAuthState() AuthState {
	s.authMu.RLock()
	defer s.authMu.RUnlock()
	return AuthState{
		Method:       s.authMethod,
		Username:     s.authUsername,
		PasswordHash: s.authPasswordHash,
	}
}

func (s *Server) setAuthState(method, username, passwordHash string) {
	s.authMu.Lock()
	s.authMethod = method
	s.authUsername = username
	s.authPasswordHash = passwordHash
	if s.cfg != nil {
		s.cfg.AuthMethod = method
		s.cfg.AuthUsername = username
		s.cfg.AuthPasswordHash = passwordHash
	}
	s.authMu.Unlock()

	if s.redactor != nil && passwordHash != "" {
		s.redactor.AddSecrets(passwordHash)
	}
}

// ValidateBrowserSession reports whether r is authorized by auth_method ("none" or "external")
// or by a valid signed telecine_session cookie.
func (s *Server) ValidateBrowserSession(r *http.Request) bool {
	if r == nil {
		return false
	}
	state := s.CurrentAuthState()
	if state.Method == config.AuthMethodNone || state.Method == config.AuthMethodExternal {
		return true
	}
	if state.Username == "" || state.PasswordHash == "" {
		return false
	}
	cookie, err := r.Cookie(config.SessionCookieName)
	if err != nil || cookie == nil || cookie.Value == "" {
		return false
	}
	secret := config.SessionSecret(s.currentAPIKey(), state.PasswordHash)
	return config.VerifySessionToken(cookie.Value, state.Username, secret, s.nowFn())
}

func (s *Server) isRequestAuthenticated(r *http.Request) bool {
	if config.VerifyAPIKey(extractAPIKey(r), s.currentAPIKey()) {
		return true
	}
	if s.sessionValidator != nil {
		return s.sessionValidator(r)
	}
	return s.ValidateBrowserSession(r)
}

func (s *Server) handleAuthStatus(w http.ResponseWriter, r *http.Request) {
	state := s.CurrentAuthState()
	hasCreds := state.Username != "" && state.PasswordHash != ""
	authenticated := s.isRequestAuthenticated(r)
	username := ""
	if authenticated {
		username = state.Username
	}
	writeJSON(w, http.StatusOK, authStatusResponse{
		Authenticated:  authenticated,
		HasCredentials: hasCreds,
		AuthMethod:     state.Method,
		Username:       username,
	})
}

func (s *Server) handleAuthSetup(w http.ResponseWriter, r *http.Request) {
	var req authSetupRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}

	username, err := validateUsername(req.Username)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}
	if err := validateNewPassword(req.Password); err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}

	s.authWriteMu.Lock()
	defer s.authWriteMu.Unlock()

	cur := s.CurrentAuthState()
	if cur.Username != "" && cur.PasswordHash != "" {
		writeError(w, http.StatusConflict, "Account is already configured", s.redactor)
		return
	}

	hash, err := config.HashPassword(req.Password)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}

	if s.configPath != "" {
		if err := config.SaveAuthCredentials(s.configPath, username, hash, config.AuthMethodForms); err != nil {
			writeError(w, http.StatusInternalServerError, "Failed to persist credentials", s.redactor)
			return
		}
	}
	s.setAuthState(config.AuthMethodForms, username, hash)

	s.setSessionCookie(w, r, username, hash, req.RememberMe)
	writeJSON(w, http.StatusOK, authStatusResponse{
		Authenticated:  true,
		HasCredentials: true,
		AuthMethod:     config.AuthMethodForms,
		Username:       username,
	})
}

func (s *Server) handleAuthLogin(w http.ResponseWriter, r *http.Request) {
	ip := clientIP(r)
	if s.loginLimiter != nil && s.loginLimiter.isLimited(ip) {
		w.Header().Set("Retry-After", "60")
		writeError(w, http.StatusTooManyRequests, "Too many failed login attempts", s.redactor)
		return
	}

	req, err := parseLoginRequest(w, r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}

	username := strings.TrimSpace(req.Username)
	state := s.CurrentAuthState()
	hasCreds := state.Username != "" && state.PasswordHash != ""

	userMatch := subtle.ConstantTimeCompare([]byte(username), []byte(state.Username)) == 1
	passMatch := config.VerifyPassword(req.Password, state.PasswordHash)

	if !hasCreds || !userMatch || !passMatch {
		if s.loginLimiter != nil {
			s.loginLimiter.recordFailure(ip)
		}
		writeError(w, http.StatusUnauthorized, "Invalid username or password", s.redactor)
		return
	}

	if s.loginLimiter != nil {
		s.loginLimiter.reset(ip)
	}
	s.setSessionCookie(w, r, state.Username, state.PasswordHash, req.RememberMe)
	writeJSON(w, http.StatusOK, authStatusResponse{
		Authenticated:  true,
		HasCredentials: true,
		AuthMethod:     state.Method,
		Username:       state.Username,
	})
}

func (s *Server) handleAuthLogout(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name:     config.SessionCookieName,
		Value:    "",
		Path:     "/",
		Expires:  time.Unix(0, 0).UTC(),
		MaxAge:   -1,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   isHTTPSRequest(r),
	})
	writeJSON(w, http.StatusOK, map[string]bool{
		"authenticated": false,
	})
}

func (s *Server) handleUpdateAuthCredentials(w http.ResponseWriter, r *http.Request) {
	var req authCredentialsRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
		return
	}

	s.authWriteMu.Lock()
	defer s.authWriteMu.Unlock()

	cur := s.CurrentAuthState()
	nextMethod := cur.Method
	if req.AuthMethod != nil {
		norm, ok := config.NormalizeAuthMethod(*req.AuthMethod)
		if !ok {
			writeError(w, http.StatusBadRequest, "authMethod must be one of: forms, none, external", s.redactor)
			return
		}
		nextMethod = norm
	}

	nextUsername := cur.Username
	if req.Username != nil {
		trimmed := strings.TrimSpace(*req.Username)
		if trimmed == "" {
			if nextMethod == config.AuthMethodForms {
				writeError(w, http.StatusBadRequest, "username must not be empty", s.redactor)
				return
			}
			nextUsername = ""
		} else {
			validated, err := validateUsername(trimmed)
			if err != nil {
				writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
				return
			}
			nextUsername = validated
		}
	}

	nextHash := cur.PasswordHash
	if req.Password != nil && *req.Password != "" {
		if err := validateNewPassword(*req.Password); err != nil {
			writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
			return
		}
		hashed, err := config.HashPassword(*req.Password)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error(), s.redactor)
			return
		}
		nextHash = hashed
	}

	if nextMethod == config.AuthMethodForms && (nextUsername == "" || nextHash == "") {
		writeError(w, http.StatusBadRequest, "username and password are required for forms authentication", s.redactor)
		return
	}

	if s.configPath != "" {
		if err := config.SaveAuthCredentials(s.configPath, nextUsername, nextHash, nextMethod); err != nil {
			writeError(w, http.StatusInternalServerError, "Failed to persist credentials", s.redactor)
			return
		}
	}
	s.setAuthState(nextMethod, nextUsername, nextHash)

	if _, err := r.Cookie(config.SessionCookieName); err == nil && nextUsername != "" && nextHash != "" {
		s.setSessionCookie(w, r, nextUsername, nextHash, false)
	}

	writeJSON(w, http.StatusOK, authStatusResponse{
		Authenticated:  true,
		HasCredentials: nextUsername != "" && nextHash != "",
		AuthMethod:     nextMethod,
		Username:       nextUsername,
	})
}

func (s *Server) setSessionCookie(w http.ResponseWriter, r *http.Request, username, passwordHash string, rememberMe bool) {
	dur := sessionDurationDefault
	if rememberMe {
		dur = sessionDurationRemember
	}
	expiresAt := s.nowFn().UTC().Add(dur)
	secret := config.SessionSecret(s.currentAPIKey(), passwordHash)
	token := config.SignSessionToken(username, secret, expiresAt)
	http.SetCookie(w, &http.Cookie{
		Name:     config.SessionCookieName,
		Value:    token,
		Path:     "/",
		Expires:  expiresAt,
		MaxAge:   int(dur.Seconds()),
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   isHTTPSRequest(r),
	})
}

func parseLoginRequest(w http.ResponseWriter, r *http.Request) (authLoginRequest, error) {
	ct := r.Header.Get("Content-Type")
	if mediaType, _, err := mime.ParseMediaType(ct); err == nil && mediaType == "application/x-www-form-urlencoded" {
		r.Body = http.MaxBytesReader(w, r.Body, maxJSONBodyBytes)
		if err := r.ParseForm(); err != nil {
			return authLoginRequest{}, errors.New("invalid form body")
		}
		remRaw := strings.TrimSpace(r.PostForm.Get("rememberMe"))
		remember := strings.EqualFold(remRaw, "true") || remRaw == "1" || strings.EqualFold(remRaw, "on")
		return authLoginRequest{
			Username:   r.PostForm.Get("username"),
			Password:   r.PostForm.Get("password"),
			RememberMe: remember,
		}, nil
	}

	var req authLoginRequest
	if err := decodeJSON(r, &req); err != nil {
		return authLoginRequest{}, err
	}
	return req, nil
}

func validateUsername(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", errors.New("username must not be empty")
	}
	if len(trimmed) > maxUsernameLength {
		return "", errors.New("username is too long")
	}
	if strings.ContainsAny(trimmed, "\r\n\x00") {
		return "", errors.New("username contains invalid characters")
	}
	return trimmed, nil
}

func validateNewPassword(password string) error {
	if strings.TrimSpace(password) == "" || len(password) < minPasswordLength {
		return errors.New("password must be at least 4 characters")
	}
	if len(password) > 1024 {
		return errors.New("password is too long")
	}
	return nil
}

func isHTTPSRequest(r *http.Request) bool {
	if r == nil {
		return false
	}
	if r.TLS != nil {
		return true
	}
	return strings.EqualFold(strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")), "https")
}

func clientIP(r *http.Request) string {
	if r == nil {
		return ""
	}
	host, _, err := net.SplitHostPort(strings.TrimSpace(r.RemoteAddr))
	if err == nil && host != "" {
		return host
	}
	return strings.TrimSpace(r.RemoteAddr)
}

type loginRateLimiter struct {
	mu       sync.Mutex
	nowFn    func() time.Time
	failures map[string][]time.Time
}

func newLoginRateLimiter(nowFn func() time.Time) *loginRateLimiter {
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	return &loginRateLimiter{
		nowFn:    nowFn,
		failures: make(map[string][]time.Time),
	}
}

func (l *loginRateLimiter) isLimited(ip string) bool {
	if ip == "" {
		return false
	}
	now := l.nowFn()
	cutoff := now.Add(-loginFailureWindow)

	l.mu.Lock()
	defer l.mu.Unlock()

	recent := pruneTimes(l.failures[ip], cutoff)
	if len(recent) == 0 {
		delete(l.failures, ip)
		return false
	}
	l.failures[ip] = recent
	return len(recent) >= maxLoginFailures
}

func (l *loginRateLimiter) recordFailure(ip string) {
	if ip == "" {
		return
	}
	now := l.nowFn()
	cutoff := now.Add(-loginFailureWindow)

	l.mu.Lock()
	defer l.mu.Unlock()

	if len(l.failures) > 1024 {
		for k, times := range l.failures {
			if len(pruneTimes(times, cutoff)) == 0 {
				delete(l.failures, k)
			}
		}
	}
	recent := pruneTimes(l.failures[ip], cutoff)
	l.failures[ip] = append(recent, now)
}

func (l *loginRateLimiter) reset(ip string) {
	if ip == "" {
		return
	}
	l.mu.Lock()
	delete(l.failures, ip)
	l.mu.Unlock()
}

func pruneTimes(times []time.Time, cutoff time.Time) []time.Time {
	if len(times) == 0 {
		return nil
	}
	kept := times[:0]
	for _, t := range times {
		if t.After(cutoff) {
			kept = append(kept, t)
		}
	}
	return kept
}
