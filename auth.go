package main

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/argon2"
)

// Session represents an authenticated session
type Session struct {
	Token     string
	ExpiresAt time.Time
}

// LoginAttempt tracks failed and pending password checks for one IP.
type LoginAttempt struct {
	Count     int
	InFlight  int
	ExpiresAt time.Time
}

// SessionManager manages user sessions and login attempts
type SessionManager struct {
	sessions       map[string]*Session
	loginAttempts  map[string]*LoginAttempt
	mu             sync.RWMutex
	config         *Config
	stopChan       chan struct{}
}

// NewSessionManager creates a new session manager
func NewSessionManager(config *Config) *SessionManager {
	sm := &SessionManager{
		sessions:      make(map[string]*Session),
		loginAttempts: make(map[string]*LoginAttempt),
		config:        config,
		stopChan:      make(chan struct{}),
	}
	
	// Start cleanup goroutine
	go sm.cleanupExpiredSessions()
	
	return sm
}

// cleanupExpiredSessions periodically removes expired sessions
func (sm *SessionManager) cleanupExpiredSessions() {
	ticker := time.NewTicker(5 * time.Minute)
	defer ticker.Stop()
	
	for {
		select {
		case <-ticker.C:
			sm.mu.Lock()
			now := time.Now()
			for token, session := range sm.sessions {
				if now.After(session.ExpiresAt) {
					delete(sm.sessions, token)
				}
			}
			// Expire partial failure counts as well as completed lockouts.
			for ip, attempt := range sm.loginAttempts {
				if attempt.InFlight == 0 && !now.Before(attempt.ExpiresAt) {
					delete(sm.loginAttempts, ip)
				}
			}
			sm.mu.Unlock()
		
		case <-sm.stopChan:
			// Stop cleanup goroutine
			return
		}
	}
}

// Stop stops the session manager cleanup goroutine
func (sm *SessionManager) Stop() {
	select {
	case <-sm.stopChan:
		// Already stopped
		return
	default:
		close(sm.stopChan)
	}
}

// GenerateArgon2Hash generates an Argon2id hash of the password
func GenerateArgon2Hash(password string, memory uint32, time uint32, threads uint8) (string, error) {
	// Generate random salt
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	
	// Generate hash
	hash := argon2.IDKey([]byte(password), salt, time, memory, threads, 32)
	
	// Encode to standard format: $argon2id$v=19$m=memory,t=time,p=threads$salt$hash
	encodedSalt := base64.RawStdEncoding.EncodeToString(salt)
	encodedHash := base64.RawStdEncoding.EncodeToString(hash)
	
	return fmt.Sprintf("$argon2id$v=19$m=%d,t=%d,p=%d$%s$%s",
		memory, time, threads, encodedSalt, encodedHash), nil
}

// VerifyArgon2Hash verifies a password against an Argon2id hash
func VerifyArgon2Hash(password, encodedHash string) (bool, error) {
	// Parse the hash
	parts := strings.Split(encodedHash, "$")
	if len(parts) != 6 {
		return false, fmt.Errorf("invalid hash format")
	}
	
	if parts[1] != "argon2id" {
		return false, fmt.Errorf("invalid algorithm")
	}
	
	var memory, time uint32
	var threads uint8
	_, err := fmt.Sscanf(parts[3], "m=%d,t=%d,p=%d", &memory, &time, &threads)
	if err != nil {
		return false, err
	}
	
	salt, err := base64.RawStdEncoding.DecodeString(parts[4])
	if err != nil {
		return false, err
	}
	
	expectedHash, err := base64.RawStdEncoding.DecodeString(parts[5])
	if err != nil {
		return false, err
	}
	
	// Generate hash with same parameters
	hash := argon2.IDKey([]byte(password), salt, time, memory, threads, uint32(len(expectedHash)))
	
	// Constant-time comparison
	return subtle.ConstantTimeCompare(hash, expectedHash) == 1, nil
}

// CreateSession creates a new session and returns the token
func (sm *SessionManager) CreateSession() (string, error) {
	// Generate random session token (32 bytes)
	tokenBytes := make([]byte, 32)
	if _, err := rand.Read(tokenBytes); err != nil {
		return "", err
	}
	token := base64.URLEncoding.EncodeToString(tokenBytes)
	
	// Create session
	session := &Session{
		Token:     token,
		ExpiresAt: time.Now().Add(time.Duration(sm.config.SessionTimeoutMinutes) * time.Minute),
	}
	
	sm.mu.Lock()
	sm.sessions[token] = session
	sm.mu.Unlock()
	
	return token, nil
}

// ValidateSession checks if a session token is valid
func (sm *SessionManager) ValidateSession(token string) bool {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	
	session, exists := sm.sessions[token]
	if !exists {
		return false
	}
	
	return time.Now().Before(session.ExpiresAt)
}

// DeleteSession removes a session
func (sm *SessionManager) DeleteSession(token string) {
	sm.mu.Lock()
	delete(sm.sessions, token)
	sm.mu.Unlock()
}

// beginLogin reserves an attempt before password verification. Concurrent
// requests from one IP share the same budget, even while verification runs.
func (sm *SessionManager) beginLogin(ip string) bool {
	sm.mu.Lock()
	defer sm.mu.Unlock()

	attempt := sm.loginAttempts[ip]
	if attempt == nil {
		attempt = &LoginAttempt{}
		sm.loginAttempts[ip] = attempt
	}
	if !time.Now().Before(attempt.ExpiresAt) {
		attempt.Count = 0
	}
	if attempt.Count+attempt.InFlight >= sm.config.MaxLoginAttempts {
		return false
	}
	attempt.InFlight++
	return true
}

func (sm *SessionManager) finishLogin(ip string, success bool) {
	sm.mu.Lock()
	defer sm.mu.Unlock()

	attempt := sm.loginAttempts[ip]
	attempt.InFlight--
	if success {
		attempt.Count = 0
		if attempt.InFlight == 0 {
			delete(sm.loginAttempts, ip)
		}
		return
	}
	attempt.Count++
	attempt.ExpiresAt = time.Now().Add(time.Duration(sm.config.LockoutDurationMinutes) * time.Minute)
	if attempt.Count >= sm.config.MaxLoginAttempts {
		log.Printf("🔒 IP %s locked out after %d failed login attempts", ip, attempt.Count)
	}
}

// validateReturnURL validates that a return URL is safe (no open redirect)
func (pm *PingMonitor) validateReturnURL(returnURL string) string {
	// Default to root if empty
	if returnURL == "" {
		return "/"
	}
	
	// Comprehensive validation in a single check to satisfy static analysis
	// Check: must start with /, but second char must not be / or \
	// Also check for schemes (:), backslashes, and newlines
	if len(returnURL) < 1 || 
	   returnURL[0] != '/' ||                           // Must start with /
	   (len(returnURL) >= 2 && (returnURL[1] == '/' || returnURL[1] == '\\')) || // Second char not / or \
	   strings.Contains(returnURL, "\\") ||              // No backslashes anywhere
	   strings.Contains(returnURL, ":") ||               // No schemes (http:, javascript:)
	   strings.ContainsAny(returnURL, "\r\n") {          // No newlines
		log.Printf("⚠️  Invalid return URL (failed security checks): %q", returnURL)
		return "/"
	}
	
	// Extract base path (without query params) for whitelist validation
	pathWithoutQuery := returnURL
	if idx := strings.Index(returnURL, "?"); idx != -1 {
		pathWithoutQuery = returnURL[:idx]
	}
	
	// Explicit whitelist: only allow known-safe paths
	switch pathWithoutQuery {
	case "/", "/reports", "/report_now", "/report_all", "/reports/graphs":
		return returnURL
	default:
		log.Printf("⚠️  Invalid return URL (not in whitelist): %q", returnURL)
		return "/"
	}
}

// AuthMiddleware is middleware that requires authentication
func (pm *PingMonitor) AuthMiddleware(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// Skip if auth is disabled
		if !pm.config.AuthEnabled {
			next(w, r)
			return
		}
		
		// Check for session cookie
		cookie, err := r.Cookie("ping_monitor_session")
		if err != nil || !pm.sessionManager.ValidateSession(cookie.Value) {
			// For API routes, return 401 instead of redirecting
			// This allows JavaScript to handle the auth error gracefully
			if strings.HasPrefix(r.URL.Path, "/api/") {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnauthorized)
				w.Write([]byte(`{"error": "unauthorized", "message": "Please login to access this resource"}`))
				return
			}
			
			// Redirect to login with return URL (validated)
			returnURL := r.URL.Path
			if r.URL.RawQuery != "" {
				returnURL += "?" + r.URL.RawQuery
			}
			// Validate the return URL before using it
			safeReturnURL := pm.validateReturnURL(returnURL)
			
			// Construct login redirect URL with validated return parameter
			// Using url.Values to properly encode the parameter
			loginURL := "/login"
			if safeReturnURL != "/" {
				values := url.Values{}
				values.Set("return", safeReturnURL)
				loginURL = "/login?" + values.Encode()
			}
			http.Redirect(w, r, loginURL, http.StatusSeeOther)
			return
		}
		
		next(w, r)
	}
}

// handleLogin handles the login page and form submission
func (pm *PingMonitor) handleLogin(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		// Show login page
		returnURL := r.URL.Query().Get("return")
		// Validate return URL to prevent open redirect
		safeReturnURL := pm.validateReturnURL(returnURL)
		
		data := struct {
			Error     string
			ReturnURL string
		}{
			ReturnURL: safeReturnURL,
		}
		
		if err := pm.templates.ExecuteTemplate(w, "login.html", data); err != nil {
			http.Error(w, "Template error", http.StatusInternalServerError)
			log.Printf("⚠️  Template error: %v", err)
		}
		return
	}
	
	if r.Method == http.MethodPost {
		if err := parseForm(w, r); err != nil {
			http.Error(w, "Invalid login form", bodyErrorStatus(err))
			return
		}
		ip := getClientIP(r)
		
		// Check if locked out
		if !pm.sessionManager.beginLogin(ip) {
			// Validate return URL
			safeReturnURL := pm.validateReturnURL(r.FormValue("return"))
			
			data := struct {
				Error     string
				ReturnURL string
			}{
				Error:     "Too many failed attempts. Please try again later.",
				ReturnURL: safeReturnURL,
			}
			w.WriteHeader(http.StatusTooManyRequests)
			pm.templates.ExecuteTemplate(w, "login.html", data)
			return
		}
		
		// Verify password
		password := r.PostForm.Get("password")
		valid, err := VerifyArgon2Hash(password, pm.config.PasswordHash)
		pm.sessionManager.finishLogin(ip, err == nil && valid)
		if err != nil || !valid {
			log.Printf("⚠️  Failed login attempt from %s", ip)
			
			// Validate return URL
			safeReturnURL := pm.validateReturnURL(r.FormValue("return"))
			
			data := struct {
				Error     string
				ReturnURL string
			}{
				Error:     "Invalid password",
				ReturnURL: safeReturnURL,
			}
			w.WriteHeader(http.StatusUnauthorized)
			pm.templates.ExecuteTemplate(w, "login.html", data)
			return
		}
		
		// Create session
		token, err := pm.sessionManager.CreateSession()
		if err != nil {
			http.Error(w, "Failed to create session", http.StatusInternalServerError)
			return
		}
		
		// Keep HTTP support for local deployments and restrict TLS sessions to HTTPS.
		http.SetCookie(w, &http.Cookie{
			Name:     "ping_monitor_session",
			Value:    token,
			Path:     "/",
			MaxAge:   pm.config.SessionTimeoutMinutes * 60,
			HttpOnly: true,
			Secure:   r.TLS != nil,
			SameSite: http.SameSiteStrictMode,
		})
		
		log.Printf("✅ Successful login from %s", ip)
		
		// Redirect to return URL (validated to prevent open redirect)
		returnURL := r.FormValue("return")
		safeReturnURL := pm.validateReturnURL(returnURL)
		
		// Extract base path (ignore query string for maximum security)
		// Query parameters are not needed for login redirects
		basePath := safeReturnURL
		if idx := strings.Index(safeReturnURL, "?"); idx != -1 {
			basePath = safeReturnURL[:idx]
		}
		
		// Only redirect to constant paths (no user input in final URL)
		// This ensures CodeQL can verify no user data reaches the redirect
		switch basePath {
		case "/":
			http.Redirect(w, r, "/", http.StatusSeeOther)
		case "/reports":
			http.Redirect(w, r, "/reports", http.StatusSeeOther)
		case "/report_now":
			http.Redirect(w, r, "/report_now", http.StatusSeeOther)
		case "/report_all":
			http.Redirect(w, r, "/report_all", http.StatusSeeOther)
		case "/reports/graphs":
			http.Redirect(w, r, "/reports/graphs", http.StatusSeeOther)
		default:
			// If validation somehow failed, redirect to root
			http.Redirect(w, r, "/", http.StatusSeeOther)
		}
		return
	}
	
	http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
}

// handleLogout handles logout
func (pm *PingMonitor) handleLogout(w http.ResponseWriter, r *http.Request) {
	// Get session cookie
	cookie, err := r.Cookie("ping_monitor_session")
	if err == nil {
		pm.sessionManager.DeleteSession(cookie.Value)
	}
	
	// Clear cookie
	http.SetCookie(w, &http.Cookie{
		Name:     "ping_monitor_session",
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   r.TLS != nil,
		SameSite: http.SameSiteStrictMode,
	})
	
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

