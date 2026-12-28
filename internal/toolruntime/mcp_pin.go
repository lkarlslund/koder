package toolruntime

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"

	"github.com/lkarlslund/koder/internal/id"
	"github.com/lkarlslund/koder/internal/provider"
)

// pinnedMCPTools is the MCP part of the tool list a chat was given. The tool
// list sits ahead of the conversation in the prompt, so when it changes the
// provider processes the whole conversation again. MCP servers come and go
// on their own (a restart, a reconnect, a settings save reloads them), so a
// chat keeps the MCP tools it started with until its next compaction.
type pinnedMCPTools struct {
	// key names what the MCP tools were built against: the local tools
	// and the MCP configuration. When either changes, the person changed
	// something, and the chat gets the current tools.
	key  string
	defs []provider.ToolDefinition
}

func mcpPinKey(local []provider.ToolDefinition, mcpConfig string) string {
	data, err := json.Marshal(local)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(append(data, mcpConfig...))
	return hex.EncodeToString(sum[:12])
}

// pinnedMCP returns the MCP tools kept for a chat, if they were built
// against key.
func (r *Runtime) pinnedMCP(chatID id.ID, key string) ([]provider.ToolDefinition, bool) {
	if chatID == "" || key == "" {
		return nil, false
	}
	r.mcpPinsMu.Lock()
	defer r.mcpPinsMu.Unlock()
	pinned, ok := r.mcpPins[chatID]
	if !ok || pinned.key != key {
		return nil, false
	}
	return slices.Clone(pinned.defs), true
}

func (r *Runtime) pinMCP(chatID id.ID, key string, defs []provider.ToolDefinition) {
	if chatID == "" || key == "" {
		return
	}
	r.mcpPinsMu.Lock()
	defer r.mcpPinsMu.Unlock()
	if r.mcpPins == nil {
		r.mcpPins = map[id.ID]pinnedMCPTools{}
	}
	r.mcpPins[chatID] = pinnedMCPTools{key: key, defs: slices.Clone(defs)}
}

// ForgetToolDefinitions drops the MCP tools kept for a chat, so its next
// request carries the current ones. Compaction calls it: the request after
// a compaction starts a new prompt anyway.
func (r *Runtime) ForgetToolDefinitions(chatID id.ID) {
	if r == nil {
		return
	}
	r.mcpPinsMu.Lock()
	defer r.mcpPinsMu.Unlock()
	delete(r.mcpPins, chatID)
}
