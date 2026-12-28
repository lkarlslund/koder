package mcp

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"time"

	"github.com/lkarlslund/koder/internal/config"
)

// BeginDiscovery marks the start of Koder's first connection to its MCP
// servers; call the returned function once it has finished, whether the
// servers connected or not. Until then WaitDiscovery holds model requests
// back, so a chat resumed at startup does not send a tool list without the
// MCP tools and then, once they connect, a different one.
func (m *Manager) BeginDiscovery() (done func()) {
	ch := make(chan struct{})
	m.mu.Lock()
	m.discovery = ch
	m.mu.Unlock()
	closed := false
	return func() {
		if !closed {
			closed = true
			close(ch)
		}
	}
}

// WaitDiscovery waits, at most max, for the discovery BeginDiscovery
// started. It reports whether discovery has finished; it returns at once
// when none was started.
func (m *Manager) WaitDiscovery(ctx context.Context, max time.Duration) bool {
	if m == nil {
		return true
	}
	m.mu.RLock()
	ch := m.discovery
	m.mu.RUnlock()
	if ch == nil {
		return true
	}
	select {
	case <-ch:
		return true
	default:
	}
	timer := time.NewTimer(max)
	defer timer.Stop()
	select {
	case <-ch:
		return true
	case <-timer.C:
		return false
	case <-ctx.Done():
		return false
	}
}

// Discovered reports whether the first connection to the MCP servers has
// finished, or none was started.
func (m *Manager) Discovered() bool {
	if m == nil {
		return true
	}
	m.mu.RLock()
	ch := m.discovery
	m.mu.RUnlock()
	if ch == nil {
		return true
	}
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

// ConfigFingerprint identifies the loaded MCP server configuration, so a
// tool list kept for a chat can tell a configuration change, which should
// reach the chat, from servers reconnecting, which should not.
func (m *Manager) ConfigFingerprint() string {
	if m == nil {
		return ""
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.fingerprint
}

func configFingerprint(cfgs map[string]config.MCPServer) string {
	data, err := json.Marshal(cfgs)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:8])
}
