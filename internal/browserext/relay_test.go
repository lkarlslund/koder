package browserext

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

// fakeExtension connects to a relay as the extension would and answers its
// requests with handle.
type fakeExtension struct {
	t    *testing.T
	conn *websocket.Conn
}

func dialExtension(t *testing.T, serverURL, token string) (*websocket.Conn, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(serverURL, "http"), nil)
	if err != nil {
		return nil, err
	}
	conn.SetReadLimit(1 << 20)
	if err := wsjson.Write(ctx, conn, map[string]any{"type": "hello", "token": token, "protocol": ProtocolVersion, "version": "1.0.0", "userAgent": "test"}); err != nil {
		return nil, err
	}
	var welcome map[string]any
	if err := wsjson.Read(ctx, conn, &welcome); err != nil {
		return nil, err
	}
	if welcome["type"] != "welcome" {
		t.Fatalf("got %v, want a welcome", welcome)
	}
	return conn, nil
}

type extRequest struct {
	ID     int64           `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
}

func (f *fakeExtension) next(ctx context.Context) extRequest {
	f.t.Helper()
	var request extRequest
	if err := wsjson.Read(ctx, f.conn, &request); err != nil {
		f.t.Fatalf("read a request: %v", err)
	}
	return request
}

func (f *fakeExtension) answer(ctx context.Context, id int64, result any) {
	f.t.Helper()
	if err := wsjson.Write(ctx, f.conn, map[string]any{"id": id, "result": result}); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fakeExtension) emit(ctx context.Context, event string, params any) {
	f.t.Helper()
	if err := wsjson.Write(ctx, f.conn, map[string]any{"event": event, "params": params}); err != nil {
		f.t.Fatal(err)
	}
}

func TestExtensionNeedsThePairingToken(t *testing.T) {
	relay := New(func() string { return "right" })
	server := httptest.NewServer(relay)
	defer server.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = wsjson.Write(ctx, conn, map[string]any{"type": "hello", "token": "wrong", "protocol": ProtocolVersion})
	var reply map[string]any
	err = wsjson.Read(ctx, conn, &reply)
	if websocket.CloseStatus(err) != websocket.StatusPolicyViolation {
		t.Fatalf("a wrong token got %v, %v; want the connection closed", reply, err)
	}
	if info := relay.Info(); info.Connected || !strings.Contains(info.LastError, "wrong pairing token") {
		t.Fatalf("info = %+v", info)
	}
	if _, err := relay.BrowserURL(); err != ErrNotConnected {
		t.Fatalf("BrowserURL without an extension = %v", err)
	}
}

// The relay answers browser-wide DevTools commands with the extension's tab
// API, routes a tab's commands and events through chrome.debugger with the
// session it named, and reports tabs closing.
func TestRelayTranslatesBetweenDevToolsAndTheExtension(t *testing.T) {
	relay := New(func() string { return "token" })
	server := httptest.NewServer(relay)
	defer server.Close()
	conn, err := dialExtension(t, server.URL, "token")
	if err != nil {
		t.Fatal(err)
	}
	ext := &fakeExtension{t: t, conn: conn}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	url, err := relay.BrowserURL()
	if err != nil {
		t.Fatal(err)
	}
	client, _, err := websocket.Dial(ctx, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	client.SetReadLimit(1 << 20)
	send := func(message map[string]any) {
		t.Helper()
		if err := wsjson.Write(ctx, client, message); err != nil {
			t.Fatal(err)
		}
	}
	receive := func() cdpMessage {
		t.Helper()
		var message cdpMessage
		if err := wsjson.Read(ctx, client, &message); err != nil {
			t.Fatalf("read from the relay: %v", err)
		}
		return message
	}

	send(map[string]any{"id": 1, "method": "Target.setDiscoverTargets", "params": map[string]any{"discover": true}})
	if reply := receive(); reply.ID != 1 || reply.Error != nil {
		t.Fatalf("setDiscoverTargets reply = %+v", reply)
	}

	send(map[string]any{"id": 2, "method": "Target.createTarget", "params": map[string]any{"url": "about:blank", "background": true}})
	request := ext.next(ctx)
	if request.Method != "tabs.create" || !strings.Contains(string(request.Params), `"active":false`) {
		t.Fatalf("the extension was asked %s %s", request.Method, request.Params)
	}
	ext.answer(ctx, request.ID, map[string]any{"tabId": 7, "url": "about:blank"})
	created, reply := receive(), receive()
	if created.Method != "Target.targetCreated" || !strings.Contains(string(created.Params), `"targetId":"tab-7"`) {
		t.Fatalf("event = %+v", created)
	}
	if reply.ID != 2 || string(reply.Result) != `{"targetId":"tab-7"}` {
		t.Fatalf("createTarget reply = %+v", reply)
	}

	send(map[string]any{"id": 3, "method": "Target.attachToTarget", "params": map[string]any{"targetId": "tab-7", "flatten": true}})
	request = ext.next(ctx)
	if request.Method != "debugger.attach" || string(request.Params) != `{"tabId":7}` {
		t.Fatalf("the extension was asked %s %s", request.Method, request.Params)
	}
	ext.answer(ctx, request.ID, map[string]any{})
	attached, reply := receive(), receive()
	if attached.Method != "Target.attachedToTarget" || reply.ID != 3 {
		t.Fatalf("attach = %+v then %+v", attached, reply)
	}
	var session struct {
		SessionID string `json:"sessionId"`
	}
	_ = json.Unmarshal(reply.Result, &session)

	// A command to the tab goes to chrome.debugger; its answer and the
	// tab's events come back on the session, in the order Chrome sent them.
	send(map[string]any{"id": 4, "method": "Runtime.evaluate", "params": map[string]any{"expression": "1+1"}, "sessionId": session.SessionID})
	request = ext.next(ctx)
	if request.Method != "debugger.send" || !strings.Contains(string(request.Params), `"method":"Runtime.evaluate"`) || !strings.Contains(string(request.Params), `"tabId":7`) {
		t.Fatalf("the extension was asked %s %s", request.Method, request.Params)
	}
	ext.answer(ctx, request.ID, map[string]any{"result": map[string]any{"type": "number", "value": 2}})
	ext.emit(ctx, "debugger.event", map[string]any{"tabId": 7, "method": "Page.loadEventFired", "params": map[string]any{"timestamp": 1}})
	reply, event := receive(), receive()
	if reply.ID != 4 || reply.SessionID != session.SessionID || !strings.Contains(string(reply.Result), `"value":2`) {
		t.Fatalf("evaluate reply = %+v", reply)
	}
	if event.Method != "Page.loadEventFired" || event.SessionID != session.SessionID {
		t.Fatalf("event = %+v", event)
	}

	// A frame's session, which Chrome names, routes to the same tab.
	ext.emit(ctx, "debugger.event", map[string]any{"tabId": 7, "method": "Target.attachedToTarget", "params": map[string]any{"sessionId": "FRAME-1", "targetInfo": map[string]any{"type": "iframe"}}})
	if event := receive(); event.Method != "Target.attachedToTarget" || event.SessionID != session.SessionID {
		t.Fatalf("frame attach event = %+v", event)
	}
	send(map[string]any{"id": 5, "method": "Runtime.enable", "sessionId": "FRAME-1"})
	request = ext.next(ctx)
	if !strings.Contains(string(request.Params), `"sessionId":"FRAME-1"`) {
		t.Fatalf("frame command went out as %s", request.Params)
	}
	ext.answer(ctx, request.ID, map[string]any{})
	if reply := receive(); reply.ID != 5 || reply.SessionID != "FRAME-1" {
		t.Fatalf("frame reply = %+v", reply)
	}

	// The user closes the tab.
	ext.emit(ctx, "tabs.removed", map[string]any{"tabId": 7})
	detached, destroyed := receive(), receive()
	if detached.Method != "Target.detachedFromTarget" || destroyed.Method != "Target.targetDestroyed" {
		t.Fatalf("closing the tab gave %+v and %+v", detached, destroyed)
	}
	send(map[string]any{"id": 6, "method": "Target.getTargets"})
	if reply := receive(); reply.ID != 6 || string(reply.Result) != `{"targetInfos":[]}` {
		t.Fatalf("getTargets = %+v", reply)
	}

	// The browser's commands that reach past Koder's tabs are refused.
	send(map[string]any{"id": 7, "method": "Target.createBrowserContext"})
	if reply := receive(); reply.Error == nil {
		t.Fatalf("createBrowserContext = %+v, want an error", reply)
	}

	// Without the extension, the client's connection ends.
	_ = conn.Close(websocket.StatusNormalClosure, "")
	var gone cdpMessage
	if err := wsjson.Read(ctx, client, &gone); err == nil {
		t.Fatalf("the client still reads %+v after the extension left", gone)
	}
}

func TestDownloadedExtensionCarriesKodersAddressAndToken(t *testing.T) {
	data, err := Zip("http://koder.test:7979", "secret-token")
	if err != nil {
		t.Fatal(err)
	}
	archive, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]bool{}
	var config map[string]string
	for _, file := range archive.File {
		names[file.Name] = true
		if file.Name == "koder-chrome/config.json" {
			r, _ := file.Open()
			raw, _ := io.ReadAll(r)
			_ = json.Unmarshal(raw, &config)
		}
	}
	for _, want := range []string{"koder-chrome/manifest.json", "koder-chrome/background.js", "koder-chrome/options.html", "koder-chrome/options.js"} {
		if !names[want] {
			t.Errorf("%s missing from %v", want, names)
		}
	}
	if config["koderURL"] != "http://koder.test:7979" || config["token"] != "secret-token" {
		t.Fatalf("config.json = %v", config)
	}
}

func TestPairingTokenIsKept(t *testing.T) {
	dir := t.TempDir()
	first, err := LoadToken(dir)
	if err != nil || len(first) < 32 {
		t.Fatalf("token %q, %v", first, err)
	}
	second, err := LoadToken(dir)
	if err != nil || second != first {
		t.Fatalf("second load %q, %v; want %q", second, err, first)
	}
}
