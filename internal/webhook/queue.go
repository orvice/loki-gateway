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
}

type recordHeader struct {
	ID        string `json:"id"`
	CreatedMS int64  `json:"created_ms"`
	FailedMS  int64  `json:"failed_ms,omitempty"`
	Status    int    `json:"status,omitempty"`
	LastError string `json:"last_error,omitempty"`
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

// First returns the oldest pending record for which eligible(seq) is true.
func (q *Queue) First(eligible func(seq uint64) bool) (Record, bool, error) {
	var rec Record
	found := false
	err := q.db.View(func(tx *bolt.Tx) error {
		c := tx.Bucket(bucketPending).Cursor()
		for k, v := c.First(); k != nil; k, v = c.Next() {
			seq := binary.BigEndian.Uint64(k)
			if !eligible(seq) {
				continue
			}
			h, payload, err := decodeRecord(v)
			if err != nil {
				return fmt.Errorf("corrupt record %d: %w", seq, err)
			}
			rec = Record{Seq: seq, ID: h.ID, Payload: append([]byte(nil), payload...)}
			found = true
			return nil
		}
		return nil
	})
	return rec, found, err
}

// Ack removes a delivered record.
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
		return err
	}
	if removed {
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
		return err
	}
	if !found {
		return nil
	}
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

// Requeue moves failed records back to the end of the pending queue, oldest
// first, keeping their delivery IDs. Only as many as fit in the remaining
// pending byte budget are moved; the rest stay in the failed bucket untouched.
// It returns how many were moved and how many remain failed.
func (q *Queue) Requeue() (moved, remaining int, err error) {
	q.mu.Lock()
	defer q.mu.Unlock()

	var movedBytes int64
	err = q.db.Update(func(tx *bolt.Tx) error {
		pending, failed := tx.Bucket(bucketPending), tx.Bucket(bucketFailed)

		// Collect first: deleting while iterating a bbolt cursor skips keys.
		type item struct {
			key, val []byte
		}
		var items []item
		if err := failed.ForEach(func(k, v []byte) error {
			items = append(items, item{append([]byte(nil), k...), append([]byte(nil), v...)})
			return nil
		}); err != nil {
			return err
		}

		budget := q.maxPendingBytes - q.pendingBytes
		for _, it := range items {
			h, payload, err := decodeRecord(it.val)
			if err != nil {
				return err
			}
			size := int64(len(payload))
			if size > budget {
				continue
			}
			h.FailedMS, h.Status, h.LastError = 0, 0, ""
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
			if err := failed.Delete(it.key); err != nil {
				return err
			}
			budget -= size
			movedBytes += size
			moved++
		}
		remaining = len(items) - moved
		return nil
	})
	if err != nil {
		return 0, 0, err
	}
	q.pendingCount += moved
	q.pendingBytes += movedBytes
	q.failedCount = max(q.failedCount-moved, 0)
	q.failedBytes = max(q.failedBytes-movedBytes, 0)
	q.publishGauges()
	if moved > 0 {
		q.signal()
	}
	return moved, remaining, nil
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
