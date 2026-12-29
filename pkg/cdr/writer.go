package cdr

import (
	"context"
	"errors"
	"hash/fnv"
	"sync"
	"sync/atomic"
	"time"

	"siprec-server/pkg/database"
	"siprec-server/pkg/metrics"

	"github.com/sirupsen/logrus"
)

// Write operation names, used in logs and as the "op" metric label.
const (
	opStartCall  = "start_call"
	opUpdateCall = "update_call"
	opFinishCall = "finish_call"
)

// writeOp is one database transaction for one call.
type writeOp struct {
	kind string
	// sessionID is the sessions.id UUID. It routes the op to a worker (so
	// ops of one call run in order) and tracks the dependency on the root op.
	sessionID string
	// root marks the op that creates the sessions row; later ops of the
	// call are skipped if it was dropped or failed permanently.
	root bool
	// final marks the last op of the call.
	final bool
	run   func(ctx context.Context, s Store) error
	// onErased, if set, runs when the store reports that the call was erased.
	onErased func()
}

// opTracker follows the ops of one call that have not settled yet.
type opTracker struct {
	outstanding int
	ended       bool // the final op has settled
}

// asyncWriter keeps database latency and outages off the SIP path. Ops go to
// bounded per-worker queues, sharded by session so each call's ops stay in
// order. Transient failures are retried with exponential backoff while the
// op stays at the head of its queue; when a queue is full, new ops are
// dropped with a warning and a metric instead of blocking the caller.
type asyncWriter struct {
	store          Store
	logger         *logrus.Logger
	queues         []chan writeOp
	attemptTimeout time.Duration
	backoffMin     time.Duration
	backoffMax     time.Duration

	mu     sync.Mutex // guards closed and sends on queues
	closed bool

	failedMu    sync.Mutex // guards failedRoots and trackers
	failedRoots map[string]struct{}
	trackers    map[string]*opTracker // by sessionID, until the call has fully settled

	ctx     context.Context // cancelled when Close gives up draining
	abort   context.CancelFunc
	wg      sync.WaitGroup
	pending atomic.Int64
}

func newAsyncWriter(store Store, logger *logrus.Logger, queueSize, workers int, attemptTimeout time.Duration) *asyncWriter {
	if workers < 1 {
		workers = 1
	}
	if queueSize < workers {
		queueSize = workers
	}
	if attemptTimeout <= 0 {
		attemptTimeout = 20 * time.Second
	}
	perWorker := (queueSize + workers - 1) / workers

	ctx, cancel := context.WithCancel(context.Background())
	w := &asyncWriter{
		store:          store,
		logger:         logger,
		queues:         make([]chan writeOp, workers),
		attemptTimeout: attemptTimeout,
		backoffMin:     200 * time.Millisecond,
		backoffMax:     10 * time.Second,
		failedRoots:    map[string]struct{}{},
		trackers:       map[string]*opTracker{},
		ctx:            ctx,
		abort:          cancel,
	}
	for i := range w.queues {
		w.queues[i] = make(chan writeOp, perWorker)
		w.wg.Add(1)
		go w.worker(w.queues[i])
	}
	return w
}

// enqueue never blocks. It returns false if the op was dropped.
func (w *asyncWriter) enqueue(op writeOp) bool {
	w.track(op)
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		w.drop(op, "writer closed")
		return false
	}
	q := w.queues[w.shard(op.sessionID)]
	select {
	case q <- op:
		n := w.pending.Add(1)
		w.mu.Unlock()
		metrics.SetDBWriteQueueDepth(int(n))
		return true
	default:
		w.mu.Unlock()
		w.drop(op, "queue full")
		return false
	}
}

// enqueueWait is enqueue for shutdown, when the caller is no longer on the
// SIP path: it waits up to timeout for queue space instead of dropping.
func (w *asyncWriter) enqueueWait(op writeOp, timeout time.Duration) bool {
	if timeout <= 0 {
		return w.enqueue(op)
	}
	w.track(op)
	timer := time.NewTimer(timeout)
	defer timer.Stop()

	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		w.drop(op, "writer closed")
		return false
	}
	q := w.queues[w.shard(op.sessionID)]
	select {
	case q <- op:
		n := w.pending.Add(1)
		w.mu.Unlock()
		metrics.SetDBWriteQueueDepth(int(n))
		return true
	case <-timer.C:
		w.mu.Unlock()
		w.drop(op, "queue full at shutdown")
		return false
	}
}

func (w *asyncWriter) shard(key string) int {
	if len(w.queues) == 1 {
		return 0
	}
	h := fnv.New32a()
	_, _ = h.Write([]byte(key))
	return int(h.Sum32() % uint32(len(w.queues))) // #nosec G115 -- len(queues) is small and positive
}

func (w *asyncWriter) drop(op writeOp, reason string) {
	metrics.RecordDBWrite(op.kind, "dropped")
	w.logger.WithFields(logrus.Fields{
		"op":         op.kind,
		"db_session": op.sessionID,
		"reason":     reason,
	}).Warn("Database write dropped; this call's record will be incomplete")
	w.settle(op, false)
}

// track registers an op before it is queued; settle is its counterpart.
func (w *asyncWriter) track(op writeOp) {
	w.failedMu.Lock()
	defer w.failedMu.Unlock()
	t := w.trackers[op.sessionID]
	if t == nil {
		t = &opTracker{}
		w.trackers[op.sessionID] = t
	}
	t.outstanding++
}

// settle updates the root-failure bookkeeping once an op is done. A dropped
// op settles at once, possibly before earlier ops of the same call that are
// still queued or running, so the call's state is released only when its
// final op and every other op have settled.
func (w *asyncWriter) settle(op writeOp, ok bool) {
	w.failedMu.Lock()
	defer w.failedMu.Unlock()
	if op.root && !ok {
		w.failedRoots[op.sessionID] = struct{}{}
	}
	t := w.trackers[op.sessionID]
	t.outstanding--
	t.ended = t.ended || op.final
	if t.ended && t.outstanding == 0 {
		delete(w.trackers, op.sessionID)
		delete(w.failedRoots, op.sessionID)
	}
}

func (w *asyncWriter) rootFailed(sessionID string) bool {
	w.failedMu.Lock()
	defer w.failedMu.Unlock()
	_, failed := w.failedRoots[sessionID]
	return failed
}

func (w *asyncWriter) worker(q chan writeOp) {
	defer w.wg.Done()
	for op := range q {
		metrics.SetDBWriteQueueDepth(int(w.pending.Add(-1)))
		w.execute(op)
	}
}

func (w *asyncWriter) execute(op writeOp) {
	log := w.logger.WithFields(logrus.Fields{"op": op.kind, "db_session": op.sessionID})

	if !op.root && w.rootFailed(op.sessionID) {
		metrics.RecordDBWrite(op.kind, "skipped")
		log.Warn("Database write skipped: the call's session row was never written")
		w.settle(op, false)
		return
	}

	backoff := w.backoffMin
	for attempt := 1; ; attempt++ {
		if w.ctx.Err() != nil {
			metrics.RecordDBWrite(op.kind, "abandoned")
			log.Error("Database write abandoned at shutdown")
			w.settle(op, false)
			return
		}

		start := time.Now()
		ctx, cancel := context.WithTimeout(w.ctx, w.attemptTimeout)
		err := op.run(ctx, w.store)
		cancel()

		if err == nil {
			metrics.RecordDBWrite(op.kind, "success")
			metrics.ObserveDBWriteDuration(op.kind, time.Since(start))
			if attempt > 1 {
				log.WithField("attempts", attempt).Info("Database write succeeded after retrying")
			}
			w.settle(op, true)
			return
		}

		if errors.Is(err, database.ErrCallErased) {
			metrics.RecordDBWrite(op.kind, "erased")
			log.Info("Database write discarded: the call was erased")
			if op.onErased != nil {
				op.onErased()
			}
			// Not a failure: the call's later ops must still run, so that its
			// final op gets here and cleans up the recordings.
			w.settle(op, true)
			return
		}

		if !database.IsTransient(err) || w.ctx.Err() != nil {
			result := "failed"
			if w.ctx.Err() != nil {
				result = "abandoned"
			}
			metrics.RecordDBWrite(op.kind, result)
			log.WithError(err).WithField("attempts", attempt).Error("Database write failed")
			w.settle(op, false)
			return
		}

		metrics.RecordDBWriteRetry(op.kind)
		if attempt == 1 || attempt%10 == 0 {
			log.WithError(err).WithFields(logrus.Fields{
				"attempt":     attempt,
				"retry_in":    backoff.String(),
				"queue_depth": w.pending.Load(),
			}).Warn("Database write failed with a transient error; retrying")
		}

		select {
		case <-time.After(backoff):
		case <-w.ctx.Done():
		}
		if backoff *= 2; backoff > w.backoffMax {
			backoff = w.backoffMax
		}
	}
}

// close stops accepting ops and waits up to timeout for the queues to drain.
// Ops still pending after the timeout are abandoned (and counted).
func (w *asyncWriter) close(timeout time.Duration) {
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return
	}
	w.closed = true
	for _, q := range w.queues {
		close(q)
	}
	w.mu.Unlock()

	done := make(chan struct{})
	go func() {
		w.wg.Wait()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(timeout):
		pending := w.pending.Load()
		w.logger.WithFields(logrus.Fields{"pending": pending, "timeout": timeout.String()}).
			Error("Database write queue did not drain before shutdown; abandoning pending writes")
		w.abort()
		<-done
	}
	w.abort()
}
