package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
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
	return &App{db: db, key: "test-key", owner: "test-owner", capacity: 1000, subs: make(map[chan Notification]struct{}), log: slog.New(slog.NewTextHandler(io.Discard, nil))}
}

func TestNotificationListScopesRecipients(t *testing.T) {
	a := testApp(t)
	a.principals = map[string]string{"list-token-alpha": "alpha", "list-token-bravo": "bravo"}
	for _, item := range []struct{ token, recipient string }{{"list-token-alpha", "alpha"}, {"list-token-bravo", "bravo"}} {
		r := httptest.NewRequest(http.MethodPost, "/api/v1/notifications", strings.NewReader(fmt.Sprintf(`{"channel":"simulated","recipient":%q,"subject":"%s only","message":"private"}`, item.recipient, item.recipient)))
		r.Header.Set("Authorization", "Bearer "+item.token)
		w := httptest.NewRecorder()
		a.handler().ServeHTTP(w, r)
		if w.Code != http.StatusAccepted {
			t.Fatalf("create for %s status=%d", item.recipient, w.Code)
		}
	}
	r := httptest.NewRequest(http.MethodGet, "/api/v1/notifications", nil)
	r.Header.Set("Authorization", "Bearer list-token-alpha")
	w := httptest.NewRecorder()
	a.handler().ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("list status=%d", w.Code)
	}
	var got []Notification
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Recipient != "alpha" {
		t.Fatalf("recipient list leaked another principal: %+v", got)
	}
}

func TestNotificationDetailRouteReturnsExistingRecordAndScopesRecipient(t *testing.T) {
	a := testApp(t)
	a.principals = map[string]string{"detail-token-alpha": "alpha", "detail-token-bravo": "bravo"}
	created := httptest.NewRequest(http.MethodPost, "/api/v1/notifications", strings.NewReader(`{"channel":"simulated","recipient":"alpha","subject":"detail","message":"body"}`))
	created.Header.Set("Authorization", "Bearer detail-token-alpha")
	w := httptest.NewRecorder()
	a.handler().ServeHTTP(w, created)
	if w.Code != http.StatusAccepted {
		t.Fatalf("create status=%d body=%s", w.Code, w.Body.String())
	}
	var n Notification
	if err := json.Unmarshal(w.Body.Bytes(), &n); err != nil {
		t.Fatal(err)
	}
	request := func(token string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, "/api/v1/notifications/"+n.ID, nil)
		r.Header.Set("Authorization", "Bearer "+token)
		result := httptest.NewRecorder()
		a.handler().ServeHTTP(result, r)
		return result
	}
	owner := request("detail-token-alpha")
	if owner.Code != http.StatusOK {
		t.Fatalf("owner status=%d body=%s", owner.Code, owner.Body.String())
	}
	var got Notification
	if err := json.Unmarshal(owner.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.ID != n.ID || got.Subject != "detail" || got.Message != "body" {
		t.Fatalf("detail=%+v", got)
	}
	if other := request("detail-token-bravo"); other.Code != http.StatusNotFound {
		t.Fatalf("foreign principal status=%d", other.Code)
	}
}

func TestCreateIdempotencyReturnsSameRecordAndConflictsOnChangedPayload(t *testing.T) {
	a := testApp(t)
	a.capacity = 1
	create := func(body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "/api/v1/notifications", strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer test-key")
		r.Header.Set("Idempotency-Key", "request-001")
		w := httptest.NewRecorder()
		a.handler().ServeHTTP(w, r)
		return w
	}
	body := `{"channel":"simulated","recipient":"u","subject":"s","message":"m"}`
	first := create(body)
	second := create(body)
	if first.Code != http.StatusAccepted || second.Code != http.StatusAccepted {
		t.Fatalf("statuses %d %d", first.Code, second.Code)
	}
	var a1, a2 Notification
	if err := json.Unmarshal(first.Body.Bytes(), &a1); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(second.Body.Bytes(), &a2); err != nil {
		t.Fatal(err)
	}
	if a1.ID == "" || a1.ID != a2.ID {
		t.Fatalf("duplicate ids %q %q", a1.ID, a2.ID)
	}
	if got := create(`{"channel":"simulated","recipient":"u","subject":"changed","message":"m"}`); got.Code != http.StatusConflict {
		t.Fatalf("changed key status=%d body=%s", got.Code, got.Body.String())
	}
	var count int
	if err := a.db.QueryRow(`SELECT count(*) FROM notifications`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("rows=%d err=%v", count, err)
	}
}

func TestVersionedMigrationPreservesLegacyNotificationRows(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "legacy.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if _, err = db.Exec(`CREATE TABLE notifications(id TEXT PRIMARY KEY,channel TEXT NOT NULL,recipient TEXT NOT NULL,subject TEXT NOT NULL,message TEXT NOT NULL,priority TEXT NOT NULL,status TEXT NOT NULL DEFAULT 'pending',created_at TEXT NOT NULL,lease_owner TEXT NOT NULL DEFAULT '',lease_until TEXT NOT NULL DEFAULT ''); INSERT INTO notifications(id,channel,recipient,subject,message,priority,status,created_at) VALUES('legacy-row','in_app','u','old','body','normal','pending','2026-01-01T00:00:00Z'); PRAGMA user_version=1`); err != nil {
		t.Fatal(err)
	}
	if err = migrate(db); err != nil {
		t.Fatal(err)
	}
	if err = migrate(db); err != nil {
		t.Fatalf("repeated migration: %v", err)
	}
	var version int
	var subject string
	if err = db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
		t.Fatal(err)
	}
	if err = db.QueryRow(`SELECT subject FROM notifications WHERE id='legacy-row'`).Scan(&subject); err != nil {
		t.Fatal(err)
	}
	if version != 4 || subject != "old" {
		t.Fatalf("version=%d subject=%q", version, subject)
	}
}

func TestIdempotencySurvivesDatabaseRestartAndDuplicateUsesNoCapacity(t *testing.T) {
	path := filepath.Join(t.TempDir(), "restart.db")
	open := func() *sql.DB {
		db, err := sql.Open("sqlite", path)
		if err != nil {
			t.Fatal(err)
		}
		db.SetMaxOpenConns(1)
		if err = migrate(db); err != nil {
			t.Fatal(err)
		}
		return db
	}
	db := open()
	a := &App{db: db, key: "admin-key", capacity: 1, subs: map[chan Notification]struct{}{}}
	create := func() *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "/api/v1/notifications", strings.NewReader(`{"channel":"in_app","recipient":"u","subject":"s","message":"m"}`))
		r.Header.Set("Authorization", "Bearer admin-key")
		r.Header.Set("Idempotency-Key", "persist-01")
		w := httptest.NewRecorder()
		a.handler().ServeHTTP(w, r)
		return w
	}
	first := create()
	if first.Code != http.StatusAccepted {
		t.Fatalf("first status=%d body=%s", first.Code, first.Body.String())
	}
	var original Notification
	if err := json.Unmarshal(first.Body.Bytes(), &original); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db = open()
	defer db.Close()
	a.db = db
	dup := create()
	if dup.Code != http.StatusAccepted {
		t.Fatalf("duplicate after restart status=%d body=%s", dup.Code, dup.Body.String())
	}
	var repeated Notification
	if err := json.Unmarshal(dup.Body.Bytes(), &repeated); err != nil {
		t.Fatal(err)
	}
	if repeated.ID != original.ID {
		t.Fatalf("IDs differ across restart %q %q", original.ID, repeated.ID)
	}
	var count int
	if err := db.QueryRow(`SELECT count(*) FROM notifications`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("queue rows=%d err=%v", count, err)
	}
}

func TestIdempotencyKeysAreScopedToAuthenticatedPrincipal(t *testing.T) {
	a := testApp(t)
	a.principals = map[string]string{"principal-token-alpha": "alpha", "principal-token-bravo": "bravo"}
	create := func(token, recipient string) *httptest.ResponseRecorder {
		body := fmt.Sprintf(`{"channel":"simulated","recipient":%q,"subject":"same","message":"m"}`, recipient)
		r := httptest.NewRequest(http.MethodPost, "/api/v1/notifications", strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("Idempotency-Key", "shared-key")
		w := httptest.NewRecorder()
		a.handler().ServeHTTP(w, r)
		return w
	}
	one, two := create("principal-token-alpha", "alpha"), create("principal-token-bravo", "bravo")
	if one.Code != http.StatusAccepted || two.Code != http.StatusAccepted {
		t.Fatalf("statuses=%d,%d", one.Code, two.Code)
	}
	var n1, n2 Notification
	_ = json.Unmarshal(one.Body.Bytes(), &n1)
	_ = json.Unmarshal(two.Body.Bytes(), &n2)
	if n1.ID == n2.ID {
		t.Fatal("distinct principals shared idempotency record")
	}
	var count int
	if err := a.db.QueryRow(`SELECT count(*) FROM notifications`).Scan(&count); err != nil || count != 2 {
		t.Fatalf("rows=%d err=%v", count, err)
	}
}

func TestIdempotencyConcurrentDuplicateSubmissions(t *testing.T) {
	a := testApp(t)
	a.capacity = 1
	const count = 12
	ids := make(chan string, count)
	statuses := make(chan int, count)
	var wg sync.WaitGroup
	for range count {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := httptest.NewRequest(http.MethodPost, "/api/v1/notifications", strings.NewReader(`{"channel":"simulated","recipient":"u","subject":"s","message":"m"}`))
			r.Header.Set("Authorization", "Bearer test-key")
			r.Header.Set("Idempotency-Key", "concurrent-key")
			w := httptest.NewRecorder()
			a.handler().ServeHTTP(w, r)
			statuses <- w.Code
			var n Notification
			if w.Code == http.StatusAccepted && json.Unmarshal(w.Body.Bytes(), &n) == nil {
				ids <- n.ID
			}
		}()
	}
	wg.Wait()
	close(ids)
	close(statuses)
	unique := map[string]bool{}
	for id := range ids {
		unique[id] = true
	}
	for status := range statuses {
		if status != http.StatusAccepted {
			t.Errorf("status=%d", status)
		}
	}
	if len(unique) != 1 {
		t.Fatalf("ids=%v", unique)
	}
	var rows int
	if err := a.db.QueryRow(`SELECT count(*) FROM notifications`).Scan(&rows); err != nil || rows != 1 {
		t.Fatalf("rows=%d err=%v", rows, err)
	}
}

func TestConcurrentDistinctSubmissionsRespectQueueCapacity(t *testing.T) {
	a := testApp(t)
	a.capacity = 3
	const total = 10
	statuses := make(chan int, total)
	var wg sync.WaitGroup
	for i := 0; i < total; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			body := fmt.Sprintf(`{"channel":"simulated","recipient":"u","subject":"s%d","message":"m"}`, i)
			r := httptest.NewRequest(http.MethodPost, "/api/v1/notifications", strings.NewReader(body))
			r.Header.Set("Authorization", "Bearer test-key")
			w := httptest.NewRecorder()
			a.handler().ServeHTTP(w, r)
			statuses <- w.Code
		}(i)
	}
	wg.Wait()
	close(statuses)
	accepted, rejected := 0, 0
	for s := range statuses {
		if s == http.StatusAccepted {
			accepted++
		} else if s == http.StatusServiceUnavailable {
			rejected++
		} else {
			t.Errorf("unexpected status %d", s)
		}
	}
	var rows int
	if err := a.db.QueryRow(`SELECT count(*) FROM notifications WHERE status IN ('pending','processing','retry_scheduled')`).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if accepted != 3 || rejected != total-3 || rows != 3 {
		t.Fatalf("accepted=%d rejected=%d queue rows=%d", accepted, rejected, rows)
	}
}

func TestWorkerSimulatedPermanentAndExhaustedFailures(t *testing.T) {
	for _, tc := range []struct {
		name    string
		results []error
		max     int
	}{{"permanent", []error{errPermanent}, 3}, {"exhausted", []error{errTransient, errTransient, errTransient}, 2}} {
		t.Run(tc.name, func(t *testing.T) {
			a := testApp(t)
			a.leaseDuration = 300 * time.Millisecond
			a.jobTimeout = time.Second
			a.retryBase = 5 * time.Millisecond
			a.retryMaxDelay = 5 * time.Millisecond
			a.retrySample = func() float64 { return .5 }
			a.maxAttempts = tc.max
			a.adapters = map[string]DeliveryAdapter{"simulated": &simulatedAdapter{results: append([]error{}, tc.results...)}}
			insertPending(t, a, "worker-failure")
			if _, err := a.db.Exec(`UPDATE notifications SET channel='simulated',max_attempts=? WHERE id='worker-failure'`, tc.max); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan struct{})
			go func() { defer close(done); a.worker(ctx) }()
			defer func() { cancel(); <-done }()
			deadline := time.Now().Add(3 * time.Second)
			for time.Now().Before(deadline) {
				var status string
				if err := a.db.QueryRow(`SELECT status FROM notifications WHERE id='worker-failure'`).Scan(&status); err == nil && status == "failed" {
					return
				}
				time.Sleep(10 * time.Millisecond)
			}
			t.Fatal("worker did not terminalize failure")
		})
	}
}

func TestWorkerRunsSimulatedRetrySequenceToSuccess(t *testing.T) {
	a := testApp(t)
	a.leaseDuration = 300 * time.Millisecond
	a.jobTimeout = time.Second
	a.retryBase = 5 * time.Millisecond
	a.retryMaxDelay = 5 * time.Millisecond
	a.retrySample = func() float64 { return .5 }
	a.maxAttempts = 3
	a.adapters = map[string]DeliveryAdapter{"simulated": &simulatedAdapter{results: []error{errTransient, nil}}}
	insertPending(t, a, "worker-sim-retry")
	if _, err := a.db.Exec(`UPDATE notifications SET channel='simulated' WHERE id='worker-sim-retry'`); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); a.worker(ctx) }()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		var status string
		var attempts int
		err := a.db.QueryRow(`SELECT status,attempts FROM notifications WHERE id='worker-sim-retry'`).Scan(&status, &attempts)
		if err == nil && status == "delivered" {
			cancel()
			<-done
			if attempts != 2 {
				t.Fatalf("attempts=%d want 2", attempts)
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-done
	var status string
	_ = a.db.QueryRow(`SELECT status FROM notifications WHERE id='worker-sim-retry'`).Scan(&status)
	t.Fatalf("worker retry did not deliver; status=%s", status)
}

func TestSimulatedAdapterTimeoutIsEnforced(t *testing.T) {
	adapter := &simulatedAdapter{delay: time.Second}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	started := time.Now()
	err := adapter.Deliver(ctx, Notification{ID: "synthetic"})
	if err == nil || !isRetryable(err) {
		t.Fatalf("timeout error=%v", err)
	}
	if time.Since(started) > 250*time.Millisecond {
		t.Fatalf("timeout took %s", time.Since(started))
	}
}

func TestSimulatedAdapterReturnsDeterministicResultsAndHonorsContext(t *testing.T) {
	a := testApp(t)
	adapter := &simulatedAdapter{results: []error{errTransient, errPermanent}}
	a.adapters = map[string]DeliveryAdapter{"simulated": adapter}
	n := Notification{ID: "stable-id", Channel: "simulated"}
	if err := a.delivery(context.Background(), n); !isRetryable(err) {
		t.Fatalf("first result=%v want retryable", err)
	}
	if err := a.delivery(context.Background(), n); err == nil || isRetryable(err) {
		t.Fatalf("second result=%v want permanent", err)
	}
	if err := a.delivery(context.Background(), n); err != nil {
		t.Fatalf("success result=%v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := a.delivery(ctx, n); !isRetryable(err) {
		t.Fatalf("cancelled result=%v", err)
	}
}

func TestHTTPInAppCreateRunsThroughWorkerAndInboxAPI(t *testing.T) {
	a := testApp(t)
	a.principals = map[string]string{"recipient-test-token": "recipient"}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); a.worker(ctx) }()
	r := httptest.NewRequest(http.MethodPost, "/api/v1/notifications", strings.NewReader(`{"channel":"in_app","recipient":"recipient","subject":"synthetic","message":"queued via HTTP"}`))
	r.Header.Set("Authorization", "Bearer recipient-test-token")
	w := httptest.NewRecorder()
	a.handler().ServeHTTP(w, r)
	if w.Code != http.StatusAccepted {
		cancel()
		<-done
		t.Fatalf("create=%d %s", w.Code, w.Body.String())
	}
	var n Notification
	if err := json.Unmarshal(w.Body.Bytes(), &n); err != nil {
		cancel()
		<-done
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		var status string
		if err := a.db.QueryRow(`SELECT status FROM notifications WHERE id=?`, n.ID).Scan(&status); err == nil && status == "delivered" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	inboxReq := httptest.NewRequest(http.MethodGet, "/api/v1/inbox", nil)
	inboxReq.Header.Set("Authorization", "Bearer recipient-test-token")
	inboxW := httptest.NewRecorder()
	a.handler().ServeHTTP(inboxW, inboxReq)
	cancel()
	<-done
	if inboxW.Code != http.StatusOK {
		t.Fatalf("inbox=%d %s", inboxW.Code, inboxW.Body.String())
	}
	var messages []inboxMessage
	if err := json.Unmarshal(inboxW.Body.Bytes(), &messages); err != nil || len(messages) != 1 || messages[0].NotificationID != n.ID {
		t.Fatalf("inbox=%v err=%v", messages, err)
	}
}

func TestInboxPersistsAcrossDatabaseRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "inbox-restart.db")
	open := func() *sql.DB {
		db, err := sql.Open("sqlite", path)
		if err != nil {
			t.Fatal(err)
		}
		db.SetMaxOpenConns(1)
		if err = migrate(db); err != nil {
			t.Fatal(err)
		}
		return db
	}
	db := open()
	a := &App{db: db, key: "admin", owner: "owner", capacity: 10}
	insertPending(t, a, "persisted-inbox")
	if _, err := db.Exec(`UPDATE notifications SET channel='in_app',recipient='u',subject='s',message='m' WHERE id='persisted-inbox'`); err != nil {
		t.Fatal(err)
	}
	n, token, ok, err := a.claim(context.Background())
	if err != nil || !ok {
		t.Fatalf("claim=%v err=%v", ok, err)
	}
	if done, err := a.processClaim(context.Background(), n, token, func(context.Context) error { return nil }); err != nil || !done {
		t.Fatalf("process=%v err=%v", done, err)
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	db = open()
	defer db.Close()
	var count int
	if err = db.QueryRow(`SELECT count(*) FROM inbox WHERE id='persisted-inbox' AND message='m'`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("persisted inbox count=%d err=%v", count, err)
	}
}

func TestWorkerDeliversInAppNotificationToInbox(t *testing.T) {
	a := testApp(t)
	insertPending(t, a, "worker-inbox")
	if _, err := a.db.Exec(`UPDATE notifications SET channel='in_app',recipient='synthetic-user',subject='hello',message='worker delivery' WHERE id='worker-inbox'`); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); a.worker(ctx) }()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		var status string
		if err := a.db.QueryRow(`SELECT status FROM notifications WHERE id='worker-inbox'`).Scan(&status); err == nil && status == "delivered" {
			var count int
			if err = a.db.QueryRow(`SELECT count(*) FROM inbox WHERE notification_id='worker-inbox' AND message='worker delivery'`).Scan(&count); err != nil || count != 1 {
				cancel()
				<-done
				t.Fatalf("inbox rows=%d err=%v", count, err)
			}
			cancel()
			<-done
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-done
	t.Fatal("worker did not persist in-app inbox delivery")
}

func TestInAppClaimCommitsInboxAndDeliveryAtomically(t *testing.T) {
	a := testApp(t)
	insertPending(t, a, "inbox-job")
	_, err := a.db.Exec(`UPDATE notifications SET channel='in_app',recipient='synthetic-user',subject='hello',message='world' WHERE id='inbox-job'`)
	if err != nil {
		t.Fatal(err)
	}
	n, token, ok, err := a.claim(context.Background())
	if err != nil || !ok {
		t.Fatalf("claim ok=%v err=%v", ok, err)
	}
	completed, err := a.processClaim(context.Background(), n, token, func(context.Context) error { return nil })
	if err != nil || !completed {
		t.Fatalf("process completed=%v err=%v", completed, err)
	}
	var status, recipient, subject, message string
	if err := a.db.QueryRow(`SELECT n.status,i.recipient,i.subject,i.message FROM notifications n JOIN inbox i ON i.notification_id=n.id WHERE n.id=?`, n.ID).Scan(&status, &recipient, &subject, &message); err != nil {
		t.Fatal(err)
	}
	if status != "delivered" || recipient != "synthetic-user" || subject != "hello" || message != "world" {
		t.Fatalf("unexpected committed delivery %q %q %q %q", status, recipient, subject, message)
	}
	completed, err = a.completeInAppClaim(context.Background(), n, token)
	if err == nil || completed {
		t.Fatal("stale claim must not commit delivery")
	}
	var count int
	if err := a.db.QueryRow(`SELECT count(*) FROM inbox WHERE notification_id=?`, n.ID).Scan(&count); err != nil || count != 1 {
		t.Fatalf("inbox rows=%d err=%v", count, err)
	}
}

func TestSMTPAdapterHonorsContextTimeout(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	accepted := make(chan struct{})
	go func() {
		conn, e := ln.Accept()
		if e != nil {
			return
		}
		defer conn.Close()
		close(accepted)
		time.Sleep(200 * time.Millisecond)
	}()
	adapter := smtpAdapter{config: SMTPConfig{Address: ln.Addr().String(), Host: "localhost", From: "sender@example.test", TLSMode: "disabled", Timeout: 30 * time.Millisecond}}
	started := time.Now()
	err = adapter.Deliver(context.Background(), Notification{ID: "timeout", Recipient: "recipient@example.test", Subject: "synthetic", Message: "synthetic"})
	if err == nil || time.Since(started) > 150*time.Millisecond {
		t.Fatalf("SMTP timeout err=%v duration=%s", err, time.Since(started))
	}
	<-accepted
}

func TestSMTPDisabledByDefaultAndRequiredTLSNeverDowngrades(t *testing.T) {
	a := testApp(t)
	r := httptest.NewRequest(http.MethodPost, "/api/v1/notifications", strings.NewReader(`{"channel":"smtp","recipient":"user@example.test","subject":"s","message":"m"}`))
	r.Header.Set("Authorization", "Bearer test-key")
	w := httptest.NewRecorder()
	a.handler().ServeHTTP(w, r)
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("SMTP disabled status=%d", w.Code)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		conn, e := ln.Accept()
		if e != nil {
			return
		}
		defer conn.Close()
		_, _ = io.WriteString(conn, "220 local SMTP\r\n")
		scanner := bufio.NewScanner(conn)
		for scanner.Scan() {
			line := scanner.Text()
			if strings.HasPrefix(line, "EHLO") {
				_, _ = io.WriteString(conn, "250 localhost no-starttls\r\n")
			} else if line == "QUIT" {
				return
			} else {
				_, _ = io.WriteString(conn, "250 ok\r\n")
			}
		}
	}()
	adapter := smtpAdapter{config: SMTPConfig{Address: ln.Addr().String(), Host: "localhost", From: "sender@example.test", TLSMode: "starttls-required", Timeout: time.Second}}
	err = adapter.Deliver(context.Background(), Notification{ID: "tls-downgrade", Recipient: "recipient@example.test", Subject: "synthetic", Message: "secret synthetic body"})
	if err == nil || isRetryable(err) {
		t.Fatalf("required TLS did not fail permanently: %v", err)
	}
	if strings.Contains(err.Error(), "secret synthetic body") {
		t.Fatalf("error leaked message: %v", err)
	}
}

func TestSMTPAdapterDeliversToLocalServerAndClassifiesReplies(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	got := make(chan string, 1)
	go func() {
		conn, e := ln.Accept()
		if e != nil {
			return
		}
		defer conn.Close()
		_, _ = io.WriteString(conn, "220 localhost ESMTP\r\n")
		reader := bufio.NewReader(conn)
		inData := false
		var data strings.Builder
		for {
			line, e := reader.ReadString('\n')
			if e != nil {
				return
			}
			trim := strings.TrimSpace(line)
			if inData {
				if trim == "." {
					inData = false
					got <- data.String()
					data.Reset()
					_, _ = io.WriteString(conn, "250 queued\r\n")
				} else {
					data.WriteString(line)
				}
				continue
			}
			switch {
			case strings.HasPrefix(trim, "EHLO"):
				_, _ = io.WriteString(conn, "250-localhost\r\n250 HELP\r\n")
			case strings.HasPrefix(trim, "MAIL FROM:"):
				_, _ = io.WriteString(conn, "250 ok\r\n")
			case strings.HasPrefix(trim, "RCPT TO:"):
				_, _ = io.WriteString(conn, "250 ok\r\n")
			case trim == "DATA":
				inData = true
				_, _ = io.WriteString(conn, "354 send\r\n")
			case trim == "QUIT":
				_, _ = io.WriteString(conn, "221 bye\r\n")
				return
			default:
				_, _ = io.WriteString(conn, "500 unsupported\r\n")
			}
		}
	}()
	adapter := smtpAdapter{config: SMTPConfig{Address: ln.Addr().String(), Host: "localhost", From: "sender@example.test", TLSMode: "disabled", Timeout: time.Second}}
	err = adapter.Deliver(context.Background(), Notification{ID: "smtp-test-id", Recipient: "recipient@example.test", Subject: "Synthetic", Message: "Test body"})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case body := <-got:
		if !strings.Contains(body, "Message-ID: <smtp-test-id@gonotify.local>") || !strings.Contains(body, "Test body") {
			t.Fatalf("unexpected SMTP DATA %q", body)
		}
	case <-time.After(time.Second):
		t.Fatal("SMTP DATA not received")
	}
	if isRetryable(classifySMTP(&textproto.Error{Code: 450, Msg: "temporary"})) != true {
		t.Fatal("450 should be retryable")
	}
	if isRetryable(classifySMTP(&textproto.Error{Code: 550, Msg: "permanent"})) {
		t.Fatal("550 should be permanent")
	}
}

func TestInboxAPIAuthorizedListGetReadAndAnonymousDenied(t *testing.T) {
	a := testApp(t)
	a.principals = map[string]string{"recipient-test-token": "u", "other-recipient-token": "another-user"}
	insertPending(t, a, "inbox-api")
	_, err := a.db.Exec(`UPDATE notifications SET channel='in_app',recipient='u',subject='s',message='m' WHERE id='inbox-api'`)
	if err != nil {
		t.Fatal(err)
	}
	n, token, ok, err := a.claim(context.Background())
	if err != nil || !ok {
		t.Fatalf("claim: %v %v", ok, err)
	}
	if done, err := a.processClaim(context.Background(), n, token, func(context.Context) error { return nil }); err != nil || !done {
		t.Fatalf("deliver: %v %v", done, err)
	}
	request := func(method, path, auth string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, nil)
		if auth != "" {
			r.Header.Set("Authorization", auth)
		}
		w := httptest.NewRecorder()
		a.handler().ServeHTTP(w, r)
		return w
	}
	if got := request(http.MethodGet, "/api/v1/inbox", ""); got.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous status=%d", got.Code)
	}
	list := request(http.MethodGet, "/api/v1/inbox", "Bearer recipient-test-token")
	if list.Code != http.StatusOK {
		t.Fatalf("list status=%d body=%s", list.Code, list.Body.String())
	}
	var messages []inboxMessage
	if err := json.Unmarshal(list.Body.Bytes(), &messages); err != nil || len(messages) != 1 {
		t.Fatalf("inbox=%v err=%v", messages, err)
	}
	item := request(http.MethodGet, "/api/v1/inbox/inbox-api", "Bearer recipient-test-token")
	if item.Code != http.StatusOK {
		t.Fatalf("get status=%d", item.Code)
	}
	if got := request(http.MethodPost, "/api/v1/inbox/inbox-api/read", "Bearer recipient-test-token"); got.Code != http.StatusNoContent {
		t.Fatalf("read status=%d", got.Code)
	}
	if got := request(http.MethodGet, "/api/v1/inbox/inbox-api", "Bearer other-recipient-token"); got.Code != http.StatusNotFound {
		t.Fatalf("cross-recipient status=%d", got.Code)
	}
	if got := request(http.MethodPost, "/api/v1/inbox/inbox-api/read", "Bearer other-recipient-token"); got.Code != http.StatusNotFound {
		t.Fatalf("cross-recipient read status=%d", got.Code)
	}
	var readAt string
	if err := a.db.QueryRow(`SELECT read_at FROM inbox WHERE id='inbox-api'`).Scan(&readAt); err != nil || readAt == "" {
		t.Fatalf("read_at=%q err=%v", readAt, err)
	}
}

func TestCreateRejectsInvalidAndOversizedIdempotencyKeys(t *testing.T) {
	a := testApp(t)
	for _, key := range []string{"bad key", strings.Repeat("x", 129)} {
		r := httptest.NewRequest(http.MethodPost, "/api/v1/notifications", strings.NewReader(`{"channel":"simulated","recipient":"u","subject":"s","message":"m"}`))
		r.Header.Set("Authorization", "Bearer test-key")
		r.Header.Set("Idempotency-Key", key)
		w := httptest.NewRecorder()
		a.handler().ServeHTTP(w, r)
		if w.Code != http.StatusBadRequest {
			t.Errorf("key length=%d status=%d", len(key), w.Code)
		}
	}
}

func TestM3RoutesReturnEmptyArraysAndMissingRecords(t *testing.T) {
	a := testApp(t)
	for _, path := range []string{"/api/v1/dead-letter", "/api/v1/notifications/missing/attempts", "/api/v1/notifications/missing/audit"} {
		r := httptest.NewRequest(http.MethodGet, path, nil)
		r.Header.Set("Authorization", "Bearer test-key")
		w := httptest.NewRecorder()
		a.handler().ServeHTTP(w, r)
		if w.Code != http.StatusOK || !strings.HasPrefix(w.Body.String(), "[]") {
			t.Errorf("GET %s status=%d body=%q", path, w.Code, w.Body.String())
		}
	}
}

func TestM3WorkerPersistsAttemptDLQAuditAndReplayIdempotency(t *testing.T) {
	path := filepath.Join(t.TempDir(), "m3-restart.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	if err = migrate(db); err != nil {
		t.Fatal(err)
	}
	a := testApp(t)
	_ = a.db.Close()
	a.db = db
	defer db.Close()
	a.adapters = map[string]DeliveryAdapter{"simulated": &simulatedAdapter{results: []error{errPermanent, nil}}}
	insertPending(t, a, "m3-original")
	_, err = a.db.Exec(`UPDATE notifications SET channel='simulated',recipient='user-one' WHERE id='m3-original'`)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); a.worker(ctx) }()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		var s string
		_ = a.db.QueryRow(`SELECT status FROM notifications WHERE id='m3-original'`).Scan(&s)
		if s == "failed" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	var count int
	if err = a.db.QueryRow(`SELECT count(*) FROM delivery_attempts WHERE notification_id='m3-original' AND outcome='failed'`).Scan(&count); err != nil || count != 1 {
		cancel()
		<-done
		t.Fatalf("attempt count=%d err=%v", count, err)
	}
	attemptRequest := httptest.NewRequest(http.MethodGet, "/api/v1/notifications/m3-original/attempts", nil)
	attemptRequest.Header.Set("Authorization", "Bearer test-key")
	attemptResponse := httptest.NewRecorder()
	a.handler().ServeHTTP(attemptResponse, attemptRequest)
	var attempts []map[string]any
	if attemptResponse.Code != http.StatusOK || json.Unmarshal(attemptResponse.Body.Bytes(), &attempts) != nil || len(attempts) != 1 || attempts[0]["failure_reason"] != "permanent delivery failure" || attempts[0]["claim_id"] != nil {
		cancel()
		<-done
		t.Fatalf("attempt API response status=%d body=%s", attemptResponse.Code, attemptResponse.Body.String())
	}
	request := func(method, path, token, key string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, nil)
		r.Header.Set("Authorization", "Bearer "+token)
		if key != "" {
			r.Header.Set("Idempotency-Key", key)
		}
		w := httptest.NewRecorder()
		a.handler().ServeHTTP(w, r)
		return w
	}
	if w := request(http.MethodGet, "/api/v1/dead-letter", "test-key", ""); w.Code != 200 || !strings.Contains(w.Body.String(), "m3-original") {
		cancel()
		<-done
		t.Fatalf("DLQ %d %s", w.Code, w.Body.String())
	}
	first := request(http.MethodPost, "/api/v1/dead-letter/m3-original/replay", "test-key", "replay-001")
	second := request(http.MethodPost, "/api/v1/dead-letter/m3-original/replay", "test-key", "replay-001")
	if first.Code != 202 || second.Code != 202 {
		cancel()
		<-done
		t.Fatalf("replay %d/%d", first.Code, second.Code)
	}
	var replay1, replay2 Notification
	if err = json.Unmarshal(first.Body.Bytes(), &replay1); err != nil {
		cancel()
		<-done
		t.Fatal(err)
	}
	if err = json.Unmarshal(second.Body.Bytes(), &replay2); err != nil {
		cancel()
		<-done
		t.Fatal(err)
	}
	if replay1.ID == "m3-original" || replay1.ID != replay2.ID {
		cancel()
		<-done
		t.Fatalf("replay IDs %q / %q", replay1.ID, replay2.ID)
	}
	var originalStatus string
	if err = a.db.QueryRow(`SELECT status FROM notifications WHERE id='m3-original'`).Scan(&originalStatus); err != nil || originalStatus != "failed" {
		cancel()
		<-done
		t.Fatalf("original status=%q err=%v", originalStatus, err)
	}
	delivered := false
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		var status string
		if err = a.db.QueryRow(`SELECT status FROM notifications WHERE id=?`, replay1.ID).Scan(&status); err == nil && status == "delivered" {
			delivered = true
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-done
	if !delivered {
		t.Fatal("replay did not traverse worker lifecycle to delivered")
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err = migrate(db); err != nil {
		t.Fatal(err)
	}
	var persisted int
	if err = db.QueryRow(`SELECT count(*) FROM delivery_attempts WHERE notification_id=?`, replay1.ID).Scan(&persisted); err != nil || persisted != 1 {
		t.Fatalf("replay attempt persistence count=%d err=%v", persisted, err)
	}
	var audit int
	if err = db.QueryRow(`SELECT count(*) FROM audit_events WHERE notification_id='m3-original' AND event_type='notification.replayed'`).Scan(&audit); err != nil || audit != 1 {
		t.Fatalf("replay audit persistence count=%d err=%v", audit, err)
	}
	persistedReplay := httptest.NewRequest(http.MethodPost, "/api/v1/dead-letter/m3-original/replay", nil)
	persistedReplay.Header.Set("Authorization", "Bearer test-key")
	persistedReplay.Header.Set("Idempotency-Key", "replay-001")
	persistedResponse := httptest.NewRecorder()
	a.db = db
	a.handler().ServeHTTP(persistedResponse, persistedReplay)
	var afterRestart Notification
	if persistedResponse.Code != http.StatusAccepted || json.Unmarshal(persistedResponse.Body.Bytes(), &afterRestart) != nil || afterRestart.ID != replay1.ID {
		t.Fatalf("replay idempotency after restart: status=%d body=%s", persistedResponse.Code, persistedResponse.Body.String())
	}
}

func TestM3InAppCompletionRequiresExactlyOneOpenAttempt(t *testing.T) {
	a := testApp(t)
	insertPending(t, a, "inapp-missing-attempt")
	if _, err := a.db.Exec(`UPDATE notifications SET channel='in_app' WHERE id='inapp-missing-attempt'`); err != nil {
		t.Fatal(err)
	}
	n, token, ok, err := a.claim(context.Background())
	if err != nil || !ok {
		t.Fatalf("claim ok=%v err=%v", ok, err)
	}
	if _, err = a.db.Exec(`DELETE FROM delivery_attempts WHERE claim_id=?`, token); err != nil {
		t.Fatal(err)
	}
	if done, err := a.completeInAppClaim(context.Background(), n, token); err == nil || done {
		t.Fatalf("completion accepted without attempt: done=%v err=%v", done, err)
	}
	var status string
	var inboxRows int
	if err = a.db.QueryRow(`SELECT status FROM notifications WHERE id=?`, n.ID).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if err = a.db.QueryRow(`SELECT count(*) FROM inbox WHERE notification_id=?`, n.ID).Scan(&inboxRows); err != nil {
		t.Fatal(err)
	}
	if status != "processing" || inboxRows != 0 {
		t.Fatalf("partial completion: status=%s inbox=%d", status, inboxRows)
	}
}

func TestShutdownRejectsNewWorkAndReadiness(t *testing.T) {
	a := testApp(t)
	h := a.handler()
	ready := httptest.NewRecorder()
	h.ServeHTTP(ready, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if ready.Code != http.StatusOK {
		t.Fatalf("ready status=%d", ready.Code)
	}
	a.beginShutdown()
	ready = httptest.NewRecorder()
	h.ServeHTTP(ready, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if ready.Code != http.StatusServiceUnavailable {
		t.Fatalf("shutdown readiness=%d", ready.Code)
	}
	r := httptest.NewRequest(http.MethodPost, "/api/v1/notifications", strings.NewReader(`{}`))
	r.Header.Set("Authorization", "Bearer test-key")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("shutdown intake=%d", w.Code)
	}
	var rows int
	if err := a.db.QueryRow(`SELECT count(*) FROM notifications`).Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("shutdown inserted rows=%d err=%v", rows, err)
	}
}

func TestSSEConnectionExitsWhenSubscribersAreClosed(t *testing.T) {
	a := testApp(t)
	done := make(chan struct{})
	go func() {
		defer close(done)
		a.events(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/api/v1/events", nil))
	}()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		a.mu.Lock()
		count := len(a.subs)
		a.mu.Unlock()
		if count > 0 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	a.closeSubscribers()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("SSE handler did not exit after subscribers closed")
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.subs) != 0 {
		t.Fatalf("subscriber leak: %d", len(a.subs))
	}
}

func TestWorkerPoolShutdownCancelsContextAwareDeliveryAtGrace(t *testing.T) {
	a := testApp(t)
	insertPending(t, a, "cancel-on-grace")
	started := make(chan struct{})
	a.deliver = func(ctx context.Context, _ Notification) error { close(started); <-ctx.Done(); return ctx.Err() }
	pool := startWorkerPool(a, context.Background(), 1)
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("worker did not start")
	}
	began := time.Now()
	err := pool.Shutdown(20 * time.Millisecond)
	if err == nil || time.Since(began) > time.Second {
		t.Fatalf("shutdown err=%v duration=%s", err, time.Since(began))
	}
	if a.activeWorkers.Load() != 0 || a.idleWorkers.Load() != 0 {
		t.Fatalf("worker counts active=%d idle=%d", a.activeWorkers.Load(), a.idleWorkers.Load())
	}
}

func TestWorkerPoolStopsClaimsAndDrainsActiveJob(t *testing.T) {
	a := testApp(t)
	insertPending(t, a, "drain-job")
	started := make(chan struct{})
	release := make(chan struct{})
	a.deliver = func(ctx context.Context, _ Notification) error {
		close(started)
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	pool := startWorkerPool(a, context.Background(), 1)
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("worker did not start")
	}
	pool.StopClaims()
	if _, _, ok, err := a.claim(context.Background()); err != nil || ok {
		close(release)
		pool.Shutdown(time.Second)
		t.Fatalf("claim remained enabled ok=%v err=%v", ok, err)
	}
	close(release)
	if err := pool.Shutdown(time.Second); err != nil {
		t.Fatal(err)
	}
	var status string
	if err := a.db.QueryRow(`SELECT status FROM notifications WHERE id='drain-job'`).Scan(&status); err != nil || status != "delivered" {
		t.Fatalf("drained status=%s err=%v", status, err)
	}
	if a.activeWorkers.Load() != 0 || a.idleWorkers.Load() != 0 {
		t.Fatalf("worker counts active=%d idle=%d", a.activeWorkers.Load(), a.idleWorkers.Load())
	}
}

func TestInvokeDeliveryContainsPanicAndReturnsAfterCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := invokeDelivery(ctx, func(context.Context) error { return nil }); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled delivery err=%v", err)
	}
	var panicked adapterPanic
	err := invokeDelivery(context.Background(), func(context.Context) error { panic("secret provider response") })
	if !errors.As(err, &panicked) || strings.Contains(err.Error(), "secret") {
		t.Fatalf("panic error leaked or unclassified: %v", err)
	}
}

func TestWorkerPoolRecoversFromAdapterPanic(t *testing.T) {
	a := testApp(t)
	insertPending(t, a, "panic-job")
	insertPending(t, a, "after-panic")
	var calls atomic.Int32
	a.deliver = func(context.Context, Notification) error {
		if calls.Add(1) == 1 {
			panic("sensitive panic details")
		}
		return nil
	}
	pool := startWorkerPool(a, context.Background(), 1)
	defer pool.Shutdown(time.Second)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		var status string
		_ = a.db.QueryRow(`SELECT status FROM notifications WHERE id='after-panic'`).Scan(&status)
		if status == "delivered" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	var first, second string
	_ = a.db.QueryRow(`SELECT status FROM notifications WHERE id='panic-job'`).Scan(&first)
	_ = a.db.QueryRow(`SELECT status FROM notifications WHERE id='after-panic'`).Scan(&second)
	if first != "delivered" || second != "delivered" {
		t.Fatalf("panic recovery states first=%s second=%s", first, second)
	}
	var count int
	if err := a.db.QueryRow(`SELECT count(*) FROM delivery_attempts WHERE notification_id='panic-job' AND outcome='interrupted'`).Scan(&count); err != nil || count < 1 {
		t.Fatalf("interrupted attempts=%d err=%v", count, err)
	}
	var outcome string
	if err := a.db.QueryRow(`SELECT outcome FROM delivery_attempts WHERE notification_id='panic-job' ORDER BY attempt_number DESC LIMIT 1`).Scan(&outcome); err != nil || outcome != "delivered" {
		t.Fatalf("panic attempt outcome=%s err=%v", outcome, err)
	}
}

func TestM3DeliveredStateCannotBeClaimedAgain(t *testing.T) {
	t.Parallel()
	a := testApp(t)
	insertPending(t, a, "delivered-terminal")
	n, token, ok, err := a.claim(context.Background())
	if err != nil || !ok {
		t.Fatalf("claim ok=%v err=%v", ok, err)
	}
	if done, err := a.completeClaim(context.Background(), n.ID, token); err != nil || !done {
		t.Fatalf("complete=%v err=%v", done, err)
	}
	if _, _, ok, err = a.claim(context.Background()); err != nil || ok {
		t.Fatalf("delivered job reclaimed ok=%v err=%v", ok, err)
	}
	if done, err := a.completeClaim(context.Background(), n.ID, token); err != nil || done {
		t.Fatalf("duplicate completion result done=%v err=%v", done, err)
	}
	var deliveredEvents int
	if err = a.db.QueryRow(`SELECT count(*) FROM audit_events WHERE notification_id=? AND event_type='notification.delivered'`, n.ID).Scan(&deliveredEvents); err != nil || deliveredEvents != 1 {
		t.Fatalf("delivered audit count=%d err=%v", deliveredEvents, err)
	}
	var attempts int
	if err = a.db.QueryRow(`SELECT count(*) FROM delivery_attempts WHERE notification_id=?`, n.ID).Scan(&attempts); err != nil || attempts != 1 {
		t.Fatalf("attempts=%d err=%v", attempts, err)
	}
}

func TestM3CancellationClosesPendingAndScheduledClaims(t *testing.T) {
	a := testApp(t)
	a.principals = map[string]string{"alice-token": "alice"}
	insertPending(t, a, "cancel-http")
	if _, err := a.db.Exec(`UPDATE notifications SET recipient='alice',channel='simulated' WHERE id='cancel-http'`); err != nil {
		t.Fatal(err)
	}
	claim, token, ok, err := a.claim(context.Background())
	if err != nil || !ok {
		t.Fatalf("claim %v %v", ok, err)
	}
	if terminal, err := a.failClaim(context.Background(), claim, token, errTransient); err != nil || terminal {
		t.Fatalf("schedule retry %v %v", terminal, err)
	}
	r := httptest.NewRequest(http.MethodDelete, "/api/v1/notifications/cancel-http", nil)
	r.Header.Set("Authorization", "Bearer alice-token")
	w := httptest.NewRecorder()
	a.handler().ServeHTTP(w, r)
	if w.Code != http.StatusNoContent {
		t.Fatalf("cancel status=%d body=%s", w.Code, w.Body.String())
	}
	if _, _, ok, err = a.claim(context.Background()); err != nil || ok {
		t.Fatalf("cancelled job reclaimed ok=%v err=%v", ok, err)
	}
	var status string
	if err = a.db.QueryRow(`SELECT status FROM notifications WHERE id='cancel-http'`).Scan(&status); err != nil || status != "cancelled" {
		t.Fatalf("status=%s err=%v", status, err)
	}
	if done, err := a.completeClaim(context.Background(), claim.ID, token); err == nil && done {
		t.Fatal("stale completion accepted")
	}
}

func TestM3ExpiredLeaseRecordsUncertainAttemptBeforeRequeue(t *testing.T) {
	a := testApp(t)
	a.leaseDuration = time.Millisecond
	insertPending(t, a, "uncertain-job")
	n, token, ok, err := a.claim(context.Background())
	if err != nil || !ok {
		t.Fatalf("claim ok=%v err=%v", ok, err)
	}
	if n.ID != "uncertain-job" {
		t.Fatalf("claimed=%s", n.ID)
	}
	time.Sleep(5 * time.Millisecond)
	if err = a.recoverClaims(context.Background()); err != nil {
		t.Fatal(err)
	}
	var status, outcome, reason string
	if err = a.db.QueryRow(`SELECT status FROM notifications WHERE id=?`, n.ID).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if err = a.db.QueryRow(`SELECT outcome,failure_reason FROM delivery_attempts WHERE claim_id=?`, token).Scan(&outcome, &reason); err != nil {
		t.Fatal(err)
	}
	if status != "pending" || outcome != "interrupted" || !strings.Contains(reason, "uncertain") {
		t.Fatalf("state=%s outcome=%s reason=%q", status, outcome, reason)
	}
}

func TestM3ReplayRejectsNonFailedAndUnauthorizedAndValidatesPagination(t *testing.T) {
	a := testApp(t)
	insertPending(t, a, "still-pending")
	if _, err := a.db.Exec(`UPDATE notifications SET recipient='alice' WHERE id='still-pending'`); err != nil {
		t.Fatal(err)
	}
	a.principals = map[string]string{"alice-token": "alice", "bob-token": "bob"}
	request := func(method, path, token string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, nil)
		r.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		a.handler().ServeHTTP(w, r)
		return w
	}
	if w := request(http.MethodPost, "/api/v1/dead-letter/still-pending/replay", "alice-token"); w.Code != http.StatusConflict {
		t.Fatalf("pending replay status=%d", w.Code)
	}
	if w := request(http.MethodGet, "/api/v1/notifications/still-pending/attempts", "bob-token"); w.Code != http.StatusNotFound {
		t.Fatalf("cross-principal attempts status=%d", w.Code)
	}
	if w := request(http.MethodGet, "/api/v1/dead-letter?limit=0", "alice-token"); w.Code != http.StatusBadRequest {
		t.Fatalf("invalid pagination status=%d", w.Code)
	}
}

func TestCreateRequiresBearerAndRejectsBadInput(t *testing.T) {
	a := testApp(t)
	h := a.auth(a.create)
	for _, tc := range []struct {
		name, auth, body string
		want             int
	}{
		{"no auth", "", `{"channel":"simulated","recipient":"u","subject":"s","message":"m"}`, http.StatusUnauthorized},
		{"unsupported channel", "Bearer test-key", `{"channel":"unknown","recipient":"u","subject":"s","message":"m"}`, http.StatusBadRequest},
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
