package server

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/Deln0r/ygo"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Each room has one independent durable writer (ws/persistence.rs). Live
// updates are broadcast immediately; acknowledgements and barriers follow a
// committed log prefix.

const (
	maxPendingUpdates = 2048
	maxPendingBytes   = 8 * 1024 * 1024
	batchWindow       = 20 * time.Millisecond
	snapshotInterval  = 5 * time.Second
)

// pendingUpdate is one thing the writer does in order: store an edit, or
// answer a durability barrier.
type pendingUpdate struct {
	id         string
	update     []byte // nil for a barrier
	actor      *string
	connection ConnectionID
	timestamp  time.Time
	outgoing   *Outbound
	barrier    *string
}

func pendingEdit(update []byte, actor *string, connection ConnectionID, outgoing *Outbound) pendingUpdate {
	return pendingUpdate{id: uuid.NewString(), update: update, actor: actor, connection: connection,
		timestamp: time.Now().UTC(), outgoing: outgoing}
}

func pendingBarrier(id string, connection ConnectionID, outgoing *Outbound) pendingUpdate {
	return pendingUpdate{id: uuid.NewString(), connection: connection, timestamp: time.Now().UTC(),
		outgoing: outgoing, barrier: &id}
}

type writerOps struct {
	commit   func(ctx context.Context, name string, batch []pendingUpdate) (int64, error)
	snapshot func(ctx context.Context, name string, doc *ygo.Doc, seq int64) error
}

func pgWriterOps(db *pgxpool.Pool) writerOps {
	return writerOps{
		commit: func(ctx context.Context, name string, batch []pendingUpdate) (int64, error) {
			return commitBatch(ctx, db, name, batch)
		},
		snapshot: func(ctx context.Context, name string, doc *ygo.Doc, seq int64) error {
			return saveSnapshot(ctx, db, name, doc, seq)
		},
	}
}

func isStopped(stop <-chan struct{}) bool {
	if stop == nil {
		return false
	}
	select {
	case <-stop:
		return true
	default:
		return false
	}
}

// runWriter is the writer of one room. It ends when the room retires or the
// server shuts down after flushing queued updates.
func runWriter(ops writerOps, name string, live *DocumentState, durable *ygo.Doc, seq int64, rx chan pendingUpdate, stop <-chan struct{}) {
	ctx := context.Background()
	lastSnapshot := time.Now()
	dirty := false
	idle := time.NewTimer(2 * time.Second)
	defer idle.Stop()
	for {
		shuttingDown := isStopped(stop)
		var first pendingUpdate
		if shuttingDown {
			select {
			case first = <-rx:
			default:
				if dirty {
					flushCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
					if err := ops.snapshot(flushCtx, name, durable, seq); err != nil {
						slog.Warn("shutdown checkpoint failed; retaining log", "room_id", name, "error", err)
					} else {
						dirty = false
					}
					cancel()
				}
				live.retireIfIdle()
				return
			}
		} else {
			if !idle.Stop() {
				select {
				case <-idle.C:
				default:
				}
			}
			idle.Reset(2 * time.Second)
			select {
			case first = <-rx:
			case <-stop:
				continue
			case <-idle.C:
				if dirty && time.Since(lastSnapshot) >= snapshotInterval {
					if ops.snapshot(ctx, name, durable, seq) == nil {
						dirty = false
					}
					lastSnapshot = time.Now()
				}
				// There are no accepted updates in flight when the queue is
				// empty. A failed snapshot is safe: the committed log remains.
				if live.retireIfIdle() {
					return
				}
				continue
			}
		}

		batch := []pendingUpdate{first}
		bytes := len(first.update)
		var window *time.Timer
		if !shuttingDown {
			window = time.NewTimer(batchWindow)
		}
	collect:
		for len(batch) < 128 && bytes < 256*1024 {
			if shuttingDown {
				select {
				case entry := <-rx:
					bytes += len(entry.update)
					batch = append(batch, entry)
				default:
					break collect
				}
			} else {
				select {
				case entry := <-rx:
					bytes += len(entry.update)
					batch = append(batch, entry)
				case <-stop:
					shuttingDown = true
				case <-window.C:
					break collect
				}
			}
		}
		if window != nil {
			window.Stop()
		}

		started := time.Now()
		retry := 100 * time.Millisecond
		var committed int64
		for {
			if !shuttingDown && isStopped(stop) {
				shuttingDown = true
			}
			commitCtx := ctx
			var cancel context.CancelFunc
			if shuttingDown {
				commitCtx, cancel = context.WithTimeout(ctx, 5*time.Second)
			}
			var err error
			committed, err = ops.commit(commitCtx, name, batch)
			if cancel != nil {
				cancel()
			}
			if err == nil {
				break
			}
			slog.Error("room log commit failed; retrying retained batch", "room_id", name, "error", err, "pending_bytes", live.pendingBytes.Load())
			live.storageFailed.Store(true)
			live.sendPersistenceStatus(name, true)
			if shuttingDown {
				slog.Error("dropping uncommitted batch on shutdown after db error", "room_id", name, "updates", len(batch), "error", err)
				return
			}
			select {
			case <-time.After(retry):
			case <-stop:
				shuttingDown = true
			}
			retry = min(retry*2, 3*time.Second)
		}
		seq = max(seq, committed)
		for _, entry := range batch {
			if entry.update == nil {
				continue
			}
			// Already validated by the live document. Only the durable
			// clone is used for checkpoints, never the live dirty state.
			if err := ygo.ApplyUpdate(durable, entry.update); err != nil {
				slog.Error("durable reconstruction failed", "room_id", name, "error", err)
				live.storageFailed.Store(true)
				return // no acknowledgements; log and client outbox survive
			}
			dirty = true
		}
		live.pendingBytes.Add(-int64(bytes))
		live.pendingCount.Add(-int64(len(batch)))
		live.durableSeq.Store(uint64(seq))
		live.storageFailed.Store(false)
		for _, entry := range batch {
			if !live.hasConnection(entry.connection) {
				continue
			}
			if entry.barrier != nil {
				ack, _ := json.Marshal(map[string]any{"type": "durability-ack", "id": *entry.barrier, "durableSeq": seq})
				entry.outgoing.send(encodeStatelessMessage(name, string(ack)))
			} else {
				entry.outgoing.send(encodeMessage(name, msgSyncStatus, []byte{1}))
			}
		}
		live.sendPersistenceStatus(name, false)
		slog.Debug("room log committed", "room_id", name, "updates", len(batch), "bytes", bytes, "elapsed_ms", time.Since(started).Milliseconds(), "seq", seq)
		if dirty && !shuttingDown && time.Since(lastSnapshot) >= snapshotInterval {
			if err := ops.snapshot(ctx, name, durable, seq); err != nil {
				slog.Warn("checkpoint failed; retaining log", "room_id", name, "error", err)
			} else {
				dirty = false
			}
			lastSnapshot = time.Now()
		}
	}
}

// commitBatch stores the edits of a batch as rows and returns the highest
// sequence number among them, 0 for a batch of barriers only.
func commitBatch(ctx context.Context, db *pgxpool.Pool, name string, batch []pendingUpdate) (int64, error) {
	var edits []pendingUpdate
	for _, entry := range batch {
		if entry.update != nil {
			edits = append(edits, entry)
		}
	}
	if len(edits) == 0 {
		return 0, nil
	}
	tx, err := db.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(context.Background())
	if _, err := tx.Exec(ctx, "SET LOCAL statement_timeout = '5s'"); err != nil {
		return 0, err
	}
	// A saved acknowledgement means WAL is durable even if a database
	// default was changed. This is not a claim of surviving loss of the
	// whole host.
	if _, err := tx.Exec(ctx, "SET LOCAL synchronous_commit = on"); err != nil {
		return 0, err
	}
	var query strings.Builder
	query.WriteString(`INSERT INTO "DocumentUpdate" (id,"documentId",update,"userId",timestamp,"connectionId") VALUES `)
	args := make([]any, 0, len(edits)*6)
	ids := make([]string, 0, len(edits))
	for i, entry := range edits {
		if i > 0 {
			query.WriteString(", ")
		}
		n := i * 6
		fmt.Fprintf(&query, "($%d, $%d, $%d, $%d, $%d, $%d)", n+1, n+2, n+3, n+4, n+5, n+6)
		args = append(args, entry.id, name, entry.update, entry.actor, entry.timestamp, strconv.FormatUint(entry.connection, 10))
		ids = append(ids, entry.id)
	}
	// Reusing event IDs makes a retry safe when the COMMIT response was lost.
	query.WriteString(" ON CONFLICT (id) DO NOTHING")
	if _, err := tx.Exec(ctx, query.String(), args...); err != nil {
		return 0, err
	}
	seq, err := scalar[int64](ctx, tx, `SELECT MAX(seq) FROM "DocumentUpdate" WHERE id = ANY($1)`, ids)
	if err != nil {
		return 0, err
	}
	if _, err := tx.Exec(ctx, `UPDATE "Room" SET "updatedAt"=NOW() WHERE id=$1 AND NOT "isEnded" AND NOT "isDeleted"`, name); err != nil {
		return 0, err
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, err
	}
	return seq, nil
}

// saveSnapshot stores the checkpoint of a room: the whole durable document
// and the sequence number it covers.
func saveSnapshot(ctx context.Context, db *pgxpool.Pool, name string, doc *ygo.Doc, seq int64) error {
	// Missing dependencies must stay in the replay tail, not get skipped by
	// a checkpoint that cannot represent them.
	if ygo.HasPending(doc) {
		return nil
	}
	state := ygo.EncodeStateAsUpdate(doc)
	tx, err := db.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(context.Background())
	if _, err := tx.Exec(ctx, "SET LOCAL statement_timeout = '5s'"); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO "Document" (id,name,data,"checkpointSeq","updatedAt") VALUES ($1,$2,$3,$4,NOW())
        ON CONFLICT (name) DO UPDATE SET data=EXCLUDED.data, "checkpointSeq"=EXCLUDED."checkpointSeq", "updatedAt"=NOW()
        WHERE "Document"."checkpointSeq" <= EXCLUDED."checkpointSeq"`, uuid.NewString(), name, state, seq); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
