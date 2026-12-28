package modelruntime

import (
	"context"
	"log/slog"
	"math"

	"github.com/lkarlslund/koder/internal/id"
	"github.com/lkarlslund/koder/internal/memory"
	"github.com/lkarlslund/koder/internal/store"
)

// restoredGeneration marks a memory index read back from the store: the
// memory generation counts changes within one process, so a restored index
// is compared with memory as it is now before it is trusted.
const restoredGeneration = math.MaxUint64

// pinnedMemoryRecord keeps a chat's memory index across restarts, so a
// restart does not rewrite the chat's instructions and lose the provider's
// prompt cache for the whole conversation.
type pinnedMemoryRecord struct {
	ChatID string          `json:"chat_id"`
	Index  string          `json:"index"`
	Known  memory.Snapshot `json:"known"`
}

func pinnedMemoryCollection(st *store.Store) store.Collection[pinnedMemoryRecord] {
	return store.NewCollection(st, store.CollectionSpec[pinnedMemoryRecord]{
		Namespace: "chat_memory_index",
		GetID:     func(v pinnedMemoryRecord) string { return v.ChatID },
		SetID:     func(v *pinnedMemoryRecord, id string) { v.ChatID = id },
	})
}

// loadPinnedMemory reads a chat's kept memory index. The caller holds
// memoryMu.
func (r *Runtime) loadPinnedMemory(chatID id.ID) (*chatMemory, bool) {
	if r.store == nil || chatID == "" {
		return nil, false
	}
	record, err := pinnedMemoryCollection(r.store).Get(context.Background(), string(chatID))
	if err != nil {
		if !store.IsNotFound(err) {
			slog.Warn("read kept memory index", "chat_id", chatID, "error", err)
		}
		return nil, false
	}
	return &chatMemory{index: record.Index, known: record.Known, generation: restoredGeneration}, true
}

// savePinnedMemory writes a chat's memory index and what it knows about
// memory. The caller holds memoryMu.
func (r *Runtime) savePinnedMemory(chatID id.ID, pinned *chatMemory) {
	if r.store == nil || chatID == "" || pinned == nil {
		return
	}
	record := pinnedMemoryRecord{ChatID: string(chatID), Index: pinned.index, Known: pinned.known}
	if err := pinnedMemoryCollection(r.store).Put(context.Background(), record); err != nil {
		slog.Warn("keep memory index", "chat_id", chatID, "error", err)
	}
}

func (r *Runtime) deletePinnedMemory(chatID id.ID) {
	if r.store == nil || chatID == "" {
		return
	}
	if err := pinnedMemoryCollection(r.store).Delete(context.Background(), string(chatID)); err != nil && !store.IsNotFound(err) {
		slog.Warn("drop kept memory index", "chat_id", chatID, "error", err)
	}
}
