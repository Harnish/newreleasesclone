package main

import (
	"encoding/json"
	"encoding/xml"
	"errors"
	"log"
	"net"
	"net/http"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"
)

var (
	resendMu       sync.Mutex
	resendAttempts = map[string][]time.Time{}
)

// getSessionUser extracts the authenticated user ID from the session cookie.
func getSessionUser(r *http.Request) (string, bool) {
	cookie, err := r.Cookie("session")
	if err != nil {
		return "", false
	}
	return store.GetSessionUser(cookie.Value)
}

// requireAuth wraps a handler that needs a user ID, returning 401 if no valid session.
func requireAuth(h func(http.ResponseWriter, *http.Request, string)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		userID, ok := getSessionUser(r)
		if !ok {
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return
		}
		h(w, r, userID)
	}
}

// requestBaseURL returns "http(s)://host" from the incoming request.
func requestBaseURL(r *http.Request) string {
	scheme := "http"
	if r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https" {
		scheme = "https"
	}
	return scheme + "://" + r.Host
}

func handleHome(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache") // a reload after a deploy must get the new page
	w.Write(indexHTML)
}

// GET /api/me — returns the current user or 401.
func handleMe(w http.ResponseWriter, r *http.Request, userID string) {
	user, err := store.GetUserByID(userID)
	if err != nil {
		http.Error(w, "User not found", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(struct {
		*User
		SMTPEnabled    bool   `json:"smtp_enabled"`
		GitLabTokenURL string `json:"gitlab_token_url,omitempty"` // set only while GitLab rejects the saved token
	}{user, smtpEnabled, store.GitLabTokenInvalidURL(userID)})
}

// GET /verify-email?token=xxx — verifies email token, redirects with result query param.
func handleVerifyEmail(w http.ResponseWriter, r *http.Request) {
	token := r.URL.Query().Get("token")
	if token == "" {
		http.Redirect(w, r, "/?verify_error=1", http.StatusFound)
		return
	}
	if _, err := store.VerifyEmailToken(token); err != nil {
		http.Redirect(w, r, "/?verify_error=1", http.StatusFound)
		return
	}
	http.Redirect(w, r, "/?verified=1", http.StatusFound)
}

// POST /api/resend-verification — resends verification email; requires auth.
func handleResendVerification(w http.ResponseWriter, r *http.Request, userID string) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	user, err := store.GetUserByID(userID)
	if err != nil {
		http.Error(w, "User not found", http.StatusInternalServerError)
		return
	}
	if user.EmailVerified {
		http.Error(w, "Email already verified", http.StatusBadRequest)
		return
	}
	if user.Email == "" {
		http.Error(w, "No email address on file", http.StatusBadRequest)
		return
	}
	// Rate limit: max 3 resends per 10 minutes per user.
	resendMu.Lock()
	now := time.Now()
	cutoff := now.Add(-10 * time.Minute)
	var recent []time.Time
	for _, t := range resendAttempts[userID] {
		if t.After(cutoff) {
			recent = append(recent, t)
		}
	}
	if len(recent) >= 3 {
		resendMu.Unlock()
		http.Error(w, "Too many requests", http.StatusTooManyRequests)
		return
	}
	if len(recent) == 0 {
		resendAttempts[userID] = []time.Time{now}
	} else {
		resendAttempts[userID] = append(recent, now)
	}
	resendMu.Unlock()

	token, err := store.CreateVerificationToken(userID)
	if err != nil {
		http.Error(w, "Failed to create token", http.StatusInternalServerError)
		return
	}
	if smtpEnabled {
		if err := smtpCfg.SendVerificationEmail(user.Email, token, requestBaseURL(r)); err != nil {
			log.Printf("⚠ failed to resend verification email to %s: %v", user.Email, err)
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.Write([]byte(`{"ok":true}`))
}

var (
	attemptMu sync.Mutex
	attempts  = map[string][]time.Time{}
	lastSweep time.Time
)

const (
	maxAttemptWindow = time.Hour // longest window passed to allow()
	maxAttemptKeys   = 10000
)

// allow records an attempt for key and reports whether it is within max per
// window. Check and record share one lock, so concurrent requests can't race
// past the limit.
// ponytail: in-memory, per-process, keyed on RemoteAddr (a reverse proxy
// collapses all clients to one IP); move to the DB / trusted XFF if that bites.
func allow(key string, max int, window time.Duration) bool {
	attemptMu.Lock()
	defer attemptMu.Unlock()
	now := time.Now()
	cutoff := now.Add(-window)
	// Sweep at most once a minute, against the longest window in use, so one
	// caller's short window can't evict another policy's live entries.
	if now.Sub(lastSweep) > time.Minute {
		lastSweep = now
		for k, ts := range attempts {
			if len(ts) == 0 || ts[len(ts)-1].Before(now.Add(-maxAttemptWindow)) {
				delete(attempts, k)
			}
		}
	}
	// Hard cap: evict the least recently used key rather than locking out new
	// callers. ponytail: O(n) scan, only runs when the map is full.
	if _, known := attempts[key]; !known && len(attempts) >= maxAttemptKeys {
		var oldest string
		var oldestT time.Time
		for k, ts := range attempts {
			if last := ts[len(ts)-1]; oldest == "" || last.Before(oldestT) {
				oldest, oldestT = k, last
			}
		}
		delete(attempts, oldest)
	}
	recent := attempts[key][:0]
	for _, t := range attempts[key] {
		if t.After(cutoff) {
			recent = append(recent, t)
		}
	}
	if len(recent) >= max {
		attempts[key] = recent
		return false
	}
	attempts[key] = append(recent, now)
	return true
}

func forgetAttempts(key string) {
	attemptMu.Lock()
	delete(attempts, key)
	attemptMu.Unlock()
}

// trustedProxies: CIDRs (TRUSTED_PROXY_CIDRS, comma-separated) of the reverse
// proxy/ingress. X-Forwarded-For is honoured only when the connection itself
// comes from one of them; otherwise clients could spoof it.
var trustedProxies = parseCIDRs(os.Getenv("TRUSTED_PROXY_CIDRS"))

func parseCIDRs(raw string) []*net.IPNet {
	var nets []*net.IPNet
	for _, c := range strings.Split(raw, ",") {
		if c = strings.TrimSpace(c); c == "" {
			continue
		}
		if _, n, err := net.ParseCIDR(c); err == nil {
			nets = append(nets, n)
		} else {
			log.Printf("⚠ ignoring bad TRUSTED_PROXY_CIDRS entry %q: %v", c, err)
		}
	}
	return nets
}

func fromTrustedProxy(remote string) bool {
	ip := net.ParseIP(remote)
	for _, n := range trustedProxies {
		if ip != nil && n.Contains(ip) {
			return true
		}
	}
	return false
}

func clientIP(r *http.Request) string {
	conn, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		conn = r.RemoteAddr
	}
	if fromTrustedProxy(conn) {
		// Rightmost entry is the one our proxy appended; earlier ones are
		// client-controlled. ponytail: assumes exactly one proxy hop.
		if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
			parts := strings.Split(xff, ",")
			if ip := strings.TrimSpace(parts[len(parts)-1]); net.ParseIP(ip) != nil {
				return ip
			}
		}
	}
	return conn
}

// POST /api/register
func handleRegister(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		Password string `json:"password"`
		Email    string `json:"email"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request body", http.StatusBadRequest)
		return
	}
	req.Email = strings.ToLower(strings.TrimSpace(req.Email))
	regKey := "reg|" + clientIP(r)
	if !allow(regKey, 10, time.Hour) {
		http.Error(w, "Too many requests", http.StatusTooManyRequests)
		return
	}
	if len(req.Password) < 8 {
		http.Error(w, "Password must be at least 8 characters", http.StatusBadRequest)
		return
	}
	atIdx := strings.Index(req.Email, "@")
	if atIdx < 1 || atIdx == len(req.Email)-1 || !strings.Contains(req.Email[atIdx+1:], ".") {
		http.Error(w, "Invalid email address", http.StatusBadRequest)
		return
	}
	user, err := store.CreateUser(req.Email, req.Password)
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE constraint failed") {
			http.Error(w, "Email already registered", http.StatusConflict)
		} else {
			http.Error(w, "Failed to create account", http.StatusInternalServerError)
		}
		return
	}
	token, err := store.CreateVerificationToken(user.ID)
	if err != nil {
		log.Printf("⚠ failed to create verification token for %s: %v", user.ID, err)
	} else if smtpEnabled {
		if err := smtpCfg.SendVerificationEmail(req.Email, token, requestBaseURL(r)); err != nil {
			log.Printf("⚠ failed to send verification email to %s: %v", req.Email, err)
		}
	}
	sessionID := store.CreateSession(user.ID)
	setSessionCookie(w, r, sessionID)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	json.NewEncoder(w).Encode(user)
}

// POST /api/login
func handleLogin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		Email    string `json:"email"`
		Password string `json:"password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request body", http.StatusBadRequest)
		return
	}
	req.Email = strings.ToLower(strings.TrimSpace(req.Email))
	if len(req.Email) > 254 {
		http.Error(w, "Invalid email or password", http.StatusUnauthorized)
		return
	}
	// Per-IP cap bounds how many per-email keys one client can create.
	if !allow("loginip|"+clientIP(r), 50, 15*time.Minute) {
		http.Error(w, "Too many requests", http.StatusTooManyRequests)
		return
	}
	loginKey := "login|" + clientIP(r) + "|" + req.Email
	if !allow(loginKey, 10, 15*time.Minute) {
		http.Error(w, "Too many requests", http.StatusTooManyRequests)
		return
	}
	user, err := store.AuthenticateUser(req.Email, req.Password)
	if err != nil {
		http.Error(w, "Invalid email or password", http.StatusUnauthorized)
		return
	}
	forgetAttempts(loginKey)
	sessionID := store.CreateSession(user.ID)
	setSessionCookie(w, r, sessionID)
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(user)
}

// POST /api/logout
func handleLogout(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if cookie, err := r.Cookie("session"); err == nil {
		store.DeleteSession(cookie.Value)
	}
	http.SetCookie(w, &http.Cookie{Name: "session", Value: "", Path: "/", MaxAge: -1})
	w.WriteHeader(http.StatusNoContent)
}

func setSessionCookie(w http.ResponseWriter, r *http.Request, sessionID string) {
	http.SetCookie(w, &http.Cookie{
		Name:     "session",
		Value:    sessionID,
		Path:     "/",
		HttpOnly: true,
		Secure:   r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https",
		SameSite: http.SameSiteStrictMode,
		MaxAge:   30 * 24 * 3600,
	})
}

// /api/projects — GET list, POST add, DELETE remove (all require auth).
func handleProjects(w http.ResponseWriter, r *http.Request, userID string) {
	w.Header().Set("Content-Type", "application/json")

	switch r.Method {
	case http.MethodGet:
		json.NewEncoder(w).Encode(store.GetUserRepos(userID))

	case http.MethodPost:
		var p Project
		if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if p.Platform == "" || p.RepoURL == "" || p.Name == "" {
			http.Error(w, "name, platform, and repo_url are required", http.StatusBadRequest)
			return
		}
		if p.Platform == "helm-repo" {
			// The one platform whose host is user-supplied. Fast-fail here; the
			// dial-time guard in helmRepoClient is the actual boundary.
			if !strings.HasPrefix(p.RepoURL, "https://") {
				http.Error(w, "repo_url must start with https://", http.StatusBadRequest)
				return
			}
			if err := validateOutboundURL(p.RepoURL, "repo_url"); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
		}
		tags, err := normalizeTags(p.Tags) // validate before adding, so a bad tag adds nothing
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		repoID, err := store.AddRepo(userID, p)
		if errors.Is(err, errAlreadyTracked) {
			http.Error(w, "You are already tracking "+p.Name+".", http.StatusConflict)
			return
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if len(tags) > 0 {
			if _, err := store.SetProjectTags(userID, repoID, tags); err != nil {
				log.Printf("add project %s: saving tags: %v", repoID, err) // project is added; tags can be set in its settings
			} else {
				store.syncAwesomePageInBackground(userID)
			}
		}
		p.Tags = tags
		go store.RefreshProject(repoID)
		p.ID = repoID
		p.LastRefresh = time.Now()
		json.NewEncoder(w).Encode(p)

	case http.MethodDelete:
		repoID := r.URL.Query().Get("id")
		if repoID == "" {
			http.Error(w, "Missing id parameter", http.StatusBadRequest)
			return
		}
		if store.RemoveUserRepo(userID, repoID) {
			store.syncAwesomePageInBackground(userID)
			json.NewEncoder(w).Encode(map[string]string{"status": "deleted", "id": repoID})
		} else {
			http.Error(w, "Project not found", http.StatusNotFound)
		}
	}
}

func handleReleases(w http.ResponseWriter, r *http.Request, userID string) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(store.GetUserReleases(userID))
}

func handleRefreshCheck(w http.ResponseWriter, r *http.Request, userID string) {
	w.Header().Set("Content-Type", "application/json")
	stale := store.GetStaleRepos()
	for _, p := range stale {
		go store.RefreshProject(p.ID)
	}
	json.NewEncoder(w).Encode(map[string]interface{}{
		"refreshed_count": len(stale),
		"stale_projects":  stale,
		"build":           buildVersion(),
	})
}

// /api/webhooks — GET list for a repo, POST add, DELETE remove.
func handleWebhooks(w http.ResponseWriter, r *http.Request, userID string) {
	w.Header().Set("Content-Type", "application/json")
	switch r.Method {
	case http.MethodGet:
		repoID := r.URL.Query().Get("repo_id")
		if repoID == "" {
			http.Error(w, "missing repo_id", http.StatusBadRequest)
			return
		}
		json.NewEncoder(w).Encode(store.GetUserWebhooksForRepo(userID, repoID))

	case http.MethodPost:
		var req struct {
			RepoID string `json:"repo_id"`
			URL    string `json:"url"`
			Secret string `json:"secret"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.RepoID == "" || req.URL == "" {
			http.Error(w, "repo_id and url are required", http.StatusBadRequest)
			return
		}
		if !strings.HasPrefix(req.URL, "http://") && !strings.HasPrefix(req.URL, "https://") {
			http.Error(w, "url must start with http:// or https://", http.StatusBadRequest)
			return
		}
		id, err := store.AddWebhook(userID, req.RepoID, req.URL, req.Secret)
		if err != nil {
			http.Error(w, "failed to add webhook", http.StatusInternalServerError)
			return
		}
		json.NewEncoder(w).Encode(map[string]string{"id": id})

	case http.MethodDelete:
		whID := r.URL.Query().Get("id")
		if whID == "" {
			http.Error(w, "missing id", http.StatusBadRequest)
			return
		}
		if store.DeleteWebhook(userID, whID) {
			json.NewEncoder(w).Encode(map[string]string{"status": "deleted"})
		} else {
			http.Error(w, "webhook not found", http.StatusNotFound)
		}

	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// GET /api/gitlab-settings — returns the user's GitLab instance config (token omitted).
// POST /api/gitlab-settings — saves gitlab_url + gitlab_token.
func handleGitLabSettings(w http.ResponseWriter, r *http.Request, userID string) {
	w.Header().Set("Content-Type", "application/json")
	switch r.Method {
	case http.MethodGet:
		settings, err := store.GetGitLabSettings(userID)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		json.NewEncoder(w).Encode(map[string]interface{}{
			"gitlab_url":          settings.GitLabURL,
			"has_token":           settings.GitLabToken != "",
			"gitlab_group":        settings.GitLabGroup,
			"awesome_enabled":     settings.AwesomeEnabled,
			"awesome_repo_name":   settings.AwesomeRepoName,
			"awesome_gitlab_path": settings.AwesomeGitLabPath,
		})

	case http.MethodPost:
		var req struct {
			GitLabURL   string `json:"gitlab_url"`
			GitLabToken string `json:"gitlab_token"`
			GitLabGroup string `json:"gitlab_group"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.GitLabURL == "" || req.GitLabToken == "" {
			http.Error(w, "gitlab_url and gitlab_token are required", http.StatusBadRequest)
			return
		}
		if err := validateGitLabURL(req.GitLabURL); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		req.GitLabGroup = strings.Trim(strings.TrimSpace(req.GitLabGroup), "/")
		if err := store.SaveGitLabSettings(userID, req.GitLabURL, req.GitLabToken, req.GitLabGroup); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		json.NewEncoder(w).Encode(map[string]string{"status": "ok"})

	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// POST /api/gitlab-settings/awesome — enable/disable the Awesome page and set its repo name.
func handleGitLabAwesome(w http.ResponseWriter, r *http.Request, userID string) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		Enabled  bool   `json:"enabled"`
		RepoName string `json:"repo_name"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if req.Enabled && req.RepoName == "" {
		http.Error(w, "repo_name is required to enable the awesome page", http.StatusBadRequest)
		return
	}
	if err := store.SetAwesomeConfig(userID, req.RepoName, req.Enabled); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if req.Enabled {
		if err := store.syncAwesomePage(userID); err != nil {
			store.noteGitLabAuth(userID, err)
			json.NewEncoder(w).Encode(map[string]string{"status": "saved", "warning": err.Error()})
			return
		}
	}
	json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
}

// POST /api/gitlab-settings/awesome/generate — rebuild and push the Awesome page
// now (no debounce) and report the outcome, for the "Generate page" button.
func handleGitLabAwesomeGenerate(w http.ResponseWriter, r *http.Request, userID string) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	settings, err := store.GetGitLabSettings(userID)
	if err != nil || !settings.AwesomeEnabled {
		http.Error(w, "turn on \"Generate Awesome page\" first", http.StatusBadRequest)
		return
	}
	if !allow("awesomegen:"+userID, 10, time.Minute) {
		http.Error(w, "too many requests, try again in a minute", http.StatusTooManyRequests)
		return
	}
	if err := store.syncAwesomePage(userID); err != nil {
		store.noteGitLabAuth(userID, err)
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
}

// POST /api/project-gitlab-sync — enable/disable GitLab mirror sync for a project and set its frequency.
func handleProjectGitLabSync(w http.ResponseWriter, r *http.Request, userID string) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		RepoID    string `json:"repo_id"`
		Enabled   bool   `json:"enabled"`
		Frequency string `json:"frequency"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.RepoID == "" {
		http.Error(w, "repo_id is required", http.StatusBadRequest)
		return
	}
	if req.Enabled {
		if req.Frequency != "daily" && req.Frequency != "weekly" && req.Frequency != "monthly" {
			http.Error(w, "frequency must be daily, weekly, or monthly", http.StatusBadRequest)
			return
		}
		settings, err := store.GetGitLabSettings(userID)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if settings.GitLabToken == "" {
			http.Error(w, "configure your GitLab instance in Account Settings first", http.StatusBadRequest)
			return
		}
	}
	ok, err := store.SetProjectGitLabSync(userID, req.RepoID, req.Enabled, req.Frequency)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if !ok {
		http.Error(w, "project not found", http.StatusNotFound)
		return
	}
	if req.Enabled {
		for _, t := range store.GetUserGitLabSyncTargets(userID) {
			if t.RepoID == req.RepoID {
				go store.syncProjectToGitLab(t)
				break
			}
		}
	} else {
		store.syncAwesomePageInBackground(userID)
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
}

// GET /api/gitlab-sync-queue — the user's sync-enabled projects with status and last error.
func handleGitLabSyncQueue(w http.ResponseWriter, r *http.Request, userID string) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	items, err := store.GetGitLabSyncQueue(userID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if items == nil {
		items = []SyncQueueItem{}
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(items)
}

// POST /api/project-gitlab-sync/sync-now — manually trigger a sync for an already-enabled project.
func handleProjectGitLabSyncNow(w http.ResponseWriter, r *http.Request, userID string) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	repoID := r.URL.Query().Get("repo_id")
	if repoID == "" {
		http.Error(w, "missing repo_id", http.StatusBadRequest)
		return
	}
	for _, t := range store.GetUserGitLabSyncTargets(userID) {
		if t.RepoID == repoID {
			go store.syncProjectToGitLab(t)
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]string{"status": "queued"})
			return
		}
	}
	http.Error(w, "project not found or gitlab sync not enabled", http.StatusNotFound)
}

// GET /api/push/vapid-key — returns the VAPID public key for subscription setup.
func handlePushVapidKey(w http.ResponseWriter, r *http.Request, userID string) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"publicKey": store.GetVAPIDPublicKey()})
}

// POST /api/push/subscribe — save a push subscription.
// DELETE /api/push/subscribe — remove a push subscription.
func handlePushSubscribe(w http.ResponseWriter, r *http.Request, userID string) {
	switch r.Method {
	case http.MethodPost:
		var body struct {
			Endpoint string `json:"endpoint"`
			Keys     struct {
				P256dh string `json:"p256dh"`
				Auth   string `json:"auth"`
			} `json:"keys"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Endpoint == "" {
			http.Error(w, "invalid subscription", http.StatusBadRequest)
			return
		}
		if err := store.SavePushSubscription(userID, body.Endpoint, body.Keys.P256dh, body.Keys.Auth); err != nil {
			http.Error(w, "failed to save subscription", http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusNoContent)

	case http.MethodDelete:
		var body struct {
			Endpoint string `json:"endpoint"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Endpoint == "" {
			http.Error(w, "invalid body", http.StatusBadRequest)
			return
		}
		store.DeletePushSubscription(userID, body.Endpoint)
		w.WriteHeader(http.StatusNoContent)

	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// POST /api/project-settings — update per-project settings (push_enabled, email_immediate).
func handleProjectSettings(w http.ResponseWriter, r *http.Request, userID string) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		RepoID         string `json:"repo_id"`
		PushEnabled    bool   `json:"push_enabled"`
		EmailImmediate bool   `json:"email_immediate"`
		// Pointer: older clients omit it, and that must not reset the setting.
		IncludePrereleases *bool `json:"include_prereleases"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if req.RepoID == "" {
		http.Error(w, "repo_id is required", http.StatusBadRequest)
		return
	}
	ok, err := store.SetProjectPushEnabled(userID, req.RepoID, req.PushEnabled)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if !ok {
		http.Error(w, "project not found", http.StatusNotFound)
		return
	}
	if smtpEnabled {
		if _, err := store.SetProjectEmailImmediate(userID, req.RepoID, req.EmailImmediate); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
	}
	if req.IncludePrereleases != nil {
		if _, err := store.SetProjectIncludePrereleases(userID, req.RepoID, *req.IncludePrereleases); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
}

func handleRefreshProject(w http.ResponseWriter, r *http.Request, userID string) {
	w.Header().Set("Content-Type", "application/json")
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	repoID := r.URL.Query().Get("id")
	if repoID == "" {
		http.Error(w, "Missing project id", http.StatusBadRequest)
		return
	}
	store.RefreshProject(repoID)
	json.NewEncoder(w).Encode(map[string]string{"status": "refreshed", "project_id": repoID})
}

// GET /api/account-settings — returns account-level preferences for the current user.
// POST /api/account-settings — updates account-level preferences.
// ---- Atom feed ----

type atomFeed struct {
	XMLName xml.Name    `xml:"feed"`
	XMLNS   string      `xml:"xmlns,attr"`
	Title   string      `xml:"title"`
	Links   []atomLink  `xml:"link"`
	Updated string      `xml:"updated"`
	ID      string      `xml:"id"`
	Entries []atomEntry `xml:"entry"`
}

type atomLink struct {
	Href string `xml:"href,attr"`
	Rel  string `xml:"rel,attr,omitempty"`
}

type atomEntry struct {
	Title   string     `xml:"title"`
	Links   []atomLink `xml:"link"`
	ID      string     `xml:"id"`
	Updated string     `xml:"updated"`
	Summary string     `xml:"summary,omitempty"`
}

// GET /feed/<token> — unauthenticated Atom feed for a user.
func handleFeed(w http.ResponseWriter, r *http.Request) {
	token := strings.TrimPrefix(r.URL.Path, "/feed/")
	if token == "" {
		http.NotFound(w, r)
		return
	}

	user, err := store.GetUserByRSSToken(token)
	if err != nil {
		log.Printf("⚠ handleFeed: token lookup failed: %v", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if user == nil {
		http.NotFound(w, r)
		return
	}

	releases := store.GetUserReleasesForFeed(user.ID, 50)

	baseURL := requestBaseURL(r)
	feedURL := baseURL + "/feed/" + token

	updated := time.Now().UTC()
	if len(releases) > 0 {
		updated = releases[0].PublishedAt.UTC()
	}

	feed := atomFeed{
		XMLNS:   "http://www.w3.org/2005/Atom",
		Title:   user.Email + "'s releases",
		Links:   []atomLink{{Href: feedURL, Rel: "self"}},
		Updated: updated.Format(time.RFC3339),
		ID:      feedURL,
	}
	for _, rel := range releases {
		entry := atomEntry{
			Title:   rel.Name + " " + rel.Version,
			Links:   []atomLink{{Href: rel.URL}},
			ID:      rel.URL,
			Updated: rel.PublishedAt.UTC().Format(time.RFC3339),
			Summary: rel.ReleaseNotes,
		}
		feed.Entries = append(feed.Entries, entry)
	}

	out, err := xml.MarshalIndent(feed, "", "  ")
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/atom+xml; charset=utf-8")
	w.Write([]byte(xml.Header))
	w.Write(out)
}

// GET /api/account-settings — returns account-level preferences for the current user.
// POST /api/account-settings — updates account-level preferences.
func handleAccountSettings(w http.ResponseWriter, r *http.Request, userID string) {
	w.Header().Set("Content-Type", "application/json")
	switch r.Method {
	case http.MethodGet:
		enabled, err := store.GetUserDigestEnabled(userID)
		if err != nil {
			http.Error(w, "user not found", http.StatusNotFound)
			return
		}
		user, err := store.GetUserByID(userID)
		if err != nil {
			http.Error(w, "user not found", http.StatusNotFound)
			return
		}
		json.NewEncoder(w).Encode(map[string]interface{}{
			"email_digest": enabled,
			"page_size":    user.PageSize,
			// The token itself is never sent back.
			"has_github_token": store.GetGitHubToken(userID) != "",
		})

	case http.MethodPost:
		var req struct {
			EmailDigest *bool   `json:"email_digest"`
			PageSize    *int    `json:"page_size"`
			GitHubToken *string `json:"github_token"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if req.EmailDigest != nil {
			if err := store.SetEmailDigest(userID, *req.EmailDigest); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
		}
		if req.PageSize != nil {
			if err := store.SetPageSize(userID, *req.PageSize); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
		}
		if req.GitHubToken != nil {
			tok := strings.TrimSpace(*req.GitHubToken)
			if tok != "" && !githubTokenRE.MatchString(tok) {
				http.Error(w, "invalid github token", http.StatusBadRequest)
				return
			}
			if err := store.SetGitHubToken(userID, tok); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
		}
		json.NewEncoder(w).Encode(map[string]string{"status": "ok"})

	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// Classic (ghp_...) and fine-grained (github_pat_...) tokens are word characters only.
var githubTokenRE = regexp.MustCompile(`^[A-Za-z0-9_-]{1,255}$`)
