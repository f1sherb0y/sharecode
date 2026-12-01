package server

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Deln0r/ygo"
)

func makeTestUpdate(text string) []byte {
	doc := ygo.NewDoc()
	txt := ygo.NewText(doc, "code")
	txn := doc.WriteTxn()
	_ = txt.Insert(txn, 0, text)
	txn.Commit()
	return ygo.EncodeStateAsUpdate(doc)
}

func TestRetireIfIdleDeletesDocumentSlot(t *testing.T) {
	ws := newWsState(&App{})
	slot := &docSlot{}
	doc := &DocumentState{
		doc:         ygo.NewDoc(),
		awareness:   ygo.NewAwareness(1),
		connections: map[ConnectionID]*documentConnection{},
		persistence: make(chan pendingUpdate, 4),
		ws:          ws,
		name:        "room-1",
		slot:        slot,
	}
	slot.doc = doc
	ws.documents["room-1"] = slot

	sender := newOutbound()
	doc.addConnection(1, sender, nil, nil, nil, "alice")
	if doc.retireIfIdle() {
		t.Fatal("retired a room while a connection was attached")
	}
	if got := len(ws.slots()); got != 1 {
		t.Fatalf("expected 1 slot while occupied, got %d", got)
	}

	doc.removeConnection(1)
	if !doc.retireIfIdle() {
		t.Fatal("failed to retire an idle room")
	}
	if !slot.retired || slot.doc != nil {
		t.Fatal("retired slot still references a document or is not marked retired")
	}
	if got := len(ws.slots()); got != 0 {
		t.Fatalf("expected 0 slots after retirement, got %d", got)
	}
	if ws.getDocument("room-1") != nil {
		t.Fatal("getDocument returned a retired document")
	}
}

func TestConcurrentRetireAndReattachRace(t *testing.T) {
	ws := newWsState(&App{})
	const room = "room-race"

	var wg sync.WaitGroup
	// Concurrent readers (OccupiedRooms / getDocument)
	stopReaders := make(chan struct{})
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stopReaders:
				return
			default:
				_ = ws.OccupiedRooms()
				_ = ws.getDocument(room)
			}
		}
	}()

	// Repeatedly attach using the same slot-acquisition protocol as attachDocument
	// while another goroutine races to retire idle slots.
	for i := range 200 {
		var slot, prev *docSlot
		for {
			ws.documentsMu.Lock()
			slot = ws.documents[room]
			if slot == nil || slot == prev {
				slot = &docSlot{}
				ws.documents[room] = slot
			}
			ws.documentsMu.Unlock()

			slot.mu.Lock()
			if !slot.retired {
				break
			}
			slot.mu.Unlock()
			prev = slot
		}
		if slot.doc == nil {
			slot.doc = &DocumentState{
				doc:         ygo.NewDoc(),
				awareness:   ygo.NewAwareness(uint64(i + 1)),
				connections: map[ConnectionID]*documentConnection{},
				persistence: make(chan pendingUpdate, 4),
				ws:          ws,
				name:        room,
				slot:        slot,
			}
		}
		doc := slot.doc
		connID := ws.newConnectionID()
		doc.addConnection(connID, newOutbound(), nil, nil, nil, "user")
		slot.mu.Unlock()

		// Spawn a concurrent retire attempt that must fail while connected, then
		// detach and retire cleanly.
		var retireWG sync.WaitGroup
		retireWG.Add(1)
		go func(d *DocumentState) {
			defer retireWG.Done()
			d.retireIfIdle()
		}(doc)

		doc.removeConnection(connID)
		retireWG.Wait()
		doc.retireIfIdle()
	}

	close(stopReaders)
	wg.Wait()

	if got := len(ws.slots()); got != 0 {
		t.Fatalf("expected 0 slots after all retirements, got %d", got)
	}
}

func TestShutdownFlushesQueuedEditsAndSnapshot(t *testing.T) {
	ws := newWsState(&App{})
	const room = "room-shutdown"
	slot := &docSlot{}
	rx := make(chan pendingUpdate, 32)
	live := &DocumentState{
		doc:         ygo.NewDoc(),
		awareness:   ygo.NewAwareness(1),
		connections: map[ConnectionID]*documentConnection{},
		persistence: rx,
		ws:          ws,
		name:        room,
		slot:        slot,
	}
	slot.doc = live
	ws.documents[room] = slot

	var committedMu sync.Mutex
	var committedUpdates [][]byte
	var nextSeq atomic.Int64
	var snapshotCount atomic.Int64
	var snapshotText string

	ops := writerOps{
		commit: func(_ context.Context, _ string, batch []pendingUpdate) (int64, error) {
			committedMu.Lock()
			defer committedMu.Unlock()
			var maxSeq int64
			for _, entry := range batch {
				if entry.update != nil {
					committedUpdates = append(committedUpdates, entry.update)
					maxSeq = nextSeq.Add(1)
				}
			}
			return maxSeq, nil
		},
		snapshot: func(_ context.Context, _ string, doc *ygo.Doc, _ int64) error {
			committedMu.Lock()
			snapshotText = ygo.NewText(doc, "code").String()
			committedMu.Unlock()
			snapshotCount.Add(1)
			return nil
		},
	}

	durable := ygo.NewDoc()
	ws.startWriter(room, live, durable, 0, rx, ops)

	// Queue 3 edits as a simulated active socket would, then detach the socket
	// and trigger shutdown immediately (without waiting for batchWindow or idle).
	if !ws.addSocket() {
		t.Fatal("addSocket returned false before shutdown")
	}
	u1 := makeTestUpdate("hello ")
	u2 := makeTestUpdate("world")
	for _, u := range [][]byte{u1, u2} {
		live.pendingBytes.Add(int64(len(u)))
		live.pendingCount.Add(1)
		rx <- pendingEdit(u, nil, 1, newOutbound())
	}
	// Simulate socket exiting on socketCtx cancellation.
	go func() {
		<-ws.socketCtx.Done()
		ws.removeSocket()
	}()

	started := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := ws.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown failed: %v", err)
	}
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("Shutdown took %v, expected immediate drain without waiting for 2s idle timer", elapsed)
	}

	if ws.addSocket() {
		t.Fatal("addSocket accepted a connection after Shutdown")
	}

	committedMu.Lock()
	defer committedMu.Unlock()
	if len(committedUpdates) != 2 {
		t.Fatalf("expected 2 committed updates, got %d", len(committedUpdates))
	}
	if snapshotCount.Load() != 1 {
		t.Fatalf("expected 1 shutdown snapshot, got %d", snapshotCount.Load())
	}
	if snapshotText != "hello world" && snapshotText != "worldhello " {
		t.Fatalf("unexpected durable snapshot text: %q", snapshotText)
	}
	if got := live.pendingCount.Load(); got != 0 {
		t.Fatalf("expected pendingCount 0 after shutdown, got %d", got)
	}
	if got := len(ws.slots()); got != 0 {
		t.Fatalf("expected 0 slots after shutdown, got %d", got)
	}
}

func TestShutdownDoesNotHangOnCommitFailure(t *testing.T) {
	ws := newWsState(&App{})
	const room = "room-db-down"
	slot := &docSlot{}
	rx := make(chan pendingUpdate, 8)
	live := &DocumentState{
		doc:         ygo.NewDoc(),
		awareness:   ygo.NewAwareness(1),
		connections: map[ConnectionID]*documentConnection{},
		persistence: rx,
		ws:          ws,
		name:        room,
		slot:        slot,
	}
	slot.doc = live
	ws.documents[room] = slot

	ops := writerOps{
		commit: func(_ context.Context, _ string, _ []pendingUpdate) (int64, error) {
			return 0, errors.New("postgres unavailable")
		},
		snapshot: func(_ context.Context, _ string, _ *ygo.Doc, _ int64) error {
			return nil
		},
	}

	ws.startWriter(room, live, ygo.NewDoc(), 0, rx, ops)
	u := makeTestUpdate("unsaved")
	live.pendingBytes.Add(int64(len(u)))
	live.pendingCount.Add(1)
	rx <- pendingEdit(u, nil, 1, newOutbound())

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := ws.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown hung or failed when commit errored: %v", err)
	}
	if !live.storageFailed.Load() {
		t.Fatal("expected storageFailed to be true after commit error")
	}
}
