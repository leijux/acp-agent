package store

import (
	"testing"
	"time"

	"github.com/leijux/acp-agent/internal/memory/embed"
)

// Vectors are only comparable inside one embedding space. Once a model is
// configured, reads must skip rows produced by another model (and rows written
// before the column existed) instead of silently scoring cosine 0 against
// incompatible dimensions.
func TestEmbeddingModelFilter(t *testing.T) {
	db := testDB(t)

	base := time.Now().UTC()
	for i, id := range []string{"legacy-1", "model-a-1", "model-b-1"} {
		ins := makeInsight(id, "content "+id, 3)
		ins.CreatedAt = base.Add(time.Duration(i) * time.Second)
		ins.UpdatedAt = ins.CreatedAt
		if err := db.InsertInsight(ins); err != nil {
			t.Fatalf("insert %s: %v", id, err)
		}
	}

	// legacy-1 was written before model tagging existed.
	if err := db.UpdateEmbedding("legacy-1", embed.SerializeVector([]float64{0, 1})); err != nil {
		t.Fatalf("update legacy embedding: %v", err)
	}
	if err := db.UpdateEmbeddingWithModel("model-a-1", embed.SerializeVector([]float64{1, 0}), "model-a"); err != nil {
		t.Fatalf("update model-a embedding: %v", err)
	}
	if err := db.UpdateEmbeddingWithModel("model-b-1", embed.SerializeVector([]float64{0, 1}), "model-b"); err != nil {
		t.Fatalf("update model-b embedding: %v", err)
	}

	// No model configured: every vector is readable (keyword+vector mode).
	all, err := db.GetAllEmbeddings()
	if err != nil {
		t.Fatalf("get all embeddings: %v", err)
	}
	if len(all) != 3 {
		t.Fatalf("no model configured: want 3 vectors, got %d", len(all))
	}
	if _, embedded, err := db.EmbeddingStats(); err != nil || embedded != 3 {
		t.Fatalf("no model configured: want 3 embedded, got %d (err=%v)", embedded, err)
	}
	if stale, err := db.CountStaleEmbeddings(); err != nil || stale != 0 {
		t.Fatalf("no model configured: want 0 stale, got %d (err=%v)", stale, err)
	}

	// Configure model-a: only its vectors remain usable.
	db.SetEmbeddingModel("model-a")

	all, err = db.GetAllEmbeddings()
	if err != nil {
		t.Fatalf("get all embeddings with model: %v", err)
	}
	if len(all) != 1 || all[0].ID != "model-a-1" {
		t.Fatalf("model filter: want only model-a-1, got %+v", all)
	}
	if all[0].Model != "model-a" {
		t.Errorf("model filter: want model name propagated, got %q", all[0].Model)
	}

	var scanned []string
	if err := db.ScanEmbeddings(func(id string, _ []byte) bool {
		scanned = append(scanned, id)
		return true
	}); err != nil {
		t.Fatalf("scan embeddings: %v", err)
	}
	if len(scanned) != 1 || scanned[0] != "model-a-1" {
		t.Fatalf("scan filter: want [model-a-1], got %v", scanned)
	}

	if _, embedded, err := db.EmbeddingStats(); err != nil || embedded != 1 {
		t.Fatalf("model filter: want 1 embedded, got %d (err=%v)", embedded, err)
	}
	if stale, err := db.CountStaleEmbeddings(); err != nil || stale != 2 {
		t.Fatalf("model filter: want 2 stale vectors, got %d (err=%v)", stale, err)
	}
	if got := db.StoredEmbeddingModel(); got != "model-b" {
		t.Fatalf("stored model: want newest vector's model (model-b), got %q", got)
	}

	// A vector from another model is invisible to point reads.
	if _, err := db.GetEmbedding("model-b-1"); err == nil {
		t.Fatal("model filter: expected model-b-1 vector to be unreachable")
	}
	if _, err := db.GetEmbedding("model-a-1"); err != nil {
		t.Fatalf("model filter: model-a-1 vector should be readable: %v", err)
	}
}

// A shared store has one writer; a second process must wait for the lock
// instead of failing immediately with SQLITE_BUSY.
func TestBusyTimeoutConfigured(t *testing.T) {
	db := testDB(t)
	var timeout int
	if err := db.Conn().QueryRow(`PRAGMA busy_timeout`).Scan(&timeout); err != nil {
		t.Fatalf("read busy_timeout: %v", err)
	}
	if timeout != 5000 {
		t.Fatalf("busy_timeout: want 5000ms, got %d", timeout)
	}
}

// With several processes sharing one store a deferred transaction that later
// writes has to upgrade its lock, and two such transactions deadlock instead
// of waiting. _txlock=immediate makes InTransaction take the write lock at
// BEGIN, so a concurrent writer is blocked rather than interleaving.
func TestTransactionTakesWriteLockAtBegin(t *testing.T) {
	dir := t.TempDir()
	a, err := Open(dir)
	if err != nil {
		t.Fatalf("open a: %v", err)
	}
	defer a.Close()
	b, err := Open(dir)
	if err != nil {
		t.Fatalf("open b: %v", err)
	}
	defer b.Close()

	if _, err := b.Conn().Exec(`PRAGMA busy_timeout=200`); err != nil {
		t.Fatalf("set busy_timeout: %v", err)
	}

	holding := make(chan struct{})
	release := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- a.InTransaction(func() error {
			close(holding)
			<-release
			return nil
		})
	}()
	<-holding

	// The holder performs no write after BEGIN: only an immediate transaction
	// can block this one.
	_, writeErr := b.Conn().Exec(`UPDATE insights SET content = content`)
	close(release)
	if err := <-done; err != nil {
		t.Fatalf("holder transaction: %v", err)
	}
	if writeErr == nil {
		t.Fatal("concurrent write succeeded while a transaction was open: BEGIN did not take the write lock (_txlock=immediate not applied)")
	}
}
