package services

import (
	"context"
	"encoding/json"
	"log/slog"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"
)

// Event kinds.
const (
	KindUser   = "user"
	KindExport = "export"
	KindError  = "error"
)

// Event actions. For KindError the action is an API error code or an S3
// operation name instead.
const (
	ActionCreate = "CREATE"
	ActionUpdate = "UPDATE"
	ActionDelete = "DELETE"
	ActionExport = "EXPORT"
)

// Worker names, also used as metric labels.
const (
	WorkerAudit  = "audit"
	WorkerNotify = "notify"
	WorkerErrors = "errors"
)

// Results reported to an Observer.
const (
	resultOK      = "ok"
	resultDropped = "dropped"
	resultPanic   = "panic"
)

// plannedFlushTimeout bounds a timer- or size-triggered audit flush; the final
// flush uses the shutdown context instead.
const plannedFlushTimeout = 10 * time.Second

// Event is one record passed from handlers to the background workers.
type Event struct {
	Kind      string    `json:"kind"`
	Action    string    `json:"action"`
	UserID    int64     `json:"user_id,omitempty"`
	Email     string    `json:"email,omitempty"`
	Count     int       `json:"count,omitempty"`
	Key       string    `json:"key,omitempty"`
	Code      int       `json:"code,omitempty"`
	Err       string    `json:"error,omitempty"`
	RequestID string    `json:"request_id"`
	At        time.Time `json:"at"`
}

// AuditSink stores a batch of audit events. Each line is one JSON-encoded
// Event without a trailing newline. Retries are the sink's business: the
// dispatcher reports a returned error as a lost batch.
type AuditSink interface {
	PutAuditBatch(ctx context.Context, lines [][]byte) (key string, err error)
}

// Observer receives worker counters; result is "ok", "dropped" or "panic".
type Observer interface {
	WorkerEvent(worker, result string)
}

// DispatcherConfig sizes the worker queues and the audit batches.
type DispatcherConfig struct {
	AuditBuffer   int
	NotifyBuffer  int
	ErrorsBuffer  int
	BatchSize     int
	FlushInterval time.Duration
}

// DefaultDispatcherConfig returns the production sizes.
func DefaultDispatcherConfig() DispatcherConfig {
	return DispatcherConfig{
		AuditBuffer:   4096,
		NotifyBuffer:  1024,
		ErrorsBuffer:  1024,
		BatchSize:     100,
		FlushInterval: 5 * time.Second,
	}
}

// withDefaults replaces non-positive values: a zero buffer would drop every
// event, and a non-positive interval would panic time.NewTicker.
func (c DispatcherConfig) withDefaults() DispatcherConfig {
	def := DefaultDispatcherConfig()
	if c.AuditBuffer <= 0 {
		c.AuditBuffer = def.AuditBuffer
	}
	if c.NotifyBuffer <= 0 {
		c.NotifyBuffer = def.NotifyBuffer
	}
	if c.ErrorsBuffer <= 0 {
		c.ErrorsBuffer = def.ErrorsBuffer
	}
	if c.BatchSize <= 0 {
		c.BatchSize = def.BatchSize
	}
	if c.FlushInterval <= 0 {
		c.FlushInterval = def.FlushInterval
	}
	return c
}

type noopObserver struct{}

func (noopObserver) WorkerEvent(string, string) {}

// Dispatcher fans events out to three fixed background workers: audit,
// notifications and errors. Handlers never wait for a worker.
type Dispatcher struct {
	cfg  DispatcherConfig
	log  *slog.Logger
	sink AuditSink
	obs  Observer

	auditCh  chan Event
	notifyCh chan Event
	errorsCh chan Event

	// mu orders Publish against Shutdown: sending on a closed channel panics,
	// so channels are closed only while no Publish holds the read lock.
	mu       sync.RWMutex
	closed   bool
	started  bool
	stopCtx  context.Context // set before the channels are closed
	wg       sync.WaitGroup
	dropped  atomic.Uint64
	errMu    sync.Mutex
	errCount map[int]uint64

	// beforeHandle is a test hook run inside the recover scope of each event.
	beforeHandle func(worker string, ev Event)
}

// NewDispatcher creates the queues. Events published before Start wait in the
// buffers. sink and obs may be nil.
func NewDispatcher(cfg DispatcherConfig, log *slog.Logger, sink AuditSink, obs Observer) *Dispatcher {
	cfg = cfg.withDefaults()
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	if obs == nil {
		obs = noopObserver{}
	}
	return &Dispatcher{
		cfg:      cfg,
		log:      log,
		sink:     sink,
		obs:      obs,
		auditCh:  make(chan Event, cfg.AuditBuffer),
		notifyCh: make(chan Event, cfg.NotifyBuffer),
		errorsCh: make(chan Event, cfg.ErrorsBuffer),
		errCount: make(map[int]uint64),
	}
}

// Start launches the workers. Calling it again, or after Shutdown, does nothing.
func (d *Dispatcher) Start() {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.started || d.closed {
		return
	}
	d.started = true
	d.wg.Add(3)
	go d.runAudit()
	go d.runNotify()
	go d.runErrors()
	d.log.Info("dispatcher started")
}

// Publish queues ev without blocking. It is safe to call on a nil Dispatcher
// and after Shutdown; an event that cannot be queued is counted as dropped.
func (d *Dispatcher) Publish(ev Event) {
	if d == nil {
		return
	}
	d.mu.RLock()
	defer d.mu.RUnlock()

	var targets [2]string
	n := 0
	switch ev.Kind {
	case KindUser:
		switch ev.Action {
		case ActionCreate, ActionDelete:
			targets[0], targets[1], n = WorkerAudit, WorkerNotify, 2
		default:
			targets[0], n = WorkerAudit, 1
		}
	case KindExport:
		targets[0], n = WorkerAudit, 1
	default:
		// KindError and anything unknown: better a surplus error line than a
		// silently lost event.
		targets[0], n = WorkerErrors, 1
	}
	for _, w := range targets[:n] {
		d.send(w, ev)
	}
}

// send must be called with d.mu held for reading.
func (d *Dispatcher) send(worker string, ev Event) {
	if d.closed {
		d.drop(worker)
		return
	}
	select {
	case d.queue(worker) <- ev:
	default:
		d.drop(worker)
	}
}

func (d *Dispatcher) drop(worker string) {
	d.dropped.Add(1)
	d.obs.WorkerEvent(worker, resultDropped)
}

func (d *Dispatcher) queue(worker string) chan Event {
	switch worker {
	case WorkerAudit:
		return d.auditCh
	case WorkerNotify:
		return d.notifyCh
	case WorkerErrors:
		return d.errorsCh
	}
	return nil
}

// QueueLen returns the number of events waiting for a worker, 0 for an
// unknown worker.
func (d *Dispatcher) QueueLen(worker string) int {
	if d == nil {
		return 0
	}
	if ch := d.queue(worker); ch != nil {
		return len(ch)
	}
	return 0
}

// ErrorCounts returns a snapshot of error events seen so far, by code.
func (d *Dispatcher) ErrorCounts() map[int]uint64 {
	d.errMu.Lock()
	defer d.errMu.Unlock()
	out := make(map[int]uint64, len(d.errCount))
	for k, v := range d.errCount {
		out[k] = v
	}
	return out
}

// Shutdown stops accepting events, lets the workers drain their queues and
// waits for them or for ctx. The audit worker sends its last batch under ctx,
// so the caller's deadline bounds the whole drain. It is safe to call twice.
func (d *Dispatcher) Shutdown(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return nil
	}
	d.closed = true
	d.stopCtx = ctx
	close(d.auditCh)
	close(d.notifyCh)
	close(d.errorsCh)
	d.mu.Unlock()

	done := make(chan struct{})
	go func() {
		d.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		d.log.Info("dispatcher stopped", "dropped", d.dropped.Load())
		return nil
	case <-ctx.Done():
		d.log.Warn("dispatcher shutdown interrupted", "dropped", d.dropped.Load(), "error", ctx.Err())
		return ctx.Err()
	}
}

// guard runs fn and turns a panic into a log line and a "panic" counter, so
// one bad event cannot kill a worker (a panic in a goroutine would take the
// whole process down). It reports whether fn returned normally.
func (d *Dispatcher) guard(worker string, fn func()) (ok bool) {
	defer func() {
		if v := recover(); v != nil {
			d.log.Error("worker panic recovered",
				"worker", worker, "panic", v, "stack", string(debug.Stack()))
			d.obs.WorkerEvent(worker, resultPanic)
			ok = false
		}
	}()
	fn()
	return true
}

// safe handles one event under guard and counts it as ok on success.
func (d *Dispatcher) safe(worker string, ev Event, fn func()) {
	okRun := d.guard(worker, func() {
		if d.beforeHandle != nil {
			d.beforeHandle(worker, ev)
		}
		fn()
	})
	if okRun {
		d.obs.WorkerEvent(worker, resultOK)
	}
}

func (d *Dispatcher) runNotify() {
	defer d.wg.Done()
	for ev := range d.notifyCh {
		d.safe(WorkerNotify, ev, func() {
			d.log.Info("notification sent",
				"user_id", ev.UserID,
				"email", ev.Email,
				"action", ev.Action,
				"request_id", ev.RequestID)
		})
	}
}

func (d *Dispatcher) runErrors() {
	defer d.wg.Done()
	for ev := range d.errorsCh {
		d.safe(WorkerErrors, ev, func() {
			d.errMu.Lock()
			d.errCount[ev.Code]++
			d.errMu.Unlock()

			// Only 4xx is a warning; 5xx, panics and S3 failures (no HTTP
			// status, code 0) are errors.
			level := slog.LevelError
			if ev.Code >= 400 && ev.Code < 500 {
				level = slog.LevelWarn
			}
			d.log.Log(context.Background(), level, "error event",
				"code", ev.Code,
				"action", ev.Action,
				"error", ev.Err,
				"request_id", ev.RequestID)
		})
	}
}

func (d *Dispatcher) runAudit() {
	defer d.wg.Done()
	ticker := time.NewTicker(d.cfg.FlushInterval)
	defer ticker.Stop()

	batch := make([]Event, 0, d.cfg.BatchSize)
	for {
		select {
		case ev, ok := <-d.auditCh:
			if !ok {
				// stopCtx was set before the channel was closed.
				d.flush(d.stopCtx, batch)
				return
			}
			d.safe(WorkerAudit, ev, func() {
				attrs := []any{"action", ev.Action, "request_id", ev.RequestID}
				// Zero means "no user" (an export), never log it as an id.
				if ev.UserID > 0 {
					attrs = append(attrs, "user_id", ev.UserID)
				}
				if ev.Kind == KindExport {
					attrs = append(attrs, "count", ev.Count, "key", ev.Key)
				}
				d.log.Info("audit", attrs...)
				batch = append(batch, ev)
			})
			if len(batch) >= d.cfg.BatchSize {
				d.flushPlanned(batch)
				batch = batch[:0]
			}
		case <-ticker.C:
			d.flushPlanned(batch)
			batch = batch[:0]
		}
	}
}

func (d *Dispatcher) flushPlanned(batch []Event) {
	if len(batch) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), plannedFlushTimeout)
	defer cancel()
	d.flush(ctx, batch)
}

// flush sends batch to the sink. A failed batch is logged and dropped.
func (d *Dispatcher) flush(ctx context.Context, batch []Event) {
	if len(batch) == 0 {
		return
	}
	if d.sink == nil {
		d.log.Info("audit batch skipped", "events", len(batch))
		return
	}
	lines := make([][]byte, 0, len(batch))
	for _, ev := range batch {
		line, err := json.Marshal(ev)
		if err != nil {
			d.log.Error("audit event not encoded", "action", ev.Action, "error", err)
			continue
		}
		lines = append(lines, line)
	}
	var (
		key string
		err error
	)
	ran := d.guard(WorkerAudit, func() {
		key, err = d.sink.PutAuditBatch(ctx, lines)
	})
	switch {
	case !ran:
		d.log.Error("audit batch lost", "events", len(batch), "err", "sink panicked")
	case err != nil:
		d.log.Error("audit batch lost", "events", len(batch), "err", err)
	default:
		d.log.Info("audit flush", "events", len(batch), "key", key)
	}
}
