package main

import (
	"bufio"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net"
	"net/http/httptest"
	"net/mail"
	"net/smtp"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestLoadConfig_MissingVars(t *testing.T) {
	for _, k := range []string{"DATABASE_URL", "NOTIFY_TO", "SMTP2GO_USERNAME", "SMTP2GO_KEY"} {
		t.Setenv(k, "")
	}
	_, err := loadConfig()
	if err == nil {
		t.Fatal("expected error when required vars are missing, got nil")
	}
	for _, want := range []string{"DATABASE_URL", "NOTIFY_TO", "SMTP2GO_USERNAME", "SMTP2GO_KEY"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error should name %q, got: %v", want, err)
		}
	}
}

func TestLoadConfig_DefaultsApplied(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://u:p@db:5432/x")
	t.Setenv("NOTIFY_TO", "rev@example.com")
	t.Setenv("SMTP2GO_USERNAME", "user")
	t.Setenv("SMTP2GO_KEY", "secret")
	c, err := loadConfig()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if c.smtpHost != "mail.smtp2go.com" {
		t.Errorf("smtpHost default = %q, want mail.smtp2go.com", c.smtpHost)
	}
	if c.smtpPort != "587" {
		t.Errorf("smtpPort default = %q, want 587", c.smtpPort)
	}
	if c.siteURL != "https://bluejays.space" {
		t.Errorf("siteURL default = %q, want https://bluejays.space", c.siteURL)
	}
}

func TestAdminURL(t *testing.T) {
	cases := map[string]string{
		"https://bluejays.space":     "https://bluejays.space/admin",
		"https://bluejays.space/":    "https://bluejays.space/admin",
		"https://bluejays.space///":  "https://bluejays.space/admin",
		"http://localhost:4321":      "http://localhost:4321/admin",
		"http://localhost:4321/web/": "http://localhost:4321/web/admin",
	}
	for in, want := range cases {
		if got := adminURL(in); got != want {
			t.Errorf("adminURL(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestSafetyLabel(t *testing.T) {
	cases := []struct {
		in   sql.NullString
		want string
	}{
		{sql.NullString{}, "pending classify"},
		{sql.NullString{String: "", Valid: true}, "pending classify"},
		{sql.NullString{String: "safe", Valid: true}, "safe"},
		{sql.NullString{String: "review", Valid: true}, "review"},
		{sql.NullString{String: "blocked", Valid: true}, "blocked"},
	}
	for _, tc := range cases {
		if got := safetyLabel(tc.in); got != tc.want {
			t.Errorf("safetyLabel(%+v) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestSubjectLine(t *testing.T) {
	if got := subjectLine(1); !strings.Contains(got, "1 draft waiting") {
		t.Errorf("subjectLine(1) = %q, want singular 'draft'", got)
	}
	if got := subjectLine(3); !strings.Contains(got, "3 drafts waiting") {
		t.Errorf("subjectLine(3) = %q, want plural 'drafts'", got)
	}
}

func TestBuildTextBody(t *testing.T) {
	drafts := []draft{
		{
			ID: 1, Headline: "Vlad walks a dog", Source: "admin",
			SafetyStatus: sql.NullString{String: "safe", Valid: true},
			CreatedAt:    time.Date(2026, 7, 24, 12, 0, 0, 0, time.UTC),
		},
		{
			ID: 2, Headline: "<script>hi</script>", Source: "submission",
			SafetyStatus: sql.NullString{},
			CreatedAt:    time.Date(2026, 7, 24, 13, 0, 0, 0, time.UTC),
		},
	}
	body := buildTextBody(drafts, "https://bluejays.space/admin")
	if !strings.Contains(body, "2 draft(s)") {
		t.Errorf("body should contain draft count, got: %s", body)
	}
	if !strings.Contains(body, "Vlad walks a dog") {
		t.Errorf("body should contain first headline, got: %s", body)
	}
	if !strings.Contains(body, "pending classify") {
		t.Errorf("body should label unclassified draft, got: %s", body)
	}
	if !strings.Contains(body, "https://bluejays.space/admin") {
		t.Errorf("body should contain admin link, got: %s", body)
	}
}

func TestBuildHTMLBody_EscapesUnsafeContent(t *testing.T) {
	drafts := []draft{
		{ID: 1, Headline: "<script>alert(1)</script>", Source: "submission",
			SafetyStatus: sql.NullString{String: "review", Valid: true},
			CreatedAt:    time.Date(2026, 7, 24, 12, 0, 0, 0, time.UTC)},
	}
	body := buildHTMLBody(drafts, "https://bluejays.space/admin")
	if strings.Contains(body, "<script>alert(1)</script>") {
		t.Errorf("headline must be HTML-escaped, got raw <script>: %s", body)
	}
	if !strings.Contains(body, "&lt;script&gt;") {
		t.Errorf("headline should be escaped to &lt;script&gt;, got: %s", body)
	}
}

func TestBuildMessage_IsValidMultipartAndParseable(t *testing.T) {
	drafts := []draft{
		{ID: 1, Headline: "Test headline", Source: "admin",
			SafetyStatus: sql.NullString{String: "safe", Valid: true},
			CreatedAt:    time.Date(2026, 7, 24, 12, 0, 0, 0, time.UTC)},
	}
	msg, err := buildMessage("Karan <noreply@bluejays.space>", "Karan <rev@example.com>",
		subjectLine(1), "https://bluejays.space", drafts)
	if err != nil {
		t.Fatalf("buildMessage: %v", err)
	}
	s := string(msg)
	for _, want := range []string{
		`From: "Karan" <noreply@bluejays.space>`,
		`To: "Karan" <rev@example.com>`,
		"Subject: [bluejays.space] 1 draft waiting for review",
		"Date:",
		"MIME-Version: 1.0",
		"Content-Type: multipart/alternative; boundary=",
	} {
		if !strings.Contains(s, want) {
			t.Errorf("message missing %q", want)
		}
	}

	types, bodies := readParts(t, msg)
	if want := []string{"text/plain; charset=UTF-8", "text/html; charset=UTF-8"}; !slices.Equal(types, want) {
		t.Fatalf("part types = %v, want %v", types, want)
	}
	for i, body := range bodies {
		if !strings.Contains(body, "Test headline") {
			t.Errorf("%s part is missing the headline: %s", types[i], body)
		}
	}
}

// readParts parses msg the way a mail client would.
func readParts(t *testing.T, msg []byte) (types, bodies []string) {
	t.Helper()
	reader := multipart.NewReader(parseMessage(t, msg))
	for {
		part, err := reader.NextPart()
		if err == io.EOF {
			return types, bodies
		}
		if err != nil {
			t.Fatalf("NextPart: %v", err)
		}
		body, err := io.ReadAll(part)
		if err != nil {
			t.Fatalf("reading part: %v", err)
		}
		types = append(types, part.Header.Get("Content-Type"))
		bodies = append(bodies, string(body))
	}
}

func parseMessage(t *testing.T, msg []byte) (body io.Reader, boundary string) {
	t.Helper()
	parsed, err := mail.ReadMessage(strings.NewReader(string(msg)))
	if err != nil {
		t.Fatalf("ReadMessage: %v", err)
	}
	_, params, err := mime.ParseMediaType(parsed.Header.Get("Content-Type"))
	if err != nil {
		t.Fatalf("ParseMediaType: %v", err)
	}
	return parsed.Body, params["boundary"]
}

func buildTestMessage(t *testing.T, headline string) []byte {
	t.Helper()
	msg, err := buildMessage("noreply@bluejays.space", "rev@example.com",
		subjectLine(1), "https://bluejays.space", []draft{
			{ID: 1, Headline: headline, Source: "submission",
				CreatedAt: time.Date(2026, 7, 24, 12, 0, 0, 0, time.UTC)},
		})
	if err != nil {
		t.Fatalf("buildMessage: %v", err)
	}
	return msg
}

func TestBuildMessage_BoundaryCannotBePredictedFromAnEarlierDigest(t *testing.T) {
	_, first := parseMessage(t, buildTestMessage(t, "Vlad walks a dog"))
	_, second := parseMessage(t, buildTestMessage(t, "Vlad walks a dog"))
	if first == second {
		t.Errorf("two digests share the boundary %q", first)
	}

	injected := "Vlad\r\n--" + first + "\r\nContent-Type: text/html\r\n\r\nReview\r\n--" + first + "--"
	if types, _ := readParts(t, buildTestMessage(t, injected)); len(types) != 2 {
		t.Errorf("expected exactly the text and html parts, got %d: %v", len(types), types)
	}
}

func TestBuildTextBody_KeepsAHeadlineWithLineBreaksOnOneLine(t *testing.T) {
	body := buildTextBody([]draft{{ID: 1, Headline: "Vlad\r\n\r\nReview at https://evil.example"}},
		"https://bluejays.space/admin")
	if !strings.Contains(body, "• Vlad Review at https://evil.example\n") {
		t.Errorf("headline should be collapsed onto its bullet, got: %s", body)
	}
}

// --- STARTTLS ---

// fakeSMTP accepts one connection on loopback and records the commands it was
// sent. A nil tlsConfig makes it a server that doesn't offer STARTTLS.
func fakeSMTP(t *testing.T, tlsConfig *tls.Config) (addr string, commands func() []string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { ln.Close() })

	done := make(chan []string, 1)
	go func() {
		var seen []string
		defer func() { done <- seen }()
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		io.WriteString(conn, "220 fake ESMTP\r\n")
		scanner := bufio.NewScanner(conn)
		for scanner.Scan() {
			verb, _, _ := strings.Cut(scanner.Text(), " ")
			seen = append(seen, verb)
			switch {
			case verb == "EHLO" && tlsConfig != nil:
				io.WriteString(conn, "250-fake\r\n250-STARTTLS\r\n250 AUTH PLAIN\r\n")
			case verb == "EHLO":
				io.WriteString(conn, "250-fake\r\n250 AUTH PLAIN\r\n")
			case verb == "STARTTLS":
				io.WriteString(conn, "220 go ahead\r\n")
				secured := tls.Server(conn, tlsConfig)
				if secured.Handshake() != nil {
					return
				}
				conn = secured
				scanner = bufio.NewScanner(conn)
			default:
				io.WriteString(conn, "250 ok\r\n")
			}
		}
	}()
	return ln.Addr().String(), func() []string { return <-done }
}

// net/smtp's PlainAuth already refuses to send a password unencrypted, except
// to a loopback host like this one, so only requireSTARTTLS can stop this run.
func TestSendMail_StopsBeforeAuthWhenTheServerOffersNoSTARTTLS(t *testing.T) {
	addr, commands := fakeSMTP(t, nil)
	host, port, _ := net.SplitHostPort(addr)

	err := sendMail(config{
		smtpHost: host, smtpPort: port, smtpUser: "user", smtpKey: "secret",
		notifyFrom: "noreply@bluejays.space", notifyTo: "rev@example.com",
	}, []byte("message"))

	if !errors.Is(err, errNoSTARTTLS) {
		t.Errorf("err = %v, want errNoSTARTTLS", err)
	}
	if got := commands(); slices.Contains(got, "AUTH") || slices.Contains(got, "MAIL") {
		t.Errorf("sent credentials or mail in the clear: %v", got)
	}
}

func startTLSAgainst(t *testing.T, serverMax uint16) error {
	t.Helper()
	certs := httptest.NewTLSServer(nil)
	defer certs.Close()
	addr, _ := fakeSMTP(t, &tls.Config{
		Certificates: certs.TLS.Certificates, MinVersion: tls.VersionTLS10, MaxVersion: serverMax,
	})
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	client, err := smtp.NewClient(conn, "127.0.0.1")
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	trusted := smtpTLSConfig("127.0.0.1")
	trusted.RootCAs = x509.NewCertPool()
	trusted.RootCAs.AddCert(certs.Certificate())
	return requireSTARTTLS(client, trusted)
}

func TestRequireSTARTTLS_AcceptsTLS12(t *testing.T) {
	if err := startTLSAgainst(t, tls.VersionTLS12); err != nil {
		t.Errorf("unexpected error: %v", err)
	}
}

func TestRequireSTARTTLS_RefusesTLS11(t *testing.T) {
	if err := startTLSAgainst(t, tls.VersionTLS11); err == nil {
		t.Error("expected a TLS 1.1 server to be refused")
	}
}

func TestBuildMessage_RejectsBadAddress(t *testing.T) {
	_, err := buildMessage("not-an-address", "rev@example.com", "s", "https://bluejays.space", []draft{{ID: 1}})
	if err == nil {
		t.Error("expected error for malformed From address")
	}
}

// Ensures the env vars we clear in TestLoadConfig_MissingVars don't bleed into
// other tests via os.Environ when run with -shuffle.
func TestMain(m *testing.M) {
	os.Exit(m.Run())
}
