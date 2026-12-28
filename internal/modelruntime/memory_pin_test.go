package modelruntime

import (
	"strings"
	"testing"

	"github.com/lkarlslund/koder/internal/config"
	"github.com/lkarlslund/koder/internal/domain"
	"github.com/lkarlslund/koder/internal/memory"
	"github.com/lkarlslund/koder/internal/provider"
	"github.com/lkarlslund/koder/internal/store"
	"github.com/lkarlslund/koder/internal/toolruntime"
)

// A restart keeps a chat's memory index, so the chat's instructions and the
// provider's prompt cache survive it; what changed in between arrives as a
// memory notice instead.
func TestMemoryIndexSurvivesARestart(t *testing.T) {
	memories := memory.NewStore(t.TempDir(), t.TempDir())
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	start := func() *Runtime {
		runtime := New(Config{Config: config.Default().WithStateDir(t.TempDir()), Store: st})
		runtime.SetToolsRuntime(toolruntime.New(toolruntime.Config{Memory: memories}))
		return runtime
	}
	session := domain.Session{ProjectRoot: "/work/koder"}
	chat := domain.Chat{ID: "chat-1"}
	memoryBlock := func(runtime *Runtime) string {
		for _, block := range runtime.BaseInstructionsForChat(session, chat) {
			if block.Kind == provider.InstructionKindMemory {
				return block.Text
			}
		}
		return ""
	}
	if _, err := memories.Create(memory.Memory{Scope: memory.ScopeGlobal, Name: "terse-answers", Description: "User wants terse answers", Content: "c"}, ""); err != nil {
		t.Fatal(err)
	}
	before := start()
	first := memoryBlock(before)

	// Memory changes while Koder is down.
	if _, err := memories.Create(memory.Memory{Scope: memory.ScopeProject, Name: "deploy", Description: "Deploy steps", Content: "c"}, "/work/koder"); err != nil {
		t.Fatal(err)
	}
	after := start()
	if again := memoryBlock(after); again != first {
		t.Fatalf("the restart rewrote the memory index:\nbefore:\n%s\nafter:\n%s", first, again)
	}
	notice := after.MemoryChangeNotice(session, chat)
	if !strings.Contains(notice, "- added project memory deploy: Deploy steps") {
		t.Fatalf("notice after the restart = %q", notice)
	}
	if again := after.MemoryChangeNotice(session, chat); again != "" {
		t.Fatalf("the change was reported twice: %q", again)
	}
	// Once told, a later restart does not tell the chat again.
	if notice := start().MemoryChangeNotice(session, chat); notice != "" {
		t.Fatalf("a second restart repeated the notice: %q", notice)
	}

	// Compaction, or deleting the chat, drops the kept index.
	after.ForgetMemoryIndex(chat.ID)
	if fresh := memoryBlock(start()); !strings.Contains(fresh, "- deploy: Deploy steps") {
		t.Fatalf("after forgetting, the index is not current: %q", fresh)
	}
}
