package main

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"database/sql"
	_ "modernc.org/sqlite"
)

func testApp(t *testing.T) *App {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	db.SetMaxOpenConns(1)
	if err := migrate(db); err != nil {
		t.Fatal(err)
	}
	return &App{db: db, key: "test-key", owner: "test-owner", capacity: 1000, subs: make(map[chan Notification]struct{})}
}

func TestCreateRequiresBearerAndRejectsBadInput(t *testing.T) {
	a := testApp(t)
	h := a.auth(a.create)
	for _, tc := range []struct {
		name, auth, body string
		want             int
	}{
		{"no auth", "", `{"channel":"simulated","recipient":"u","subject":"s","message":"m"}`, http.StatusUnauthorized},
		{"unsupported channel", "Bearer test-key", `{"channel":"smtp","recipient":"u","subject":"s","message":"m"}`, http.StatusBadRequest},
		{"missing fields", "Bearer test-key", `{"channel":"simulated","recipient":"u"}`, http.StatusBadRequest},
		{"valid", "Bearer test-key", `{"channel":"simulated","recipient":"u","subject":"s","message":"m"}`, http.StatusAccepted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodPost, "/api/v1/notifications", strings.NewReader(tc.body))
			if tc.auth != "" {
				r.Header.Set("Authorization", tc.auth)
			}
			w := httptest.NewRecorder()
			h(w, r)
			if w.Code != tc.want {
				t.Fatalf("status=%d want=%d body=%s", w.Code, tc.want, w.Body.String())
			}
		})
	}
}

func TestCreateRejectsTrailingJSON(t *testing.T) {
	a := testApp(t)
	for _, body := range []string{
		`{"channel":"simulated","recipient":"u","subject":"s","message":"m"} {}`,
		`{"channel":"simulated","recipient":"u","subject":"s","message":"m"} trailing`,
	} {
		r := httptest.NewRequest(http.MethodPost, "/api/v1/notifications", strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer test-key")
		w := httptest.NewRecorder()
		a.auth(a.create)(w, r)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("body=%q status=%d; want 400", body, w.Code)
		}
	}
}

func TestBrowserSessionProtectsSSEWithoutBearerHeader(t *testing.T) {
	a := testApp(t)
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/api/v1/session", nil)
	r.Header.Set("Authorization", "Bearer test-key")
	a.auth(a.createBrowserSession)(w, r)
	cookies := w.Result().Cookies()
	if len(cookies) != 1 || !cookies[0].HttpOnly || cookies[0].SameSite != http.SameSiteStrictMode {
		t.Fatalf("unsafe or missing session cookie: %#v", cookies)
	}
	without := httptest.NewRecorder()
	a.sessionAuth(a.events)(without, httptest.NewRequest(http.MethodGet, "/api/v1/events", nil))
	if without.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated SSE status=%d", without.Code)
	}
	stream := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/events", nil)
	req.AddCookie(cookies[0])
	ctx, cancel := context.WithCancel(req.Context())
	req = req.WithContext(ctx)
	cancel()
	a.sessionAuth(a.events)(stream, req)
	if got := stream.Header().Get("Content-Type"); got != "text/event-stream" {
		t.Fatalf("SSE content type=%q", got)
	}
}

func TestDurableRetrySchedulesAndClaimsOnlyWhenDue(t *testing.T) {
	a := testApp(t)
	a.now = func() time.Time { return time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC) }
	a.retryBase, a.retryMaxDelay, a.maxAttempts = time.Minute, time.Hour, 3
	insertPending(t, a, "retry-job")
	n, token, ok, err := a.claim(context.Background())
	if err != nil || !ok {
		t.Fatalf("claim: ok=%v err=%v", ok, err)
	}
	if n.Attempts != 1 {
		t.Fatalf("attempts=%d want=1", n.Attempts)
	}
	if done, err := a.failClaim(context.Background(), n, token, errTransient); err != nil || done {
		t.Fatalf("schedule retry: terminal=%v err=%v", done, err)
	}
	var status string
	var due string
	if err := a.db.QueryRow(`SELECT status,next_attempt_at FROM notifications WHERE id='retry-job'`).Scan(&status, &due); err != nil {
		t.Fatal(err)
	}
	if status != "retry_scheduled" {
		t.Fatalf("status=%q", status)
	}
	if _, _, ok, err := a.claim(context.Background()); err != nil || ok {
		t.Fatalf("claimed before due: ok=%v err=%v", ok, err)
	}
	a.now = func() time.Time { return time.Date(2026, 12, 7, 12, 2, 0, 0, time.UTC) }
	n, token, ok, err = a.claim(context.Background())
	if err != nil || !ok || n.Attempts != 2 {
		t.Fatalf("due claim: n=%+v ok=%v err=%v", n, ok, err)
	}
	if done, err := a.failClaim(context.Background(), n, token, errPermanent); err != nil || !done {
		t.Fatalf("permanent failure terminal=%v err=%v", done, err)
	}
	if err := a.db.QueryRow(`SELECT status FROM notifications WHERE id='retry-job'`).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != "failed" {
		t.Fatalf("terminal status=%q", status)
	}
}

func TestWorkerRetriesDurablyAndProcessesOtherJobs(t *testing.T) {
	a := testApp(t)
	var clockMu sync.Mutex
	clock := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	a.now = func() time.Time { clockMu.Lock(); defer clockMu.Unlock(); return clock }
	a.retryBase, a.retryMaxDelay, a.maxAttempts = time.Minute, time.Hour, 3
	insertPending(t, a, "retry-first")
	insertPending(t, a, "other-job")
	var mu sync.Mutex
	attempts := 0
	a.deliver = func(_ context.Context, n Notification) error {
		if n.ID == "retry-first" {
			mu.Lock()
			defer mu.Unlock()
			attempts++
			if attempts == 1 {
				return errTransient
			}
		}
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go a.worker(ctx)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var retryStatus, otherStatus string
		_ = a.db.QueryRow(`SELECT status FROM notifications WHERE id='retry-first'`).Scan(&retryStatus)
		_ = a.db.QueryRow(`SELECT status FROM notifications WHERE id='other-job'`).Scan(&otherStatus)
		if retryStatus == "retry_scheduled" && otherStatus == "delivered" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	var retryStatus, otherStatus string
	if err := a.db.QueryRow(`SELECT status FROM notifications WHERE id='retry-first'`).Scan(&retryStatus); err != nil {
		t.Fatal(err)
	}
	if err := a.db.QueryRow(`SELECT status FROM notifications WHERE id='other-job'`).Scan(&otherStatus); err != nil {
		t.Fatal(err)
	}
	if retryStatus != "retry_scheduled" || otherStatus != "delivered" {
		t.Fatalf("worker not available during backoff: retry=%q other=%q", retryStatus, otherStatus)
	}
	clockMu.Lock()
	clock = clock.Add(2 * time.Minute)
	clockMu.Unlock()
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		_ = a.db.QueryRow(`SELECT status FROM notifications WHERE id='retry-first'`).Scan(&retryStatus)
		if retryStatus == "delivered" {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("subsequent delivery did not finish retry; status=%q", retryStatus)
}

func TestRetryRejectsStaleAndCancelledClaimsAndExhausts(t *testing.T) {
	a := testApp(t)
	a.maxAttempts = 1
	insertPending(t, a, "exhausted")
	if _, err := a.db.Exec(`UPDATE notifications SET max_attempts=1 WHERE id='exhausted'`); err != nil {
		t.Fatal(err)
	}
	n, token, ok, err := a.claim(context.Background())
	if err != nil || !ok {
		t.Fatalf("claim: %v %v", ok, err)
	}
	terminal, err := a.failClaim(context.Background(), n, token, errTransient)
	if err != nil || !terminal {
		t.Fatalf("exhaustion: terminal=%v err=%v", terminal, err)
	}
	var status string
	if err := a.db.QueryRow(`SELECT status FROM notifications WHERE id='exhausted'`).Scan(&status); err != nil || status != "failed" {
		t.Fatalf("exhausted status=%q err=%v", status, err)
	}
	insertPending(t, a, "cancelled")
	n, token, ok, err = a.claim(context.Background())
	if err != nil || !ok {
		t.Fatalf("claim cancelled candidate: %v %v", ok, err)
	}
	if _, err := a.db.Exec(`UPDATE notifications SET status='cancelled' WHERE id='cancelled' AND lease_owner=?`, token); err != nil {
		t.Fatal(err)
	}
	if terminal, err = a.failClaim(context.Background(), n, token, errTransient); err == nil || terminal {
		t.Fatalf("cancelled job scheduled: terminal=%v err=%v", terminal, err)
	}
	if terminal, err = a.failClaim(context.Background(), n, "stale", errTransient); err == nil || terminal {
		t.Fatalf("stale token accepted: terminal=%v err=%v", terminal, err)
	}
	if err := a.db.QueryRow(`SELECT status FROM notifications WHERE id='cancelled'`).Scan(&status); err != nil || status != "cancelled" {
		t.Fatalf("cancelled status=%q err=%v", status, err)
	}
}

func TestRetrySurvivesDatabaseRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "retry-restart.db")
	open := func() *sql.DB {
		db, err := sql.Open("sqlite", path)
		if err != nil {
			t.Fatal(err)
		}
		db.SetMaxOpenConns(1)
		if err := migrate(db); err != nil {
			t.Fatal(err)
		}
		return db
	}
	db := open()
	a := &App{db: db, owner: "before", retryBase: time.Second, retryMaxDelay: time.Minute, retrySample: func() float64 { return .5 }}
	insertPending(t, a, "restart-retry")
	n, token, ok, err := a.claim(context.Background())
	if err != nil || !ok {
		t.Fatalf("claim: %v %v", ok, err)
	}
	if _, err = a.failClaim(context.Background(), n, token, errTransient); err != nil {
		t.Fatal(err)
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	db = open()
	defer db.Close()
	a = &App{db: db, owner: "after", now: func() time.Time { return time.Now().Add(time.Hour) }}
	n, _, ok, err = a.claim(context.Background())
	if err != nil || !ok || n.ID != "restart-retry" || n.Attempts != 2 {
		t.Fatalf("restart claim n=%+v ok=%v err=%v", n, ok, err)
	}
}

func TestDurableRetryMigrationPreservesExistingRows(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "legacy.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	_, err = db.Exec(`CREATE TABLE notifications (id TEXT PRIMARY KEY, channel TEXT NOT NULL, recipient TEXT NOT NULL, subject TEXT NOT NULL, message TEXT NOT NULL, priority TEXT NOT NULL, status TEXT NOT NULL, created_at TEXT NOT NULL, lease_owner TEXT NOT NULL DEFAULT '', lease_until TEXT NOT NULL DEFAULT ''); INSERT INTO notifications VALUES ('old','simulated','r','s','m','normal','pending','2026-12-07T00:00:00Z','','')`)
	if err != nil {
		t.Fatal(err)
	}
	if err := migrate(db); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := db.QueryRow(`SELECT count(*) FROM notifications WHERE id='old'`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("legacy row count=%d err=%v", count, err)
	}
	if err := migrate(db); err != nil {
		t.Fatalf("repeat migration: %v", err)
	}
}

func TestRetryDelayUsesCappedExponentialAndBoundedJitter(t *testing.T) {
	for _, tc := range []struct {
		attempt int
		sample  float64
		want    time.Duration
	}{
		{1, .5, time.Second}, {2, 0, 1600 * time.Millisecond}, {3, 1, 4800 * time.Millisecond}, {1000, .5, 10 * time.Second},
	} {
		if got := retryDelay(tc.attempt, time.Second, 10*time.Second, tc.sample); got != tc.want {
			t.Errorf("attempt %d sample %v: got %s want %s", tc.attempt, tc.sample, got, tc.want)
		}
	}
	if retryDelay(0, time.Second, time.Minute, .5) != 0 || retryDelay(1, 0, time.Minute, .5) != 0 {
		t.Fatal("invalid input should return zero")
	}
	if got := retryDelay(1, time.Duration(1<<63-1), time.Duration(1<<63-1), 1); got != time.Duration(1<<63-1) {
		t.Fatalf("maximum duration jitter overflowed: got %s", got)
	}
}

func TestQueueRejectsAtCapacityWithoutPersisting(t *testing.T) {
	a := testApp(t)
	a.capacity = 1
	h := a.auth(a.create)
	body := `{"channel":"simulated","recipient":"u","subject":"s","message":"m"}`
	for i, want := range []int{http.StatusAccepted, http.StatusServiceUnavailable} {
		r := httptest.NewRequest(http.MethodPost, "/api/v1/notifications", strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer test-key")
		w := httptest.NewRecorder()
		h(w, r)
		if w.Code != want {
			t.Fatalf("request %d status=%d want=%d", i, w.Code, want)
		}
	}
	var count int
	if err := a.db.QueryRow(`SELECT count(*) FROM notifications`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("persisted count=%d want=1", count)
	}
}

func TestConcurrentQueueAdmissionNeverPersistsBeyondCapacity(t *testing.T) {
	a := testApp(t)
	a.capacity = 1
	body := `{"channel":"simulated","recipient":"u","subject":"s","message":"m"}`
	var wg sync.WaitGroup
	codes := make(chan int, 16)
	for i := 0; i < cap(codes); i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := httptest.NewRequest(http.MethodPost, "/api/v1/notifications", strings.NewReader(body))
			r.Header.Set("Authorization", "Bearer test-key")
			w := httptest.NewRecorder()
			a.auth(a.create)(w, r)
			codes <- w.Code
		}()
	}
	wg.Wait()
	close(codes)
	accepted, rejected := 0, 0
	for code := range codes {
		switch code {
		case http.StatusAccepted:
			accepted++
		case http.StatusServiceUnavailable:
			rejected++
		default:
			t.Fatalf("unexpected status %d", code)
		}
	}
	if accepted != 1 || rejected != 15 {
		t.Fatalf("accepted=%d rejected=%d; want 1 and 15", accepted, rejected)
	}
	var count int
	if err := a.db.QueryRow(`SELECT count(*) FROM notifications`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("persisted=%d; capacity=1", count)
	}
}

func TestClaimIsAtomicAndCompletionFenced(t *testing.T) {
	a := testApp(t)
	insertPending(t, a, "job-1")
	first, token, ok, err := a.claim(context.Background())
	if err != nil || !ok {
		t.Fatalf("claim first: ok=%v err=%v", ok, err)
	}
	if _, _, ok, err = a.claim(context.Background()); err != nil || ok {
		t.Fatalf("duplicate claim: ok=%v err=%v", ok, err)
	}
	res, err := a.db.Exec(`UPDATE notifications SET status='delivered' WHERE id=? AND status='processing' AND lease_owner=?`, first.ID, "stale-token")
	if err != nil {
		t.Fatal(err)
	}
	changed, _ := res.RowsAffected()
	if changed != 0 {
		t.Fatalf("stale claim updated %d rows", changed)
	}
	res, err = a.db.Exec(`UPDATE notifications SET status='delivered' WHERE id=? AND status='processing' AND lease_owner=?`, first.ID, token)
	if err != nil {
		t.Fatal(err)
	}
	changed, _ = res.RowsAffected()
	if changed != 1 {
		t.Fatalf("active claim updated %d rows", changed)
	}
}

func TestSQLiteQueueAcrossProcesses(t *testing.T) {
	path := filepath.Join(t.TempDir(), "multi-process.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(`PRAGMA busy_timeout=5000; CREATE TABLE notifications (id TEXT PRIMARY KEY, channel TEXT NOT NULL, recipient TEXT NOT NULL, subject TEXT NOT NULL, message TEXT NOT NULL, priority TEXT NOT NULL, status TEXT NOT NULL, created_at TEXT NOT NULL, lease_owner TEXT NOT NULL DEFAULT '', lease_until TEXT NOT NULL DEFAULT '')`); err != nil {
		t.Fatal(err)
	}
	if err = migrate(db); err != nil {
		t.Fatal(err)
	}
	setup := &App{db: db}
	for i := 0; i < 40; i++ {
		insertPending(t, setup, fmt.Sprintf("process-job-%02d", i))
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	outputs := runQueueChildren(t, path, "claim", 2)
	seen := make(map[string]bool)
	for _, output := range outputs {
		for _, line := range strings.Split(output, "\n") {
			if strings.HasPrefix(line, "CLAIMED:") {
				id := strings.TrimPrefix(line, "CLAIMED:")
				if seen[id] {
					t.Fatalf("duplicate cross-process claim %q", id)
				}
				seen[id] = true
			}
		}
	}
	if len(seen) != 40 {
		t.Fatalf("unique claimed=%d; want 40", len(seen))
	}
}

func TestServerProcessLeaseRecoveryAndStaleCompletion(t *testing.T) {
	path := filepath.Join(t.TempDir(), "live-lease.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(`CREATE TABLE notifications (id TEXT PRIMARY KEY, channel TEXT NOT NULL, recipient TEXT NOT NULL, subject TEXT NOT NULL, message TEXT NOT NULL, priority TEXT NOT NULL, status TEXT NOT NULL, created_at TEXT NOT NULL, lease_owner TEXT NOT NULL DEFAULT '', lease_until TEXT NOT NULL DEFAULT '')`); err != nil {
		t.Fatal(err)
	}
	insertPending(t, &App{db: db}, "slow-job")
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command(os.Args[0], "-test.run=^TestServerProcessHelper$")
	cmd.Env = append(os.Environ(), "GONOTIFY_SERVER_HELPER=hold", "GONOTIFY_SERVER_DB="+path)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err = cmd.Start(); err != nil {
		t.Fatal(err)
	}
	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil {
		_ = cmd.Process.Kill()
		t.Fatal(err)
	}
	parts := strings.Split(strings.TrimSpace(line), ":")
	if len(parts) != 2 || parts[0] != "CLAIMED" || parts[1] != "slow-job" {
		_ = cmd.Process.Kill()
		t.Fatalf("unexpected child line %q", line)
	}
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()

	// Recovery runs while the first process is still executing a delayed job.
	time.Sleep(300 * time.Millisecond)
	recovery := exec.Command(os.Args[0], "-test.run=^TestServerProcessHelper$")
	recovery.Env = append(os.Environ(), "GONOTIFY_SERVER_HELPER=recover", "GONOTIFY_SERVER_DB="+path)
	out, err := recovery.CombinedOutput()
	if err != nil {
		t.Fatalf("second process recovery: %v: %s", err, out)
	}
	if strings.Contains(string(out), "RECLAIMED") {
		t.Fatalf("second process reclaimed a live lease: %s", out)
	}
	if err = cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	db, err = sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var status string
	if err = db.QueryRow(`SELECT status FROM notifications WHERE id='slow-job'`).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != "delivered" {
		t.Fatalf("delayed process status=%q; want delivered", status)
	}
}

func TestFullServerSharedDatabaseRecovery(t *testing.T) {
	path := filepath.Join(t.TempDir(), "servers.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`PRAGMA journal_mode=WAL; PRAGMA busy_timeout=5000; CREATE TABLE notifications (id TEXT PRIMARY KEY, channel TEXT NOT NULL, recipient TEXT NOT NULL, subject TEXT NOT NULL, message TEXT NOT NULL, priority TEXT NOT NULL, status TEXT NOT NULL DEFAULT 'pending', created_at TEXT NOT NULL, lease_owner TEXT NOT NULL DEFAULT '', lease_until TEXT NOT NULL DEFAULT ''); CREATE TABLE deliveries (id INTEGER PRIMARY KEY)`)
	if err != nil {
		t.Fatal(err)
	}
	if err = migrate(db); err != nil {
		t.Fatal(err)
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	var servers []*exec.Cmd
	t.Cleanup(func() {
		for _, server := range servers {
			if server.Process != nil && server.ProcessState == nil {
				_ = server.Process.Kill()
			}
			_ = server.Wait()
		}
	})
	start := func() (*exec.Cmd, string) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		addr := ln.Addr().String()
		ln.Close()
		cmd := exec.Command(os.Args[0], "-test.run=^TestServerProcessHelper$")
		cmd.Env = append(os.Environ(), "GONOTIFY_SERVER_HELPER=serve", "GONOTIFY_SERVER_DB="+path, "GONOTIFY_SERVER_ADDR="+addr)
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		servers = append(servers, cmd)
		client := &http.Client{Timeout: 100 * time.Millisecond}
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			resp, err := client.Get("http://" + addr + "/healthz")
			if err == nil {
				resp.Body.Close()
				return cmd, addr
			}
			time.Sleep(25 * time.Millisecond)
		}
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatal("server did not become healthy")
		return nil, ""
	}
	first, addr := start()
	client := &http.Client{Timeout: 2 * time.Second}
	payload := `{"channel":"simulated","recipient":"integration","subject":"restart","message":"test"}`
	req, _ := http.NewRequest(http.MethodPost, "http://"+addr+"/api/v1/notifications", strings.NewReader(payload))
	req.Header.Set("Authorization", "Bearer integration-test-key")
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusAccepted {
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		t.Fatalf("enqueue status=%d body=%s", resp.StatusCode, b)
	}
	resp.Body.Close()
	deadline := time.Now().Add(3 * time.Second)
	var status string
	for time.Now().Before(deadline) {
		db, _ = sql.Open("sqlite", path)
		_ = db.QueryRow(`SELECT status FROM notifications`).Scan(&status)
		db.Close()
		if status == "processing" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if status != "processing" {
		t.Fatalf("job status=%q; want processing", status)
	}
	second, _ := start()
	time.Sleep(450 * time.Millisecond)
	db, _ = sql.Open("sqlite", path)
	var deliveries int
	_ = db.QueryRow(`SELECT count(*) FROM deliveries`).Scan(&deliveries)
	db.Close()
	if deliveries != 0 {
		t.Fatalf("second server duplicated valid leased work; deliveries=%d", deliveries)
	}
	_ = first.Process.Kill()
	_ = first.Wait()
	defer func() { _ = second.Process.Kill(); _ = second.Wait() }()
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		db, _ = sql.Open("sqlite", path)
		_ = db.QueryRow(`SELECT count(*) FROM deliveries`).Scan(&deliveries)
		_ = db.QueryRow(`SELECT status FROM notifications`).Scan(&status)
		db.Close()
		if status == "delivered" {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	if status != "delivered" || deliveries != 1 {
		t.Fatalf("after restart status=%q deliveries=%d; want delivered/1", status, deliveries)
	}
}

func TestServerProcessHelper(t *testing.T) {
	mode := os.Getenv("GONOTIFY_SERVER_HELPER")
	if mode == "" {
		return
	}
	if mode == "serve" {
		db, err := sql.Open("sqlite", os.Getenv("GONOTIFY_SERVER_DB"))
		if err != nil {
			t.Fatal(err)
		}
		db.SetMaxOpenConns(1)
		_, err = db.Exec(`PRAGMA busy_timeout=5000`)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		a := &App{db: db, key: "integration-test-key", owner: fmt.Sprintf("server-%d", os.Getpid()), capacity: 1000, subs: make(map[chan Notification]struct{}), log: slog.New(slog.NewTextHandler(io.Discard, nil)), leaseDuration: 300 * time.Millisecond, jobTimeout: 10 * time.Second}
		if err = a.recoverClaims(ctx); err != nil {
			t.Fatal(err)
		}
		a.deliver = func(ctx context.Context, n Notification) error {
			timer := time.NewTimer(1200 * time.Millisecond)
			defer timer.Stop()
			select {
			case <-timer.C:
				_, err := db.ExecContext(ctx, `INSERT INTO deliveries DEFAULT VALUES`)
				return err
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		for i := 0; i < 2; i++ {
			go a.worker(ctx)
		}
		server := &http.Server{Addr: os.Getenv("GONOTIFY_SERVER_ADDR"), Handler: a.handler()}
		if err = server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			t.Fatal(err)
		}
		return
	}
	db, err := sql.Open("sqlite", os.Getenv("GONOTIFY_SERVER_DB"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if _, err = db.Exec(`PRAGMA busy_timeout=5000`); err != nil {
		t.Fatal(err)
	}
	if err = migrate(db); err != nil {
		t.Fatal(err)
	}
	a := &App{db: db, owner: "process-owner", leaseDuration: 200 * time.Millisecond}
	if mode == "hold" {
		n, token, ok, err := a.claim(context.Background())
		if err != nil || !ok {
			t.Fatalf("claim: ok=%v err=%v", ok, err)
		}
		fmt.Println("CLAIMED:" + n.ID)
		completed, err := a.processClaim(context.Background(), n, token, func(ctx context.Context) error {
			timer := time.NewTimer(900 * time.Millisecond)
			defer timer.Stop()
			select {
			case <-timer.C:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		})
		if err != nil || !completed {
			t.Fatalf("delayed processing: completed=%v err=%v", completed, err)
		}
		return
	}
	if mode == "recover" {
		if err = a.recoverClaims(context.Background()); err != nil {
			t.Fatal(err)
		}
		_, _, ok, err := a.claim(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if ok {
			fmt.Println("RECLAIMED")
		}
		return
	}
	t.Fatalf("unknown helper mode %q", mode)
}

func TestQueueCapacityAcrossProcesses(t *testing.T) {
	path := filepath.Join(t.TempDir(), "capacity.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	if _, err = db.Exec(`PRAGMA busy_timeout=5000; CREATE TABLE notifications (id TEXT PRIMARY KEY, channel TEXT NOT NULL, recipient TEXT NOT NULL, subject TEXT NOT NULL, message TEXT NOT NULL, priority TEXT NOT NULL, status TEXT NOT NULL, created_at TEXT NOT NULL, lease_owner TEXT NOT NULL DEFAULT '', lease_until TEXT NOT NULL DEFAULT '')`); err != nil {
		t.Fatal(err)
	}
	if err = migrate(db); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	outputs := runQueueChildren(t, path, "admit", 2)
	accepted, rejected := 0, 0
	for _, output := range outputs {
		for _, line := range strings.Split(output, "\n") {
			if strings.HasPrefix(line, "ACCEPTED:") {
				accepted++
			}
			if strings.HasPrefix(line, "REJECTED:") {
				rejected++
			}
		}
	}
	if accepted != 5 || rejected != 15 {
		t.Fatalf("cross-process accepted=%d rejected=%d; want 5 and 15", accepted, rejected)
	}
}

func runQueueChildren(t *testing.T, path, mode string, count int) []string {
	t.Helper()
	cmds := make([]*exec.Cmd, count)
	outputs := make([]string, count)
	buffers := make([]bytes.Buffer, count)
	for i := range cmds {
		cmd := exec.Command(os.Args[0], "-test.run=^TestQueueProcessHelper$")
		cmd.Env = append(os.Environ(), "GONOTIFY_QUEUE_HELPER=1", "GONOTIFY_QUEUE_DB="+path, "GONOTIFY_QUEUE_MODE="+mode, fmt.Sprintf("GONOTIFY_QUEUE_OWNER=child-%d", i))
		cmd.Stdout = &buffers[i]
		cmds[i] = cmd
	}
	for _, cmd := range cmds {
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
	}
	for i, cmd := range cmds {
		if err := cmd.Wait(); err != nil {
			t.Fatalf("child %d failed: %v; output=%s", i, err, buffers[i].String())
		}
		outputs[i] = buffers[i].String()
	}
	return outputs
}

func TestQueueProcessHelper(t *testing.T) {
	if os.Getenv("GONOTIFY_QUEUE_HELPER") != "1" {
		return
	}
	db, err := sql.Open("sqlite", os.Getenv("GONOTIFY_QUEUE_DB"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if _, err = db.Exec(`PRAGMA busy_timeout=5000`); err != nil {
		t.Fatal(err)
	}
	if err = migrate(db); err != nil {
		t.Fatal(err)
	}
	a := &App{db: db, key: "test-key", owner: os.Getenv("GONOTIFY_QUEUE_OWNER"), capacity: 5}
	switch os.Getenv("GONOTIFY_QUEUE_MODE") {
	case "claim":
		for {
			n, _, ok, err := a.claim(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if !ok {
				break
			}
			fmt.Println("CLAIMED:" + n.ID)
		}
	case "admit":
		for i := 0; i < 10; i++ {
			body := `{"channel":"simulated","recipient":"u","subject":"s","message":"m"}`
			r := httptest.NewRequest(http.MethodPost, "/api/v1/notifications", strings.NewReader(body))
			r.Header.Set("Authorization", "Bearer test-key")
			w := httptest.NewRecorder()
			a.auth(a.create)(w, r)
			if w.Code == http.StatusAccepted {
				fmt.Println("ACCEPTED:", i)
			} else if w.Code == http.StatusServiceUnavailable {
				fmt.Println("REJECTED:", i)
			} else {
				t.Fatalf("unexpected admission status %d: %s", w.Code, w.Body.String())
			}
		}
	default:
		t.Fatalf("unknown helper mode")
	}
	return
}

func TestConcurrentClaimsDoNotDuplicateJobs(t *testing.T) {
	a := testApp(t)
	for i := 0; i < 20; i++ {
		insertPending(t, a, fmt.Sprintf("job-%02d", i))
	}
	var wg sync.WaitGroup
	claimed := make(chan string, 20)
	errs := make(chan error, 20)
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			n, _, ok, err := a.claim(context.Background())
			if err != nil {
				errs <- err
				return
			}
			if ok {
				claimed <- n.ID
			}
		}()
	}
	wg.Wait()
	close(claimed)
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	seen := make(map[string]bool)
	for id := range claimed {
		if seen[id] {
			t.Fatalf("duplicate claim %q", id)
		}
		seen[id] = true
	}
	if len(seen) != 20 {
		t.Fatalf("claimed %d jobs; want 20", len(seen))
	}
}

func insertPending(t *testing.T, a *App, id string) {
	t.Helper()
	_, err := a.db.Exec(`INSERT INTO notifications(id,channel,recipient,subject,message,priority,status,created_at) VALUES(?,?,?,?,?,?,?,?)`, id, "simulated", "u", "s", "m", "normal", "pending", time.Now().UTC().Format(time.RFC3339Nano))
	if err != nil {
		t.Fatal(err)
	}
}

func TestPendingJobSurvivesDatabaseReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "queue.db")
	open := func() *sql.DB {
		db, err := sql.Open("sqlite", path)
		if err != nil {
			t.Fatal(err)
		}
		db.SetMaxOpenConns(1)
		return db
	}
	db := open()
	if _, err := db.Exec(`CREATE TABLE notifications (id TEXT PRIMARY KEY, channel TEXT NOT NULL, recipient TEXT NOT NULL, subject TEXT NOT NULL, message TEXT NOT NULL, priority TEXT NOT NULL, status TEXT NOT NULL, created_at TEXT NOT NULL, lease_owner TEXT NOT NULL DEFAULT '', lease_until TEXT NOT NULL DEFAULT '')`); err != nil {
		t.Fatal(err)
	}
	if err := migrate(db); err != nil {
		t.Fatal(err)
	}
	a := &App{db: db, owner: "before-restart", capacity: 10}
	insertPending(t, a, "durable-pending")
	if _, err := db.Exec(`UPDATE notifications SET status='processing',lease_owner='crashed-process',lease_until=? WHERE id=?`, time.Now().UTC().Add(-time.Second).Format(time.RFC3339Nano), "durable-pending"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db = open()
	defer db.Close()
	a = &App{db: db, owner: "after-restart", capacity: 10}
	if err := a.recoverClaims(context.Background()); err != nil {
		t.Fatal(err)
	}
	n, _, ok, err := a.claim(context.Background())
	if err != nil || !ok {
		t.Fatalf("recovered claim: ok=%v err=%v", ok, err)
	}
	if n.ID != "durable-pending" {
		t.Fatalf("recovered id=%q", n.ID)
	}
}

func TestLeaseTimestampSortsChronologically(t *testing.T) {
	earlier := leaseTimestamp(time.Date(2026, time.December, 7, 10, 0, 0, 100, time.UTC))
	later := leaseTimestamp(time.Date(2026, time.December, 7, 10, 0, 0, 900, time.UTC))
	if !(earlier < later) {
		t.Fatalf("timestamps not lexically chronological: %q >= %q", earlier, later)
	}
}

func TestRecoverClaimsAfterRestart(t *testing.T) {
	a := testApp(t)
	insertPending(t, a, "pending")
	insertPending(t, a, "processing")
	if _, err := a.db.Exec(`UPDATE notifications SET status='processing',lease_owner='old-process',lease_until=? WHERE id='processing'`, time.Now().UTC().Add(-time.Minute).Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	if err := a.recoverClaims(context.Background()); err != nil {
		t.Fatal(err)
	}
	var status, owner string
	if err := a.db.QueryRow(`SELECT status,lease_owner FROM notifications WHERE id='processing'`).Scan(&status, &owner); err != nil {
		t.Fatal(err)
	}
	if status != "pending" || owner != "" {
		t.Fatalf("recovered status=%q owner=%q", status, owner)
	}
	claimed, _, ok, err := a.claim(context.Background())
	if err != nil || !ok || claimed.ID == "" {
		t.Fatalf("reclaimed: ok=%v err=%v", ok, err)
	}
}

func TestCreateOversizedBodyIsRejected(t *testing.T) {
	a := testApp(t)
	body := `{"channel":"simulated","recipient":"u","subject":"s","message":"` + strings.Repeat("x", 65<<10) + `"}`
	r := httptest.NewRequest(http.MethodPost, "/api/v1/notifications", strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer test-key")
	w := httptest.NewRecorder()
	a.auth(a.create)(w, r)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status=%d want=%d", w.Code, http.StatusBadRequest)
	}
}

func TestCreatePersistsBeforeAccepting(t *testing.T) {
	a := testApp(t)
	r := httptest.NewRequest(http.MethodPost, "/api/v1/notifications", strings.NewReader(`{"channel":"simulated","recipient":"u","subject":"s","message":"m"}`))
	r.Header.Set("Authorization", "Bearer test-key")
	w := httptest.NewRecorder()
	a.auth(a.create)(w, r)
	if w.Code != http.StatusAccepted {
		t.Fatalf("status=%d", w.Code)
	}
	var status string
	if err := a.db.QueryRowContext(context.Background(), `SELECT status FROM notifications`).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != "pending" {
		t.Fatalf("status=%q want pending", status)
	}
}
