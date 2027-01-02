package browserext

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

// Relay joins the connected extension and the DevTools client, chromedp in
// Koder's browser manager, that drives it.
type Relay struct {
	token func() string
	// seenPath is a file that exists once an extension has connected, so a
	// restarted Koder knows to wait for it to come back.
	seenPath string
	// installDir is the folder of Koder's own copy of the extension.
	installDir string
	// build is the extension build this Koder carries; see Build.
	build string
	// trace, when set, sees every message between the relay and its two
	// sides; tests use it.
	trace func(direction string, message any)

	mu        sync.Mutex
	ext       *extension
	lastError string
	changed   func()

	serveOnce sync.Once
	serveErr  error
	addr      string
	secret    string

	client *client
	// tabs are Koder's tabs in the user's Chrome, by extension tab ID.
	tabs map[int]*tab
	// sessions are DevTools sessions by ID: one per attached tab, which the
	// relay names, and the tab's child sessions, which Chrome names.
	sessions    map[string]*session
	discover    bool
	nextSession int
}

type tab struct {
	id      int
	opener  int
	url     string
	title   string
	session string
}

type session struct {
	tabID int
	// child is Chrome's session ID for a frame or worker in the tab; empty
	// for the tab itself.
	child string
}

// client is one DevTools client connection.
type client struct {
	conn    *websocket.Conn
	writeMu sync.Mutex
	done    chan struct{}
}

type cdpMessage struct {
	ID        int64           `json:"id,omitempty"`
	Method    string          `json:"method,omitempty"`
	Params    json.RawMessage `json:"params,omitempty"`
	SessionID string          `json:"sessionId,omitempty"`
	Result    json.RawMessage `json:"result,omitempty"`
	Error     *cdpError       `json:"error,omitempty"`
}

type cdpError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// New returns a relay that accepts an extension presenting token().
func New(token func() string) *Relay {
	return &Relay{token: token, build: Build(), tabs: map[int]*tab{}, sessions: map[string]*session{}}
}

// Open returns a relay that keeps its pairing token, and whether an
// extension has connected before, in stateDir.
func Open(stateDir string) (*Relay, error) {
	token, err := LoadToken(stateDir)
	if err != nil {
		return nil, fmt.Errorf("load the browser extension's pairing token: %w", err)
	}
	r := New(func() string { return token })
	r.seenPath = filepath.Join(stateDir, "browser-extension-seen")
	r.installDir = filepath.Join(stateDir, "chrome-extension")
	return r, nil
}

// InstallDir returns the folder of Koder's own copy of the extension, for
// Chrome on the same computer to load unpacked, or "" if there is none.
func (r *Relay) InstallDir() string {
	return r.installDir
}

// Install writes Koder's own copy of the extension into InstallDir, set to
// connect to koderURL. Koder calls it when it starts, so a copy Chrome
// loaded from there picks up a new Koder's extension when it reloads.
func (r *Relay) Install(koderURL string) error {
	if r.installDir == "" {
		return errors.New("Koder keeps no copy of the extension")
	}
	return WriteDir(r.installDir, koderURL, r.token(), true)
}

// Token returns the pairing token the extension must present.
func (r *Relay) Token() string {
	return r.token()
}

// Seen reports whether an extension has ever connected to this Koder.
func (r *Relay) Seen() bool {
	if r.seenPath == "" {
		return false
	}
	_, err := os.Stat(r.seenPath)
	return err == nil
}

// WaitConnected waits, at most max, for an extension to be connected.
func (r *Relay) WaitConnected(ctx context.Context, max time.Duration) bool {
	deadline := time.Now().Add(max)
	for {
		if r.Info().Connected {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// OnChange sets a function called when an extension connects or goes away.
func (r *Relay) OnChange(fn func()) {
	r.mu.Lock()
	r.changed = fn
	r.mu.Unlock()
}

// Info describes the connected extension, if any.
func (r *Relay) Info() Info {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.ext == nil {
		return Info{LastError: r.lastError}
	}
	return r.ext.info
}

func (r *Relay) setLastError(text string) {
	r.mu.Lock()
	r.lastError = text
	r.mu.Unlock()
}

func (r *Relay) notify() {
	r.mu.Lock()
	fn := r.changed
	r.mu.Unlock()
	if fn != nil {
		fn()
	}
}

func (r *Relay) attachExtension(ext *extension) {
	r.mu.Lock()
	old := r.ext
	r.ext = ext
	r.lastError = ""
	oldClient := r.client
	r.client = nil
	r.resetLocked()
	r.mu.Unlock()
	if old != nil {
		old.close("Another copy of Koder's extension connected.")
	}
	if r.seenPath != "" && !r.Seen() {
		if err := os.WriteFile(r.seenPath, []byte(ext.info.ConnectedAt.Format(time.RFC3339)+"\n"), 0o600); err != nil {
			slog.Warn("remember that the browser extension connected", "error", err)
		}
	}
	if oldClient != nil {
		oldClient.close()
	}
	r.notify()
}

func (r *Relay) detachExtension(ext *extension) {
	r.mu.Lock()
	if r.ext != ext {
		r.mu.Unlock()
		return
	}
	r.ext = nil
	oldClient := r.client
	r.client = nil
	r.resetLocked()
	r.mu.Unlock()
	// Without the extension the browser is gone, as if Chrome had closed.
	if oldClient != nil {
		oldClient.close()
	}
	r.notify()
}

// Close ends the connections to the extension and to the DevTools client.
// The extension keeps trying to reconnect, as it does when Koder restarts.
func (r *Relay) Close() {
	r.mu.Lock()
	ext, c := r.ext, r.client
	r.mu.Unlock()
	if c != nil {
		c.close()
	}
	if ext != nil {
		ext.close("Koder is shutting down.")
	}
}

func (r *Relay) resetLocked() {
	r.tabs = map[int]*tab{}
	r.sessions = map[string]*session{}
	r.discover = false
}

// BrowserURL returns the DevTools WebSocket address for the extension's
// browser, for chromedp to connect to.
func (r *Relay) BrowserURL() (string, error) {
	r.mu.Lock()
	connected := r.ext != nil
	r.mu.Unlock()
	if !connected {
		return "", ErrNotConnected
	}
	r.serveOnce.Do(r.serve)
	if r.serveErr != nil {
		return "", r.serveErr
	}
	return "ws://" + r.addr + "/devtools/browser/" + r.secret, nil
}

// serve listens on the loopback interface for the DevTools client. The path
// carries a random secret, so only Koder, which asks BrowserURL, finds it.
func (r *Relay) serve() {
	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		r.serveErr = err
		return
	}
	r.secret = hex.EncodeToString(raw)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		r.serveErr = fmt.Errorf("listen for the extension's DevTools client: %w", err)
		return
	}
	r.addr = listener.Addr().String()
	mux := http.NewServeMux()
	mux.HandleFunc("/devtools/browser/"+r.secret, r.serveClient)
	server := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = server.Serve(listener) }()
}

func (r *Relay) traced(direction string, message any) {
	if r.trace != nil {
		r.trace(direction, message)
	}
}

func (c *client) write(message any) {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_ = wsjson.Write(ctx, c.conn, message)
}

func (c *client) close() {
	_ = c.conn.Close(websocket.StatusGoingAway, "the extension disconnected")
}

func (r *Relay) serveClient(w http.ResponseWriter, req *http.Request) {
	conn, err := websocket.Accept(w, req, nil)
	if err != nil {
		return
	}
	conn.SetReadLimit(64 << 20)
	c := &client{conn: conn, done: make(chan struct{})}
	r.mu.Lock()
	if r.ext == nil {
		r.mu.Unlock()
		_ = conn.Close(websocket.StatusTryAgainLater, ErrNotConnected.Error())
		return
	}
	old := r.client
	r.client = c
	r.mu.Unlock()
	if old != nil {
		old.close()
	}
	defer r.clientGone(c)
	for {
		var message cdpMessage
		if err := wsjson.Read(req.Context(), conn, &message); err != nil {
			return
		}
		r.traced("client>", message)
		r.command(c, message)
	}
}

// clientGone stops debugging Koder's tabs when Koder disconnects. The tabs
// stay open; Koder closes those it is done with before it disconnects.
func (r *Relay) clientGone(c *client) {
	close(c.done)
	r.mu.Lock()
	if r.client != c {
		r.mu.Unlock()
		return
	}
	r.client = nil
	ext := r.ext
	r.resetLocked()
	r.mu.Unlock()
	if ext != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := ext.call(ctx, "tabs.release", nil); err != nil {
			slog.Warn("release Koder's tabs in the extension", "error", err)
		}
	}
}

func (r *Relay) reply(c *client, message cdpMessage, result any, err error) {
	out := cdpMessage{ID: message.ID, SessionID: message.SessionID}
	if err != nil {
		out.Error = &cdpError{Code: -32000, Message: err.Error()}
		r.traced("<client", out)
		c.write(out)
		return
	}
	raw, marshalErr := json.Marshal(result)
	if marshalErr != nil {
		out.Error = &cdpError{Code: -32603, Message: marshalErr.Error()}
		c.write(out)
		return
	}
	if len(raw) == 0 || string(raw) == "null" {
		raw = json.RawMessage("{}")
	}
	out.Result = raw
	r.traced("<client", out)
	c.write(out)
}

// event sends a DevTools event to the client, if one is connected.
func (r *Relay) event(sessionID, method string, params any) {
	r.mu.Lock()
	c := r.client
	r.mu.Unlock()
	if c == nil {
		return
	}
	raw, err := json.Marshal(params)
	if err != nil {
		return
	}
	c.write(cdpMessage{Method: method, Params: raw, SessionID: sessionID})
}

func (r *Relay) command(c *client, message cdpMessage) {
	r.mu.Lock()
	ext := r.ext
	r.mu.Unlock()
	if ext == nil {
		r.reply(c, message, nil, ErrNotConnected)
		return
	}
	if message.SessionID == "" {
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()
			result, err := r.browserCommand(ctx, ext, message.Method, message.Params)
			r.reply(c, message, result, err)
		}()
		return
	}
	r.mu.Lock()
	s := r.sessions[message.SessionID]
	r.mu.Unlock()
	if s == nil {
		r.reply(c, message, nil, fmt.Errorf("session with given id not found: %s", message.SessionID))
		return
	}
	switch message.Method {
	case "Target.setDiscoverTargets":
		// Koder's tabs are reported on the browser session; an extension
		// cannot discover targets from a tab.
		r.reply(c, message, struct{}{}, nil)
		return
	}
	params := map[string]any{"tabId": s.tabID, "method": message.Method, "params": message.Params}
	if s.child != "" {
		params["sessionId"] = s.child
	}
	ext.send("debugger.send", params, func(answer extReply) {
		if answer.err != nil {
			r.reply(c, message, nil, answer.err)
			return
		}
		r.reply(c, message, answer.result, nil)
	})
}

type targetInfo struct {
	TargetID         string `json:"targetId"`
	Type             string `json:"type"`
	Title            string `json:"title"`
	URL              string `json:"url"`
	Attached         bool   `json:"attached"`
	OpenerID         string `json:"openerId,omitempty"`
	CanAccessOpener  bool   `json:"canAccessOpener"`
	BrowserContextID string `json:"browserContextId"`
}

func targetID(tabID int) string { return "tab-" + strconv.Itoa(tabID) }

func parseTargetID(id string) (int, error) {
	n, err := strconv.Atoi(strings.TrimPrefix(id, "tab-"))
	if err != nil || !strings.HasPrefix(id, "tab-") {
		return 0, fmt.Errorf("no target with given id found: %s", id)
	}
	return n, nil
}

func (t *tab) info() targetInfo {
	info := targetInfo{TargetID: targetID(t.id), Type: "page", Title: t.title, URL: t.url, Attached: t.session != "", BrowserContextID: "default"}
	if t.opener != 0 {
		info.OpenerID = targetID(t.opener)
	}
	return info
}

type extTab struct {
	TabID       int    `json:"tabId"`
	OpenerTabID int    `json:"openerTabId"`
	URL         string `json:"url"`
	Title       string `json:"title"`
}

// browserCommand answers a command sent to the browser itself.
func (r *Relay) browserCommand(ctx context.Context, ext *extension, method string, raw json.RawMessage) (any, error) {
	switch method {
	case "Browser.getVersion":
		result, err := ext.call(ctx, "browser.version", nil)
		if err != nil {
			return nil, err
		}
		var version struct {
			UserAgent string `json:"userAgent"`
			Version   string `json:"version"`
		}
		_ = json.Unmarshal(result, &version)
		product := "Chrome"
		if version.Version != "" {
			product += "/" + version.Version
		}
		return map[string]string{"protocolVersion": "1.3", "product": product + " (Koder extension)", "revision": "", "userAgent": version.UserAgent, "jsVersion": ""}, nil
	case "Browser.close":
		// Koder never closes the user's browser.
		return struct{}{}, nil
	case "Browser.setDownloadBehavior", "Target.setAutoAttach":
		return struct{}{}, nil
	case "Target.setDiscoverTargets":
		var params struct {
			Discover bool `json:"discover"`
		}
		_ = json.Unmarshal(raw, &params)
		r.mu.Lock()
		r.discover = params.Discover
		var infos []targetInfo
		if params.Discover {
			for _, t := range r.tabs {
				infos = append(infos, t.info())
			}
		}
		r.mu.Unlock()
		for _, info := range infos {
			r.event("", "Target.targetCreated", map[string]any{"targetInfo": info})
		}
		return struct{}{}, nil
	case "Target.getTargets":
		r.mu.Lock()
		infos := make([]targetInfo, 0, len(r.tabs))
		for _, t := range r.tabs {
			infos = append(infos, t.info())
		}
		r.mu.Unlock()
		return map[string]any{"targetInfos": infos}, nil
	case "Target.getTargetInfo":
		var params struct {
			TargetID string `json:"targetId"`
		}
		_ = json.Unmarshal(raw, &params)
		t, err := r.tab(params.TargetID)
		if err != nil {
			return nil, err
		}
		return map[string]any{"targetInfo": t}, nil
	case "Target.createTarget":
		var params struct {
			URL        string `json:"url"`
			Background bool   `json:"background"`
		}
		_ = json.Unmarshal(raw, &params)
		result, err := ext.call(ctx, "tabs.create", map[string]any{"url": params.URL, "active": !params.Background})
		if err != nil {
			return nil, err
		}
		var created extTab
		if err := json.Unmarshal(result, &created); err != nil || created.TabID == 0 {
			return nil, fmt.Errorf("the extension did not open a tab: %s", result)
		}
		info := r.addTab(created)
		return map[string]string{"targetId": info.TargetID}, nil
	case "Target.closeTarget":
		var params struct {
			TargetID string `json:"targetId"`
		}
		_ = json.Unmarshal(raw, &params)
		tabID, err := parseTargetID(params.TargetID)
		if err != nil {
			return nil, err
		}
		if _, err := ext.call(ctx, "tabs.remove", map[string]int{"tabId": tabID}); err != nil {
			return nil, err
		}
		r.removeTab(tabID)
		return map[string]bool{"success": true}, nil
	case "Target.activateTarget":
		var params struct {
			TargetID string `json:"targetId"`
		}
		_ = json.Unmarshal(raw, &params)
		tabID, err := parseTargetID(params.TargetID)
		if err != nil {
			return nil, err
		}
		_, err = ext.call(ctx, "tabs.activate", map[string]int{"tabId": tabID})
		return struct{}{}, err
	case "Target.attachToTarget":
		var params struct {
			TargetID string `json:"targetId"`
			Flatten  bool   `json:"flatten"`
		}
		_ = json.Unmarshal(raw, &params)
		if !params.Flatten {
			return nil, errors.New("Koder's extension supports only flat sessions")
		}
		return r.attach(ctx, ext, params.TargetID)
	case "Target.detachFromTarget":
		var params struct {
			SessionID string `json:"sessionId"`
		}
		_ = json.Unmarshal(raw, &params)
		r.mu.Lock()
		s := r.sessions[params.SessionID]
		r.mu.Unlock()
		if s == nil || s.child != "" {
			return nil, fmt.Errorf("no session with given id found: %s", params.SessionID)
		}
		if _, err := ext.call(ctx, "debugger.detach", map[string]int{"tabId": s.tabID}); err != nil {
			return nil, err
		}
		r.detached(s.tabID)
		return struct{}{}, nil
	default:
		return nil, fmt.Errorf("%s is not available through Koder's Chrome extension", method)
	}
}

func (r *Relay) tab(id string) (targetInfo, error) {
	tabID, err := parseTargetID(id)
	if err != nil {
		return targetInfo{}, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	t := r.tabs[tabID]
	if t == nil {
		return targetInfo{}, fmt.Errorf("no target with given id found: %s", id)
	}
	return t.info(), nil
}

func (r *Relay) addTab(created extTab) targetInfo {
	r.mu.Lock()
	t := r.tabs[created.TabID]
	isNew := t == nil
	if isNew {
		t = &tab{id: created.TabID}
		r.tabs[created.TabID] = t
	}
	t.opener, t.url, t.title = created.OpenerTabID, created.URL, created.Title
	info := t.info()
	discover := r.discover
	r.mu.Unlock()
	if discover {
		if isNew {
			r.event("", "Target.targetCreated", map[string]any{"targetInfo": info})
		} else {
			r.event("", "Target.targetInfoChanged", map[string]any{"targetInfo": info})
		}
	}
	return info
}

func (r *Relay) removeTab(tabID int) {
	r.mu.Lock()
	t := r.tabs[tabID]
	if t == nil {
		r.mu.Unlock()
		return
	}
	delete(r.tabs, tabID)
	sessionID := t.session
	r.dropSessionsLocked(tabID)
	discover := r.discover
	r.mu.Unlock()
	if sessionID != "" {
		r.event("", "Target.detachedFromTarget", map[string]string{"sessionId": sessionID, "targetId": targetID(tabID)})
	}
	if discover {
		r.event("", "Target.targetDestroyed", map[string]string{"targetId": targetID(tabID)})
	}
}

func (r *Relay) dropSessionsLocked(tabID int) {
	for id, s := range r.sessions {
		if s.tabID == tabID {
			delete(r.sessions, id)
		}
	}
}

func (r *Relay) attach(ctx context.Context, ext *extension, id string) (any, error) {
	tabID, err := parseTargetID(id)
	if err != nil {
		return nil, err
	}
	r.mu.Lock()
	t := r.tabs[tabID]
	if t == nil {
		r.mu.Unlock()
		return nil, fmt.Errorf("no target with given id found: %s", id)
	}
	if t.session != "" {
		// chrome.debugger attaches once per tab; a second client session
		// shares the first.
		sessionID := t.session
		r.mu.Unlock()
		return map[string]string{"sessionId": sessionID}, nil
	}
	r.mu.Unlock()
	if _, err := ext.call(ctx, "debugger.attach", map[string]int{"tabId": tabID}); err != nil {
		return nil, fmt.Errorf("attach to the tab: %w", err)
	}
	r.mu.Lock()
	t = r.tabs[tabID]
	if t == nil {
		r.mu.Unlock()
		return nil, fmt.Errorf("the tab closed while Koder attached to it")
	}
	r.nextSession++
	sessionID := fmt.Sprintf("KODER-%d", r.nextSession)
	t.session = sessionID
	r.sessions[sessionID] = &session{tabID: tabID}
	info := t.info()
	r.mu.Unlock()
	r.event("", "Target.attachedToTarget", map[string]any{"sessionId": sessionID, "targetInfo": info, "waitingForDebugger": false})
	return map[string]string{"sessionId": sessionID}, nil
}

// detached forgets a tab's sessions after Chrome or Koder ended them.
func (r *Relay) detached(tabID int) {
	r.mu.Lock()
	t := r.tabs[tabID]
	sessionID := ""
	if t != nil {
		sessionID = t.session
		t.session = ""
	}
	r.dropSessionsLocked(tabID)
	r.mu.Unlock()
	if sessionID != "" {
		r.event("", "Target.detachedFromTarget", map[string]string{"sessionId": sessionID, "targetId": targetID(tabID)})
	}
}

// extensionEvent turns what the extension reports into DevTools events.
func (r *Relay) extensionEvent(ext *extension, name string, raw json.RawMessage) {
	switch name {
	case "debugger.event":
		var event struct {
			TabID     int             `json:"tabId"`
			SessionID string          `json:"sessionId"`
			Method    string          `json:"method"`
			Params    json.RawMessage `json:"params"`
		}
		if err := json.Unmarshal(raw, &event); err != nil {
			return
		}
		r.mu.Lock()
		t := r.tabs[event.TabID]
		if t == nil || t.session == "" {
			r.mu.Unlock()
			return
		}
		// Chrome names the sessions of a tab's frames and workers; they
		// are used as they are. Events of the tab itself carry the
		// session the relay named.
		sessionID := t.session
		if event.SessionID != "" {
			sessionID = event.SessionID
		}
		switch event.Method {
		case "Target.attachedToTarget":
			var child struct {
				SessionID string `json:"sessionId"`
			}
			if json.Unmarshal(event.Params, &child) == nil && child.SessionID != "" {
				r.sessions[child.SessionID] = &session{tabID: event.TabID, child: child.SessionID}
			}
		case "Target.detachedFromTarget":
			var child struct {
				SessionID string `json:"sessionId"`
			}
			if json.Unmarshal(event.Params, &child) == nil {
				delete(r.sessions, child.SessionID)
			}
		}
		c := r.client
		r.mu.Unlock()
		if c != nil {
			c.write(cdpMessage{Method: event.Method, Params: event.Params, SessionID: sessionID})
		}
	case "debugger.detached":
		var event struct {
			TabID  int    `json:"tabId"`
			Reason string `json:"reason"`
		}
		if json.Unmarshal(raw, &event) == nil {
			r.detached(event.TabID)
		}
	case "tabs.created", "tabs.updated":
		var t extTab
		if json.Unmarshal(raw, &t) != nil || t.TabID == 0 {
			return
		}
		r.mu.Lock()
		_, known := r.tabs[t.TabID]
		r.mu.Unlock()
		// The extension reports popups of Koder's tabs as created, and
		// changes only to tabs it knows are Koder's.
		if name == "tabs.created" || known {
			r.addTab(t)
		}
	case "tabs.removed":
		var t extTab
		if json.Unmarshal(raw, &t) == nil {
			r.removeTab(t.TabID)
		}
	}
}
