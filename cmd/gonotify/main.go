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
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	_ "modernc.org/sqlite"
)

//go:embed web/*
var assets embed.FS

type Notification struct {
	ID            string    `json:"id"`
	Channel       string    `json:"channel"`
	Recipient     string    `json:"recipient"`
	Subject       string    `json:"subject"`
	Message       string    `json:"message"`
	Priority      string    `json:"priority"`
	Status        string    `json:"status"`
	CreatedAt     time.Time `json:"created_at"`
	Attempts      int       `json:"attempts"`
	MaxAttempts   int       `json:"max_attempts"`
	FailureReason string    `json:"failure_reason,omitempty"`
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

type auditEvent struct {
	ID                    string    `json:"id"`
	NotificationID        string    `json:"notification_id"`
	EventType             string    `json:"event_type"`
	OccurredAt            time.Time `json:"occurred_at"`
	Actor                 string    `json:"actor"`
	PreviousState         string    `json:"previous_state"`
	NewState              string    `json:"new_state"`
	Metadata              string    `json:"metadata"`
	RelatedNotificationID string    `json:"related_notification_id"`
}
type deliveryAttempt struct {
	ID             string    `json:"id"`
	NotificationID string    `json:"notification_id"`
	AttemptNumber  int       `json:"attempt_number"`
	ClaimID        string    `json:"-"`
	StartedAt      time.Time `json:"started_at"`
	CompletedAt    time.Time `json:"completed_at"`
	Adapter        string    `json:"adapter"`
	Outcome        string    `json:"outcome"`
	FailureReason  string    `json:"failure_reason"`
	Retryable      bool      `json:"retryable"`
	DurationMS     int64     `json:"duration_ms"`
	NextAttemptAt  string    `json:"next_attempt_at,omitempty"`
}

func randomID() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}
func addAudit(ctx context.Context, tx *sql.Tx, notificationID, event, actor, prev, next, metadata, related string, at time.Time) error {
	id, err := randomID()
	if err != nil {
		return err
	}
	if metadata == "" {
		metadata = "{}"
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO audit_events(id,notification_id,event_type,occurred_at,actor,previous_state,new_state,metadata,related_notification_id) VALUES(?,?,?,?,?,?,?,?,?)`, id, notificationID, event, leaseTimestamp(at), actor, prev, next, metadata, related)
	return err
}

type App struct {
	adapters          map[string]DeliveryAdapter
	db                *sql.DB
	key               string
	principalID       string
	principals        map[string]string
	mu                sync.Mutex
	subs              map[chan Notification]struct{}
	log               *slog.Logger
	owner             string
	capacity          int
	leaseDuration     time.Duration
	jobTimeout        time.Duration
	retryBase         time.Duration
	retryMaxDelay     time.Duration
	maxAttempts       int
	now               func() time.Time
	retrySample       func() float64
	deliver           func(context.Context, Notification) error
	sessions          map[string]time.Time
	stopping          atomic.Bool
	claimMu           sync.Mutex
	shutdownOnce      sync.Once
	shutdownCloseOnce sync.Once
	shutdownDone      chan struct{}
	activeWorkers     atomic.Int32
	idleWorkers       atomic.Int32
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
	if _, err = tx.Exec(`CREATE TABLE IF NOT EXISTS delivery_attempts (id TEXT PRIMARY KEY, notification_id TEXT NOT NULL, attempt_number INTEGER NOT NULL, claim_id TEXT NOT NULL UNIQUE, started_at TEXT NOT NULL, completed_at TEXT NOT NULL, adapter TEXT NOT NULL, outcome TEXT NOT NULL, failure_reason TEXT NOT NULL DEFAULT '', retryable INTEGER NOT NULL DEFAULT 0, duration_ms INTEGER NOT NULL DEFAULT 0, next_attempt_at TEXT NOT NULL DEFAULT '', FOREIGN KEY(notification_id) REFERENCES notifications(id))`); err != nil {
		return err
	}
	if _, err = tx.Exec(`CREATE INDEX IF NOT EXISTS attempts_notification_order ON delivery_attempts(notification_id,attempt_number,id)`); err != nil {
		return err
	}
	if _, err = tx.Exec(`CREATE TABLE IF NOT EXISTS audit_events (id TEXT PRIMARY KEY, notification_id TEXT NOT NULL, event_type TEXT NOT NULL, occurred_at TEXT NOT NULL, actor TEXT NOT NULL, previous_state TEXT NOT NULL DEFAULT '', new_state TEXT NOT NULL DEFAULT '', metadata TEXT NOT NULL DEFAULT '{}', related_notification_id TEXT NOT NULL DEFAULT '', FOREIGN KEY(notification_id) REFERENCES notifications(id))`); err != nil {
		return err
	}
	if _, err = tx.Exec(`CREATE INDEX IF NOT EXISTS audit_notification_order ON audit_events(notification_id,occurred_at,id)`); err != nil {
		return err
	}
	if _, err = tx.Exec(`CREATE TABLE IF NOT EXISTS replay_keys (principal TEXT NOT NULL, key TEXT NOT NULL, fingerprint BLOB NOT NULL, notification_id TEXT, created_at TEXT NOT NULL, PRIMARY KEY(principal,key))`); err != nil {
		return err
	}
	if _, err = tx.Exec(`CREATE INDEX IF NOT EXISTS notifications_dlq ON notifications(status,created_at,id)`); err != nil {
		return err
	}
	if _, err = tx.Exec(`CREATE INDEX IF NOT EXISTS notifications_due ON notifications(status,next_attempt_at,created_at)`); err != nil {
		return err
	}
	var version int
	if err = tx.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
		return err
	}
	if version < 4 {
		if _, err = tx.Exec(`PRAGMA user_version=4`); err != nil {
			return err
		}
	}
	return tx.Commit()
}

type adapterPanic struct{}

func (adapterPanic) Error() string { return "delivery adapter panic; outcome uncertain" }

func invokeDelivery(ctx context.Context, deliver func(context.Context) error) (err error) {
	if err := ctx.Err(); err != nil {
		return err
	}
	defer func() {
		if recover() != nil {
			err = adapterPanic{}
		}
	}()
	return deliver(ctx)
}

type workerPool struct {
	app     *App
	ctx     context.Context
	cancel  context.CancelFunc
	workers sync.WaitGroup
}

func startWorkerPool(a *App, parent context.Context, count int) *workerPool {
	if count < 1 {
		count = 1
	}
	if count > 64 {
		count = 64
	}
	ctx, cancel := context.WithCancel(parent)
	p := &workerPool{app: a, ctx: ctx, cancel: cancel}
	for i := 0; i < count; i++ {
		p.workers.Add(1)
		go func() { defer p.workers.Done(); a.worker(ctx) }()
	}
	return p
}

func (p *workerPool) StopClaims() { p.app.beginShutdown() }

func (p *workerPool) Shutdown(grace time.Duration) error {
	p.app.beginShutdown()
	done := make(chan struct{})
	go func() { p.workers.Wait(); close(done) }()
	if grace <= 0 {
		grace = time.Second
	}
	t := time.NewTimer(grace)
	defer t.Stop()
	select {
	case <-done:
		p.cancel()
		return nil
	case <-t.C:
		p.cancel()
		<-done
		return errors.New("worker shutdown deadline exceeded; active deliveries cancelled")
	}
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
			if len(token) < 32 || principal == "" || principal == "administrator" || len(principal) > 256 {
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
	workers := 4
	if raw := os.Getenv("GONOTIFY_WORKERS"); raw != "" {
		parsed, parseErr := strconv.Atoi(raw)
		if parseErr != nil || parsed < 1 || parsed > 64 {
			panic("GONOTIFY_WORKERS must be between 1 and 64")
		}
		workers = parsed
	}
	grace := 15 * time.Second
	if raw := os.Getenv("GONOTIFY_SHUTDOWN_GRACE"); raw != "" {
		d, e := time.ParseDuration(raw)
		if e != nil || d <= 0 {
			panic("GONOTIFY_SHUTDOWN_GRACE must be a positive duration")
		}
		grace = d
	}
	pool := startWorkerPool(a, context.Background(), workers)
	srv := &http.Server{Addr: "127.0.0.1:8080", Handler: a.handler(), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 0, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 1 << 20}
	signals := make(chan os.Signal, 2)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.ListenAndServe() }()
	a.log.Info("GoNotify listening", "addr", srv.Addr, "workers", workers)
	select {
	case sig := <-signals:
		a.log.Info("shutdown requested", "signal", sig.String())
	case err = <-serveErr:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			a.log.Error("server failed", "error", err)
		}
	}
	a.beginShutdown()
	// Give HTTP/SSE handlers a short independent bound, then close remaining streams.
	httpGrace := grace
	if httpGrace > 2*time.Second {
		httpGrace = 2 * time.Second
	}
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), httpGrace)
	_ = srv.Shutdown(shutdownCtx)
	shutdownCancel()
	a.closeSubscribers()
	_ = srv.Close()
	if err = pool.Shutdown(grace); err != nil {
		a.log.Error("worker shutdown", "error", err)
	}
	pool.cancel()
	_ = srv.Close()
	a.finishShutdown()
	if err = <-serveErr; err != nil && !errors.Is(err, http.ErrServerClosed) {
		a.log.Error("server failed", "error", err)
	}
	if err = db.Close(); err != nil {
		a.log.Error("database close failed", "error", err)
	}
}

func (a *App) rejectWhileStopping(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		a.claimMu.Lock()
		defer a.claimMu.Unlock()
		if a.stopping.Load() {
			http.Error(w, "shutting down", http.StatusServiceUnavailable)
			return
		}
		next(w, r)
	}
}

func (a *App) shutdownSignal() <-chan struct{} {
	a.shutdownOnce.Do(func() { a.shutdownDone = make(chan struct{}) })
	return a.shutdownDone
}

func (a *App) closeSubscribers() {
	a.mu.Lock()
	defer a.mu.Unlock()
	for ch := range a.subs {
		close(ch)
		delete(a.subs, ch)
	}
}

func (a *App) beginShutdown() <-chan struct{} {
	done := a.shutdownSignal()
	a.claimMu.Lock()
	a.stopping.Store(true)
	a.claimMu.Unlock()
	a.shutdownCloseOnce.Do(func() { close(a.shutdownDone) })
	return done
}

func (a *App) finishShutdown() {
	a.beginShutdown()
	a.shutdownCloseOnce.Do(func() { close(a.shutdownDone) })
}

func (a *App) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		if a.stopping.Load() {
			http.Error(w, "shutting down", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
		io.WriteString(w, "ok\n")
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		if a.stopping.Load() {
			http.Error(w, "shutting down", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
		io.WriteString(w, "ready\n")
	})
	mux.HandleFunc("GET /metrics/workers", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]int32{"active": a.activeWorkers.Load(), "idle": a.idleWorkers.Load()})
	})
	mux.HandleFunc("GET /app.js", func(w http.ResponseWriter, r *http.Request) {
		b, _ := assets.ReadFile("web/app.js")
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		_, _ = w.Write(b)
	})
	mux.HandleFunc("GET /api/v1/notifications", a.auth(a.list))
	mux.HandleFunc("GET /api/v1/notifications/{id}", a.auth(a.getNotification))
	mux.HandleFunc("POST /api/v1/notifications", a.rejectWhileStopping(a.auth(a.create)))
	mux.HandleFunc("DELETE /api/v1/notifications/{id}", a.auth(a.cancelNotification))
	mux.HandleFunc("GET /api/v1/inbox", a.auth(a.listInbox))
	mux.HandleFunc("GET /api/v1/inbox/{id}", a.auth(a.getInbox))
	mux.HandleFunc("POST /api/v1/inbox/{id}/read", a.auth(a.markInboxRead))
	mux.HandleFunc("GET /api/v1/notifications/{id}/attempts", a.auth(a.listAttempts))
	mux.HandleFunc("GET /api/v1/notifications/{id}/audit", a.auth(a.listAudit))
	mux.HandleFunc("GET /api/v1/dead-letter", a.auth(a.listDeadLetter))
	mux.HandleFunc("GET /api/v1/dead-letter/{id}", a.auth(a.getDeadLetter))
	mux.HandleFunc("POST /api/v1/dead-letter/{id}/replay", a.rejectWhileStopping(a.auth(a.replayDeadLetter)))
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

func boundedPage(r *http.Request) (int, int, bool) {
	limit := 50
	offset := 0
	if raw := r.URL.Query().Get("limit"); raw != "" {
		n, e := strconv.Atoi(raw)
		if e != nil || n < 1 || n > 100 {
			return 0, 0, false
		}
		limit = n
	}
	if raw := r.URL.Query().Get("offset"); raw != "" {
		n, e := strconv.Atoi(raw)
		if e != nil || n < 0 || n > 1000000 {
			return 0, 0, false
		}
		offset = n
	}
	return limit, offset, true
}
func (a *App) owns(r *http.Request, id string) bool {
	if a.principal(r) == "administrator" {
		return true
	}
	var recipient string
	err := a.db.QueryRowContext(r.Context(), `SELECT recipient FROM notifications WHERE id=?`, id).Scan(&recipient)
	return err == nil && recipient == a.principal(r)
}
func (a *App) listAttempts(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !a.owns(r, id) {
		http.NotFound(w, r)
		return
	}
	limit, offset, ok := boundedPage(r)
	if !ok {
		http.Error(w, "invalid pagination", 400)
		return
	}
	rows, err := a.db.QueryContext(r.Context(), `SELECT id,notification_id,attempt_number,claim_id,started_at,completed_at,adapter,outcome,failure_reason,retryable,duration_ms,next_attempt_at FROM delivery_attempts WHERE notification_id=? ORDER BY attempt_number,id LIMIT ? OFFSET ?`, id, limit, offset)
	if err != nil {
		http.Error(w, "attempt query failed", 500)
		return
	}
	defer rows.Close()
	out := []deliveryAttempt{}
	for rows.Next() {
		var x deliveryAttempt
		var start, done string
		var retry int
		if err = rows.Scan(&x.ID, &x.NotificationID, &x.AttemptNumber, &x.ClaimID, &start, &done, &x.Adapter, &x.Outcome, &x.FailureReason, &retry, &x.DurationMS, &x.NextAttemptAt); err != nil {
			http.Error(w, "attempt query failed", 500)
			return
		}
		x.StartedAt, _ = time.Parse(time.RFC3339Nano, start)
		x.CompletedAt, _ = time.Parse(time.RFC3339Nano, done)
		x.Retryable = retry != 0
		out = append(out, x)
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out)
}
func (a *App) listAudit(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !a.owns(r, id) {
		http.NotFound(w, r)
		return
	}
	limit, offset, ok := boundedPage(r)
	if !ok {
		http.Error(w, "invalid pagination", 400)
		return
	}
	rows, err := a.db.QueryContext(r.Context(), `SELECT id,notification_id,event_type,occurred_at,actor,previous_state,new_state,metadata,related_notification_id FROM audit_events WHERE notification_id=? ORDER BY occurred_at,id LIMIT ? OFFSET ?`, id, limit, offset)
	if err != nil {
		http.Error(w, "audit query failed", 500)
		return
	}
	defer rows.Close()
	out := []auditEvent{}
	for rows.Next() {
		var e auditEvent
		var at string
		if err = rows.Scan(&e.ID, &e.NotificationID, &e.EventType, &at, &e.Actor, &e.PreviousState, &e.NewState, &e.Metadata, &e.RelatedNotificationID); err != nil {
			http.Error(w, "audit query failed", 500)
			return
		}
		e.OccurredAt, _ = time.Parse(time.RFC3339Nano, at)
		out = append(out, e)
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out)
}
func (a *App) listDeadLetter(w http.ResponseWriter, r *http.Request) {
	limit, offset, ok := boundedPage(r)
	if !ok {
		http.Error(w, "invalid pagination", 400)
		return
	}
	q := `SELECT id,channel,recipient,subject,message,priority,status,created_at,attempts,max_attempts,last_error FROM notifications WHERE status='failed'`
	args := []any{}
	if a.principal(r) != "administrator" {
		q += ` AND recipient=?`
		args = append(args, a.principal(r))
	}
	for _, f := range []struct{ key, col string }{{"channel", "channel"}, {"category", "last_error"}, {"from", "created_at"}, {"to", "created_at"}} {
		v := r.URL.Query().Get(f.key)
		if v == "" {
			continue
		}
		op := "="
		if f.key == "from" {
			op = ">="
		}
		if f.key == "to" {
			op = "<="
		}
		q += ` AND ` + f.col + op + `?`
		args = append(args, v)
	}
	q += ` ORDER BY created_at,id LIMIT ? OFFSET ?`
	args = append(args, limit, offset)
	rows, err := a.db.QueryContext(r.Context(), q, args...)
	if err != nil {
		http.Error(w, "dead-letter query failed", 500)
		return
	}
	defer rows.Close()
	out := []Notification{}
	for rows.Next() {
		var n Notification
		var created string
		if err = rows.Scan(&n.ID, &n.Channel, &n.Recipient, &n.Subject, &n.Message, &n.Priority, &n.Status, &created, &n.Attempts, &n.MaxAttempts, &n.FailureReason); err != nil {
			http.Error(w, "dead-letter query failed", 500)
			return
		}
		n.CreatedAt, _ = time.Parse(time.RFC3339Nano, created)
		if a.principal(r) != "administrator" && n.Recipient != a.principal(r) {
			continue
		}
		out = append(out, n)
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out)
}
func (a *App) getDeadLetter(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !a.owns(r, id) {
		http.NotFound(w, r)
		return
	}
	var n Notification
	var created string
	err := a.db.QueryRowContext(r.Context(), `SELECT id,channel,recipient,subject,message,priority,status,created_at,attempts,max_attempts,last_error FROM notifications WHERE id=? AND status='failed'`, id).Scan(&n.ID, &n.Channel, &n.Recipient, &n.Subject, &n.Message, &n.Priority, &n.Status, &created, &n.Attempts, &n.MaxAttempts, &n.FailureReason)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	n.CreatedAt, _ = time.Parse(time.RFC3339Nano, created)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(n)
}
func (a *App) replayDeadLetter(w http.ResponseWriter, r *http.Request) {
	originalID := r.PathValue("id")
	if !a.owns(r, originalID) {
		http.NotFound(w, r)
		return
	}
	key := r.Header.Get("Idempotency-Key")
	if key != "" && !validIdempotencyKey(key) {
		http.Error(w, "invalid idempotency key", 400)
		return
	}
	var original Notification
	var created string
	err := a.db.QueryRowContext(r.Context(), `SELECT id,channel,recipient,subject,message,priority,status,created_at,max_attempts FROM notifications WHERE id=? AND status='failed'`, originalID).Scan(&original.ID, &original.Channel, &original.Recipient, &original.Subject, &original.Message, &original.Priority, &original.Status, &created, &original.MaxAttempts)
	if errors.Is(err, sql.ErrNoRows) {
		var status string
		if e := a.db.QueryRowContext(r.Context(), `SELECT status FROM notifications WHERE id=?`, originalID).Scan(&status); e == nil && status != "failed" {
			http.Error(w, "notification is not terminally failed", 409)
			return
		}
		http.NotFound(w, r)
		return
	}
	if err != nil {
		http.Error(w, "replay source lookup failed", 500)
		return
	}
	if original.Channel == "smtp" && a.adapters["smtp"] == nil {
		http.Error(w, "SMTP is disabled", 503)
		return
	}
	original.CreatedAt, _ = time.Parse(time.RFC3339Nano, created)
	principal := a.principal(r)
	fingerprint, _ := json.Marshal(struct{ ID, Channel, Recipient, Subject, Message, Priority string }{original.ID, original.Channel, original.Recipient, original.Subject, original.Message, original.Priority})
	sum := sha256.Sum256(fingerprint)
	tx, err := a.db.BeginTx(r.Context(), nil)
	if err != nil {
		http.Error(w, "persistence failure", 500)
		return
	}
	defer tx.Rollback()
	if key != "" {
		res, e := tx.ExecContext(r.Context(), `INSERT INTO replay_keys(principal,key,fingerprint,notification_id,created_at) VALUES(?,?,?,?,?) ON CONFLICT(principal,key) DO NOTHING`, principal, key, sum[:], "", leaseTimestamp(migrationNow(a)))
		if e != nil {
			http.Error(w, "replay persistence failure", 500)
			return
		}
		inserted, _ := res.RowsAffected()
		if inserted == 0 {
			var prior []byte
			var replayID string
			e = tx.QueryRowContext(r.Context(), `SELECT fingerprint,notification_id FROM replay_keys WHERE principal=? AND key=?`, principal, key).Scan(&prior, &replayID)
			if e != nil {
				http.Error(w, "replay persistence failure", 500)
				return
			}
			if !hmac.Equal(prior, sum[:]) {
				http.Error(w, "idempotency key conflict", 409)
				return
			}
			var n Notification
			var ct string
			e = tx.QueryRowContext(r.Context(), `SELECT id,channel,recipient,subject,message,priority,status,created_at,attempts,max_attempts FROM notifications WHERE id=?`, replayID).Scan(&n.ID, &n.Channel, &n.Recipient, &n.Subject, &n.Message, &n.Priority, &n.Status, &ct, &n.Attempts, &n.MaxAttempts)
			if e != nil {
				http.Error(w, "replay persistence failure", 500)
				return
			}
			n.CreatedAt, _ = time.Parse(time.RFC3339Nano, ct)
			if e = tx.Commit(); e != nil {
				http.Error(w, "replay persistence failure", 500)
				return
			}
			writeNotification(w, n)
			return
		}
	}
	id, e := randomID()
	if e != nil {
		http.Error(w, "request failed", 500)
		return
	}
	now := migrationNow(a)
	replay := original
	replay.ID = id
	replay.Status = "pending"
	replay.CreatedAt = now
	replay.Attempts = 0
	replay.MaxAttempts = original.MaxAttempts
	if replay.MaxAttempts <= 0 {
		replay.MaxAttempts = a.maxAttempts
	}
	res, e := tx.ExecContext(r.Context(), `INSERT INTO notifications(id,channel,recipient,subject,message,priority,status,created_at,max_attempts) SELECT ?,?,?,?,?,?,'pending',?,? WHERE (SELECT count(*) FROM notifications WHERE status IN ('pending','processing','retry_scheduled')) < ?`, id, replay.Channel, replay.Recipient, replay.Subject, replay.Message, replay.Priority, now.Format(time.RFC3339Nano), replay.MaxAttempts, a.capacity)
	if e != nil {
		http.Error(w, "replay persistence failed", 500)
		return
	}
	count, _ := res.RowsAffected()
	if count != 1 {
		http.Error(w, "queue full", 503)
		return
	}
	if key != "" {
		if _, e = tx.ExecContext(r.Context(), `UPDATE replay_keys SET notification_id=? WHERE principal=? AND key=?`, id, principal, key); e != nil {
			http.Error(w, "replay persistence failed", 500)
			return
		}
	}
	if e = addAudit(r.Context(), tx, originalID, "notification.replayed", principal, "failed", "failed", "{}", id, now); e != nil {
		http.Error(w, "replay persistence failed", 500)
		return
	}
	if e = addAudit(r.Context(), tx, id, "notification.created", principal, "", "pending", "{}", originalID, now); e != nil {
		http.Error(w, "replay persistence failed", 500)
		return
	}
	if e = tx.Commit(); e != nil {
		http.Error(w, "replay persistence failed", 500)
		return
	}
	a.publish(replay)
	writeNotification(w, replay)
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
	if err = addAudit(r.Context(), tx, n.ID, "notification.created", principal, "", "pending", "{}", "", migrationNow(a)); err != nil {
		http.Error(w, "persistence failure", 500)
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

func (a *App) getNotification(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !a.owns(r, id) {
		http.NotFound(w, r)
		return
	}
	var n Notification
	var created string
	err := a.db.QueryRowContext(r.Context(), `SELECT id,channel,recipient,subject,message,priority,status,created_at,attempts,max_attempts,last_error FROM notifications WHERE id=?`, id).Scan(&n.ID, &n.Channel, &n.Recipient, &n.Subject, &n.Message, &n.Priority, &n.Status, &created, &n.Attempts, &n.MaxAttempts, &n.FailureReason)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	n.CreatedAt, _ = time.Parse(time.RFC3339Nano, created)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(n)
}

func (a *App) list(w http.ResponseWriter, r *http.Request) {
	query := `SELECT id,channel,recipient,subject,message,priority,status,created_at FROM notifications ORDER BY created_at DESC LIMIT 100`
	var rows *sql.Rows
	var err error
	if principal := a.principal(r); principal != "administrator" {
		rows, err = a.db.QueryContext(r.Context(), `SELECT id,channel,recipient,subject,message,priority,status,created_at FROM notifications WHERE recipient=? ORDER BY created_at DESC LIMIT 100`, principal)
	} else {
		rows, err = a.db.QueryContext(r.Context(), query)
	}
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
func (a *App) cancelNotification(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !a.owns(r, id) {
		http.NotFound(w, r)
		return
	}
	tx, err := a.db.BeginTx(r.Context(), nil)
	if err != nil {
		http.Error(w, "cancellation failed", 500)
		return
	}
	defer tx.Rollback()
	var status string
	if err = tx.QueryRowContext(r.Context(), `SELECT status FROM notifications WHERE id=?`, id).Scan(&status); err != nil {
		http.NotFound(w, r)
		return
	}
	if status != "pending" && status != "retry_scheduled" {
		http.Error(w, "notification cannot be cancelled in its current state", 409)
		return
	}
	now := migrationNow(a)
	res, err := tx.ExecContext(r.Context(), `UPDATE notifications SET status='cancelled',next_attempt_at='',lease_owner='',lease_until='' WHERE id=? AND status=?`, id, status)
	if err != nil {
		http.Error(w, "cancellation failed", 500)
		return
	}
	count, _ := res.RowsAffected()
	if count != 1 {
		http.Error(w, "notification state changed", 409)
		return
	}
	if err = addAudit(r.Context(), tx, id, "notification.cancelled", a.principal(r), status, "cancelled", "{}", "", now); err != nil {
		http.Error(w, "cancellation failed", 500)
		return
	}
	if err = tx.Commit(); err != nil {
		http.Error(w, "cancellation failed", 500)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (a *App) markInboxRead(w http.ResponseWriter, r *http.Request) {
	tx, err := a.db.BeginTx(r.Context(), nil)
	if err != nil {
		http.Error(w, "inbox update failed", 500)
		return
	}
	defer tx.Rollback()
	id := r.PathValue("id")
	principal := a.principal(r)
	now := migrationNow(a)
	var notificationID string
	if err = tx.QueryRowContext(r.Context(), `SELECT notification_id FROM inbox WHERE id=? AND recipient=?`, id, principal).Scan(&notificationID); err != nil {
		http.NotFound(w, r)
		return
	}
	res, err := tx.ExecContext(r.Context(), `UPDATE inbox SET read_at=? WHERE id=? AND recipient=? AND read_at=''`, leaseTimestamp(now), id, principal)
	if err != nil {
		http.Error(w, "inbox update failed", 500)
		return
	}
	n, err := res.RowsAffected()
	if err != nil {
		http.Error(w, "inbox update failed", 500)
		return
	}
	if n == 1 {
		if err = addAudit(r.Context(), tx, notificationID, "notification.read", principal, "unread", "read", "{}", "", now); err != nil {
			http.Error(w, "inbox update failed", 500)
			return
		}
	}
	if err = tx.Commit(); err != nil {
		http.Error(w, "inbox update failed", 500)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func leaseTimestamp(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000000000Z") }

func (a *App) recoverClaims(ctx context.Context) error {
	nowTime := migrationNow(a)
	now := leaseTimestamp(nowTime)
	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, `SELECT id,lease_owner FROM notifications WHERE status='processing' AND julianday(lease_until)<=julianday(?)`, now)
	if err != nil {
		return err
	}
	type stale struct{ id, token string }
	var expired []stale
	for rows.Next() {
		var x stale
		if err = rows.Scan(&x.id, &x.token); err != nil {
			rows.Close()
			return err
		}
		expired = append(expired, x)
	}
	if err = rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	for _, x := range expired {
		if _, err = tx.ExecContext(ctx, `UPDATE notifications SET status='pending',lease_owner='',lease_until='' WHERE id=? AND status='processing' AND lease_owner=?`, x.id, x.token); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE delivery_attempts SET completed_at=?,outcome='interrupted',failure_reason='delivery outcome uncertain after lease expiry' WHERE claim_id=? AND outcome='processing'`, now, x.token)
		if err != nil {
			return err
		}
		if err = addAudit(ctx, tx, x.id, "notification.interrupted", "system", "processing", "pending", `{"delivery_outcome":"uncertain"}`, "", nowTime); err != nil {
			return err
		}
	}
	return tx.Commit()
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
	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	now := migrationNow(a)
	res, err := tx.ExecContext(ctx, `UPDATE notifications SET status='delivered',lease_owner='',lease_until='' WHERE id=? AND status='processing' AND lease_owner=?`, id, token)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil || n != 1 {
		return false, err
	}
	var started string
	_ = tx.QueryRowContext(ctx, `SELECT started_at FROM delivery_attempts WHERE claim_id=? AND outcome='processing'`, token).Scan(&started)
	begin, _ := time.Parse(time.RFC3339Nano, started)
	duration := int64(0)
	if !begin.IsZero() {
		duration = now.Sub(begin).Milliseconds()
	}
	attempt, err := tx.ExecContext(ctx, `UPDATE delivery_attempts SET completed_at=?,outcome='delivered',duration_ms=? WHERE claim_id=? AND outcome='processing'`, leaseTimestamp(now), duration, token)
	if err != nil {
		return false, err
	}
	changed, err := attempt.RowsAffected()
	if err != nil {
		return false, err
	}
	if changed != 1 {
		return false, errors.New("delivery attempt transition rejected")
	}
	var previousState string
	if err = tx.QueryRowContext(ctx, `SELECT previous_state FROM audit_events WHERE notification_id=? AND event_type='notification.claimed' ORDER BY occurred_at DESC,id DESC LIMIT 1`, id).Scan(&previousState); err != nil {
		return false, err
	}
	if err = addAudit(ctx, tx, id, "notification.delivered", "system", previousState, "delivered", "{}", "", now); err != nil {
		return false, err
	}
	if err = tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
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
	workErr := invokeDelivery(jobCtx, deliver)
	if workErr == nil && jobCtx.Err() != nil {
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
	var previousState string
	if err = tx.QueryRowContext(ctx, `SELECT previous_state FROM audit_events WHERE notification_id=? AND event_type='notification.claimed' ORDER BY occurred_at DESC,id DESC LIMIT 1`, n.ID).Scan(&previousState); err != nil {
		return false, err
	}
	now := migrationNow(a)
	var started string
	_ = tx.QueryRowContext(ctx, `SELECT started_at FROM delivery_attempts WHERE claim_id=? AND outcome='processing'`, token).Scan(&started)
	begin, _ := time.Parse(time.RFC3339Nano, started)
	duration := int64(0)
	if !begin.IsZero() {
		duration = now.Sub(begin).Milliseconds()
	}
	attempt, err := tx.ExecContext(ctx, `UPDATE delivery_attempts SET completed_at=?,outcome='delivered',duration_ms=? WHERE claim_id=? AND outcome='processing'`, leaseTimestamp(now), duration, token)
	if err != nil {
		return false, err
	}
	changed, err := attempt.RowsAffected()
	if err != nil {
		return false, err
	}
	if changed != 1 {
		return false, errors.New("delivery attempt transition rejected")
	}
	if err = addAudit(ctx, tx, n.ID, "notification.delivered", "system", previousState, "delivered", "{}", "", now); err != nil {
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
	terminal := !isRetryable(cause) || n.Attempts >= maxAttempts
	due := ""
	now := migrationNow(a)
	if !terminal {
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
		due = leaseTimestamp(now.Add(retryDelay(n.Attempts, base, ceiling, sample)))
	}
	failure := failureSummary(cause)
	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	prev := "processing"
	next := "retry_scheduled"
	outcome := "retry_scheduled"
	if terminal {
		next = "failed"
		outcome = "failed"
	}
	query := `UPDATE notifications SET status=?,lease_owner='',lease_until='',next_attempt_at=?,last_error=? WHERE id=? AND status='processing' AND lease_owner=?`
	res, err := tx.ExecContext(ctx, query, next, due, failure, n.ID, token)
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
	claim := token
	duration := int64(0)
	var started string
	_ = tx.QueryRowContext(ctx, `SELECT started_at FROM delivery_attempts WHERE claim_id=? AND outcome='processing'`, claim).Scan(&started)
	begin, _ := time.Parse(time.RFC3339Nano, started)
	if !begin.IsZero() {
		duration = now.Sub(begin).Milliseconds()
	}
	retry := 0
	if isRetryable(cause) {
		retry = 1
	}
	attempt, err := tx.ExecContext(ctx, `UPDATE delivery_attempts SET completed_at=?,outcome=?,failure_reason=?,retryable=?,duration_ms=?,next_attempt_at=? WHERE claim_id=? AND outcome='processing'`, leaseTimestamp(now), outcome, failureSummary(cause), retry, duration, due, claim)
	if err != nil {
		return false, err
	}
	changed, err := attempt.RowsAffected()
	if err != nil {
		return false, err
	}
	if changed != 1 {
		return false, errors.New("delivery attempt transition rejected")
	}
	event := `notification.retry_scheduled`
	if terminal {
		event = `notification.failed`
	}
	if err = addAudit(ctx, tx, n.ID, event, "system", prev, next, `{}`, "", now); err != nil {
		return false, err
	}
	if err = tx.Commit(); err != nil {
		return false, err
	}
	return terminal, nil
}

func failureSummary(err error) string {
	if isRetryable(err) {
		return "retryable delivery failure"
	}
	return "permanent delivery failure"
}

func (a *App) claim(ctx context.Context) (Notification, string, bool, error) {
	a.claimMu.Lock()
	defer a.claimMu.Unlock()
	if a.stopping.Load() || ctx.Err() != nil {
		return Notification{}, "", false, nil
	}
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
	res, err := tx.ExecContext(ctx, `UPDATE notifications SET status='processing',lease_owner=?,lease_until=?,attempts=attempts+1 WHERE id=(SELECT id FROM notifications WHERE status='pending' OR (status='retry_scheduled' AND next_attempt_at<=?) ORDER BY CASE priority WHEN 'high' THEN 0 WHEN 'normal' THEN 1 ELSE 2 END,created_at,id LIMIT 1) AND (status='pending' OR (status='retry_scheduled' AND next_attempt_at<=?))`, token, lease, nowText, nowText)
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
	started := leaseTimestamp(now)
	attemptID, err := randomID()
	if err != nil {
		return Notification{}, "", false, err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO delivery_attempts(id,notification_id,attempt_number,claim_id,started_at,completed_at,adapter,outcome) VALUES(?,?,?,?,?,? ,?,'processing')`, attemptID, n.ID, n.Attempts, token, started, "", n.Channel); err != nil {
		return Notification{}, "", false, err
	}
	previousState := "pending"
	if n.Attempts > 1 {
		var lastOutcome string
		if err = tx.QueryRowContext(ctx, `SELECT outcome FROM delivery_attempts WHERE notification_id=? AND attempt_number<? ORDER BY attempt_number DESC,id DESC LIMIT 1`, n.ID, n.Attempts).Scan(&lastOutcome); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return Notification{}, "", false, err
		}
		if lastOutcome == "retry_scheduled" {
			previousState = "retry_scheduled"
		}
	}
	if err = addAudit(ctx, tx, n.ID, "notification.claimed", "system", previousState, "processing", "{}", "", now); err != nil {
		return Notification{}, "", false, err
	}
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
	tick := time.NewTicker(25 * time.Millisecond)
	defer tick.Stop()
	for {
		if a.stopping.Load() || ctx.Err() != nil {
			return
		}
		a.idleWorkers.Add(1)
		select {
		case <-ctx.Done():
			a.idleWorkers.Add(-1)
			return
		case <-a.shutdownSignal():
			a.idleWorkers.Add(-1)
			return
		case <-tick.C:
			a.idleWorkers.Add(-1)
		}
		if a.stopping.Load() {
			return
		}
		if err := a.recoverClaims(ctx); err != nil {
			if ctx.Err() == nil {
				a.log.Error("lease recovery failed", "error", err)
			}
			continue
		}
		if a.stopping.Load() {
			return
		}
		n, token, ok, err := a.claim(ctx)
		if err != nil {
			if ctx.Err() == nil && !a.stopping.Load() {
				a.log.Error("claim failed", "error", err)
			}
			continue
		}
		if !ok {
			continue
		}
		a.activeWorkers.Add(1)
		func() {
			defer a.activeWorkers.Add(-1)
			deliver := a.deliver
			if deliver == nil {
				deliver = func(workCtx context.Context, n Notification) error { return a.delivery(workCtx, n) }
			}
			completed, processErr := a.processClaim(ctx, n, token, func(workCtx context.Context) error { return deliver(workCtx, n) })
			if processErr != nil {
				var panicked adapterPanic
				if errors.As(processErr, &panicked) {
					if recoverErr := a.recoverClaimAsInterrupted(context.Background(), n.ID, token); recoverErr != nil {
						a.log.Error("panic recovery persistence failed", "notification_id", n.ID, "error", recoverErr)
					}
					return
				}
				if ctx.Err() != nil || a.stopping.Load() {
					return
				}
				terminal, failErr := a.failClaim(ctx, n, token, processErr)
				if failErr != nil {
					a.log.Error("retry scheduling failed", "id", n.ID, "error", failErr)
					return
				}
				if terminal {
					n.Status = "failed"
				} else {
					n.Status = "retry_scheduled"
				}
				a.publish(n)
				return
			}
			if completed {
				n.Status = "delivered"
				a.publish(n)
			}
		}()
	}
}

func (a *App) recoverClaimAsInterrupted(ctx context.Context, id, token string) error {
	a.log.Error("delivery adapter panic recovered", "notification_id", id, "outcome", "uncertain")
	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := migrationNow(a)
	res, err := tx.ExecContext(ctx, `UPDATE notifications SET status='pending',lease_owner='',lease_until='' WHERE id=? AND status='processing' AND lease_owner=?`, id, token)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return errors.New("interrupted notification transition rejected")
	}
	res, err = tx.ExecContext(ctx, `UPDATE delivery_attempts SET completed_at=?,outcome='interrupted',failure_reason='worker panic; delivery outcome uncertain' WHERE claim_id=? AND outcome='processing'`, leaseTimestamp(now), token)
	if err != nil {
		return err
	}
	n, err = res.RowsAffected()
	if err != nil || n != 1 {
		return errors.New("interrupted attempt transition rejected")
	}
	if err = addAudit(ctx, tx, id, "notification.interrupted", "system", "processing", "pending", `{"reason":"worker_panic","delivery_outcome":"uncertain"}`, "", now); err != nil {
		return err
	}
	return tx.Commit()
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
