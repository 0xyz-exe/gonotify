package main

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"database/sql"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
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
	ID        string    `json:"id"`
	Channel   string    `json:"channel"`
	Recipient string    `json:"recipient"`
	Subject   string    `json:"subject"`
	Message   string    `json:"message"`
	Priority  string    `json:"priority"`
	Status    string    `json:"status"`
	CreatedAt time.Time `json:"created_at"`
}

type App struct {
	db            *sql.DB
	key           string
	mu            sync.Mutex
	subs          map[chan Notification]struct{}
	log           *slog.Logger
	owner         string
	capacity      int
	leaseDuration time.Duration
	jobTimeout    time.Duration
	deliver       func(context.Context, Notification) error
	sessions      map[string]time.Time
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
	if _, err = db.Exec(`PRAGMA journal_mode=WAL; PRAGMA busy_timeout=5000; CREATE TABLE IF NOT EXISTS notifications (id TEXT PRIMARY KEY, channel TEXT NOT NULL, recipient TEXT NOT NULL, subject TEXT NOT NULL, message TEXT NOT NULL, priority TEXT NOT NULL, status TEXT NOT NULL DEFAULT 'pending', created_at TEXT NOT NULL, lease_owner TEXT NOT NULL DEFAULT '', lease_until TEXT NOT NULL DEFAULT ''); CREATE INDEX IF NOT EXISTS notifications_status_created ON notifications(status, created_at);`); err != nil {
		panic(err)
	}
	for _, column := range []string{"lease_owner TEXT NOT NULL DEFAULT ''", "lease_until TEXT NOT NULL DEFAULT ''"} {
		name := strings.Fields(column)[0]
		rows, e := db.Query(`PRAGMA table_info(notifications)`)
		if e != nil {
			panic(e)
		}
		found := false
		for rows.Next() {
			var cid int
			var n, typ string
			var notnull, pk int
			var def any
			if e = rows.Scan(&cid, &n, &typ, &notnull, &def, &pk); e != nil {
				rows.Close()
				panic(e)
			}
			if n == name {
				found = true
			}
		}
		rows.Close()
		if !found {
			if _, e = db.Exec(`ALTER TABLE notifications ADD COLUMN ` + column); e != nil {
				panic(e)
			}
		}
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ownerBytes := make([]byte, 16)
	if _, err = rand.Read(ownerBytes); err != nil {
		panic(err)
	}
	a := &App{db: db, key: key, subs: make(map[chan Notification]struct{}), log: slog.New(slog.NewJSONHandler(os.Stdout, nil)), owner: hex.EncodeToString(ownerBytes), capacity: 1000}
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
		got := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if got == r.Header.Get("Authorization") || subtle.ConstantTimeCompare([]byte(got), []byte(a.key)) != 1 {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next(w, r)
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
	if n.Channel != "in_app" && n.Channel != "simulated" {
		http.Error(w, "unsupported channel", 400)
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
	id := make([]byte, 16)
	if _, err := rand.Read(id); err != nil {
		http.Error(w, "request failed", 500)
		return
	}
	n.ID = hex.EncodeToString(id)
	n.Status = "pending"
	n.CreatedAt = time.Now().UTC()
	res, err := a.db.ExecContext(r.Context(), `INSERT INTO notifications(id,channel,recipient,subject,message,priority,status,created_at) SELECT ?,?,?,?,?,?,?,? WHERE (SELECT count(*) FROM notifications WHERE status IN ('pending','processing')) < ?`, n.ID, n.Channel, n.Recipient, n.Subject, n.Message, n.Priority, n.Status, n.CreatedAt.Format(time.RFC3339Nano), a.capacity)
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
	a.publish(n)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(202)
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
	return a.completeClaim(ctx, n.ID, token)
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
	lease := leaseTimestamp(time.Now().Add(duration))
	res, err := tx.ExecContext(ctx, `UPDATE notifications SET status='processing',lease_owner=?,lease_until=? WHERE id=(SELECT id FROM notifications WHERE status='pending' ORDER BY CASE priority WHEN 'high' THEN 0 WHEN 'normal' THEN 1 ELSE 2 END,created_at LIMIT 1) AND status='pending'`, token, lease)
	if err != nil {
		return Notification{}, "", false, err
	}
	changed, err := res.RowsAffected()
	if err != nil || changed == 0 {
		return Notification{}, "", false, err
	}
	var n Notification
	var created string
	err = tx.QueryRowContext(ctx, `SELECT id,channel,recipient,subject,message,priority,status,created_at FROM notifications WHERE status='processing' AND lease_owner=?`, token).Scan(&n.ID, &n.Channel, &n.Recipient, &n.Subject, &n.Message, &n.Priority, &n.Status, &created)
	if err != nil {
		return Notification{}, "", false, err
	}
	n.CreatedAt, _ = time.Parse(time.RFC3339Nano, created)
	if err = tx.Commit(); err != nil {
		return Notification{}, "", false, err
	}
	return n, token, true, nil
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
				deliver = func(context.Context, Notification) error { return nil }
			}
			completed, err := a.processClaim(ctx, n, token, func(workCtx context.Context) error { return deliver(workCtx, n) })
			if err != nil {
				a.log.Error("processing failed", "id", n.ID, "error", err)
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
