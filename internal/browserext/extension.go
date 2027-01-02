// Package browserext connects Koder to the user's Chrome through Koder's
// Chrome extension, so Koder can drive its own tabs there without Chrome's
// "Allow remote debugging?" prompt.
//
// The extension dials Koder and passes DevTools Protocol traffic for the tabs
// Koder opens through chrome.debugger. An extension cannot reach the
// browser-wide DevTools target, so the Relay stands in for it: it serves a
// DevTools WebSocket on the loopback interface, answers the browser-wide
// commands (opening, listing, closing and switching tabs) with the
// extension's tab API, and forwards everything sent to a tab.
package browserext

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

//go:embed chrome
var extensionFiles embed.FS

// ProtocolVersion is the version of the messages between Koder and the
// extension. The extension sends its own in its hello.
const ProtocolVersion = 1

// ErrNotConnected reports that no extension is connected.
var ErrNotConnected = errors.New("Koder's Chrome extension is not connected")

const (
	helloTimeout = 10 * time.Second
	// extReadLimit bounds one message from the extension. Screenshots and
	// response bodies arrive as base64 in one message.
	extReadLimit = 256 << 20
)

// Info describes the connected extension.
type Info struct {
	Connected bool   `json:"connected"`
	Version   string `json:"version,omitempty"`
	// Build is the build of the extension's files; see Build.
	Build string `json:"build,omitempty"`
	// Managed reports a copy Koder keeps up to date itself.
	Managed bool `json:"managed,omitempty"`
	// Outdated reports a copy older than this Koder's that Koder could not
	// update: a downloaded one, or Koder's own that did not reload.
	Outdated    bool      `json:"outdated,omitempty"`
	UserAgent   string    `json:"user_agent,omitempty"`
	ConnectedAt time.Time `json:"connected_at,omitzero"`
	// LastError says why the last extension that tried could not connect.
	LastError string `json:"last_error,omitempty"`
}

// extension is one connected extension.
type extension struct {
	conn    *websocket.Conn
	writeMu sync.Mutex
	mu      sync.Mutex
	next    int64
	pending map[int64]func(extReply)
	info    Info
	done    chan struct{}
	closed  bool
}

type extReply struct {
	result json.RawMessage
	err    error
}

// extMessage is any message from the extension.
type extMessage struct {
	Type   string          `json:"type,omitempty"`
	ID     *int64          `json:"id,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  string          `json:"error,omitempty"`
	Event  string          `json:"event,omitempty"`
	Params json.RawMessage `json:"params,omitempty"`
}

type hello struct {
	Type      string `json:"type"`
	Token     string `json:"token"`
	Protocol  int    `json:"protocol"`
	Version   string `json:"version"`
	Build     string `json:"build"`
	Managed   bool   `json:"managed"`
	UserAgent string `json:"userAgent"`
}

// send sends a request, and calls onReply with the answer from the loop
// that reads the extension's messages, or with an error if the extension
// goes away first. Requests go out in the order send is called, which keeps
// a tab's commands in the order Koder sent them, and answers are handled in
// the order they arrive among the tab's events, as Chrome sent them.
func (e *extension) send(method string, params any, onReply func(extReply)) {
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		onReply(extReply{err: ErrNotConnected})
		return
	}
	e.next++
	id := e.next
	e.pending[id] = onReply
	e.mu.Unlock()

	message := map[string]any{"id": id, "method": method, "params": params}
	e.writeMu.Lock()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	err := wsjson.Write(ctx, e.conn, message)
	cancel()
	e.writeMu.Unlock()
	if err != nil {
		e.mu.Lock()
		_, waiting := e.pending[id]
		delete(e.pending, id)
		e.mu.Unlock()
		if waiting {
			onReply(extReply{err: fmt.Errorf("send %s to the extension: %w", method, err)})
		}
	}
}

// call sends a request and waits for its answer.
func (e *extension) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	reply := make(chan extReply, 1)
	e.send(method, params, func(r extReply) { reply <- r })
	select {
	case r := <-reply:
		return r.result, r.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (e *extension) answer(id int64, result json.RawMessage, errText string) {
	e.mu.Lock()
	onReply := e.pending[id]
	delete(e.pending, id)
	e.mu.Unlock()
	if onReply == nil {
		return
	}
	if errText != "" {
		onReply(extReply{err: errors.New(errText)})
		return
	}
	onReply(extReply{result: result})
}

func (e *extension) close(reason string) {
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return
	}
	e.closed = true
	close(e.done)
	pending := e.pending
	e.pending = map[int64]func(extReply){}
	e.mu.Unlock()
	for _, onReply := range pending {
		onReply(extReply{err: ErrNotConnected})
	}
	_ = e.conn.Close(websocket.StatusNormalClosure, reason)
}

// LoadToken returns the pairing token kept in stateDir, creating it the
// first time. The extension must present it to connect.
func LoadToken(stateDir string) (string, error) {
	path := filepath.Join(stateDir, "browser-extension-token")
	if data, err := os.ReadFile(path); err == nil {
		if token := strings.TrimSpace(string(data)); token != "" {
			return token, nil
		}
	} else if !os.IsNotExist(err) {
		return "", err
	}
	raw := make([]byte, 24)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	token := hex.EncodeToString(raw)
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return "", err
	}
	if err := os.WriteFile(path, []byte(token+"\n"), 0o600); err != nil {
		return "", err
	}
	return token, nil
}

// ServeHTTP accepts the extension's WebSocket.
func (r *Relay) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	// The extension's origin is chrome-extension://<id>; the pairing token,
	// not the origin, decides who may connect.
	conn, err := websocket.Accept(w, req, &websocket.AcceptOptions{InsecureSkipVerify: true})
	if err != nil {
		return
	}
	conn.SetReadLimit(extReadLimit)
	helloCtx, cancel := context.WithTimeout(req.Context(), helloTimeout)
	var greeting hello
	err = wsjson.Read(helloCtx, conn, &greeting)
	cancel()
	if err != nil || greeting.Type != "hello" {
		_ = conn.Close(websocket.StatusPolicyViolation, "expected a hello")
		return
	}
	token := r.token()
	if token == "" || subtle.ConstantTimeCompare([]byte(greeting.Token), []byte(token)) != 1 {
		r.setLastError("an extension tried to connect with a wrong pairing token")
		_ = conn.Close(websocket.StatusPolicyViolation, "The pairing token is wrong. Copy it from Koder's browser settings.")
		return
	}
	// Koder's own copy of the extension is rewritten when Koder is
	// upgraded; an older one connecting has not reloaded its files yet.
	// It asks once per build, so a copy loaded from elsewhere does not
	// reload over and over.
	update := greeting.Managed && greeting.Build != r.build
	if update {
		if err := wsjson.Write(req.Context(), conn, map[string]any{"type": "update", "build": r.build}); err != nil {
			_ = conn.Close(websocket.StatusInternalError, "")
			return
		}
		slog.Info("asked Chrome extension to reload its updated files", "from", greeting.Build, "to", r.build)
	}
	if greeting.Protocol != ProtocolVersion {
		r.setLastError(fmt.Sprintf("the extension speaks protocol %d, Koder %d; download the extension again from Koder", greeting.Protocol, ProtocolVersion))
		_ = conn.Close(websocket.StatusPolicyViolation, "This copy of the extension does not match Koder. Download it again from Koder's browser settings.")
		return
	}
	ext := &extension{
		conn:    conn,
		pending: map[int64]func(extReply){},
		done:    make(chan struct{}),
		info: Info{
			Connected: true, Version: greeting.Version, Build: greeting.Build, Managed: greeting.Managed,
			Outdated: greeting.Build != r.build, UserAgent: greeting.UserAgent, ConnectedAt: time.Now().UTC(),
		},
	}
	if err := wsjson.Write(req.Context(), conn, map[string]any{"type": "welcome", "protocol": ProtocolVersion}); err != nil {
		_ = conn.Close(websocket.StatusInternalError, "")
		return
	}
	r.attachExtension(ext)
	slog.Info("Chrome extension connected", "version", greeting.Version, "build", greeting.Build, "managed", greeting.Managed, "user_agent", greeting.UserAgent)
	r.readExtension(req.Context(), ext)
	r.detachExtension(ext)
	slog.Info("Chrome extension disconnected")
}

func (r *Relay) readExtension(ctx context.Context, ext *extension) {
	defer ext.close("")
	for {
		var message extMessage
		if err := wsjson.Read(ctx, ext.conn, &message); err != nil {
			return
		}
		r.traced("ext>", message)
		switch {
		case message.ID != nil:
			ext.answer(*message.ID, message.Result, message.Error)
		case message.Event != "":
			r.extensionEvent(ext, message.Event, message.Params)
		}
	}
}
