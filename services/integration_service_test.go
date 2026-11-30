package services

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"os"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"

	"go-microservice/models"
)

type integrationPut struct {
	key         string
	body        []byte
	contentType string
}

// integrationFakeStore это ObjectStore в памяти с заданными сбоями.
type integrationFakeStore struct {
	mu          sync.Mutex
	ensureFails int // число падающих вызовов EnsureBucket, отрицательное значит все
	putFails    int // число падающих вызовов Put, отрицательное значит все
	ensureCalls int
	putCalls    int
	puts        []integrationPut
}

func (f *integrationFakeStore) EnsureBucket(context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ensureCalls++
	if f.ensureFails < 0 || f.ensureCalls <= f.ensureFails {
		return errors.New("fake ensure failure")
	}
	return nil
}

func (f *integrationFakeStore) Put(_ context.Context, key string, body []byte, contentType string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.putCalls++
	if f.putFails < 0 || f.putCalls <= f.putFails {
		return errors.New("fake put failure")
	}
	f.puts = append(f.puts, integrationPut{key: key, body: append([]byte(nil), body...), contentType: contentType})
	return nil
}

func (f *integrationFakeStore) counts() (ensure, put int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.ensureCalls, f.putCalls
}

func (f *integrationFakeStore) stored() []integrationPut {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]integrationPut(nil), f.puts...)
}

// integrationSleeper запоминает запрошенные паузы и сразу возвращается.
type integrationSleeper struct {
	mu     sync.Mutex
	delays []time.Duration
}

func (s *integrationSleeper) sleep(ctx context.Context, d time.Duration) error {
	s.mu.Lock()
	s.delays = append(s.delays, d)
	s.mu.Unlock()
	return ctx.Err()
}

func (s *integrationSleeper) recorded() []time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]time.Duration(nil), s.delays...)
}

type integrationObserved struct {
	mu   sync.Mutex
	seen [][2]string
}

func (o *integrationObserved) observe(op, result string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.seen = append(o.seen, [2]string{op, result})
}

func (o *integrationObserved) all() [][2]string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([][2]string(nil), o.seen...)
}

func integrationTestLogger(buf *bytes.Buffer) *slog.Logger {
	return slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
}

func integrationDiscardLogger() *slog.Logger {
	return integrationTestLogger(&bytes.Buffer{})
}

func integrationFixedClock(ts string) func() time.Time {
	t, err := time.Parse(time.RFC3339Nano, ts)
	if err != nil {
		panic(err)
	}
	return func() time.Time { return t }
}

// integrationWaitReady запускает цикл создания бакета и ждёт успеха.
func integrationWaitReady(t *testing.T, svc *IntegrationService) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	svc.Start(ctx)
	deadline := time.Now().Add(5 * time.Second)
	for !svc.Ready() {
		if time.Now().After(deadline) {
			t.Fatal("service did not become ready")
		}
		time.Sleep(time.Millisecond)
	}
}

func integrationWaitDone(t *testing.T, svc *IntegrationService) {
	t.Helper()
	select {
	case <-svc.done:
	case <-time.After(5 * time.Second):
		t.Fatal("bucket loop did not exit")
	}
}

func TestAuditBatch_KeyFormat(t *testing.T) {
	store := &integrationFakeStore{}
	svc := NewIntegrationService(store, "b", integrationDiscardLogger(),
		WithNow(integrationFixedClock("2026-11-26T15:30:00Z")))

	key, err := svc.PutAuditBatch(context.Background(), [][]byte{[]byte(`{"a":1}`), []byte(`{"a":2}`)})
	if err != nil {
		t.Fatal(err)
	}
	if key != "audit/2026/11/26/153000-1.jsonl" {
		t.Fatalf("key %q", key)
	}
	puts := store.stored()
	if len(puts) != 1 {
		t.Fatalf("puts %d", len(puts))
	}
	if puts[0].key != key {
		t.Fatalf("stored under %q, returned %q", puts[0].key, key)
	}
	if want := "{\"a\":1}\n{\"a\":2}\n"; string(puts[0].body) != want {
		t.Fatalf("body %q, want %q", puts[0].body, want)
	}
	if puts[0].contentType != "application/x-ndjson" {
		t.Fatalf("content type %q", puts[0].contentType)
	}

	key2, err := svc.PutAuditBatch(context.Background(), [][]byte{[]byte(`{}`)})
	if err != nil || key2 != "audit/2026/11/26/153000-2.jsonl" {
		t.Fatalf("second key %q, err %v", key2, err)
	}
}

func TestAuditBatch_UsesUTC(t *testing.T) {
	zone := time.FixedZone("UTC+3", 3*3600)
	at := time.Date(2026, 11, 27, 1, 5, 9, 0, zone) // 2026-11-26 22:05:09 UTC
	svc := NewIntegrationService(&integrationFakeStore{}, "b", integrationDiscardLogger(),
		WithNow(func() time.Time { return at }))
	key, err := svc.PutAuditBatch(context.Background(), [][]byte{[]byte(`{}`)})
	if err != nil || key != "audit/2026/11/26/220509-1.jsonl" {
		t.Fatalf("key %q, err %v", key, err)
	}
}

func TestAuditBatch_RetriesThenError(t *testing.T) {
	store := &integrationFakeStore{putFails: -1}
	sleeper := &integrationSleeper{}
	obs := &integrationObserved{}
	var onErrOps []string
	svc := NewIntegrationService(store, "b", integrationDiscardLogger(),
		WithSleep(sleeper.sleep), WithObserve(obs.observe),
		WithOnError(func(op string, err error) {
			if err == nil {
				t.Error("onError got nil error")
			}
			onErrOps = append(onErrOps, op)
		}))

	key, err := svc.PutAuditBatch(context.Background(), [][]byte{[]byte(`{}`)})
	if err == nil {
		t.Fatal("expected an error")
	}
	if key != "" {
		t.Fatalf("key %q on failure", key)
	}
	if _, puts := store.counts(); puts != 3 {
		t.Fatalf("Put called %d times, want 3", puts)
	}
	if got := sleeper.recorded(); len(got) != 2 || got[0] != 250*time.Millisecond || got[1] != 500*time.Millisecond {
		t.Fatalf("sleeps %v", got)
	}
	if got := obs.all(); len(got) != 1 || got[0] != [2]string{"put_audit", "error"} {
		t.Fatalf("observed %v", got)
	}
	if len(onErrOps) != 1 || onErrOps[0] != "put_audit" {
		t.Fatalf("onError ops %v", onErrOps)
	}
}

func TestAuditBatch_SucceedsAfterRetry(t *testing.T) {
	store := &integrationFakeStore{putFails: 2}
	sleeper := &integrationSleeper{}
	obs := &integrationObserved{}
	svc := NewIntegrationService(store, "b", integrationDiscardLogger(),
		WithSleep(sleeper.sleep), WithObserve(obs.observe),
		WithOnError(func(string, error) { t.Error("onError must not be called on success") }))

	key, err := svc.PutAuditBatch(context.Background(), [][]byte{[]byte(`{}`)})
	if err != nil || key == "" {
		t.Fatalf("key %q, err %v", key, err)
	}
	if got := obs.all(); len(got) != 1 || got[0] != [2]string{"put_audit", "ok"} {
		t.Fatalf("observed %v", got)
	}
	if len(store.stored()) != 1 {
		t.Fatal("object not stored")
	}
}

func TestAuditBatch_CancelledDuringBackoffStops(t *testing.T) {
	store := &integrationFakeStore{putFails: -1}
	ctx, cancel := context.WithCancel(context.Background())
	svc := NewIntegrationService(store, "b", integrationDiscardLogger(),
		WithSleep(func(ctx context.Context, _ time.Duration) error {
			cancel()
			return ctx.Err()
		}))
	if _, err := svc.PutAuditBatch(ctx, [][]byte{[]byte(`{}`)}); err == nil {
		t.Fatal("expected an error")
	}
	if _, puts := store.counts(); puts != 1 {
		t.Fatalf("Put called %d times after cancel, want 1", puts)
	}
}

func TestEnsureBucket_Backoff(t *testing.T) {
	store := &integrationFakeStore{ensureFails: 2}
	sleeper := &integrationSleeper{}
	obs := &integrationObserved{}
	var buf bytes.Buffer
	svc := NewIntegrationService(store, "users-audit", integrationTestLogger(&buf),
		WithSleep(sleeper.sleep), WithObserve(obs.observe))
	if svc.Ready() {
		t.Fatal("ready before Start")
	}

	integrationWaitReady(t, svc)
	integrationWaitDone(t, svc)

	if got := sleeper.recorded(); len(got) != 2 || got[0] != 250*time.Millisecond || got[1] != 500*time.Millisecond {
		t.Fatalf("delays %v", got)
	}
	want := [][2]string{{"ensure_bucket", "error"}, {"ensure_bucket", "error"}, {"ensure_bucket", "ok"}}
	got := obs.all()
	if len(got) != len(want) {
		t.Fatalf("observed %v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("observed %v, want %v", got, want)
		}
	}
	if !strings.Contains(buf.String(), "s3 bucket ready") || !strings.Contains(buf.String(), "attempts=3") {
		t.Fatalf("log %q", buf.String())
	}
	if svc.Bucket() != "users-audit" {
		t.Fatalf("bucket %q", svc.Bucket())
	}
}

func TestEnsureBucket_NoDeadlineUntilCancel(t *testing.T) {
	store := &integrationFakeStore{ensureFails: -1}
	reached := make(chan struct{})
	var mu sync.Mutex
	var delays []time.Duration
	sleep := func(ctx context.Context, d time.Duration) error {
		mu.Lock()
		delays = append(delays, d)
		n := len(delays)
		mu.Unlock()
		switch {
		case n < 30:
			return ctx.Err()
		case n == 30:
			close(reached)
		}
		// Начиная с 30-й паузы ждать отмены, как настоящий sleep.
		<-ctx.Done()
		return ctx.Err()
	}
	var buf bytes.Buffer
	svc := NewIntegrationService(store, "b", integrationTestLogger(&buf), WithSleep(sleep))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	svc.Start(ctx)

	select {
	case <-reached:
	case <-time.After(5 * time.Second):
		t.Fatal("did not reach 30 attempts")
	}
	if svc.Ready() {
		t.Fatal("ready although the store always fails")
	}
	select {
	case <-svc.done:
		t.Fatal("loop gave up before cancel")
	default:
	}

	cancel()
	integrationWaitDone(t, svc)
	if svc.Ready() {
		t.Fatal("ready after cancel")
	}
	if !strings.Contains(buf.String(), "s3 bucket not ready") {
		t.Fatalf("log %q", buf.String())
	}

	mu.Lock()
	defer mu.Unlock()
	wantStart := []time.Duration{250 * time.Millisecond, 500 * time.Millisecond, time.Second, 2 * time.Second, 4 * time.Second, 5 * time.Second}
	for i, w := range wantStart {
		if delays[i] != w {
			t.Fatalf("delay %d = %v, want %v (all %v)", i, delays[i], w, delays[:8])
		}
	}
	var total time.Duration
	for _, d := range delays {
		if d > 5*time.Second {
			t.Fatalf("delay %v above the cap", d)
		}
		total += d
	}
	if total <= 60*time.Second {
		t.Fatalf("summed delays %v, test must exceed a 60 s deadline", total)
	}
}

func TestExport_KeyFormat(t *testing.T) {
	store := &integrationFakeStore{}
	obs := &integrationObserved{}
	svc := NewIntegrationService(store, "b", integrationDiscardLogger(),
		WithNow(integrationFixedClock("2026-11-26T15:30:00.123Z")), WithObserve(obs.observe))
	integrationWaitReady(t, svc)

	re := regexp.MustCompile(`^exports/users-20261126T153000\.123Z-[0-9a-f]{4}\.json$`)
	keys := map[string]bool{}
	// Суффикс из 4 hex-символов совпадает раз на 65536. Восемь
	// одинаковых ключей означали бы, что суффикс не случайный.
	for i := 0; i < 8; i++ {
		key, err := svc.ExportUsers(context.Background(), []models.User{{ID: 1, Name: "A", Email: "a@example.com"}})
		if err != nil {
			t.Fatal(err)
		}
		if !re.MatchString(key) {
			t.Fatalf("key %q", key)
		}
		keys[key] = true
	}
	if len(keys) < 2 {
		t.Fatalf("all exports in the same millisecond got the same key: %v", keys)
	}
	puts := store.stored()
	if len(puts) != 8 || puts[0].contentType != "application/json" {
		t.Fatalf("puts %d, content type %q", len(puts), puts[0].contentType)
	}
	var got []models.User
	if err := json.Unmarshal(puts[0].body, &got); err != nil || len(got) != 1 || got[0].Email != "a@example.com" {
		t.Fatalf("body %q: %v", puts[0].body, err)
	}
	if seen := obs.all(); seen[len(seen)-1] != [2]string{"put_export", "ok"} {
		t.Fatalf("observed %v", seen)
	}
}

func TestExport_EmptyIsArray(t *testing.T) {
	store := &integrationFakeStore{}
	svc := NewIntegrationService(store, "b", integrationDiscardLogger())
	integrationWaitReady(t, svc)
	if _, err := svc.ExportUsers(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if body := string(store.stored()[0].body); body != "[]" {
		t.Fatalf("body %q", body)
	}
}

func TestExport_NotReadyDoesNotTouchStore(t *testing.T) {
	store := &integrationFakeStore{}
	svc := NewIntegrationService(store, "b", integrationDiscardLogger())
	_, err := svc.ExportUsers(context.Background(), nil)
	if !errors.Is(err, ErrStorageUnavailable) {
		t.Fatalf("err %v", err)
	}
	if ensure, put := store.counts(); ensure != 0 || put != 0 {
		t.Fatalf("store used: ensure %d, put %d", ensure, put)
	}
}

func TestExport_SingleAttemptAndCallback(t *testing.T) {
	store := &integrationFakeStore{putFails: -1}
	obs := &integrationObserved{}
	var onErrOps []string
	svc := NewIntegrationService(store, "b", integrationDiscardLogger(),
		WithObserve(obs.observe), WithOnError(func(op string, _ error) { onErrOps = append(onErrOps, op) }))
	integrationWaitReady(t, svc)

	if _, err := svc.ExportUsers(context.Background(), nil); err == nil {
		t.Fatal("expected an error")
	}
	if _, put := store.counts(); put != 1 {
		t.Fatalf("Put called %d times, want 1", put)
	}
	if seen := obs.all(); seen[len(seen)-1] != [2]string{"put_export", "error"} {
		t.Fatalf("observed %v", seen)
	}
	if len(onErrOps) != 1 || onErrOps[0] != "put_export" {
		t.Fatalf("onError ops %v", onErrOps)
	}
}

func TestIntegration_NilServiceIsNotReady(t *testing.T) {
	var svc *IntegrationService
	if svc.Ready() || svc.Bucket() != "" {
		t.Fatal("nil service must be not ready")
	}
}

func TestIntegration_NoSecretInLogs(t *testing.T) {
	const ak, sk = "test-access-key-4f1a", "test-secret-key-9c2e"
	var buf bytes.Buffer
	log := integrationTestLogger(&buf)
	secrets := func() {
		t.Helper()
		for _, s := range []string{ak, sk} {
			if strings.Contains(buf.String(), s) {
				t.Fatalf("log contains a credential value:\n%s", buf.String())
			}
		}
	}

	// Поддельное хранилище со сбоями в обеих операциях.
	fake := &integrationFakeStore{ensureFails: -1, putFails: -1}
	svc := NewIntegrationService(fake, "b", log, WithSleep((&integrationSleeper{}).sleep))
	ctx, cancel := context.WithCancel(context.Background())
	svc.Start(ctx)
	deadline := time.Now().Add(5 * time.Second)
	for {
		if n, _ := fake.counts(); n >= 3 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no ensure attempts")
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	integrationWaitDone(t, svc)
	if _, err := svc.PutAuditBatch(context.Background(), [][]byte{[]byte(`{}`)}); err == nil {
		t.Fatal("expected a put error")
	}
	secrets()

	// Настоящий клиент на закрытом порту, в журнал доходят настоящие ошибки minio-go.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()
	store, err := NewMinioStore(addr, ak, sk, "b", false)
	if err != nil {
		t.Fatal(err)
	}
	realSvc := NewIntegrationService(store, "b", log, WithSleep((&integrationSleeper{}).sleep))
	rctx, rcancel := context.WithTimeout(context.Background(), 700*time.Millisecond)
	defer rcancel()
	realSvc.Start(rctx)
	integrationWaitDone(t, realSvc)
	if !strings.Contains(buf.String(), "s3 bucket attempt failed") {
		t.Fatalf("no failure logged:\n%s", buf.String())
	}
	secrets()
}

func TestIntegration_MinioRoundTrip(t *testing.T) {
	endpoint := os.Getenv("S3_TEST_ENDPOINT")
	if endpoint == "" {
		t.Skip("S3_TEST_ENDPOINT is not set")
	}
	ak, sk := os.Getenv("S3_TEST_ACCESS_KEY"), os.Getenv("S3_TEST_SECRET_KEY")
	if ak == "" || sk == "" {
		t.Skip("set S3_TEST_ACCESS_KEY and S3_TEST_SECRET_KEY")
	}
	const bucket = "users-audit-test"
	store, err := NewMinioStore(endpoint, ak, sk, bucket, false)
	if err != nil {
		t.Fatal(err)
	}
	svc := NewIntegrationService(store, bucket, integrationDiscardLogger())
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	// Повторный EnsureBucket на существующем бакете тоже должен пройти.
	if err := store.EnsureBucket(ctx); err != nil {
		t.Fatal(err)
	}
	svc.Start(ctx)
	deadline := time.Now().Add(10 * time.Second)
	for !svc.Ready() {
		if time.Now().After(deadline) {
			t.Fatal("bucket not ready")
		}
		time.Sleep(10 * time.Millisecond)
	}

	auditKey, err := svc.PutAuditBatch(ctx, [][]byte{[]byte(`{"action":"CREATE"}`), []byte(`{"action":"DELETE"}`)})
	if err != nil {
		t.Fatal(err)
	}
	exportKey, err := svc.ExportUsers(ctx, []models.User{{ID: 1, Name: "Ivan", Email: "ivan@example.com"}})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("wrote %s and %s", auditKey, exportKey)

	client, err := minio.New(endpoint, &minio.Options{Creds: credentials.NewStaticV4(ak, sk, ""), Region: "us-east-1"})
	if err != nil {
		t.Fatal(err)
	}
	found := map[string]bool{}
	for obj := range client.ListObjects(ctx, bucket, minio.ListObjectsOptions{Recursive: true}) {
		if obj.Err != nil {
			t.Fatal(obj.Err)
		}
		t.Logf("object %s (%d bytes)", obj.Key, obj.Size)
		found[obj.Key] = true
	}
	if !found[auditKey] || !found[exportKey] {
		t.Fatalf("written keys missing from the listing: %v", found)
	}
}
