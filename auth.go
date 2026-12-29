package main

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

//go:embed web/login.html
var loginPage []byte

const (
	cookieName  = "whereisit.sid"
	sessionLife = 8 * time.Hour
	failLimit   = 8
	failWindow  = 15 * time.Minute
)

type failure struct {
	count int
	first time.Time
}

type Auth struct {
	mu           sync.Mutex
	user, pass   [32]byte
	username     string
	sessions     map[string]time.Time
	fails        map[string]failure
	httpsOnly    bool
	localNoLogin bool
	noPassword   bool
	settingsPath string
}

func newAuth(dbPath string) (*Auth, error) {
	name, pass := envOr("WHEREISIT_USER", "admin"), os.Getenv("WHEREISIT_PASSWORD")
	// The Windows desktop app may run without a password: it then serves this PC only.
	noPassword := pass == "" && runtime.GOOS == "windows"
	if !noPassword && (pass == "" || strings.Contains(pass, "CHANGE-THIS")) {
		return nil, errors.New("set WHEREISIT_PASSWORD to a strong password before starting")
	}
	a := &Auth{username: name, user: sha256.Sum256([]byte(name)), pass: sha256.Sum256([]byte(pass)),
		noPassword: noPassword,
		sessions:   map[string]time.Time{}, fails: map[string]failure{},
		settingsPath: filepath.Join(filepath.Dir(dbPath), "security.json")}
	b, err := os.ReadFile(a.settingsPath)
	if errors.Is(err, os.ErrNotExist) {
		return a, nil
	}
	var s struct{ HTTPSOnly, LocalNoLogin bool }
	if err == nil {
		err = json.Unmarshal(b, &s)
	}
	a.httpsOnly, a.localNoLogin = s.HTTPSOnly, s.LocalNoLogin
	return a, err // fail closed: never silently drop Block HTTP
}

func same(value string, want [32]byte) bool {
	got := sha256.Sum256([]byte(value))
	return subtle.ConstantTimeCompare(got[:], want[:]) == 1
}

func isHTTPS(r *http.Request) bool {
	first := func(h string) string {
		return strings.ToLower(strings.TrimSpace(strings.Split(r.Header.Get(h), ",")[0]))
	}
	if r.TLS != nil || first("X-Forwarded-Proto") == "https" || first("X-Forwarded-Ssl") == "on" {
		return true
	}
	for _, p := range strings.FieldsFunc(strings.ToLower(r.Header.Get("Forwarded")), func(c rune) bool { return c == ';' || c == ',' || c == ' ' }) {
		if p == "proto=https" {
			return true
		}
	}
	return false
}

func clientIP(r *http.Request) string {
	h, _, _ := net.SplitHostPort(r.RemoteAddr)
	return h
}

// The Windows desktop window talks to itself over loopback, so never block it.
func desktopLocal(r *http.Request) bool {
	ip := net.ParseIP(clientIP(r))
	return runtime.GOOS == "windows" && ip != nil && ip.IsLoopback() && r.Header.Get("X-Forwarded-For") == ""
}

// isLocal reports a direct visit from the home network. Anything that looks
// proxied, or uses a public address or domain name, must sign in.
func isLocal(r *http.Request) bool {
	for _, h := range []string{"Forwarded", "X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto", "X-Real-Ip", "Cf-Connecting-Ip", "Via"} {
		if len(r.Header.Values(h)) > 0 {
			return false
		}
	}
	private := func(s string) bool {
		ip := net.ParseIP(s)
		return ip != nil && (ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast())
	}
	host, _, err := net.SplitHostPort(r.Host)
	if err != nil {
		host = strings.Trim(r.Host, "[]")
	}
	host = strings.ToLower(host)
	localName := host != "" && !strings.ContainsAny(host, ".:") || strings.HasSuffix(host, ".local")
	// Refuse changes sent by another website through a local browser.
	if o := r.Header.Get("Origin"); r.Method != http.MethodGet && o != "" {
		u, err := url.Parse(o)
		if err != nil || u.Host != r.Host {
			return false
		}
	}
	return private(clientIP(r)) && (private(host) || localName)
}

func (a *Auth) signedIn(r *http.Request) bool {
	c, err := r.Cookie(cookieName)
	if err != nil {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if time.Now().After(a.sessions[c.Value]) {
		delete(a.sessions, c.Value)
		return false
	}
	a.sessions[c.Value] = time.Now().Add(sessionLife)
	return true
}

func setCookie(w http.ResponseWriter, r *http.Request, value string, maxAge int) {
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: value, Path: "/", MaxAge: maxAge, HttpOnly: true,
		SameSite: http.SameSiteStrictMode, Secure: isHTTPS(r) || os.Getenv("COOKIE_SECURE") == "true"})
}

func fail(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

func (a *Auth) login(w http.ResponseWriter, r *http.Request) {
	var in struct{ Username, Password string }
	if r.Method != http.MethodPost || json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&in) != nil {
		fail(w, 400, "Invalid sign-in request.")
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	ip, now := clientIP(r), time.Now()
	f := a.fails[ip]
	if now.Sub(f.first) > failWindow {
		f = failure{first: now}
	}
	if f.count >= failLimit {
		fail(w, 429, "Too many failed attempts. Please wait a few minutes and try again.")
		return
	}
	userOK, passOK := same(in.Username, a.user), same(in.Password, a.pass)
	if a.noPassword || !userOK || !passOK {
		f.count++
		a.fails[ip] = f
		fail(w, 401, "Incorrect username or password.")
		return
	}
	delete(a.fails, ip)
	for t, expiry := range a.sessions {
		if now.After(expiry) {
			delete(a.sessions, t)
		}
	}
	if old, err := r.Cookie(cookieName); err == nil {
		delete(a.sessions, old.Value)
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		fail(w, 500, "Could not start a session.")
		return
	}
	token := base64.RawURLEncoding.EncodeToString(raw)
	a.sessions[token] = now.Add(sessionLife)
	setCookie(w, r, token, 0)
	jsonOut(w, map[string]bool{"ok": true})
}

func (a *Auth) security(w http.ResponseWriter, r *http.Request) {
	signedIn := a.signedIn(r)
	a.mu.Lock()
	defer a.mu.Unlock()
	if r.Method == http.MethodPost {
		if !signedIn {
			fail(w, 403, "Sign in to change security settings.")
			return
		}
		var in struct{ HTTPSOnly, LocalNoLogin *bool }
		if json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<10)).Decode(&in) != nil || (in.HTTPSOnly == nil && in.LocalNoLogin == nil) {
			fail(w, 400, "Invalid setting.")
			return
		}
		httpsOnly, local := a.httpsOnly, a.localNoLogin
		if in.LocalNoLogin != nil {
			local = *in.LocalNoLogin
		}
		if in.HTTPSOnly != nil {
			httpsOnly = *in.HTTPSOnly
		}
		if in.HTTPSOnly != nil && httpsOnly && !isHTTPS(r) {
			fail(w, 400, "You are on plain HTTP right now. Open WhereIsIt through its HTTPS address first, then turn this on.")
			return
		}
		b, _ := json.Marshal(map[string]bool{"httpsOnly": httpsOnly, "localNoLogin": local})
		if err := os.WriteFile(a.settingsPath, b, 0600); err != nil {
			fail(w, 500, "Could not save the setting.")
			return
		}
		a.httpsOnly, a.localNoLogin = httpsOnly, local
	}
	name := ""
	if signedIn {
		name = a.username
	}
	jsonOut(w, map[string]any{"username": name, "signedIn": signedIn, "localNoLogin": a.localNoLogin, "httpsOnly": a.httpsOnly, "viaHttps": isHTTPS(r),
		"overridden": a.httpsOnly && os.Getenv("ALLOW_HTTP") == "true"})
}

func (a *Auth) protect(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Frame-Options", "DENY")
		a.mu.Lock()
		blocked := a.httpsOnly && os.Getenv("ALLOW_HTTP") != "true"
		open := a.localNoLogin || a.noPassword
		a.mu.Unlock()
		if blocked && !isHTTPS(r) && !desktopLocal(r) {
			fail(w, 403, "Plain HTTP is blocked. Open WhereIsIt through its HTTPS address.")
			return
		}
		switch {
		case r.URL.Path == "/login":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write(loginPage)
		case r.URL.Path == "/api/login":
			a.login(w, r)
		case !a.signedIn(r) && !(open && isLocal(r)):
			if r.URL.Path == "/" {
				http.Redirect(w, r, "/login", http.StatusSeeOther)
			} else {
				fail(w, 401, "Please sign in.")
			}
		case r.URL.Path == "/api/logout" && r.Method == http.MethodPost:
			if c, err := r.Cookie(cookieName); err == nil {
				a.mu.Lock()
				delete(a.sessions, c.Value)
				a.mu.Unlock()
			}
			setCookie(w, r, "", -1)
			jsonOut(w, map[string]bool{"ok": true})
		case r.URL.Path == "/api/security":
			a.security(w, r)
		default:
			next.ServeHTTP(w, r)
		}
	})
}
