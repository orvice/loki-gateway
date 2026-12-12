package webhook

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/google/uuid"
	bolt "go.etcd.io/bbolt"

	"github.com/orvice/loki-gateway/internal/metrics"
)

var (
	// ErrQueueFull means the pending byte budget is exhausted.
	ErrQueueFull = errors.New("webhook queue full")
	// ErrFailedFull means permanently rejected batches have used up their
	// byte budget. They are never discarded, so new batches are refused until
	// an operator replays or clears them.
	ErrFailedFull = errors.New("webhook failed bucket full")
	// ErrPersist means the batch could not be written to disk.
	ErrPersist = errors.New("webhook queue persist failed")

	bucketPending = []byte("pending")
	bucketFailed  = []byte("failed")
)

// Record is one queued batch. ID is the delivery ID sent as Idempotency-Key.
// It is assigned at first enqueue and never changes, so retries and
// redeliveries after restarts carry the same value.
type Record struct {
	Seq     uint64
	ID      string
	Payload []byte

	// Set only for records in the failed bucket.
	FailedAt  time.Time
	Status    int
	LastError string

	// Set only for records in the pending bucket. Attempts counts failed
	// deliveries so far and NextAttempt is the earliest time the next one may
	// be sent (zero means "now"). Both are persisted, so a receiver's
	// Retry-After survives a gateway restart.
	Attempts    int
	NextAttempt time.Time
}

type recordHeader struct {
	ID        string `json:"id"`
	CreatedMS int64  `json:"created_ms"`
	FailedMS  int64  `json:"failed_ms,omitempty"`
	Status    int    `json:"status,omitempty"`
	LastError string `json:"last_error,omitempty"`
	Attempts  int    `json:"attempts,omitempty"`
	NextMS    int64  `json:"next_ms,omitempty"`
}

// schedule is the retry state of one pending record.
type schedule struct {
	attempts int
	next     time.Time
}

// Queue is a durable bbolt-backed FIFO. A batch is committed (fsync) before
// Enqueue returns. Only a single process may open the file at a time.
type Queue struct {
	db              *bolt.DB
	maxPendingBytes int64
	maxFailedBytes  int64

	mu           sync.Mutex
	pendingBytes int64
	pendingCount int
	failedBytes  int64
	failedCount  int

	notify chan struct{}

	// sched overrides the persisted retry state of a record. It is written
	// before the disk write in Defer, so a failing disk cannot turn a backed-off
	// batch into a hot retry loop. schedMu guards it independently of mu so the
	// delivery loop never waits behind an Enqueue.
	schedMu sync.Mutex
	sched   map[uint64]schedule

	// inflight holds the Seq of every record lent out by Claim and not yet
	// released (Ack, Fail, Defer or Release). It is memory only: the on-disk
	// format is unchanged, and after a restart nothing is in flight, so every
	// pending record is claimable again. It is guarded by schedMu. claimMu
	// serializes Claim so two workers can never pick the same record.
	claimMu  sync.Mutex
	inflight map[uint64]struct{}
}

// OpenQueue opens or creates the queue file and rebuilds counters from disk.
func OpenQueue(path string, maxPendingBytes, maxFailedBytes int64) (*Queue, error) {
	db, err := bolt.Open(path, 0o600, &bolt.Options{Timeout: 3 * time.Second})
	if err != nil {
		return nil, fmt.Errorf("open webhook queue %s: %w", path, err)
	}
	q := &Queue{
		db:              db,
		maxPendingBytes: maxPendingBytes,
		maxFailedBytes:  maxFailedBytes,
		notify:          make(chan struct{}, 1),
		sched:           make(map[uint64]schedule),
		inflight:        make(map[uint64]struct{}),
	}
	err = db.Update(func(tx *bolt.Tx) error {
		for _, name := range [][]byte{bucketPending, bucketFailed} {
			if _, err := tx.CreateBucketIfNotExists(name); err != nil {
				return err
			}
		}
		q.pendingCount, q.pendingBytes = sizeOf(tx.Bucket(bucketPending))
		q.failedCount, q.failedBytes = sizeOf(tx.Bucket(bucketFailed))
		return nil
	})
	if err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("init webhook queue %s: %w", path, err)
	}
	q.publishGauges()
	return q, nil
}

func sizeOf(b *bolt.Bucket) (count int, bytes int64) {
	_ = b.ForEach(func(_, v []byte) error {
		if _, payload, err := decodeRecord(v); err == nil {
			count++
			bytes += int64(len(payload))
		}
		return nil
	})
	return
}

// Close releases the file lock.
func (q *Queue) Close() error { return q.db.Close() }

// Notify is signalled after every successful Enqueue or Requeue.
func (q *Queue) Notify() <-chan struct{} { return q.notify }

// Stats reports current queue occupancy.
func (q *Queue) Stats() (pendingBatches int, pendingBytes int64, failedBatches int, failedBytes int64) {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.pendingCount, q.pendingBytes, q.failedCount, q.failedBytes
}

func (q *Queue) publishGauges() {
	metrics.WebhookQueueGauges(q.pendingCount, q.pendingBytes, q.failedCount, q.failedBytes)
}

// Enqueue durably stores payload and returns its delivery ID. It returns
// ErrQueueFull when the byte budget would be exceeded and an error wrapping
// ErrPersist when the disk write fails; in both cases nothing was stored.
func (q *Queue) Enqueue(payload []byte) (string, error) {
	q.mu.Lock()
	defer q.mu.Unlock()

	if q.failedBytes >= q.maxFailedBytes {
		return "", ErrFailedFull
	}
	if q.pendingBytes+int64(len(payload)) > q.maxPendingBytes {
		return "", ErrQueueFull
	}

	id := uuid.NewString()
	value, err := encodeRecord(recordHeader{ID: id, CreatedMS: time.Now().UnixMilli()}, payload)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrPersist, err)
	}
	err = q.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucketPending)
		seq, err := b.NextSequence()
		if err != nil {
			return err
		}
		return b.Put(seqKey(seq), value)
	})
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrPersist, err)
	}

	q.pendingCount++
	q.pendingBytes += int64(len(payload))
	q.publishGauges()
	q.signal()
	return id, nil
}

// Next returns the oldest pending record that is due at now and not currently
// lent out by Claim. When none is due it returns found=false and, if some
// record is backed off, wakeAt set to the earliest time one becomes due (zero
// when the queue holds nothing). Next only peeks: it does not lend the record
// out, so concurrent callers should use Claim instead.
func (q *Queue) Next(now time.Time) (rec Record, found bool, wakeAt time.Time, err error) {
	return q.next(now, false)
}

// Claim is Next for concurrent workers: the returned record is lent out and
// no other Claim returns it until it is released by Ack, Fail, Defer or
// Release. Every claimed record must be released exactly once by its holder.
func (q *Queue) Claim(now time.Time) (rec Record, found bool, wakeAt time.Time, err error) {
	return q.next(now, true)
}

func (q *Queue) next(now time.Time, claim bool) (rec Record, found bool, wakeAt time.Time, err error) {
	if claim {
		q.claimMu.Lock()
		defer q.claimMu.Unlock()
	}

	q.schedMu.Lock()
	overrides := make(map[uint64]schedule, len(q.sched))
	for k, v := range q.sched {
		overrides[k] = v
	}
	busy := make(map[uint64]struct{}, len(q.inflight))
	for k := range q.inflight {
		busy[k] = struct{}{}
	}
	q.schedMu.Unlock()

	err = q.db.View(func(tx *bolt.Tx) error {
		c := tx.Bucket(bucketPending).Cursor()
		for k, v := c.First(); k != nil; k, v = c.Next() {
			seq := binary.BigEndian.Uint64(k)
			if _, ok := busy[seq]; ok {
				continue
			}
			h, payload, err := decodeRecord(v)
			if err != nil {
				return fmt.Errorf("corrupt record %d: %w", seq, err)
			}
			sc := schedule{attempts: h.Attempts}
			if h.NextMS > 0 {
				sc.next = time.UnixMilli(h.NextMS)
			}
			if o, ok := overrides[seq]; ok {
				sc = o
			}
			if sc.next.After(now) {
				if wakeAt.IsZero() || sc.next.Before(wakeAt) {
					wakeAt = sc.next
				}
				continue
			}
			rec = Record{
				Seq:         seq,
				ID:          h.ID,
				Payload:     append([]byte(nil), payload...),
				Attempts:    sc.attempts,
				NextAttempt: sc.next,
			}
			found = true
			wakeAt = time.Time{}
			return nil
		}
		return nil
	})
	if err == nil && found && claim {
		q.schedMu.Lock()
		q.inflight[rec.Seq] = struct{}{}
		q.schedMu.Unlock()
	}
	return rec, found, wakeAt, err
}

// Release returns a claimed record without changing it, for a holder that
// gave up (for example on shutdown) before knowing the outcome. The record
// becomes claimable again at once.
func (q *Queue) Release(seq uint64) {
	q.release(seq)
	q.signal()
}

func (q *Queue) release(seq uint64) {
	q.schedMu.Lock()
	delete(q.inflight, seq)
	q.schedMu.Unlock()
}

// Defer records that delivery of seq failed: attempts is the new failure count
// and next the earliest time to try again. The state is committed to disk so
// it survives a restart. If the write fails the in-memory schedule still
// applies for this process and the error is returned.
func (q *Queue) Defer(seq uint64, attempts int, next time.Time) error {
	q.schedMu.Lock()
	q.sched[seq] = schedule{attempts: attempts, next: next}
	q.schedMu.Unlock()

	// The in-memory schedule is in place, so releasing now cannot turn a
	// backed-off record into a hot retry loop. Waking idle workers lets one of
	// them arm a timer for the new due time.
	defer q.signal()
	defer q.release(seq)

	q.mu.Lock()
	defer q.mu.Unlock()
	return q.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucketPending)
		v := b.Get(seqKey(seq))
		if v == nil {
			return nil
		}
		h, payload, err := decodeRecord(v)
		if err != nil {
			return err
		}
		h.Attempts = attempts
		h.NextMS = next.UnixMilli()
		nv, err := encodeRecord(h, payload)
		if err != nil {
			return err
		}
		return b.Put(seqKey(seq), nv)
	})
}

func (q *Queue) forget(seq uint64) {
	q.schedMu.Lock()
	delete(q.sched, seq)
	q.schedMu.Unlock()
}

// Ack removes a delivered record and, on success, releases its claim. When it
// fails the record stays claimed so the caller can Defer it.
func (q *Queue) Ack(seq uint64) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	var size int64
	removed := false
	err := q.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucketPending)
		v := b.Get(seqKey(seq))
		if v == nil {
			return nil
		}
		_, payload, err := decodeRecord(v)
		if err != nil {
			return err
		}
		size = int64(len(payload))
		removed = true
		return b.Delete(seqKey(seq))
	})
	if err != nil {
		// Still lent out: the holder decides what to do next (Defer).
		return err
	}
	q.release(seq)
	if removed {
		q.forget(seq)
		q.pendingCount = max(q.pendingCount-1, 0)
		q.pendingBytes = max(q.pendingBytes-size, 0)
		q.publishGauges()
	}
	return nil
}

// Fail parks a record that the receiver permanently rejected. The record is
// kept intact (same ID and payload) in the failed bucket and is never evicted:
// the sender was already told the push succeeded, so these batches are only
// ever removed by an operator. The failed budget is enforced by refusing new
// batches in Enqueue, not by dropping old ones; it can be exceeded by at most
// the batches that were already pending.
func (q *Queue) Fail(seq uint64, status int, reason string) error {
	q.mu.Lock()
	defer q.mu.Unlock()

	var moved int64
	found := false
	err := q.db.Update(func(tx *bolt.Tx) error {
		pending, failed := tx.Bucket(bucketPending), tx.Bucket(bucketFailed)
		v := pending.Get(seqKey(seq))
		if v == nil {
			return nil
		}
		h, payload, err := decodeRecord(v)
		if err != nil {
			return err
		}
		h.Attempts, h.NextMS = 0, 0
		h.FailedMS = time.Now().UnixMilli()
		h.Status = status
		h.LastError = reason
		nv, err := encodeRecord(h, payload)
		if err != nil {
			return err
		}
		fseq, err := failed.NextSequence()
		if err != nil {
			return err
		}
		if err := failed.Put(seqKey(fseq), nv); err != nil {
			return err
		}
		if err := pending.Delete(seqKey(seq)); err != nil {
			return err
		}
		moved = int64(len(payload))
		found = true
		return nil
	})
	if err != nil {
		// Still lent out: the holder decides what to do next (Defer).
		return err
	}
	q.release(seq)
	if !found {
		return nil
	}
	q.forget(seq)
	q.pendingCount = max(q.pendingCount-1, 0)
	q.pendingBytes = max(q.pendingBytes-moved, 0)
	q.failedCount++
	q.failedBytes += moved
	q.publishGauges()
	return nil
}

// Failed lists the records parked after a permanent rejection, oldest first.
func (q *Queue) Failed() ([]Record, error) {
	var out []Record
	err := q.db.View(func(tx *bolt.Tx) error {
		return tx.Bucket(bucketFailed).ForEach(func(k, v []byte) error {
			h, payload, err := decodeRecord(v)
			if err != nil {
				return err
			}
			out = append(out, Record{
				Seq:       binary.BigEndian.Uint64(k),
				ID:        h.ID,
				Payload:   append([]byte(nil), payload...),
				FailedAt:  time.UnixMilli(h.FailedMS),
				Status:    h.Status,
				LastError: h.LastError,
			})
			return nil
		})
	})
	return out, err
}

// RequeueResult describes one offline replay.
type RequeueResult struct {
	// Moved batches went back to the pending queue.
	Moved int
	// Remaining batches are still in the failed bucket, untouched. It equals
	// Deferred + Oversized.
	Remaining int
	// Deferred batches fit the configured pending capacity but not the room
	// left right now; they can be replayed after the queue drains.
	Deferred int
	// Oversized batches are larger than the whole configured pending capacity
	// and can never be replayed until it is raised.
	Oversized int
	// MinCapacity is, when Oversized > 0, the smallest max_pending_bytes that
	// admits the largest failed batch.
	MinCapacity int64
}

// Requeue moves failed records back to the end of the pending queue, oldest
// first, keeping their delivery IDs. Only as many as fit in the remaining
// pending byte budget are moved; the rest stay in the failed bucket untouched.
//
// It walks the failed bucket with a cursor and sizes each record from its
// encoded length, so batches that are not moved are never copied or decoded:
// memory grows with the bytes actually moved, not with the failed bucket.
func (q *Queue) Requeue() (RequeueResult, error) {
	q.mu.Lock()
	defer q.mu.Unlock()

	var res RequeueResult
	var movedBytes int64
	err := q.db.Update(func(tx *bolt.Tx) error {
		pending, failed := tx.Bucket(bucketPending), tx.Bucket(bucketFailed)

		// Deleting while iterating a bbolt cursor skips keys, so remember the
		// keys of moved records and delete them afterwards.
		var movedKeys [][]byte
		budget := q.maxPendingBytes - q.pendingBytes
		err := failed.ForEach(func(k, v []byte) error {
			size, err := payloadSize(v)
			if err != nil {
				return err
			}
			if size > budget {
				res.Remaining++
				if size > q.maxPendingBytes {
					res.Oversized++
					res.MinCapacity = max(res.MinCapacity, size)
				} else {
					res.Deferred++
				}
				return nil
			}
			h, payload, err := decodeRecord(v)
			if err != nil {
				return err
			}
			h.FailedMS, h.Status, h.LastError = 0, 0, ""
			h.Attempts, h.NextMS = 0, 0
			nv, err := encodeRecord(h, payload)
			if err != nil {
				return err
			}
			seq, err := pending.NextSequence()
			if err != nil {
				return err
			}
			if err := pending.Put(seqKey(seq), nv); err != nil {
				return err
			}
			movedKeys = append(movedKeys, append([]byte(nil), k...))
			budget -= size
			movedBytes += size
			res.Moved++
			return nil
		})
		if err != nil {
			return err
		}
		for _, k := range movedKeys {
			if err := failed.Delete(k); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return RequeueResult{}, err
	}
	q.pendingCount += res.Moved
	q.pendingBytes += movedBytes
	q.failedCount = max(q.failedCount-res.Moved, 0)
	q.failedBytes = max(q.failedBytes-movedBytes, 0)
	q.publishGauges()
	if res.Moved > 0 {
		q.signal()
	}
	return res, nil
}

// payloadSize returns the payload length of an encoded record without
// decoding or copying it.
func payloadSize(v []byte) (int64, error) {
	if len(v) < 4 {
		return 0, errors.New("short record")
	}
	n := int64(binary.BigEndian.Uint32(v))
	if 4+n > int64(len(v)) {
		return 0, errors.New("bad header length")
	}
	return int64(len(v)) - 4 - n, nil
}

func (q *Queue) signal() {
	select {
	case q.notify <- struct{}{}:
	default:
	}
}

func seqKey(seq uint64) []byte {
	k := make([]byte, 8)
	binary.BigEndian.PutUint64(k, seq)
	return k
}

// Record layout: 4-byte big-endian header length, JSON header, raw payload.
func encodeRecord(h recordHeader, payload []byte) ([]byte, error) {
	hb, err := json.Marshal(h)
	if err != nil {
		return nil, err
	}
	out := make([]byte, 4+len(hb)+len(payload))
	binary.BigEndian.PutUint32(out, uint32(len(hb)))
	copy(out[4:], hb)
	copy(out[4+len(hb):], payload)
	return out, nil
}

func decodeRecord(v []byte) (recordHeader, []byte, error) {
	var h recordHeader
	if len(v) < 4 {
		return h, nil, errors.New("short record")
	}
	n := int(binary.BigEndian.Uint32(v))
	if n < 0 || 4+n > len(v) {
		return h, nil, errors.New("bad header length")
	}
	if err := json.Unmarshal(v[4:4+n], &h); err != nil {
		return h, nil, err
	}
	return h, v[4+n:], nil
}
