package main

import (
	"bytes"
	"crypto/rand"
	"embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"
)

//go:embed templates/index.html
var templateFS embed.FS

//go:embed static
var staticFS embed.FS

type jobResult struct {
	PRURL   string
	ErrMsg  string
	Done    bool
	created time.Time
}

var handles map[string]string

// The public form can't tell whether the person submitting a DID controls it,
// and a rename would drop that DID's current handle, so renames are done by
// hand (add-handle.go) instead.
var errDIDHasHandle = errors.New("DID already has a handle")

const didRegisteredMsg = "That DID already has a handle. To change it, open an issue on the repo."

func main() {
	port := envOr("PORT", "8080")
	baseDomain := envOr("BASE_DOMAIN", "bluejays.space")
	configPath := envOr("HANDLES_FILE", "handles.json")
	githubToken := os.Getenv("GITHUB_TOKEN")
	githubRepo := envOr("GITHUB_REPO", "karanshukla/bluejays-space")

	var err error
	handles, err = loadHandles(configPath)
	if err != nil {
		log.Fatalf("could not load %s: %v", configPath, err)
	}
	warnDuplicateDIDs(handles, log.Printf)
	log.Printf("loaded %d handle(s) from %s", len(handles), configPath)

	limiter := newPublicRouteLimiter(5, 50, time.Hour)

	var jobsMu sync.Mutex
	jobs := make(map[string]jobResult)

	go func() {
		for range time.Tick(5 * time.Minute) {
			cutoff := time.Now().Add(-10 * time.Minute)
			jobsMu.Lock()
			for id, j := range jobs {
				if j.created.Before(cutoff) {
					delete(jobs, id)
				}
			}
			jobsMu.Unlock()
		}
	}()

	mux := http.NewServeMux()

	// Bluesky GETs https://<username>.bluejays.space/.well-known/atproto-did and
	// expects the plain-text DID in the response.
	mux.HandleFunc("/.well-known/atproto-did", func(w http.ResponseWriter, r *http.Request) {
		host := requestHost(r)
		username := strings.TrimSuffix(host, "."+baseDomain)
		if username == host {
			http.NotFound(w, r)
			return
		}
		did, ok := handles[username]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Access-Control-Allow-Origin", "*")
		fmt.Fprint(w, did)
	})

	mux.HandleFunc("/status", func(w http.ResponseWriter, r *http.Request) {
		id := r.URL.Query().Get("job")
		jobsMu.Lock()
		j, ok := jobs[id]
		jobsMu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		if !ok {
			json.NewEncoder(w).Encode(map[string]interface{}{
				"done":  true,
				"error": "Status unavailable. Check GitHub for your pull request.",
			})
			return
		}
		json.NewEncoder(w).Encode(map[string]interface{}{
			"done":   j.Done,
			"pr_url": j.PRURL,
			"error":  j.ErrMsg,
		})
	})

	mux.HandleFunc("/request-handle", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if !limiter.allow(clientIP(r)) {
			http.Redirect(w, r, "/?error=rate-limited", http.StatusSeeOther)
			return
		}
		if githubToken == "" {
			http.Redirect(w, r, "/?error=not-configured", http.StatusSeeOther)
			return
		}

		r.Body = http.MaxBytesReader(w, r.Body, 4096)
		if err := r.ParseForm(); err != nil {
			http.Redirect(w, r, "/?error=server-error", http.StatusSeeOther)
			return
		}

		handle := strings.ToLower(strings.TrimSpace(r.FormValue("handle")))
		did := strings.TrimSpace(r.FormValue("did"))

		if !isValidHandle(handle) {
			http.Redirect(w, r, "/?error=invalid-handle", http.StatusSeeOther)
			return
		}
		if isReservedHandle(handle) {
			http.Redirect(w, r, "/?error=reserved-handle", http.StatusSeeOther)
			return
		}
		if !isValidDID(did) {
			http.Redirect(w, r, "/?error=invalid-did", http.StatusSeeOther)
			return
		}
		if _, taken := handles[handle]; taken {
			http.Redirect(w, r, "/?error=handle-taken", http.StatusSeeOther)
			return
		}
		if didHasHandle(handles, did) {
			http.Redirect(w, r, "/?error=did-registered", http.StatusSeeOther)
			return
		}

		jobID := newJobID()
		jobsMu.Lock()
		jobs[jobID] = jobResult{created: time.Now()}
		jobsMu.Unlock()

		go func() {
			prURL, err := createHandlePR(githubToken, githubRepo, handle, did, baseDomain)
			result := jobResult{Done: true, PRURL: prURL, created: time.Now()}
			if err != nil {
				log.Printf("PR creation failed for %s: %v", handle, err)
				switch {
				case strings.Contains(err.Error(), "already taken"):
					result.ErrMsg = "That handle is already taken. Please choose a different one."
				case errors.Is(err, errDIDHasHandle):
					result.ErrMsg = didRegisteredMsg
				default:
					result.ErrMsg = "Something went wrong creating the pull request. Please try again."
				}
			}
			jobsMu.Lock()
			jobs[jobID] = result
			jobsMu.Unlock()
		}()

		http.Redirect(w, r, "/?job="+jobID+"&handle="+handle, http.StatusSeeOther)
	})

	mux.Handle("/static/", http.FileServer(http.FS(staticFS)))

	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if to := canonicalRedirect(requestHost(r), baseDomain, r.URL.RequestURI()); to != "" {
			http.Redirect(w, r, to, http.StatusMovedPermanently)
			return
		}
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}

		var flash string
		if jobID := r.URL.Query().Get("job"); jobID != "" {
			handle := r.URL.Query().Get("handle")
			if !isValidHandle(handle) {
				handle = "your-handle"
			}
			// filterHex before embedding the job ID in JS (XSS guard).
			safeID := filterHex(jobID)
			flash = fmt.Sprintf(
				`<div class="notice processing" id="js-notice"><span class="spinner"></span> Opening pull request for <strong>@%s.%s</strong>&hellip;</div>`+
					`<script>(function(){`+
					`var t=setInterval(function(){`+
					`fetch('/status?job=%s')`+
					`.then(function(r){return r.json()})`+
					`.then(function(d){`+
					`if(!d.done)return;`+
					`clearInterval(t);`+
					`var n=document.getElementById('js-notice');`+
					`if(d.error){n.className='notice error';n.textContent=d.error}`+
					`else{n.className='notice success';n.innerHTML=`+
					`'Request for <strong>@%s.%s</strong> submitted. '`+
					`+'<a href="'+d.pr_url+'" style="color:inherit;text-decoration:underline">View pull request →</a>'}`+
					`})`+
					`.catch(function(){clearInterval(t)})`+
					`},1000)`+
					`})()`+
					`</script>`,
				handle, baseDomain, safeID, handle, baseDomain,
			)
		} else if errCode := r.URL.Query().Get("error"); errCode != "" {
			switch errCode {
			case "handle-taken":
				flash = `<div class="notice error">That handle is already taken. Please choose a different one.</div>`
			case "reserved-handle":
				flash = `<div class="notice error">That handle is reserved. Please choose a different one.</div>`
			case "did-registered":
				flash = `<div class="notice error">` + didRegisteredMsg + `</div>`
			case "invalid-handle":
				flash = `<div class="notice error">Invalid handle. Use only lowercase letters, numbers, and hyphens.</div>`
			case "invalid-did":
				flash = `<div class="notice error">Invalid DID - it must start with <code>did:plc:</code> or <code>did:web:</code>.</div>`
			case "rate-limited":
				flash = `<div class="notice error">Too many requests. Please try again later.</div>`
			case "not-configured":
				flash = `<div class="notice error">Handle requests are not available right now.</div>`
			default:
				flash = `<div class="notice error">Something went wrong. Please try again.</div>`
			}
		}

		tmpl, err := template.ParseFS(templateFS, "templates/index.html")
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		tmpl.Execute(w, struct {
			D     string
			Flash template.HTML
		}{baseDomain, template.HTML(flash)})
	})

	srv := &http.Server{
		Addr:         ":" + port,
		Handler:      securityHeaders(mux),
		ReadTimeout:  10 * time.Second,
		WriteTimeout: 30 * time.Second,
		IdleTimeout:  120 * time.Second,
	}
	log.Printf("listening on :%s for %s", port, baseDomain)
	log.Fatal(srv.ListenAndServe())
}

func newJobID() string {
	b := make([]byte, 8)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// requestHost is the request's hostname, lowercased and without any port.
func requestHost(r *http.Request) string {
	host := r.Host
	if i := strings.LastIndex(host, ":"); i >= 0 {
		host = host[:i]
	}
	return strings.ToLower(host)
}

// canonicalRedirect returns the URL a request for the handle-request form
// should be sent to, or "" when it is already in the right place.
//
// The whole *.<baseDomain> wildcard resolves to this service and the form
// handler is not host-gated, so every hostname under it — every handle ever
// merged, plus www and anything else pointed here — served a byte-identical
// copy of the form at /. Search Console reads that as one page duplicated
// across an ever-growing set of hosts, which is what made linking to this
// service from the main site a problem. Collapsing them onto the one canonical
// URL is the fix.
//
// Deliberately a crawlable 301 rather than a robots.txt Disallow: a URL that
// Google has already indexed and can no longer crawl cannot be re-checked, so
// it lingers in the index as "indexed, though blocked by robots.txt" instead
// of being replaced by the canonical one. The redirect is the signal that
// actually cleans the index up.
//
// Hosts outside the wildcard are left alone — localhost in dev, Railway's
// internal health check, a direct IP — so this never fires anywhere it would
// only get in the way. /.well-known/atproto-did is a separate route and is not
// affected: Bluesky must keep resolving it per-handle.
func canonicalRedirect(host, baseDomain, requestURI string) string {
	canonical := "handles." + baseDomain
	if host == canonical || !strings.HasSuffix(host, "."+baseDomain) {
		return ""
	}
	return "https://" + canonical + requestURI
}

// filterHex strips any non-hex characters before embedding a job ID in JS.
func filterHex(s string) string {
	var out strings.Builder
	for _, c := range s {
		if (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') {
			out.WriteRune(c)
		}
	}
	return out.String()
}

// isValidHandle accepts lowercase letters, digits, and interior hyphens, max 30 chars.
func isValidHandle(s string) bool {
	if len(s) == 0 || len(s) > 30 {
		return false
	}
	for _, c := range s {
		if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-') {
			return false
		}
	}
	return s[0] != '-' && s[len(s)-1] != '-'
}

// reservedHandles are names the public form won't request: hostnames this
// domain uses or is likely to need, the role addresses that certificate
// authorities and mail providers trust, and names that would read as the site,
// the team or Bluesky speaking. handles.json and add-handle.go don't consult
// it, so a maintainer can still assign one by hand.
var reservedHandles = map[string]bool{
	"handles": true, "www": true, "api": true, "admin": true, "app": true,
	"auth": true, "login": true, "cdn": true, "static": true, "status": true,
	"dev": true, "staging": true,

	"mail": true, "email": true, "smtp": true, "imap": true, "pop": true,
	"mx": true, "ns1": true, "ns2": true, "autoconfig": true, "autodiscover": true,

	"abuse": true, "administrator": true, "hostmaster": true, "noreply": true,
	"no-reply": true, "postmaster": true, "root": true, "security": true,
	"support": true, "webmaster": true,

	"official": true, "bluejays": true, "torontobluejays": true, "mlb": true,
	"bluesky": true, "bsky": true, "atproto": true, "moderator": true, "mod": true,
}

func isReservedHandle(handle string) bool {
	return reservedHandles[handle]
}

// didPattern accepts the two DID methods Bluesky supports: did:plc with its
// 24-character base32 identifier, and hostname-only did:web. The DID is pasted
// into the PR body, so anything looser lets a submitter put Markdown of their
// choosing into the PR.
var didPattern = regexp.MustCompile(`^did:(plc:[a-z2-7]{24}|web:[a-z0-9-]+(\.[a-z0-9-]+)+)$`)

func isValidDID(s string) bool {
	return len(s) <= 253 && didPattern.MatchString(s)
}

// Cloudflare replaces any client-supplied CF-Connecting-IP, but the origin also
// answers for this hostname directly, and on that path the header is whatever
// the caller sent. Requiring it to parse as an address keeps a forged value to
// one bucket per address instead of one per arbitrary string; the route-wide
// ceiling in publicRouteLimiter is what bounds the forging itself.
func clientIP(r *http.Request) string {
	if ip := strings.TrimSpace(r.Header.Get("CF-Connecting-IP")); net.ParseIP(ip) != nil {
		return ip
	}
	ip, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return ip
}

type rateLimiter struct {
	mu      sync.Mutex
	entries map[string][]time.Time
	limit   int
	window  time.Duration
}

func newRateLimiter(limit int, window time.Duration) *rateLimiter {
	rl := &rateLimiter{
		entries: make(map[string][]time.Time),
		limit:   limit,
		window:  window,
	}
	go rl.cleanup()
	return rl
}

// Same verdict as allow() without spending anything, so a caller checking
// several budgets can decline before it has consumed any of them.
func (rl *rateLimiter) wouldAllow(key string) bool {
	cutoff := time.Now().Add(-rl.window)
	rl.mu.Lock()
	defer rl.mu.Unlock()
	n := 0
	for _, t := range rl.entries[key] {
		if t.After(cutoff) {
			n++
		}
	}
	return n < rl.limit
}

func (rl *rateLimiter) allow(key string) bool {
	now := time.Now()
	cutoff := now.Add(-rl.window)
	rl.mu.Lock()
	defer rl.mu.Unlock()
	times := rl.entries[key]
	n := 0
	for _, t := range times {
		if t.After(cutoff) {
			times[n] = t
			n++
		}
	}
	times = times[:n]
	if n >= rl.limit {
		rl.entries[key] = times
		return false
	}
	rl.entries[key] = append(times, now)
	return true
}

const routeWideKey = "*"

// /request-handle budgets per client by clientIP(), which reads a request
// header. The origin is reachable without passing through Cloudflare, so a
// caller that goes straight there supplies that header itself, and rotating it
// mints a fresh per-client budget on every request. Since every accepted
// request opens a pull request against the repo, the route-wide ceiling is what
// keeps forged identities to a larger share of one fixed budget rather than an
// unlimited one. The trade-off is that a flood can exhaust the ceiling and make
// the route refuse everyone for the rest of the window, which is bounded
// degradation in place of unbounded PR spam.
type publicRouteLimiter struct {
	mu        sync.Mutex
	perClient *rateLimiter
	routeWide *rateLimiter
}

func newPublicRouteLimiter(perClientLimit, routeWideLimit int, window time.Duration) *publicRouteLimiter {
	return &publicRouteLimiter{
		perClient: newRateLimiter(perClientLimit, window),
		routeWide: newRateLimiter(routeWideLimit, window),
	}
}

func (l *publicRouteLimiter) allow(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.perClient.wouldAllow(key) || !l.routeWide.wouldAllow(routeWideKey) {
		return false
	}
	l.perClient.allow(key)
	l.routeWide.allow(routeWideKey)
	return true
}

func (rl *rateLimiter) cleanup() {
	for range time.Tick(10 * time.Minute) {
		cutoff := time.Now().Add(-rl.window)
		rl.mu.Lock()
		for key, times := range rl.entries {
			n := 0
			for _, t := range times {
				if t.After(cutoff) {
					times[n] = t
					n++
				}
			}
			if n == 0 {
				delete(rl.entries, key)
			} else {
				rl.entries[key] = times[:n]
			}
		}
		rl.mu.Unlock()
	}
}

type ghFileContent struct {
	Content string `json:"content"`
	SHA     string `json:"sha"`
}

type ghRef struct {
	Object struct {
		SHA string `json:"sha"`
	} `json:"object"`
}

const githubTimeout = 15 * time.Second

var githubClient = &http.Client{Timeout: githubTimeout}

// The largest response read here is handles.json from the contents API, which
// GitHub only inlines up to 1 MB, or about 1.4 MB once base64-encoded.
const maxGitHubResponseBytes = 2 << 20

func decodeGitHubJSON(body io.Reader, v any) error {
	return json.NewDecoder(io.LimitReader(body, maxGitHubResponseBytes)).Decode(v)
}

func ghRequest(token, method, url string, body interface{}) (*http.Response, error) {
	var b []byte
	if body != nil {
		var err error
		b, err = json.Marshal(body)
		if err != nil {
			return nil, err
		}
	}
	req, err := http.NewRequest(method, url, bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	return githubClient.Do(req)
}

func createHandlePR(token, repo, handle, did, baseDomain string) (string, error) {
	apiBase := "https://api.github.com/repos/" + repo

	resp, err := ghRequest(token, "GET", apiBase+"/contents/handles/handles.json", nil)
	if err != nil {
		return "", fmt.Errorf("get file: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return "", fmt.Errorf("get file: status %d", resp.StatusCode)
	}
	var fc ghFileContent
	if err := decodeGitHubJSON(resp.Body, &fc); err != nil {
		return "", fmt.Errorf("decode file: %w", err)
	}

	raw, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(fc.Content, "\n", ""))
	if err != nil {
		return "", fmt.Errorf("decode base64: %w", err)
	}
	var existing map[string]string
	if err := json.Unmarshal(raw, &existing); err != nil {
		return "", fmt.Errorf("unmarshal: %w", err)
	}
	if _, ok := existing[handle]; ok {
		return "", fmt.Errorf("handle %q is already taken", handle)
	}
	if didHasHandle(existing, did) {
		return "", errDIDHasHandle
	}
	existing[handle] = did
	updated, err := json.MarshalIndent(existing, "", "  ")
	if err != nil {
		return "", fmt.Errorf("marshal: %w", err)
	}
	updated = append(updated, '\n')

	resp2, err := ghRequest(token, "GET", apiBase+"/git/refs/heads/main", nil)
	if err != nil {
		return "", fmt.Errorf("get main ref: %w", err)
	}
	defer resp2.Body.Close()
	if resp2.StatusCode != 200 {
		return "", fmt.Errorf("get main ref: status %d", resp2.StatusCode)
	}
	var mainRef ghRef
	if err := decodeGitHubJSON(resp2.Body, &mainRef); err != nil {
		return "", fmt.Errorf("decode main ref: %w", err)
	}

	branch := "handle-request/" + handle
	resp3, err := ghRequest(token, "POST", apiBase+"/git/refs", map[string]string{
		"ref": "refs/heads/" + branch,
		"sha": mainRef.Object.SHA,
	})
	if err != nil {
		return "", fmt.Errorf("create branch: %w", err)
	}
	resp3.Body.Close()
	if resp3.StatusCode != 201 {
		return "", fmt.Errorf("create branch: status %d", resp3.StatusCode)
	}

	resp4, err := ghRequest(token, "PUT", apiBase+"/contents/handles/handles.json", map[string]interface{}{
		"message": "Add handle: " + handle,
		"content": base64.StdEncoding.EncodeToString(updated),
		"sha":     fc.SHA,
		"branch":  branch,
	})
	if err != nil {
		return "", fmt.Errorf("update file: %w", err)
	}
	resp4.Body.Close()
	if resp4.StatusCode != 200 {
		return "", fmt.Errorf("update file: status %d", resp4.StatusCode)
	}

	prTitle := "Add handle: " + handle
	prBody := fmt.Sprintf("Requested handle `@%s.%s`\n\nDID: `%s`\nBluesky profile: https://bsky.app/profile/%s\n\n---\n_Auto-generated by the handle request form._", handle, baseDomain, did, did)
	resp5, err := ghRequest(token, "POST", apiBase+"/pulls", map[string]interface{}{
		"title": prTitle,
		"body":  prBody,
		"head":  branch,
		"base":  "main",
	})
	if err != nil {
		return "", fmt.Errorf("create PR: %w", err)
	}
	defer resp5.Body.Close()
	if resp5.StatusCode != 201 {
		return "", fmt.Errorf("create PR: status %d", resp5.StatusCode)
	}
	var pr struct {
		HTMLURL string `json:"html_url"`
	}
	if err := decodeGitHubJSON(resp5.Body, &pr); err != nil {
		return "", fmt.Errorf("decode PR: %w", err)
	}
	return pr.HTMLURL, nil
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
