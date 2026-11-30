package services

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go-microservice/models"
)

// eventsLogBuf собирает строки журнала в JSON. Обработчики slog пишут под своей
// блокировкой, но тест читает параллельно, поэтому доступ защищён и здесь.
type eventsLogBuf struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *eventsLogBuf) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *eventsLogBuf) Raw() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// Lines возвращает разобранные записи журнала, у которых поле msg равно msg.
func (b *eventsLogBuf) Lines(t *testing.T, msg string) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, l := range strings.Split(strings.TrimSpace(b.Raw()), "\n") {
		if l == "" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(l), &m); err != nil {
			t.Fatalf("bad log line %q: %v", l, err)
		}
		if m["msg"] == msg {
			out = append(out, m)
		}
	}
	return out
}

func eventsTestLogger() (*slog.Logger, *eventsLogBuf) {
	b := &eventsLogBuf{}
	return slog.New(slog.NewJSONHandler(b, &slog.HandlerOptions{Level: slog.LevelDebug})), b
}

// eventsFakeSink запоминает пачки, err и block меняют его поведение.
type eventsFakeSink struct {
	mu      sync.Mutex
	batches [][][]byte
	err     error
	block   bool // ждать ctx вместо возврата
}

func (s *eventsFakeSink) PutAuditBatch(ctx context.Context, lines [][]byte) (string, error) {
	if s.block {
		<-ctx.Done()
		return "", ctx.Err()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return "", s.err
	}
	s.batches = append(s.batches, lines)
	return fmt.Sprintf("audit/batch-%d.jsonl", len(s.batches)), nil
}

func (s *eventsFakeSink) Batches() [][][]byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([][][]byte(nil), s.batches...)
}

// eventsFakeObserver считает пары worker и result.
type eventsFakeObserver struct {
	mu sync.Mutex
	n  map[string]int
}

func (o *eventsFakeObserver) WorkerEvent(worker, result string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.n == nil {
		o.n = make(map[string]int)
	}
	o.n[worker+"/"+result]++
}

func (o *eventsFakeObserver) Count(worker, result string) int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.n[worker+"/"+result]
}

func eventsShutdown(t *testing.T, d *Dispatcher) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := d.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
}

// eventsDecodeLines превращает строки пачки обратно в события.
func eventsDecodeLines(t *testing.T, lines [][]byte) []Event {
	t.Helper()
	out := make([]Event, 0, len(lines))
	for _, l := range lines {
		var ev Event
		if err := json.Unmarshal(l, &ev); err != nil {
			t.Fatalf("bad batch line %q: %v", l, err)
		}
		out = append(out, ev)
	}
	return out
}

func TestWorkers_PanicRecovered(t *testing.T) {
	log, buf := eventsTestLogger()
	obs := &eventsFakeObserver{}
	d := NewDispatcher(DefaultDispatcherConfig(), log, nil, obs)
	var panicked atomic.Bool
	d.beforeHandle = func(worker string, _ Event) {
		if worker == WorkerNotify && panicked.CompareAndSwap(false, true) {
			panic("boom in notify")
		}
	}
	d.Start()
	d.Publish(Event{Kind: KindUser, Action: ActionCreate, UserID: 1, Email: "a@example.com"})
	d.Publish(Event{Kind: KindUser, Action: ActionCreate, UserID: 2, Email: "b@example.com"})
	eventsShutdown(t, d)

	if got := obs.Count(WorkerNotify, "panic"); got != 1 {
		t.Errorf("notify/panic = %d, want 1", got)
	}
	if got := obs.Count(WorkerNotify, "ok"); got < 1 {
		t.Errorf("notify/ok = %d, want >= 1", got)
	}
	sent := buf.Lines(t, "notification sent")
	if len(sent) == 0 {
		t.Fatal("no notification after the panic: worker did not survive")
	}
	if sent[0]["user_id"] != float64(2) {
		t.Errorf("surviving notification is for user %v, want 2", sent[0]["user_id"])
	}
	rec := buf.Lines(t, "worker panic recovered")
	if len(rec) != 1 || rec[0]["level"] != "ERROR" || !strings.Contains(fmt.Sprint(rec[0]["stack"]), "goroutine") {
		t.Errorf("panic log = %v", rec)
	}
}

func TestAudit_EventHasNonZeroID(t *testing.T) {
	log, buf := eventsTestLogger()
	sink := &eventsFakeSink{}
	d := NewDispatcher(DefaultDispatcherConfig(), log, sink, nil)
	d.Start()

	u := NewUserService().Create(models.UserInput{Name: "Ivan", Email: "ivan@example.com"})
	d.Publish(Event{Kind: KindUser, Action: ActionCreate, UserID: u.ID, Email: u.Email, RequestID: "r1"})
	eventsShutdown(t, d)

	if !strings.Contains(buf.Raw(), `"msg":"audit"`) || !strings.Contains(buf.Raw(), `"user_id":1`) {
		t.Errorf("audit log line with user_id 1 not found:\n%s", buf.Raw())
	}
	batches := sink.Batches()
	if len(batches) != 1 {
		t.Fatalf("batches = %d, want 1", len(batches))
	}
	evs := eventsDecodeLines(t, batches[0])
	if len(evs) != 1 || evs[0].UserID < 1 {
		t.Errorf("batch events = %+v, want one with UserID >= 1", evs)
	}
}

func TestShutdown_DrainsAudit(t *testing.T) {
	log, _ := eventsTestLogger()
	sink := &eventsFakeSink{}
	cfg := DefaultDispatcherConfig()
	cfg.BatchSize = 100
	cfg.FlushInterval = time.Hour
	d := NewDispatcher(cfg, log, sink, nil)
	d.Start()
	for i := 1; i <= 250; i++ {
		d.Publish(Event{Kind: KindUser, Action: ActionUpdate, UserID: int64(i)})
	}
	eventsShutdown(t, d)

	var sizes []int
	total := 0
	for _, b := range sink.Batches() {
		sizes = append(sizes, len(b))
		total += len(b)
	}
	if !reflect.DeepEqual(sizes, []int{100, 100, 50}) || total != 250 {
		t.Errorf("batch sizes = %v (total %d), want [100 100 50] (250)", sizes, total)
	}
}

func TestAudit_ExportHasNoZeroUserID(t *testing.T) {
	log, buf := eventsTestLogger()
	sink := &eventsFakeSink{}
	d := NewDispatcher(DefaultDispatcherConfig(), log, sink, nil)
	d.Start()
	d.Publish(Event{Kind: KindExport, Action: ActionExport, Count: 10, Key: "exports/users-20260101T000000Z.json"})
	eventsShutdown(t, d)

	lines := buf.Lines(t, "audit")
	if len(lines) != 1 {
		t.Fatalf("audit lines = %d, want 1", len(lines))
	}
	l := lines[0]
	if l["action"] != "EXPORT" || l["count"] != float64(10) || l["key"] == nil {
		t.Errorf("audit line = %v", l)
	}
	if _, has := l["user_id"]; has {
		t.Errorf("export audit line has user_id: %v", l)
	}
	if strings.Contains(buf.Raw(), `"user_id":0`) {
		t.Error(`log contains "user_id":0`)
	}
	batches := sink.Batches()
	if len(batches) != 1 || len(batches[0]) != 1 {
		t.Fatalf("batches = %v", batches)
	}
	if strings.Contains(string(batches[0][0]), "user_id") {
		t.Errorf("batch line has user_id: %s", batches[0][0])
	}
}

func TestWorkers_ErrorEventsConsumed(t *testing.T) {
	log, buf := eventsTestLogger()
	d := NewDispatcher(DefaultDispatcherConfig(), log, nil, nil)
	d.Start()
	d.Publish(Event{Kind: KindError, Action: "invalid_json", Code: 400, Err: "bad body", RequestID: "r1"})
	d.Publish(Event{Kind: KindError, Action: "body_too_large", Code: 413, Err: "too large", RequestID: "r2"})
	d.Publish(Event{Kind: KindError, Action: "internal", Code: 500,
		Err: "GET /x: boom\ngoroutine 7 [running]:\nmain.f()", RequestID: "r3"})
	eventsShutdown(t, d)

	want := map[int]uint64{400: 1, 413: 1, 500: 1}
	if got := d.ErrorCounts(); !reflect.DeepEqual(got, want) {
		t.Errorf("ErrorCounts = %v, want %v", got, want)
	}
	lines := buf.Lines(t, "error event")
	if len(lines) != 3 {
		t.Fatalf("error event lines = %d, want 3", len(lines))
	}
	for _, l := range lines {
		code := l["code"]
		switch code {
		case float64(400), float64(413):
			if l["level"] != "WARN" {
				t.Errorf("code %v level = %v, want WARN", code, l["level"])
			}
		case float64(500):
			if l["level"] != "ERROR" || !strings.Contains(fmt.Sprint(l["error"]), "goroutine") {
				t.Errorf("code 500 line = %v", l)
			}
		}
	}
}

func TestWorkers_UnknownKindGoesToErrors(t *testing.T) {
	log, buf := eventsTestLogger()
	d := NewDispatcher(DefaultDispatcherConfig(), log, nil, nil)
	d.Start()
	d.Publish(Event{Kind: "weird", Action: "x"})
	eventsShutdown(t, d)
	if n := len(buf.Lines(t, "error event")); n != 1 {
		t.Errorf("error event lines = %d, want 1", n)
	}
}

func TestPublish_DropsWhenFull(t *testing.T) {
	log, _ := eventsTestLogger()
	obs := &eventsFakeObserver{}
	cfg := DefaultDispatcherConfig()
	cfg.NotifyBuffer = 2
	d := NewDispatcher(cfg, log, nil, obs) // не запущен, очереди никто не читает

	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 1; i <= 5; i++ {
			d.Publish(Event{Kind: KindUser, Action: ActionCreate, UserID: int64(i)})
		}
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Publish blocked on a full queue")
	}
	if got := obs.Count(WorkerNotify, "dropped"); got != 3 {
		t.Errorf("notify/dropped = %d, want 3", got)
	}
	if got := d.QueueLen(WorkerNotify); got != 2 {
		t.Errorf("QueueLen(notify) = %d, want 2", got)
	}
	if got := d.QueueLen("nope"); got != 0 {
		t.Errorf("QueueLen(unknown) = %d, want 0", got)
	}
}

func TestPublish_AfterShutdownNoPanic(t *testing.T) {
	log, _ := eventsTestLogger()
	obs := &eventsFakeObserver{}
	d := NewDispatcher(DefaultDispatcherConfig(), log, nil, obs)
	d.Start()
	eventsShutdown(t, d)

	d.Publish(Event{Kind: KindUser, Action: ActionCreate, UserID: 1})
	d.Publish(Event{Kind: KindError, Code: 500})
	if got := obs.Count(WorkerAudit, "dropped") + obs.Count(WorkerNotify, "dropped") + obs.Count(WorkerErrors, "dropped"); got != 3 {
		t.Errorf("dropped = %d, want 3", got)
	}
}

func TestPublish_NilDispatcher(t *testing.T) {
	var d *Dispatcher
	d.Publish(Event{Kind: KindUser, Action: ActionCreate})
	if d.QueueLen(WorkerAudit) != 0 {
		t.Error("nil QueueLen != 0")
	}
}

func TestPublish_ConcurrentWithShutdown(t *testing.T) {
	log, _ := eventsTestLogger()
	d := NewDispatcher(DefaultDispatcherConfig(), log, nil, nil)
	d.Start()
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 500; i++ {
				d.Publish(Event{Kind: KindUser, Action: ActionCreate, UserID: int64(i + 1)})
			}
		}()
	}
	eventsShutdown(t, d)
	wg.Wait()
}

func TestShutdown_NoGoroutineLeak(t *testing.T) {
	log, _ := eventsTestLogger()
	before := runtime.NumGoroutine()
	d := NewDispatcher(DefaultDispatcherConfig(), log, &eventsFakeSink{}, nil)
	d.Start()
	for i := 1; i <= 20; i++ {
		d.Publish(Event{Kind: KindUser, Action: ActionCreate, UserID: int64(i)})
	}
	eventsShutdown(t, d)

	deadline := time.Now().Add(time.Second)
	after := runtime.NumGoroutine()
	for after > before+2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
		after = runtime.NumGoroutine()
	}
	if after > before+2 {
		t.Errorf("goroutines: before %d, after %d", before, after)
	}
}

func TestShutdown_Idempotent(t *testing.T) {
	log, _ := eventsTestLogger()
	d := NewDispatcher(DefaultDispatcherConfig(), log, nil, nil)
	d.Start()
	eventsShutdown(t, d)
	if err := d.Shutdown(context.Background()); err != nil {
		t.Errorf("second Shutdown = %v, want nil", err)
	}
}

func TestShutdown_SinkErrorLogsLost(t *testing.T) {
	log, buf := eventsTestLogger()
	sink := &eventsFakeSink{err: errors.New("s3 down")}
	d := NewDispatcher(DefaultDispatcherConfig(), log, sink, nil)
	d.Start()
	d.Publish(Event{Kind: KindUser, Action: ActionUpdate, UserID: 1})
	d.Publish(Event{Kind: KindUser, Action: ActionUpdate, UserID: 2})
	eventsShutdown(t, d)

	lost := buf.Lines(t, "audit batch lost")
	if len(lost) != 1 || lost[0]["events"] != float64(2) {
		t.Errorf("audit batch lost lines = %v", lost)
	}
}

func TestShutdown_ContextBoundsFinalFlush(t *testing.T) {
	log, _ := eventsTestLogger()
	sink := &eventsFakeSink{block: true}
	d := NewDispatcher(DefaultDispatcherConfig(), log, sink, nil)
	d.Start()
	d.Publish(Event{Kind: KindUser, Action: ActionUpdate, UserID: 1})

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	err := d.Shutdown(ctx)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Shutdown = %v, want deadline exceeded", err)
	}
	if time.Since(start) > 2*time.Second {
		t.Error("Shutdown ignored the context deadline")
	}
}

func TestAudit_NilSinkSkipsBatch(t *testing.T) {
	log, buf := eventsTestLogger()
	d := NewDispatcher(DefaultDispatcherConfig(), log, nil, nil)
	d.Start()
	d.Publish(Event{Kind: KindUser, Action: ActionDelete, UserID: 3, Email: "x@example.com"})
	eventsShutdown(t, d)
	if n := len(buf.Lines(t, "audit batch skipped")); n != 1 {
		t.Errorf("audit batch skipped lines = %d, want 1", n)
	}
}

func TestAudit_TimerFlush(t *testing.T) {
	log, _ := eventsTestLogger()
	sink := &eventsFakeSink{}
	cfg := DefaultDispatcherConfig()
	cfg.FlushInterval = 20 * time.Millisecond
	d := NewDispatcher(cfg, log, sink, nil)
	d.Start()
	d.Publish(Event{Kind: KindUser, Action: ActionUpdate, UserID: 1})

	deadline := time.Now().Add(2 * time.Second)
	for len(sink.Batches()) == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if len(sink.Batches()) == 0 {
		t.Error("no flush by timer")
	}
	eventsShutdown(t, d)
}
