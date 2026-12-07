package main

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"database/sql"
	"embed"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/mail"
	"net/smtp"
	"net/textproto"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	_ "modernc.org/sqlite"
)

//go:embed web/*
var assets embed.FS

type Notification struct {
	ID          string    `json:"id"`
	Channel     string    `json:"channel"`
	Recipient   string    `json:"recipient"`
	Subject     string    `json:"subject"`
	Message     string    `json:"message"`
	Priority    string    `json:"priority"`
	Status      string    `json:"status"`
	CreatedAt   time.Time `json:"created_at"`
	Attempts    int       `json:"attempts"`
	MaxAttempts int       `json:"max_attempts"`
}

type DeliveryError struct {
	Err       error
	Retryable bool
}

func (e DeliveryError) Error() string { return e.Err.Error() }
func (e DeliveryError) Unwrap() error { return e.Err }

var errTransient = DeliveryError{Err: errors.New("transient delivery failure"), Retryable: true}
var errPermanent = DeliveryError{Err: errors.New("permanent delivery failure"), Retryable: false}

func isRetryable(err error) bool {
	var failure DeliveryError
	return errors.As(err, &failure) && failure.Retryable
}

type DeliveryAdapter interface {
	Deliver(context.Context, Notification) error
}

type simulatedAdapter struct {
	mu      sync.Mutex
	results []error
	delay   time.Duration
}

func (s *simulatedAdapter) Deliver(ctx context.Context, _ Notification) error {
	if s.delay > 0 {
		timer := time.NewTimer(s.delay)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return DeliveryError{Err: errors.New("delivery cancelled or timed out"), Retryable: true}
		case <-timer.C:
		}
	}
	if err := ctx.Err(); err != nil {
		return DeliveryError{Err: errors.New("delivery cancelled or timed out"), Retryable: true}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.results) == 0 {
		return nil
	}
	err := s.results[0]
	s.results = s.results[1:]
	return err
}

type SMTPConfig struct {
	Address  string
	Host     string
	From     string
	Username string
	Password string
	TLSMode  string // disabled, starttls-required, implicit
	Timeout  time.Duration
}

type smtpAdapter struct{ config SMTPConfig }

func (s smtpAdapter) Deliver(ctx context.Context, n Notification) error {
	c := s.config
	if c.Address == "" || c.Host == "" || c.From == "" || c.TLSMode == "" {
		return DeliveryError{Err: errors.New("SMTP is not configured"), Retryable: false}
	}
	if _, err := mail.ParseAddress(c.From); err != nil {
		return DeliveryError{Err: errors.New("invalid SMTP sender"), Retryable: false}
	}
	if _, err := mail.ParseAddress(n.Recipient); err != nil {
		return DeliveryError{Err: errors.New("invalid SMTP recipient"), Retryable: false}
	}
	if strings.ContainsAny(n.Subject, string([]byte{13, 10})) {
		return DeliveryError{Err: errors.New("invalid SMTP subject"), Retryable: false}
	}
	if c.TLSMode != "disabled" && c.TLSMode != "starttls-required" && c.TLSMode != "implicit" {
		return DeliveryError{Err: errors.New("invalid SMTP TLS mode"), Retryable: false}
	}
	if c.TLSMode == "disabled" && (c.Username != "" || c.Password != "") {
		return DeliveryError{Err: errors.New("SMTP credentials require TLS"), Retryable: false}
	}
	timeout := c.Timeout
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	d := net.Dialer{Timeout: timeout}
	conn, err := d.DialContext(ctx, "tcp", c.Address)
	if err != nil {
		return DeliveryError{Err: errors.New("SMTP connection failed"), Retryable: true}
	}
	defer conn.Close()
	if c.TLSMode == "implicit" {
		tlsConn := tls.Client(conn, &tls.Config{ServerName: c.Host, MinVersion: tls.VersionTLS12})
		if err = tlsConn.HandshakeContext(ctx); err != nil {
			return DeliveryError{Err: errors.New("SMTP TLS negotiation failed"), Retryable: false}
		}
		conn = tlsConn
	}
	deadline, _ := ctx.Deadline()
	_ = conn.SetDeadline(deadline)
	stop := context.AfterFunc(ctx, func() { _ = conn.SetDeadline(time.Now()) })
	defer stop()
	client, err := smtp.NewClient(conn, c.Host)
	if err != nil {
		return classifySMTP(err)
	}
	defer client.Close()
	if c.TLSMode == "starttls-required" {
		if err = client.StartTLS(&tls.Config{ServerName: c.Host, MinVersion: tls.VersionTLS12}); err != nil {
			return DeliveryError{Err: errors.New("SMTP TLS negotiation failed"), Retryable: false}
		}
	} else if c.TLSMode != "implicit" && c.TLSMode != "disabled" {
		return DeliveryError{Err: errors.New("invalid SMTP TLS mode"), Retryable: false}
	}
	if c.Username != "" {
		if c.TLSMode == "disabled" {
			return DeliveryError{Err: errors.New("SMTP authentication requires TLS"), Retryable: false}
		}
		if err = client.Auth(smtp.PlainAuth("", c.Username, c.Password, c.Host)); err != nil {
			return classifySMTP(err)
		}
	}
	if err = client.Mail(c.From); err != nil {
		return classifySMTP(err)
	}
	if err = client.Rcpt(n.Recipient); err != nil {
		return classifySMTP(err)
	}
	w, err := client.Data()
	if err != nil {
		return classifySMTP(err)
	}
	_, writeErr := fmt.Fprintf(w, "From: %s\r\nTo: %s\r\nSubject: %s\r\nMessage-ID: <%s@gonotify.local>\r\n\r\n%s\r\n", c.From, n.Recipient, strings.ReplaceAll(strings.ReplaceAll(n.Subject, "\r", " "), "\n", " "), n.ID, n.Message)
	closeErr := w.Close()
	if writeErr != nil {
		return DeliveryError{Err: errors.New("SMTP delivery failed"), Retryable: true}
	}
	if closeErr != nil {
		return classifySMTP(closeErr)
	}
	return nil
}
func classifySMTP(err error) error {
	var se *textproto.Error
	if errors.As(err, &se) {
		return DeliveryError{Err: errors.New("SMTP server rejected delivery"), Retryable: se.Code >= 400 && se.Code < 500}
	}
	var ne net.Error
	if errors.As(err, &ne) {
		return DeliveryError{Err: errors.New("SMTP transport timeout"), Retryable: true}
	}
	return DeliveryError{Err: errors.New("SMTP transport failed"), Retryable: true}
}

type principalContextKey struct{}

func requestPrincipal(r *http.Request) string {
	p, _ := r.Context().Value(principalContextKey{}).(string)
	return p
}

func (a *App) authenticate(token string) (string, bool) {
	if len(token) == len(a.key) && subtle.ConstantTimeCompare([]byte(token), []byte(a.key)) == 1 {
		return "administrator", true
	}
	for credential, principal := range a.principals {
		if len(token) == len(credential) && subtle.ConstantTimeCompare([]byte(token), []byte(credential)) == 1 {
			return principal, true
		}
	}
	return "", false
}

type App struct {
	adapters      map[string]DeliveryAdapter
	db            *sql.DB
	key           string
	principalID   string
	principals    map[string]string
	mu            sync.Mutex
	subs          map[chan Notification]struct{}
	log           *slog.Logger
	owner         string
	capacity      int
	leaseDuration time.Duration
	jobTimeout    time.Duration
	retryBase     time.Duration
	retryMaxDelay time.Duration
	maxAttempts   int
	now           func() time.Time
	retrySample   func() float64
	deliver       func(context.Context, Notification) error
	sessions      map[string]time.Time
}

func migrationNow(a *App) time.Time {
	if a.now != nil {
		return a.now().UTC()
	}
	return time.Now().UTC()
}

func migrate(db *sql.DB) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.Exec(`CREATE TABLE IF NOT EXISTS notifications (id TEXT PRIMARY KEY, channel TEXT NOT NULL, recipient TEXT NOT NULL, subject TEXT NOT NULL, message TEXT NOT NULL, priority TEXT NOT NULL, status TEXT NOT NULL DEFAULT 'pending', created_at TEXT NOT NULL, lease_owner TEXT NOT NULL DEFAULT '', lease_until TEXT NOT NULL DEFAULT '')`); err != nil {
		return err
	}
	columns := map[string]string{"lease_owner": "TEXT NOT NULL DEFAULT ''", "lease_until": "TEXT NOT NULL DEFAULT ''", "attempts": "INTEGER NOT NULL DEFAULT 0", "max_attempts": "INTEGER NOT NULL DEFAULT 5", "next_attempt_at": "TEXT NOT NULL DEFAULT ''", "last_error": "TEXT NOT NULL DEFAULT ''"}
	rows, err := tx.Query(`PRAGMA table_info(notifications)`)
	if err != nil {
		return err
	}
	existing := map[string]bool{}
	for rows.Next() {
		var cid, notnull, pk int
		var name, typ string
		var def any
		if err = rows.Scan(&cid, &name, &typ, &notnull, &def, &pk); err != nil {
			rows.Close()
			return err
		}
		existing[name] = true
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return err
	}
	if err = rows.Close(); err != nil {
		return err
	}
	for name, spec := range columns {
		if !existing[name] {
			if _, err = tx.Exec(`ALTER TABLE notifications ADD COLUMN ` + name + ` ` + spec); err != nil {
				return err
			}
		}
	}
	if _, err = tx.Exec(`CREATE TABLE IF NOT EXISTS idempotency_keys (principal TEXT NOT NULL, key TEXT NOT NULL, fingerprint BLOB NOT NULL, notification_id TEXT NOT NULL, created_at TEXT NOT NULL, PRIMARY KEY(principal,key))`); err != nil {
		return err
	}
	if _, err = tx.Exec(`CREATE TABLE IF NOT EXISTS inbox (id TEXT PRIMARY KEY, notification_id TEXT NOT NULL UNIQUE, recipient TEXT NOT NULL, subject TEXT NOT NULL, message TEXT NOT NULL, delivered_at TEXT NOT NULL, read_at TEXT NOT NULL DEFAULT '', FOREIGN KEY(notification_id) REFERENCES notifications(id))`); err != nil {
		return err
	}
	if _, err = tx.Exec(`CREATE INDEX IF NOT EXISTS inbox_recipient_date ON inbox(recipient,delivered_at DESC)`); err != nil {
		return err
	}
	if _, err = tx.Exec(`CREATE INDEX IF NOT EXISTS notifications_due ON notifications(status,next_attempt_at,created_at)`); err != nil {
		return err
	}
	var version int
	if err = tx.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
		return err
	}
	if version < 3 {
		if _, err = tx.Exec(`PRAGMA user_version=3`); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func main() {
	key := os.Getenv("GONOTIFY_API_KEY")
	if len(key) < 32 {
		fmt.Fprintln(os.Stderr, "GONOTIFY_API_KEY must contain at least 32 characters")
		os.Exit(2)
	}
	path := os.Getenv("GONOTIFY_DB_PATH")
	if path == "" {
		path = "./data/gonotify.db"
	}
	if path != ":memory:" {
		if err := os.MkdirAll("./data", 0700); err != nil {
			panic(err)
		}
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		panic(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if _, err = db.Exec(`PRAGMA journal_mode=WAL; PRAGMA busy_timeout=5000`); err != nil {
		panic(err)
	}
	if err = migrate(db); err != nil {
		panic(err)
	}
	if _, err = db.Exec(`CREATE INDEX IF NOT EXISTS notifications_status_created ON notifications(status, created_at)`); err != nil {
		panic(err)
	}
	for _, q := range []string{`UPDATE notifications SET status='pending' WHERE status='retry_scheduled' AND next_attempt_at=''`, `UPDATE notifications SET max_attempts=5 WHERE max_attempts<=0`} {
		if _, err = db.Exec(q); err != nil {
			panic(err)
		}
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ownerBytes := make([]byte, 16)
	if _, err = rand.Read(ownerBytes); err != nil {
		panic(err)
	}
	principals := map[string]string{}
	if encoded := os.Getenv("GONOTIFY_PRINCIPALS_JSON"); encoded != "" {
		if err := json.Unmarshal([]byte(encoded), &principals); err != nil {
			panic("invalid GONOTIFY_PRINCIPALS_JSON")
		}
		for token, principal := range principals {
			if len(token) < 32 || principal == "" || len(principal) > 256 {
				panic("invalid principal credential configuration")
			}
		}
	}
	adapters := map[string]DeliveryAdapter{"simulated": &simulatedAdapter{}}
	if os.Getenv("GONOTIFY_SMTP_ENABLED") == "true" {
		port := os.Getenv("GONOTIFY_SMTP_PORT")
		if port == "" {
			port = "587"
		}
		address := net.JoinHostPort(os.Getenv("GONOTIFY_SMTP_HOST"), port)
		adapters["smtp"] = smtpAdapter{config: SMTPConfig{Address: address, Host: os.Getenv("GONOTIFY_SMTP_HOST"), From: os.Getenv("GONOTIFY_SMTP_FROM"), Username: os.Getenv("GONOTIFY_SMTP_USERNAME"), Password: os.Getenv("GONOTIFY_SMTP_PASSWORD"), TLSMode: os.Getenv("GONOTIFY_SMTP_TLS_MODE"), Timeout: 10 * time.Second}}
	}
	a := &App{db: db, key: key, subs: make(map[chan Notification]struct{}), log: slog.New(slog.NewJSONHandler(os.Stdout, nil)), owner: hex.EncodeToString(ownerBytes), capacity: 1000, adapters: adapters, principals: principals}
	// The current demo is single-process. Shared-process recovery is not supported yet.
	if err = a.recoverClaims(ctx); err != nil {
		panic(err)
	}
	for i := 0; i < 4; i++ {
		go a.worker(ctx)
	}
	srv := &http.Server{Addr: "127.0.0.1:8080", Handler: a.handler(), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 0, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 1 << 20}
	go func() {
		<-ctx.Done()
		c, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = srv.Shutdown(c)
	}()
	a.log.Info("GoNotify listening", "addr", srv.Addr)
	if err = srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		a.log.Error("server failed", "error", err)
		os.Exit(1)
	}
}

func (a *App) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK); io.WriteString(w, "ok\n") })
	mux.HandleFunc("GET /app.js", func(w http.ResponseWriter, r *http.Request) {
		b, _ := assets.ReadFile("web/app.js")
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		_, _ = w.Write(b)
	})
	mux.HandleFunc("GET /api/v1/notifications", a.auth(a.list))
	mux.HandleFunc("POST /api/v1/notifications", a.auth(a.create))
	mux.HandleFunc("GET /api/v1/inbox", a.auth(a.listInbox))
	mux.HandleFunc("GET /api/v1/inbox/{id}", a.auth(a.getInbox))
	mux.HandleFunc("POST /api/v1/inbox/{id}/read", a.auth(a.markInboxRead))
	mux.HandleFunc("POST /api/v1/session", a.auth(a.createBrowserSession))
	mux.HandleFunc("GET /api/v1/events", a.sessionAuth(a.events))
	mux.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) {
		b, _ := assets.ReadFile("web/index.html")
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(b)
	})
	return secureHeaders(mux)
}

func (a *App) createBrowserSession(w http.ResponseWriter, r *http.Request) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		http.Error(w, "session creation failed", 500)
		return
	}
	token := hex.EncodeToString(b)
	a.mu.Lock()
	if a.sessions == nil {
		a.sessions = make(map[string]time.Time)
	}
	a.sessions[token] = time.Now().Add(12 * time.Hour)
	a.mu.Unlock()
	http.SetCookie(w, &http.Cookie{Name: "gonotify_session", Value: token, Path: "/", HttpOnly: true, SameSite: http.SameSiteStrictMode, MaxAge: 12 * 60 * 60})
	w.WriteHeader(http.StatusNoContent)
}
func (a *App) sessionAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		c, err := r.Cookie("gonotify_session")
		if err != nil {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		a.mu.Lock()
		expiry, ok := a.sessions[c.Value]
		if ok && time.Now().After(expiry) {
			delete(a.sessions, c.Value)
			ok = false
		}
		a.mu.Unlock()
		if !ok {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next(w, r)
	}
}

func (a *App) auth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		header := r.Header.Get("Authorization")
		got := strings.TrimPrefix(header, "Bearer ")
		if got == header {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		principal, ok := a.authenticate(got)
		if !ok {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next(w, r.WithContext(context.WithValue(r.Context(), principalContextKey{}, principal)))
	}
}
func secureHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; style-src 'self' 'unsafe-inline'; script-src 'self'; connect-src 'self'")
		next.ServeHTTP(w, r)
	})
}
func validIdempotencyKey(key string) bool {
	if key == "" || len(key) > 128 {
		return false
	}
	for _, c := range key {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_' || c == '.') {
			return false
		}
	}
	return true
}

func (a *App) principal(r *http.Request) string {
	if p := requestPrincipal(r); p != "" {
		return p
	}
	if a.principalID != "" {
		return a.principalID
	}
	return "administrator"
}

func (a *App) create(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	var n Notification
	d := json.NewDecoder(r.Body)
	d.DisallowUnknownFields()
	if err := d.Decode(&n); err != nil {
		http.Error(w, "invalid JSON", 400)
		return
	}
	var trailing any
	if err := d.Decode(&trailing); err != io.EOF {
		http.Error(w, "invalid JSON", 400)
		return
	}
	if n.Channel != "in_app" && n.Channel != "simulated" && n.Channel != "smtp" {
		http.Error(w, "unsupported channel", 400)
		return
	}
	if n.Channel == "smtp" {
		if _, ok := a.adapters["smtp"]; !ok {
			http.Error(w, "SMTP is disabled", http.StatusServiceUnavailable)
			return
		}
	}
	principal := a.principal(r)
	if principal != "administrator" && n.Recipient != principal {
		http.Error(w, "recipient is not authorized", http.StatusForbidden)
		return
	}
	if n.Recipient == "" || n.Subject == "" || n.Message == "" || len(n.Recipient) > 256 || len(n.Subject) > 500 || len(n.Message) > 10000 {
		http.Error(w, "invalid notification fields", 400)
		return
	}
	if n.Priority == "" {
		n.Priority = "normal"
	}
	if n.Priority != "low" && n.Priority != "normal" && n.Priority != "high" {
		http.Error(w, "invalid priority", 400)
		return
	}
	key := r.Header.Get("Idempotency-Key")
	if len(key) > 128 || (key != "" && !validIdempotencyKey(key)) {
		http.Error(w, "invalid idempotency key", http.StatusBadRequest)
		return
	}
	fingerprintInput := struct{ Channel, Recipient, Subject, Message, Priority string }{n.Channel, n.Recipient, n.Subject, n.Message, n.Priority}
	fingerprintBytes, _ := json.Marshal(fingerprintInput)
	fingerprint := sha256.Sum256(fingerprintBytes)
	idBytes := make([]byte, 16)
	if _, err := rand.Read(idBytes); err != nil {
		http.Error(w, "request failed", 500)
		return
	}
	n.ID, n.Status, n.CreatedAt = hex.EncodeToString(idBytes), "pending", migrationNow(a)
	n.MaxAttempts = a.maxAttempts
	if n.MaxAttempts <= 0 {
		n.MaxAttempts = 5
	}
	tx, err := a.db.BeginTx(r.Context(), nil)
	if err != nil {
		http.Error(w, "persistence failure", 500)
		return
	}
	defer tx.Rollback()
	if key != "" {
		res, err := tx.ExecContext(r.Context(), `INSERT INTO idempotency_keys(principal,key,fingerprint,notification_id,created_at) VALUES(?,?,?,?,?) ON CONFLICT(principal,key) DO NOTHING`, a.principal(r), key, fingerprint[:], n.ID, leaseTimestamp(n.CreatedAt))
		if err != nil {
			http.Error(w, "persistence failure", 500)
			return
		}
		inserted, err := res.RowsAffected()
		if err != nil {
			http.Error(w, "persistence failure", 500)
			return
		}
		if inserted == 0 {
			var priorID string
			var priorFingerprint []byte
			if err = tx.QueryRowContext(r.Context(), `SELECT notification_id,fingerprint FROM idempotency_keys WHERE principal=? AND key=?`, a.principal(r), key).Scan(&priorID, &priorFingerprint); err != nil {
				http.Error(w, "persistence failure", 500)
				return
			}
			if !hmac.Equal(priorFingerprint, fingerprint[:]) {
				http.Error(w, "idempotency key conflict", http.StatusConflict)
				return
			}
			var created string
			if err = tx.QueryRowContext(r.Context(), `SELECT id,channel,recipient,subject,message,priority,status,created_at,attempts,max_attempts FROM notifications WHERE id=?`, priorID).Scan(&n.ID, &n.Channel, &n.Recipient, &n.Subject, &n.Message, &n.Priority, &n.Status, &created, &n.Attempts, &n.MaxAttempts); err != nil {
				http.Error(w, "persistence failure", 500)
				return
			}
			n.CreatedAt, _ = time.Parse(time.RFC3339Nano, created)
			if err = tx.Commit(); err != nil {
				http.Error(w, "persistence failure", 500)
				return
			}
			writeNotification(w, n)
			return
		}
	}
	res, err := tx.ExecContext(r.Context(), `INSERT INTO notifications(id,channel,recipient,subject,message,priority,status,created_at,max_attempts) SELECT ?,?,?,?,?,?,?,?,? WHERE (SELECT count(*) FROM notifications WHERE status IN ('pending','processing','retry_scheduled')) < ?`, n.ID, n.Channel, n.Recipient, n.Subject, n.Message, n.Priority, n.Status, n.CreatedAt.Format(time.RFC3339Nano), n.MaxAttempts, a.capacity)
	if err != nil {
		http.Error(w, "persistence failure", 500)
		return
	}
	inserted, err := res.RowsAffected()
	if err != nil {
		http.Error(w, "persistence failure", 500)
		return
	}
	if inserted == 0 {
		http.Error(w, "queue full", 503)
		return
	}
	if err = tx.Commit(); err != nil {
		http.Error(w, "persistence failure", 500)
		return
	}
	a.publish(n)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(202)
	_ = json.NewEncoder(w).Encode(n)
}
func writeNotification(w http.ResponseWriter, n Notification) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusAccepted)
	_ = json.NewEncoder(w).Encode(n)
}

func (a *App) list(w http.ResponseWriter, r *http.Request) {
	rows, err := a.db.QueryContext(r.Context(), `SELECT id,channel,recipient,subject,message,priority,status,created_at FROM notifications ORDER BY created_at DESC LIMIT 100`)
	if err != nil {
		http.Error(w, "query failed", 500)
		return
	}
	defer rows.Close()
	out := []Notification{}
	for rows.Next() {
		var n Notification
		var t string
		if err = rows.Scan(&n.ID, &n.Channel, &n.Recipient, &n.Subject, &n.Message, &n.Priority, &n.Status, &t); err != nil {
			http.Error(w, "query failed", 500)
			return
		}
		n.CreatedAt, _ = time.Parse(time.RFC3339Nano, t)
		out = append(out, n)
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out)
}

type inboxMessage struct {
	ID             string    `json:"id"`
	NotificationID string    `json:"notification_id"`
	Recipient      string    `json:"recipient"`
	Subject        string    `json:"subject"`
	Message        string    `json:"message"`
	DeliveredAt    time.Time `json:"delivered_at"`
	Read           bool      `json:"read"`
}

func (a *App) inboxQuery(w http.ResponseWriter, r *http.Request, id string) {
	principal := a.principal(r)
	var rows *sql.Rows
	var err error
	if id == "" {
		if principal == "administrator" {
			rows, err = a.db.QueryContext(r.Context(), `SELECT id,notification_id,recipient,subject,message,delivered_at,read_at FROM inbox ORDER BY delivered_at DESC LIMIT 100`)
		} else {
			rows, err = a.db.QueryContext(r.Context(), `SELECT id,notification_id,recipient,subject,message,delivered_at,read_at FROM inbox WHERE recipient=? ORDER BY delivered_at DESC LIMIT 100`, principal)
		}
	} else if principal == "administrator" {
		rows, err = a.db.QueryContext(r.Context(), `SELECT id,notification_id,recipient,subject,message,delivered_at,read_at FROM inbox WHERE id=?`, id)
	} else {
		rows, err = a.db.QueryContext(r.Context(), `SELECT id,notification_id,recipient,subject,message,delivered_at,read_at FROM inbox WHERE id=? AND recipient=?`, id, principal)
	}
	if err != nil {
		http.Error(w, "inbox query failed", 500)
		return
	}
	defer rows.Close()
	out := []inboxMessage{}
	for rows.Next() {
		var m inboxMessage
		var delivered, readAt string
		if err = rows.Scan(&m.ID, &m.NotificationID, &m.Recipient, &m.Subject, &m.Message, &delivered, &readAt); err != nil {
			http.Error(w, "inbox query failed", 500)
			return
		}
		m.DeliveredAt, _ = time.Parse(time.RFC3339Nano, delivered)
		m.Read = readAt != ""
		out = append(out, m)
	}
	if err = rows.Err(); err != nil {
		http.Error(w, "inbox query failed", 500)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if id != "" && len(out) == 0 {
		http.NotFound(w, r)
		return
	}
	if id != "" {
		_ = json.NewEncoder(w).Encode(out[0])
		return
	}
	_ = json.NewEncoder(w).Encode(out)
}
func (a *App) listInbox(w http.ResponseWriter, r *http.Request) { a.inboxQuery(w, r, "") }
func (a *App) getInbox(w http.ResponseWriter, r *http.Request)  { a.inboxQuery(w, r, r.PathValue("id")) }
func (a *App) markInboxRead(w http.ResponseWriter, r *http.Request) {
	res, err := a.db.ExecContext(r.Context(), `UPDATE inbox SET read_at=? WHERE id=? AND recipient=? AND read_at=''`, leaseTimestamp(migrationNow(a)), r.PathValue("id"), a.principal(r))
	if err != nil {
		http.Error(w, "inbox update failed", 500)
		return
	}
	n, err := res.RowsAffected()
	if err != nil {
		http.Error(w, "inbox update failed", 500)
		return
	}
	if n == 0 {
		var exists int
		if err = a.db.QueryRowContext(r.Context(), `SELECT count(*) FROM inbox WHERE id=? AND recipient=?`, r.PathValue("id"), a.principal(r)).Scan(&exists); err != nil || exists == 0 {
			http.NotFound(w, r)
			return
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

func leaseTimestamp(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000000000Z") }

func (a *App) recoverClaims(ctx context.Context) error {
	now := leaseTimestamp(time.Now())
	_, err := a.db.ExecContext(ctx, `UPDATE notifications SET status='pending', lease_owner='', lease_until='' WHERE status='processing' AND julianday(lease_until)<=julianday(?)`, now)
	return err
}

func (a *App) renewClaim(ctx context.Context, id, token string) (bool, error) {
	duration := a.leaseDuration
	if duration <= 0 {
		duration = time.Minute
	}
	lease := leaseTimestamp(time.Now().Add(duration))
	res, err := a.db.ExecContext(ctx, `UPDATE notifications SET lease_until=? WHERE id=? AND status='processing' AND lease_owner=?`, lease, id, token)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

func retryDelay(attempt int, base, ceiling time.Duration, sample float64) time.Duration {
	if attempt < 1 || base <= 0 || ceiling <= 0 {
		return 0
	}
	delay := base
	for i := 1; i < attempt && delay < ceiling; i++ {
		if delay > ceiling/2 {
			delay = ceiling
			break
		}
		delay *= 2
	}
	if delay > ceiling {
		delay = ceiling
	}
	if sample < 0 {
		sample = 0
	}
	if sample > 1 {
		sample = 1
	}
	jittered := float64(delay) * (0.8 + 0.4*sample)
	if jittered >= float64(ceiling) {
		return ceiling
	}
	return time.Duration(jittered)
}

func (a *App) completeClaim(ctx context.Context, id, token string) (bool, error) {
	res, err := a.db.ExecContext(ctx, `UPDATE notifications SET status='delivered',lease_owner='',lease_until='' WHERE id=? AND status='processing' AND lease_owner=?`, id, token)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

func (a *App) processClaim(ctx context.Context, n Notification, token string, deliver func(context.Context) error) (bool, error) {
	lease := a.leaseDuration
	if lease <= 0 {
		lease = time.Minute
	}
	timeout := a.jobTimeout
	if n.Channel == "smtp" {
		if smtp, ok := a.adapters["smtp"].(smtpAdapter); ok && smtp.config.Timeout > 0 {
			timeout = smtp.config.Timeout
		}
	}
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	jobCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	stop := make(chan struct{})
	lost := make(chan struct{}, 1)
	ticker := time.NewTicker(lease / 3)
	defer ticker.Stop()
	var heartbeat sync.WaitGroup
	heartbeat.Add(1)
	go func() {
		defer heartbeat.Done()
		for {
			select {
			case <-stop:
				return
			case <-jobCtx.Done():
				return
			case <-ticker.C:
				ok, err := a.renewClaim(jobCtx, n.ID, token)
				if err != nil || !ok {
					select {
					case lost <- struct{}{}:
					default:
					}
					cancel()
					return
				}
			}
		}
	}()
	done := make(chan error, 1)
	go func() { done <- deliver(jobCtx) }()
	var workErr error
	select {
	case workErr = <-done:
	case <-jobCtx.Done():
		workErr = jobCtx.Err()
	}
	close(stop)
	heartbeat.Wait()
	if workErr != nil {
		return false, workErr
	}
	select {
	case <-lost:
		return false, errors.New("processing lease lost")
	default:
	}
	if n.Channel == "in_app" {
		return a.completeInAppClaim(ctx, n, token)
	}
	return a.completeClaim(ctx, n.ID, token)
}

func (a *App) completeInAppClaim(ctx context.Context, n Notification, token string) (bool, error) {
	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `UPDATE notifications SET status='delivered',lease_owner='',lease_until='' WHERE id=? AND status='processing' AND lease_owner=?`, n.ID, token)
	if err != nil {
		return false, err
	}
	count, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	if count != 1 {
		return false, errors.New("claim token rejected")
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO inbox(id,notification_id,recipient,subject,message,delivered_at) VALUES(?,?,?,?,?,?) ON CONFLICT(notification_id) DO NOTHING`, n.ID, n.ID, n.Recipient, n.Subject, n.Message, leaseTimestamp(migrationNow(a))); err != nil {
		return false, err
	}
	if err = tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

func (a *App) failClaim(ctx context.Context, n Notification, token string, cause error) (bool, error) {
	maxAttempts := a.maxAttempts
	if maxAttempts <= 0 {
		maxAttempts = 5
	}
	if n.MaxAttempts > 0 {
		maxAttempts = n.MaxAttempts
	}
	if !isRetryable(cause) || n.Attempts >= maxAttempts {
		res, err := a.db.ExecContext(ctx, `UPDATE notifications SET status='failed',lease_owner='',lease_until='',next_attempt_at='',last_error=? WHERE id=? AND status='processing' AND lease_owner=?`, failureSummary(cause), n.ID, token)
		if err != nil {
			return false, err
		}
		count, err := res.RowsAffected()
		if err != nil {
			return false, err
		}
		if count != 1 {
			return false, errors.New("claim token rejected")
		}
		return true, nil
	}
	base, ceiling := a.retryBase, a.retryMaxDelay
	if base <= 0 {
		base = time.Second
	}
	if ceiling <= 0 {
		ceiling = time.Hour
	}
	sample := .5
	if a.retrySample != nil {
		sample = a.retrySample()
	} else {
		var b [8]byte
		if _, err := rand.Read(b[:]); err != nil {
			return false, err
		}
		sample = float64(binary.LittleEndian.Uint64(b[:])>>11) / float64(uint64(1)<<53)
	}
	due := leaseTimestamp(migrationNow(a).Add(retryDelay(n.Attempts, base, ceiling, sample)))
	res, err := a.db.ExecContext(ctx, `UPDATE notifications SET status='retry_scheduled',lease_owner='',lease_until='',next_attempt_at=?,last_error=? WHERE id=? AND status='processing' AND lease_owner=?`, due, failureSummary(cause), n.ID, token)
	if err != nil {
		return false, err
	}
	count, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	if count != 1 {
		return false, errors.New("claim token rejected")
	}
	return false, nil
}

func failureSummary(err error) string {
	var failure DeliveryError
	if errors.As(err, &failure) && failure.Err != nil {
		err = failure.Err
	}
	s := strings.Map(func(r rune) rune {
		if r < 32 || r == 127 {
			return ' '
		}
		return r
	}, err.Error())
	if len(s) > 500 {
		s = s[:500]
	}
	return s
}

func (a *App) claim(ctx context.Context) (Notification, string, bool, error) {
	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		return Notification{}, "", false, err
	}
	defer tx.Rollback()
	tokenBytes := make([]byte, 16)
	if _, err = rand.Read(tokenBytes); err != nil {
		return Notification{}, "", false, err
	}
	token := a.owner + ":" + hex.EncodeToString(tokenBytes)
	duration := a.leaseDuration
	if duration <= 0 {
		duration = time.Minute
	}
	now := migrationNow(a)
	lease := leaseTimestamp(now.Add(duration))
	nowText := leaseTimestamp(now)
	res, err := tx.ExecContext(ctx, `UPDATE notifications SET status='processing',lease_owner=?,lease_until=?,attempts=attempts+1 WHERE id=(SELECT id FROM notifications WHERE (status='pending' OR (status='retry_scheduled' AND next_attempt_at<=?)) ORDER BY CASE priority WHEN 'high' THEN 0 WHEN 'normal' THEN 1 ELSE 2 END,created_at LIMIT 1) AND (status='pending' OR (status='retry_scheduled' AND next_attempt_at<=?))`, token, lease, nowText, nowText)
	if err != nil {
		return Notification{}, "", false, err
	}
	changed, err := res.RowsAffected()
	if err != nil || changed == 0 {
		return Notification{}, "", false, err
	}
	var n Notification
	var created string
	err = tx.QueryRowContext(ctx, `SELECT id,channel,recipient,subject,message,priority,status,created_at,attempts,max_attempts FROM notifications WHERE status='processing' AND lease_owner=?`, token).Scan(&n.ID, &n.Channel, &n.Recipient, &n.Subject, &n.Message, &n.Priority, &n.Status, &created, &n.Attempts, &n.MaxAttempts)
	if err != nil {
		return Notification{}, "", false, err
	}
	n.CreatedAt, _ = time.Parse(time.RFC3339Nano, created)
	if err = tx.Commit(); err != nil {
		return Notification{}, "", false, err
	}
	return n, token, true, nil
}

type inAppAdapter struct{ app *App }

func (i inAppAdapter) Deliver(context.Context, Notification) error { return nil }

func (a *App) delivery(ctx context.Context, n Notification) error {
	if n.Channel == "simulated" {
		adapter := a.adapters["simulated"]
		if adapter == nil {
			return nil
		}
		return adapter.Deliver(ctx, n)
	}
	if n.Channel == "in_app" {
		return nil
	}
	if n.Channel == "smtp" {
		adapter := a.adapters["smtp"]
		if adapter == nil {
			return DeliveryError{Err: errors.New("SMTP is disabled"), Retryable: false}
		}
		return adapter.Deliver(ctx, n)
	}
	return DeliveryError{Err: errors.New("unsupported delivery channel"), Retryable: false}
}

func (a *App) worker(ctx context.Context) {
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			if err := a.recoverClaims(ctx); err != nil {
				if ctx.Err() == nil {
					a.log.Error("lease recovery failed", "error", err)
				}
				continue
			}
			n, token, ok, err := a.claim(ctx)
			if err != nil {
				if ctx.Err() == nil {
					a.log.Error("claim failed", "error", err)
				}
				continue
			}
			if !ok {
				continue
			}
			// Simulation is immediate; adapters can use the bounded context and renewed lease.
			deliver := a.deliver
			if deliver == nil {
				deliver = func(workCtx context.Context, n Notification) error { return a.delivery(workCtx, n) }
			}
			completed, err := a.processClaim(ctx, n, token, func(workCtx context.Context) error { return deliver(workCtx, n) })
			if err != nil {
				if ctx.Err() != nil {
					continue
				}
				terminal, failErr := a.failClaim(ctx, n, token, err)
				if failErr != nil {
					a.log.Error("retry scheduling failed", "id", n.ID, "error", failErr)
					continue
				}
				if terminal {
					n.Status = "failed"
				} else {
					n.Status = "retry_scheduled"
				}
				a.publish(n)
				continue
			}
			if completed {
				n.Status = "delivered"
				a.publish(n)
			}
		}
	}
}
func (a *App) publish(n Notification) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for ch := range a.subs {
		select {
		case ch <- n:
		default:
			close(ch)
			delete(a.subs, ch)
		}
	}
}
func (a *App) events(w http.ResponseWriter, r *http.Request) {
	f, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "stream unsupported", 500)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	ch := make(chan Notification, 32)
	a.mu.Lock()
	a.subs[ch] = struct{}{}
	a.mu.Unlock()
	defer func() { a.mu.Lock(); delete(a.subs, ch); a.mu.Unlock() }()
	tick := time.NewTicker(15 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case n, ok := <-ch:
			if !ok {
				return
			}
			b, _ := json.Marshal(n)
			fmt.Fprintf(w, "event: notification.updated\ndata: %s\n\n", b)
			f.Flush()
		case <-tick.C:
			io.WriteString(w, ": heartbeat\n\n")
			f.Flush()
		}
	}
}
