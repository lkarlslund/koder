package webui

import (
	"bytes"
	"context"
	"crypto/sha256"
	"embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf16"

	"github.com/coder/websocket"
	qrcode "github.com/skip2/go-qrcode"

	"github.com/lkarlslund/koder/internal/accesssettings"
	"github.com/lkarlslund/koder/internal/agent"
	"github.com/lkarlslund/koder/internal/app"
	"github.com/lkarlslund/koder/internal/attachment"
	"github.com/lkarlslund/koder/internal/browserext"
	"github.com/lkarlslund/koder/internal/chat"
	"github.com/lkarlslund/koder/internal/debugsrv"
	"github.com/lkarlslund/koder/internal/deviceauth"
	"github.com/lkarlslund/koder/internal/domain"
	"github.com/lkarlslund/koder/internal/id"
	"github.com/lkarlslund/koder/internal/memory"
	"github.com/lkarlslund/koder/internal/tools"
	"github.com/lkarlslund/koder/internal/tools/chattool"
	"github.com/lkarlslund/koder/internal/voice"
	"github.com/lkarlslund/koder/internal/voiceapi"
)

const defaultOpenDelay = 5 * time.Second
const assetHashPlaceholder = "__KODER_ASSET_HASH__"
const indexAssetPath = "assets/index.html"
const defaultTimelinePageSize = 30

//go:embed assets
var webAssets embed.FS

var (
	indexHTML        = mustReadAsset(indexAssetPath)
	currentAssetHash = computeAssetHash(webAssets)
)

// Options configures the web UI server.
type Options struct {
	Bind                  string
	NoOpenBrowser         bool
	OpenDelay             time.Duration
	OpenBrowser           func(string) error
	Debug                 *debugsrv.Recorder
	RequestProcessRestart func() error
	VoiceToken            string
}

// Server serves the browser UI and bridges websocket RPC to the controller.
type Server struct {
	controller        *app.Controller
	options           Options
	server            *http.Server
	listener          net.Listener
	connected         chan struct{}
	once              sync.Once
	debug             *debugsrv.Recorder
	clientSelectionMu sync.Mutex
	clientSelections  map[string]clientSelection
	devices           *deviceauth.Registry
	voice             *voiceapi.Handler
}

type clientSelection struct {
	SessionID id.ID
	ChatID    id.ID
}

type timelinePageResponse struct {
	ChatID    id.ID                 `json:"chat_id"`
	Items     []domain.TimelineItem `json:"items"`
	HasMore   bool                  `json:"has_more"`
	HasNewer  bool                  `json:"has_newer"`
	Before    id.ID                 `json:"before"`
	After     id.ID                 `json:"after"`
	LoadedAll bool                  `json:"loaded_all"`
	Total     int                   `json:"total"`
}

// Start starts the web UI server.
func Start(ctx context.Context, controller *app.Controller, options Options) (*Server, error) {
	if controller == nil {
		return nil, fmt.Errorf("controller is nil")
	}
	bind := strings.TrimSpace(options.Bind)
	if bind == "" {
		bind = "127.0.0.1:0"
	}
	listener, err := net.Listen("tcp", bind)
	if err != nil {
		return nil, fmt.Errorf("listen web ui: %w", err)
	}
	devices, err := deviceauth.Open(controller.StateDir())
	if err != nil {
		_ = listener.Close()
		return nil, fmt.Errorf("open voice device registry: %w", err)
	}
	if _, _, err := devices.ImportLegacy(options.VoiceToken); err != nil {
		_ = listener.Close()
		return nil, fmt.Errorf("migrate voice token: %w", err)
	}
	s := &Server{
		controller:       controller,
		options:          options,
		listener:         listener,
		connected:        make(chan struct{}),
		debug:            options.Debug,
		clientSelections: map[string]clientSelection{},
		devices:          devices,
	}
	s.debug.SetChatSource(controller.DebugChats)
	mux := http.NewServeMux()
	mux.HandleFunc("/", s.handleIndex)
	mux.HandleFunc("/favicon.ico", handleFavicon)
	mux.Handle("/assets/", assetHandler())
	mux.HandleFunc("/api/health", handleHealth)
	mux.HandleFunc("/api/restart-needed", s.handleRestartNeeded)
	mux.HandleFunc("/api/rpc", s.handleHTTPRPC)
	mux.HandleFunc("/api/rpc/", s.handleHTTPRPC)
	mux.HandleFunc("/api/sessions/", s.handleSessionAPI)
	mux.HandleFunc("/api/show-image", handleShowImage)
	mux.HandleFunc("/api/attachments/clipboard-image", s.handleClipboardImage)
	mux.HandleFunc("/api/attachments/session/", s.handleSessionAttachment)
	mux.HandleFunc("/api/offered-files/", s.handleOfferedFile)
	mux.HandleFunc("/api/voice-devices/qr", s.handleVoiceDeviceQR)
	mux.HandleFunc("/ws", s.handleWebSocket)
	mux.HandleFunc("/api/browser-extension", s.handleBrowserExtension)
	mux.HandleFunc("/api/browser-extension.zip", s.handleBrowserExtensionZip)
	voiceHandler := voiceapi.NewHandler(controller, options.VoiceToken)
	voiceHandler.Auth = devices
	s.voice = voiceHandler
	mux.Handle("/voice/v1", voiceHandler)
	mux.Handle("/voice/v1/", voiceHandler)
	if s.debug != nil {
		s.debug.SetDebugAPI(s.URL())
		debugServer := debugsrv.NewServer(controller, s.debug)
		debugServer.Register(mux)
	}
	if relay := controller.BrowserExtension(); relay != nil && relay.InstallDir() != "" {
		if err := relay.Install(localURL(listener.Addr())); err != nil {
			slog.Warn("could not write Koder's copy of the Chrome extension", "dir", relay.InstallDir(), "error", err)
		}
	}
	s.server = &http.Server{
		Handler: mux, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 90 * time.Second,
		MaxHeaderBytes: 64 << 10,
	}
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = s.server.Shutdown(shutdownCtx)
	}()
	go func() {
		if err := s.server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			slog.Error("web ui server stopped", "error", err)
		}
	}()
	go s.openBrowserIfNeeded(ctx)
	return s, nil
}

func (s *Server) handleSessionAttachment(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/attachments/session/"), "/")
	if len(parts) != 2 {
		http.NotFound(w, r)
		return
	}
	path, err := s.controller.SessionAttachmentPath(id.ID(parts[0]), parts[1])
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Cache-Control", "private, max-age=31536000, immutable")
	http.ServeFile(w, r, path)
}

func (s *Server) handleOfferedFile(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	token := strings.TrimSpace(strings.TrimPrefix(r.URL.Path, "/api/offered-files/"))
	if token == "" || strings.Contains(token, "/") {
		http.NotFound(w, r)
		return
	}
	record, err := s.controller.ResolveOfferedFile(r.Context(), token)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	file, err := os.Open(record.Path)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		http.NotFound(w, r)
		return
	}
	mimeType := strings.TrimSpace(record.MIME)
	if mimeType == "" {
		mimeType = "application/octet-stream"
	}
	w.Header().Set("Content-Type", mimeType)
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": record.Name}))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "no-cache")
	http.ServeContent(w, r, record.Name, info.ModTime(), file)
}

// localURL is the address a browser on this computer reaches the server
// at: the loopback address when it listens on every interface.
func localURL(addr net.Addr) string {
	tcp, ok := addr.(*net.TCPAddr)
	if !ok {
		return "http://" + addr.String()
	}
	host := tcp.IP
	if host == nil || host.IsUnspecified() {
		host = net.IPv4(127, 0, 0, 1)
	}
	return "http://" + net.JoinHostPort(host.String(), strconv.Itoa(tcp.Port))
}

// Addr returns the resolved server bind address.
func (s *Server) Addr() string {
	if s == nil || s.listener == nil {
		return ""
	}
	return s.listener.Addr().String()
}

// URL returns the local browser URL.
func (s *Server) URL() string {
	if s == nil {
		return ""
	}
	return "http://" + s.Addr()
}

// AppURL returns the canonical browser app URL for the active session.
func (s *Server) AppURL() string {
	if s == nil {
		return ""
	}
	return s.URL()
}

func (s *Server) openBrowserIfNeeded(ctx context.Context) {
	if s.options.NoOpenBrowser {
		return
	}
	delay := s.options.OpenDelay
	if delay <= 0 {
		delay = defaultOpenDelay
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return
	case <-s.connected:
		return
	case <-timer.C:
	}
	open := s.options.OpenBrowser
	if open == nil {
		open = OpenBrowser
	}
	if err := open(s.AppURL()); err != nil {
		slog.Warn("open browser failed", "url", s.AppURL(), "error", err)
	}
}

func (s *Server) markConnected() {
	s.once.Do(func() {
		close(s.connected)
	})
}

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	s.markConnected()
	if _, ok := fileBrowserSessionFromPath(r.URL.Path); ok {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		_, _ = w.Write([]byte(renderFileBrowserHTML()))
		return
	}
	if _, ok := planningBoardSessionFromPath(r.URL.Path); ok {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		_, _ = w.Write([]byte(renderPlanningBoardHTML()))
		return
	}
	if r.URL.Path != "/" {
		selection, ok := routeSelectionFromPath(r.URL.Path)
		if !ok || selection.SessionID == "" {
			http.NotFound(w, r)
			return
		}
		if !s.routeSelectionExists(r.Context(), selection) {
			http.Redirect(w, r, "/", http.StatusFound)
			return
		}
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	_, _ = w.Write([]byte(renderIndexHTML()))
}

func (s *Server) routeSelectionExists(ctx context.Context, selection clientSelection) bool {
	if selection.SessionID == "" {
		return false
	}
	if selection.ChatID == "" {
		_, err := s.controller.SessionByID(ctx, selection.SessionID)
		return err == nil
	}
	_, err := s.controller.StateForSelection(ctx, app.Selection{SessionID: selection.SessionID, ChatID: selection.ChatID})
	return err == nil
}

func routeSelectionFromPath(path string) (clientSelection, bool) {
	path = strings.Trim(strings.TrimSpace(path), "/")
	if path == "" {
		return clientSelection{}, true
	}
	parts := strings.Split(path, "/")
	if len(parts) != 2 && len(parts) != 4 {
		return clientSelection{}, false
	}
	if parts[0] != "s" || strings.TrimSpace(parts[1]) == "" {
		return clientSelection{}, false
	}
	selection := clientSelection{SessionID: id.ID(strings.TrimSpace(parts[1]))}
	if len(parts) == 2 {
		return selection, true
	}
	if parts[2] != "c" || strings.TrimSpace(parts[3]) == "" {
		return clientSelection{}, false
	}
	selection.ChatID = id.ID(strings.TrimSpace(parts[3]))
	return selection, true
}

func handleFavicon(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/favicon.ico" {
		http.NotFound(w, r)
		return
	}
	data, err := fs.ReadFile(webAssets, "assets/favicon.ico")
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "image/x-icon")
	w.Header().Set("Cache-Control", "public, max-age=86400")
	_, _ = w.Write(data)
}

func handleHealth(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-cache")
	if r.Method == http.MethodHead {
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"ok":         true,
		"asset_hash": currentAssetHash,
	})
}

func (s *Server) handleVoiceDeviceQR(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	value := strings.TrimSpace(r.URL.Query().Get("value"))
	if value == "" || len(value) > 2048 {
		http.Error(w, "QR value is required and must be at most 2048 bytes", http.StatusBadRequest)
		return
	}
	png, err := qrcode.Encode(value, qrcode.Medium, 320)
	if err != nil {
		http.Error(w, "create QR code", http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	_, _ = w.Write(png)
}

type voiceDeviceInvitation struct {
	ExpiresAt   time.Time `json:"expires_at"`
	DownloadURI string    `json:"download_uri"`
	BindingURI  string    `json:"binding_uri"`
	DownloadQR  string    `json:"download_qr_uri"`
	BindingQR   string    `json:"binding_qr_uri"`
}

func (s *Server) createVoiceDeviceInvitation(origin string) (voiceDeviceInvitation, error) {
	if s.devices == nil {
		return voiceDeviceInvitation{}, errors.New("voice device registry is unavailable")
	}
	base, err := url.Parse(strings.TrimSpace(origin))
	if err != nil || (base.Scheme != "http" && base.Scheme != "https") || base.Host == "" || base.User != nil {
		return voiceDeviceInvitation{}, errors.New("browser origin must be an HTTP or HTTPS server URL")
	}
	base.Path, base.RawPath, base.RawQuery, base.Fragment = "", "", "", ""
	invitation, err := s.devices.CreateInvitation()
	if err != nil {
		return voiceDeviceInvitation{}, err
	}
	download := *base
	download.Path = "/voice/v1/android/koder.apk"
	download.RawQuery = url.Values{"bind_code": []string{invitation.Code}}.Encode()
	binding := url.URL{Scheme: "koder", Host: "bind", RawQuery: url.Values{
		"server": []string{base.String()},
		"code":   []string{invitation.Code},
	}.Encode()}
	qrPath := func(value string) string {
		return "/api/voice-devices/qr?value=" + url.QueryEscape(value)
	}
	return voiceDeviceInvitation{
		ExpiresAt:   invitation.ExpiresAt,
		DownloadURI: download.String(),
		BindingURI:  binding.String(),
		DownloadQR:  qrPath(download.String()),
		BindingQR:   qrPath(binding.String()),
	}, nil
}

func (s *Server) handleRestartNeeded(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var build app.RestartBuildInfo
	if r.Body != nil {
		if err := json.NewDecoder(r.Body).Decode(&build); err != nil && !errors.Is(err, io.EOF) {
			http.Error(w, fmt.Sprintf("decode restart build info: %v", err), http.StatusBadRequest)
			return
		}
	}
	if build.BuildID == "" {
		build.BuildID = restartBuildID(build)
	}
	slog.Info("restart-needed api received",
		"remote", r.RemoteAddr,
		"build_id", build.BuildID,
		"commit", build.Commit,
		"dirty", build.Dirty,
		"build_time", build.BuildTime,
	)
	s.controller.MarkRestartNeeded(build)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-cache")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"ok":             true,
		"restart_needed": true,
		"restart_build":  build,
	})
}

func restartBuildID(build app.RestartBuildInfo) string {
	commit := strings.TrimSpace(build.Commit)
	if commit == "" {
		return ""
	}
	if strings.TrimSpace(build.Dirty) == "true" {
		commit += "-dirty"
	}
	if built := strings.TrimSpace(build.BuildTime); built != "" {
		return commit + " @ " + built
	}
	return commit
}

func assetHandler() http.Handler {
	files := http.FileServer(http.FS(webAssets))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-cache")
		files.ServeHTTP(w, r)
	})
}

func handleShowImage(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	rawPath := strings.TrimSpace(r.URL.Query().Get("path"))
	if rawPath == "" {
		http.Error(w, "path is required", http.StatusBadRequest)
		return
	}
	path := filepath.Clean(rawPath)
	info, err := os.Stat(path)
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	if info.IsDir() {
		http.Error(w, "path is a directory", http.StatusBadRequest)
		return
	}
	data, mimeType, err := attachment.LoadImage(path)
	if err != nil {
		http.Error(w, "path is not an image", http.StatusUnsupportedMediaType)
		return
	}
	w.Header().Set("Content-Type", mimeType)
	w.Header().Set("Cache-Control", "no-cache")
	http.ServeContent(w, r, filepath.Base(path), info.ModTime(), bytes.NewReader(data))
}

func (s *Server) handleClipboardImage(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 25<<20)
	if err := r.ParseMultipartForm(25 << 20); err != nil {
		http.Error(w, "parse image upload: "+err.Error(), http.StatusBadRequest)
		return
	}
	file, header, err := r.FormFile("image")
	if err != nil {
		http.Error(w, "image is required", http.StatusBadRequest)
		return
	}
	defer func() { _ = file.Close() }()
	data, err := io.ReadAll(file)
	if err != nil {
		http.Error(w, "read image upload: "+err.Error(), http.StatusBadRequest)
		return
	}
	mimeType := strings.TrimSpace(header.Header.Get("Content-Type"))
	draft, err := s.controller.ImportImageAttachment(data, header.Filename, mimeType, attachment.SourceClipboardImage)
	if err != nil {
		http.Error(w, err.Error(), http.StatusUnsupportedMediaType)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-cache")
	_ = json.NewEncoder(w).Encode(draft)
}

// handleBrowserExtension accepts Koder's Chrome extension.
func (s *Server) handleBrowserExtension(w http.ResponseWriter, r *http.Request) {
	relay := s.controller.BrowserExtension()
	if relay == nil {
		http.Error(w, "Koder's Chrome extension is unavailable", http.StatusServiceUnavailable)
		return
	}
	relay.ServeHTTP(w, r)
}

// handleBrowserExtensionZip serves the extension, set up to connect back to
// the address the page was loaded from.
func (s *Server) handleBrowserExtensionZip(w http.ResponseWriter, r *http.Request) {
	relay := s.controller.BrowserExtension()
	if relay == nil {
		http.Error(w, "Koder's Chrome extension is unavailable", http.StatusServiceUnavailable)
		return
	}
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	data, err := browserext.Zip(scheme+"://"+r.Host, relay.Token())
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", `attachment; filename="koder-chrome-extension.zip"`)
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(data)
}

func (s *Server) handleWebSocket(w http.ResponseWriter, r *http.Request) {
	// The state sent on connect is JSON of up to several megabytes;
	// compressed it is about a quarter of that.
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{CompressionMode: websocket.CompressionNoContextTakeover})
	if err != nil {
		return
	}
	conn.SetReadLimit(websocketReadLimit)
	defer func() { _ = conn.Close(websocket.StatusNormalClosure, "") }()
	s.markConnected()

	ctx := r.Context()
	clientID := string(id.New())
	initialSelection := clientSelection{
		SessionID: id.ID(strings.TrimSpace(r.URL.Query().Get("session"))),
		ChatID:    id.ID(strings.TrimSpace(r.URL.Query().Get("chat"))),
	}
	slog.Info("websocket connected", "client", clientID, "remote", r.RemoteAddr, "session", initialSelection.SessionID, "chat", initialSelection.ChatID)
	if initialSelection.SessionID != "" || initialSelection.ChatID != "" {
		if initialSelection.SessionID != "" {
			if err := s.controller.EnsureSessionWorkspace(ctx, initialSelection.SessionID); err != nil {
				slog.Debug("ensure websocket session workspace", "client", clientID, "session", initialSelection.SessionID, "error", err)
			}
		}
		s.setClientSelection(clientID, initialSelection)
	}
	if s.debug != nil {
		s.debug.RegisterClient(debugsrv.ClientDebug{
			ID:         clientID,
			RemoteAddr: r.RemoteAddr,
			UserAgent:  r.UserAgent(),
		})
		defer s.debug.UnregisterClient(clientID)
	}
	defer s.deleteClientSelection(clientID)
	pushEvents := make(chan app.Event, 128)
	controllerEvents, controllerUnsub := s.controller.Subscribe()
	defer controllerUnsub()
	go func() {
		for event := range controllerEvents {
			if !websocketUsesGlobalControllerEvent(event.Type) {
				continue
			}
			s.applyGlobalSessionEvent(event)
			select {
			case pushEvents <- event:
			case <-ctx.Done():
				return
			}
		}
	}()
	var selectedUnsub func()
	var selectedSubscription clientSelection
	syncSelectedSubscription := func() {
		selection := s.clientSelection(clientID)
		if selection.SessionID == selectedSubscription.SessionID && selection.ChatID == selectedSubscription.ChatID {
			return
		}
		if selectedUnsub != nil {
			selectedUnsub()
			selectedUnsub = nil
		}
		selectedSubscription = selection
		if selection.SessionID == "" {
			return
		}
		events, unsub, err := s.controller.SubscribeSelection(ctx, app.Selection{SessionID: selection.SessionID, ChatID: selection.ChatID})
		if err != nil {
			slog.Error("subscribe websocket to selected session", "client", clientID, "session", selection.SessionID, "chat", selection.ChatID, "error", err)
			return
		}
		selectedUnsub = unsub
		slog.Info("websocket subscribed to selected session", "client", clientID, "session", selection.SessionID, "chat", selection.ChatID)
		go func(sessionID, chatID id.ID, events <-chan app.Event) {
			for event := range events {
				select {
				case pushEvents <- event:
				case <-ctx.Done():
					return
				}
			}
			slog.Info("websocket selected session subscription closed", "client", clientID, "session", sessionID, "chat", chatID)
		}(selection.SessionID, selection.ChatID, events)
	}
	defer func() {
		if selectedUnsub != nil {
			selectedUnsub()
		}
	}()
	done := make(chan struct{})
	var writeMu sync.Mutex
	var baselineMu sync.RWMutex
	// The file browser page watches the folders it shows over this connection.
	fileWatch := newFileWatch(func(msg filesChanged) {
		size, err := writeJSON(ctx, conn, &writeMu, map[string]any{"type": "files_changed", "payload": msg})
		if err == nil {
			s.recordWebSocketWrite(clientID, "files_changed", size)
		}
	})
	defer fileWatch.Close()
	baselineEstablished := false
	go func() {
		defer close(done)
		heartbeat := time.NewTicker(websocketHeartbeatInterval)
		defer heartbeat.Stop()
		stream := websocketStreamCoalescer{interval: websocketStreamInterval}
		var streamTimer *time.Timer
		var streamTimerC <-chan time.Time
		defer func() {
			if streamTimer != nil {
				streamTimer.Stop()
			}
		}()
		scheduleStreamFlush := func(now time.Time) {
			wait, ok := stream.wait(now)
			if !ok {
				if streamTimer != nil {
					streamTimer.Stop()
				}
				streamTimerC = nil
				return
			}
			if streamTimer == nil {
				streamTimer = time.NewTimer(wait)
			} else {
				streamTimer.Reset(wait)
			}
			streamTimerC = streamTimer.C
		}
		writeEvent := func(webEvent app.Event) bool {
			size, err := writeJSON(ctx, conn, &writeMu, webEvent)
			if err != nil {
				slog.Info("websocket closed while writing event", "client", clientID, "type", webEvent.Type, "error", err)
				return false
			}
			s.recordWebSocketWrite(clientID, webEvent.Type, size)
			return true
		}
		for {
			select {
			case event := <-pushEvents:
				baselineMu.RLock()
				ready := baselineEstablished
				baselineMu.RUnlock()
				if !ready {
					continue
				}
				webEvent, ok := webEventFromControllerEvent(event)
				if !ok {
					continue
				}
				now := time.Now()
				readyEvents := stream.add(now, webEvent)
				scheduleStreamFlush(now)
				for _, readyEvent := range readyEvents {
					if !writeEvent(readyEvent) {
						return
					}
				}
			case now := <-streamTimerC:
				streamTimerC = nil
				if webEvent, ok := stream.flush(now); ok && !writeEvent(webEvent) {
					return
				}
			case <-heartbeat.C:
				size, err := writeJSON(ctx, conn, &writeMu, map[string]any{
					"type":    "heartbeat",
					"payload": s.websocketHeartbeatPayload(),
				})
				if err != nil {
					slog.Info("websocket closed while writing heartbeat", "client", clientID, "error", err)
					return
				}
				s.recordWebSocketWrite(clientID, "heartbeat", size)
			case <-ctx.Done():
				slog.Info("websocket context closed", "client", clientID, "error", ctx.Err())
				return
			}
		}
	}()
	for {
		_, data, err := conn.Read(ctx)
		if err != nil {
			slog.Info("websocket closed while reading", "client", clientID, "error", err)
			return
		}
		var req rpcRequest
		if err := json.Unmarshal(data, &req); err != nil {
			if size, writeErr := writeJSON(ctx, conn, &writeMu, rpcResponse{ID: nil, OK: false, Error: err.Error()}); writeErr == nil {
				s.recordWebSocketWrite(clientID, "rpc_response", size)
			}
			continue
		}
		var result any
		switch req.Method {
		case "watch_files":
			result, err = s.handleWatchFiles(ctx, fileWatch, req.Params)
		case "file_baseline":
			result, err = fileWatch.handleBaseline(req.Params)
		case "reset_file_baselines":
			result, err = fileWatch.resetBaselines()
		default:
			result, err = s.handleRPC(ctx, clientID, req.Method, req.Params)
		}
		if err == nil {
			s.updateClientSelectionFromResult(clientID, result)
		}
		resp := rpcResponse{ID: req.ID, OK: err == nil, Result: result}
		if err != nil {
			resp.Error = err.Error()
			resp.ErrorCode = domain.ClientErrorCode(err)
		}
		establishesBaseline := err == nil && rpcEstablishesSnapshotBaseline(req.Method, result)
		var size int
		var writeErr error
		if establishesBaseline {
			// Subscribe before the client can act on this baseline, and hold the
			// write lock until the response is out: events that follow the
			// baseline are then neither lost nor delivered ahead of it.
			writeMu.Lock()
			baselineMu.Lock()
			baselineEstablished = true
			baselineMu.Unlock()
			syncSelectedSubscription()
			size, writeErr = writeJSONLocked(ctx, conn, resp)
			writeMu.Unlock()
		} else {
			size, writeErr = writeJSON(ctx, conn, &writeMu, resp)
		}
		if writeErr != nil {
			slog.Info("websocket closed while writing rpc response", "client", clientID, "method", req.Method, "error", writeErr)
			return
		}
		s.recordWebSocketWrite(clientID, "rpc_response", size)
		if establishesBaseline {
			s.sendSelectedGitDiff(ctx, conn, &writeMu, clientID)
		}
		select {
		case <-done:
			return
		default:
		}
	}
}

func (s *Server) websocketHeartbeatPayload() map[string]any {
	return map[string]any{"server_time": time.Now().UTC().Format(time.RFC3339Nano)}
}

func (s *Server) applyGlobalSessionEvent(event app.Event) {
	if event.Type != "sessions_delta" {
		return
	}
	payload, ok := event.Payload.(map[string]any)
	if !ok {
		return
	}
	deleted, ok := payload["deleted_session_id"].(id.ID)
	if !ok || deleted == "" {
		return
	}
	s.clientSelectionMu.Lock()
	for clientID, selection := range s.clientSelections {
		if selection.SessionID == deleted {
			delete(s.clientSelections, clientID)
		}
	}
	s.clientSelectionMu.Unlock()
}

func (s *Server) recordWebSocketWrite(clientID string, eventType string, size int) {
	if s.debug == nil || size <= 0 {
		return
	}
	patch := debugsrv.ClientDebug{LastOutboundWSBytes: size}
	switch eventType {
	case "chat_delta":
		patch.LastChatDeltaBytes = size
	case "state_delta":
		patch.LastStateDeltaBytes = size
	}
	s.debug.PatchClient(clientID, patch)
}

func (s *Server) sendSelectedGitDiff(ctx context.Context, conn *websocket.Conn, writeMu *sync.Mutex, clientID string) {
	selection := s.clientSelection(clientID)
	if selection.SessionID == "" {
		return
	}
	diff, err := s.controller.WorkspaceDiffForSelection(ctx, app.Selection{SessionID: selection.SessionID, ChatID: selection.ChatID})
	if err != nil {
		slog.Debug("load selected git diff", "client", clientID, "session", selection.SessionID, "error", err)
		return
	}
	if diff.RefreshedAt.IsZero() && len(diff.Files) == 0 && !diff.FilesTruncated {
		return
	}
	size, err := writeJSON(ctx, conn, writeMu, app.Event{
		Type: "git_delta",
		Payload: map[string]any{
			"session_id": selection.SessionID,
			"git_diff":   diff,
		},
	})
	if err != nil {
		slog.Debug("send selected git diff", "client", clientID, "session", selection.SessionID, "error", err)
		return
	}
	s.recordWebSocketWrite(clientID, "git_delta", size)
}

func (s *Server) handleHTTPRPC(w http.ResponseWriter, r *http.Request) {
	s.markConnected()
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	req, err := decodeHTTPRPCRequest(r)
	if err != nil {
		writeHTTPRPCResponse(w, rpcResponse{OK: false, Error: err.Error()})
		return
	}
	clientID := strings.TrimSpace(req.ClientID)
	if clientID == "" {
		clientID = "http-" + string(id.New())
	}
	if req.SelectedSession != "" || req.SelectedChat != "" {
		if req.SelectedSession != "" {
			if current := s.clientSelection(clientID); current.SessionID != req.SelectedSession {
				if err := s.controller.EnsureSessionWorkspace(r.Context(), req.SelectedSession); err != nil {
					slog.Debug("ensure http rpc session workspace", "client", clientID, "session", req.SelectedSession, "error", err)
				}
			}
		}
		s.setClientSelection(clientID, clientSelection{SessionID: req.SelectedSession, ChatID: req.SelectedChat})
	}
	result, err := s.handleRPC(r.Context(), clientID, req.Method, req.Params)
	if err == nil {
		s.updateClientSelectionFromResult(clientID, result)
	}
	resp := rpcResponse{ID: req.ID, OK: err == nil, Result: result}
	if err != nil {
		resp.Error = err.Error()
		resp.ErrorCode = domain.ClientErrorCode(err)
	}
	writeHTTPRPCResponse(w, resp)
}

func (s *Server) handleRPC(ctx context.Context, clientID string, method string, params json.RawMessage) (any, error) {
	switch strings.TrimSpace(method) {
	case "hello":
		state, err := s.stateForClient(ctx, clientID)
		if err != nil {
			return nil, err
		}
		return rpcHello{
			AssetHash: currentAssetHash,
			ClientID:  clientID,
			State:     state,
		}, nil
	case "get_state":
		return s.stateForClient(ctx, clientID)
	case "client_state":
		var in debugsrv.ClientDebug
		if err := decodeParams(params, &in); err != nil {
			return nil, err
		}
		s.setClientSelection(clientID, clientSelection{SessionID: in.SelectedSession, ChatID: in.SelectedChat})
		if s.debug != nil {
			s.debug.UpdateClient(clientID, in)
		}
		return map[string]bool{"accepted": true}, nil
	case "send_prompt":
		var in struct {
			Text        string             `json:"text"`
			Attachments []attachment.Draft `json:"attachments"`
			Steer       bool               `json:"steer"`
		}
		if err := decodeParams(params, &in); err != nil {
			return nil, err
		}
		selection := s.appSelection(clientID)
		if in.Steer {
			return map[string]bool{"queued": true}, s.controller.SendPromptWithKindSelection(ctx, selection, chat.QueueKindSteer, in.Text, in.Attachments)
		}
		return map[string]bool{"queued": true}, s.controller.SendPromptWithKindSelection(ctx, selection, chat.QueueKindUser, in.Text, in.Attachments)
	case "continue":
		var in struct {
			Note string `json:"note"`
		}
		_ = decodeParams(params, &in)
		return map[string]bool{"queued": true}, s.controller.ContinueForSelection(ctx, s.appSelection(clientID), in.Note)
	case "reorder_queue":
		var in struct {
			IDs []id.ID `json:"ids"`
		}
		if err := decodeParams(params, &in); err != nil {
			return nil, err
		}
		return map[string]bool{"reordered": true}, s.controller.ReorderQueueForSelection(ctx, s.appSelection(clientID), in.IDs)
	case "delete_queue_item":
		var in struct {
			ID id.ID `json:"id"`
		}
		if err := decodeParams(params, &in); err != nil {
			return nil, err
		}
		return map[string]bool{"deleted": true}, s.controller.DeleteQueueItemForSelection(ctx, s.appSelection(clientID), in.ID)
	case "toggle_queue_item_kind":
		var in struct {
			ID id.ID `json:"id"`
		}
		if err := decodeParams(params, &in); err != nil {
			return nil, err
		}
		return map[string]bool{"updated": true}, s.controller.ToggleQueueItemKindForSelection(ctx, s.appSelection(clientID), in.ID)
	case "send_queue_item_now":
		var in struct {
			ID id.ID `json:"id"`
		}
		if err := decodeParams(params, &in); err != nil {
			return nil, err
		}
		return map[string]bool{"queued": true}, s.controller.SendQueueItemNowForSelection(ctx, s.appSelection(clientID), in.ID)
	case "abort_and_send_queue_item_now":
		var in struct {
			ID id.ID `json:"id"`
		}
		if err := decodeParams(params, &in); err != nil {
			return nil, err
		}
		return map[string]bool{"queued": true}, s.controller.AbortAndSendQueueItemNowForSelection(ctx, s.appSelection(clientID), in.ID)
	case "stop":
		return map[string]bool{"stopped": true}, s.controller.StopForSelection(ctx, s.appSelection(clientID))
	case "retry_now":
		return map[string]bool{"retrying": true}, s.controller.RetryNowForSelection(ctx, s.appSelection(clientID))
	case "give_up_retry":
		return map[string]bool{"stopped": true}, s.controller.GiveUpRetryForSelection(ctx, s.appSelection(clientID))
	case "stop_after_turn":
		return map[string]bool{"stopping": true}, s.controller.StopAfterCurrentTurnForSelection(ctx, s.appSelection(clientID))
	case "shutdown":
		var in struct {
			Reason string `json:"reason"`
		}
		if err := decodeParams(params, &in); err != nil {
			return nil, err
		}
		reason, ok := chat.ParseCancelReason(in.Reason)
		if !ok {
			return nil, fmt.Errorf("unknown shutdown reason %q", in.Reason)
		}
		slog.Info("shutdown rpc received", "client", clientID, "reason", reason)
		return map[string]bool{"stopping": true}, s.controller.ShutdownWithCancelReason(ctx, reason)
	case "restart_process":
		var in struct {
			Hard bool `json:"hard"`
		}
		if err := decodeParams(params, &in); err != nil {
			return nil, err
		}
		reason := chat.CancelReasonRestartInterrupt
		if in.Hard {
			reason = chat.CancelReasonRestartInterruptHard
		}
		slog.Info("restart rpc received", "client", clientID, "hard", in.Hard, "reason", reason)
		go func() {
			s.restartAfterShutdown(reason, in.Hard)
		}()
		return map[string]bool{"restarting": true, "acknowledged": true, "hard": in.Hard}, nil
	case "compact":
		var in struct {
			Instructions string `json:"instructions"`
		}
		if err := decodeParams(params, &in); err != nil {
			return nil, err
		}
		return map[string]bool{"started": true}, s.controller.CompactForSelection(ctx, s.appSelection(clientID), in.Instructions)
	case "worktrees":
		var in struct {
			Operation string `json:"operation"`
			ChatID    string `json:"chat_id"`
		}
		if err := decodeParams(params, &in); err != nil {
			return nil, err
		}
		if in.Operation == "" {
			in.Operation = "list"
		}
		return s.controller.WorktreesForSelection(ctx, s.appSelection(clientID), in.Operation, in.ChatID)
	case "poll_workspace":
		return map[string]bool{"ok": true}, s.controller.PollWorkspaceForSelection(ctx, s.appSelection(clientID))
	case "refresh_workspace":
		result, err := s.controller.RefreshWorkspaceForSelection(ctx, s.appSelection(clientID))
		if err != nil {
			return nil, err
		}
		return map[string]any{"workspace_status": result.Status, "git_diff": result.Diff}, nil
	case "load_timeline":
		var in struct {
			ChatID id.ID `json:"chat_id"`
			Before id.ID `json:"before"`
			After  id.ID `json:"after"`
			Limit  int   `json:"limit"`
			All    bool  `json:"all"`
		}
		if err := decodeParams(params, &in); err != nil {
			return nil, err
		}
		limit := in.Limit
		if limit <= 0 || limit > defaultTimelinePageSize*4 {
			limit = defaultTimelinePageSize
		}
		var page chat.TimelinePage
		var err error
		if in.After != "" {
			page, err = s.controller.TimelinePageAfter(ctx, s.clientSelection(clientID).SessionID, in.ChatID, in.After, limit)
		} else {
			page, err = s.controller.TimelinePage(ctx, s.clientSelection(clientID).SessionID, in.ChatID, in.Before, limit, in.All)
		}
		if err != nil {
			return nil, err
		}
		return timelinePageResponse{
			ChatID:    in.ChatID,
			Items:     browserTimeline(page.Items),
			HasMore:   page.HasMore,
			HasNewer:  page.HasNewer,
			Before:    page.Before,
			After:     page.After,
			LoadedAll: page.LoadedAll,
			Total:     page.Total,
		}, nil
	case "timeline_item":
		var in struct {
			ChatID id.ID `json:"chat_id"`
			ItemID id.ID `json:"item_id"`
		}
		if err := decodeParams(params, &in); err != nil {
			return nil, err
		}
		return s.controller.TimelineItem(ctx, s.clientSelection(clientID).SessionID, in.ChatID, in.ItemID)
	case "switch_chat":
		var in struct {
			ChatID id.ID `json:"chat_id"`
		}
		if err := decodeParams(params, &in); err != nil {
			return nil, err
		}
		selection := s.clientSelection(clientID)
		selection.ChatID = in.ChatID
		s.setClientSelection(clientID, selection)
		return s.stateForClient(ctx, clientID)
	case "new_chat":
		var in struct {
			domain.ChatCreateSpec
			Role domain.WorkflowRole `json:"role"`
		}
		_ = decodeParams(params, &in)
		if in.WorkflowRole == "" {
			in.WorkflowRole = in.Role
		}
		chatRecord, err := s.controller.CreateChatForSelection(ctx, s.appSelection(clientID), in.ChatCreateSpec)
		if err != nil {
			return nil, err
		}
		selection := s.clientSelection(clientID)
		selection.ChatID = chatRecord.ID
		s.setClientSelection(clientID, selection)
		return s.stateForClient(ctx, clientID)
	case "chat_backends":
		return s.controller.ChatBackends(ctx), nil
	case "voice_chat_presence":
		var in struct {
			ChatID id.ID `json:"chat_id"`
		}
		if err := decodeParams(params, &in); err != nil {
			return nil, err
		}
		if in.ChatID == "" {
			return nil, fmt.Errorf("chat id is required")
		}
		return s.voice.VoiceChatPresence(string(in.ChatID), clientID), nil
	case "rename_chat":
		var in struct {
			ChatID id.ID  `json:"chat_id"`
			Title  string `json:"title"`
		}
		if err := decodeParams(params, &in); err != nil {
			return nil, err
		}
		if in.ChatID == "" {
			return nil, fmt.Errorf("chat id is required")
		}
		title := strings.TrimSpace(in.Title)
		if title == "" {
			return nil, fmt.Errorf("chat title is required")
		}
		selection := s.clientSelection(clientID)
		if selection.SessionID == "" {
			return nil, fmt.Errorf("session is required")
		}
		if _, err := s.controller.UpdateChat(ctx, selection.SessionID, in.ChatID, in.ChatID, chattool.UpdateRequest{Title: title}); err != nil {
			return nil, err
		}
		return s.stateForClient(ctx, clientID)
	case "rollback_chat":
		var in struct {
			ChatID       id.ID `json:"chat_id"`
			AnchorItemID id.ID `json:"anchor_item_id"`
		}
		if err := decodeParams(params, &in); err != nil {
			return nil, err
		}
		if _, err := s.controller.RollbackChatForSelection(ctx, s.appSelection(clientID), in.ChatID, in.AnchorItemID); err != nil {
			return nil, err
		}
		return s.stateForClient(ctx, clientID)
	case "fork_chat":
		var in struct {
			ChatID       id.ID  `json:"chat_id"`
			AnchorItemID id.ID  `json:"anchor_item_id"`
			Title        string `json:"title"`
		}
		if err := decodeParams(params, &in); err != nil {
			return nil, err
		}
		chatRecord, err := s.controller.ForkChatForSelection(ctx, s.appSelection(clientID), in.ChatID, in.AnchorItemID, in.Title)
		if err != nil {
			return nil, err
		}
		selection := s.clientSelection(clientID)
		selection.ChatID = chatRecord.ID
		s.setClientSelection(clientID, selection)
		return s.stateForClient(ctx, clientID)
	case "list_sessions":
		return s.controller.ManageableSessions(ctx)
	case "search_sessions":
		var in struct {
			Query string `json:"query"`
		}
		if err := decodeParams(params, &in); err != nil {
			return nil, err
		}
		return s.controller.SearchSessions(ctx, in.Query)
	case "switch_session":
		var in struct {
			SessionID id.ID `json:"session_id"`
		}
		if err := decodeParams(params, &in); err != nil {
			return nil, err
		}
		exists, err := s.sessionExists(ctx, in.SessionID)
		if err != nil {
			return nil, err
		}
		if !exists {
			return nil, fmt.Errorf("session not found: %s", in.SessionID)
		}
		if err := s.controller.EnsureSessionWorkspace(ctx, in.SessionID); err != nil {
			return nil, err
		}
		s.setClientSelection(clientID, clientSelection{SessionID: in.SessionID})
		return s.stateForClient(ctx, clientID)
	case "new_session":
		var in struct {
			Title             string `json:"title"`
			ProjectRoot       string `json:"project_root"`
			CreateProjectRoot bool   `json:"create_project_root"`
		}
		_ = decodeParams(params, &in)
		session, err := s.controller.CreateSession(ctx, in.Title, in.ProjectRoot, in.CreateProjectRoot)
		if err != nil {
			return nil, err
		}
		if err := s.controller.EnsureSessionWorkspace(ctx, session.ID); err != nil {
			return nil, err
		}
		s.setClientSelection(clientID, clientSelection{SessionID: session.ID})
		return s.stateForClient(ctx, clientID)
	case "new_quick_chat":
		session, chatRecord, err := s.controller.CreateQuickChat(ctx)
		if err != nil {
			return nil, err
		}
		return map[string]any{"session_id": session.ID, "chat_id": chatRecord.ID}, nil
	case "close_quick_chat":
		var in struct {
			SessionID    id.ID `json:"session_id"`
			CancelActive bool  `json:"cancel_active"`
		}
		if err := decodeParams(params, &in); err != nil {
			return nil, err
		}
		selection := s.clientSelection(clientID)
		if err := s.controller.CloseQuickChat(ctx, in.SessionID, in.CancelActive); err != nil {
			return nil, err
		}
		if selection.SessionID == in.SessionID {
			s.clearClientSelection(clientID)
			return s.welcomeState(ctx, "Quick Chat closed."), nil
		}
		return s.stateForClient(ctx, clientID)
	case "promote_quick_chat":
		var in struct {
			SessionID             id.ID                    `json:"session_id"`
			Mode                  agent.QuickPromotionMode `json:"mode"`
			ProjectRoot           string                   `json:"project_root"`
			DiscardGeneratedFiles bool                     `json:"discard_generated_files"`
		}
		if err := decodeParams(params, &in); err != nil {
			return nil, err
		}
		if _, err := s.controller.PromoteQuickChat(ctx, in.SessionID, agent.PromoteQuickRequest{
			Mode: in.Mode, ProjectRoot: in.ProjectRoot, DiscardGeneratedFiles: in.DiscardGeneratedFiles,
		}); err != nil {
			return nil, err
		}
		return s.stateForClient(ctx, clientID)
	case "rename_session":
		var in struct {
			SessionID id.ID  `json:"session_id"`
			Title     string `json:"title"`
		}
		if err := decodeParams(params, &in); err != nil {
			return nil, err
		}
		if err := s.controller.RenameSession(ctx, in.SessionID, in.Title); err != nil {
			return nil, err
		}
		return s.stateForClient(ctx, clientID)
	case "update_session":
		var in struct {
			SessionID id.ID `json:"session_id"`
			Archived  *bool `json:"archived"`
			Favorite  *bool `json:"favorite"`
		}
		if err := decodeParams(params, &in); err != nil {
			return nil, err
		}
		if in.Archived == nil && in.Favorite == nil {
			return nil, fmt.Errorf("session update is empty")
		}
		if _, err := s.controller.UpdateClientSession(ctx, string(in.SessionID), voice.SessionUpdate{
			Archived: in.Archived,
			Favorite: in.Favorite,
		}); err != nil {
			return nil, err
		}
		selection := s.clientSelection(clientID)
		if in.Archived != nil && *in.Archived && selection.SessionID == in.SessionID {
			s.clearClientSelection(clientID)
			return s.welcomeState(ctx, "Session archived."), nil
		}
		return s.stateForClient(ctx, clientID)
	case "delete_session":
		var in struct {
			SessionID id.ID `json:"session_id"`
		}
		if err := decodeParams(params, &in); err != nil {
			return nil, err
		}
		selection := s.clientSelection(clientID)
		if err := s.controller.DeleteSession(ctx, in.SessionID); err != nil {
			return nil, err
		}
		if selection.SessionID == in.SessionID {
			s.clearClientSelection(clientID)
			return s.welcomeState(ctx, "Session deleted."), nil
		}
		return s.stateForClient(ctx, clientID)
	case "browse_project_folder":
		var in struct {
			Path string `json:"path"`
		}
		if err := decodeParams(params, &in); err != nil {
			return nil, err
		}
		listing, err := browseProjectFolder(in.Path)
		if err != nil {
			return nil, err
		}
		return listing, nil
	case "archive_chat":
		var in struct {
			ChatID   id.ID `json:"chat_id"`
			Archived bool  `json:"archived"`
		}
		if err := decodeParams(params, &in); err != nil {
			return nil, err
		}
		selection := s.clientSelection(clientID)
		if _, err := s.controller.UpdateChat(ctx, selection.SessionID, selection.ChatID, in.ChatID, chattool.UpdateRequest{Archived: &in.Archived}); err != nil {
			return nil, err
		}
		if in.Archived && selection.ChatID == in.ChatID {
			selection.ChatID = ""
			s.setClientSelection(clientID, selection)
		}
		return s.stateForClient(ctx, clientID)
	case "delete_chat":
		var in struct {
			ChatID id.ID `json:"chat_id"`
		}
		if err := decodeParams(params, &in); err != nil {
			return nil, err
		}
		selection := s.clientSelection(clientID)
		if err := s.controller.DeleteClientChat(ctx, string(selection.SessionID), string(in.ChatID)); err != nil {
			return nil, err
		}
		if selection.ChatID == in.ChatID {
			selection.ChatID = ""
			s.setClientSelection(clientID, selection)
		}
		return s.stateForClient(ctx, clientID)
	case "reorder_chats":
		var in struct {
			ChatIDs []id.ID `json:"chat_ids"`
		}
		if err := decodeParams(params, &in); err != nil {
			return nil, err
		}
		if err := s.controller.ReorderChatsForSelection(ctx, s.appSelection(clientID), in.ChatIDs); err != nil {
			return nil, err
		}
		return map[string]bool{"reordered": true}, nil
	case "delete_cron_job":
		var in struct {
			ChatID id.ID  `json:"chat_id"`
			JobID  string `json:"job_id"`
		}
		if err := decodeParams(params, &in); err != nil {
			return nil, err
		}
		selection := s.appSelection(clientID)
		if in.ChatID != "" {
			selection.ChatID = in.ChatID
		}
		if err := s.controller.DeleteCronJobForSelection(ctx, selection, in.JobID); err != nil {
			return nil, err
		}
		return map[string]bool{"deleted": true}, nil
	case "terminate_exec_process":
		var in struct {
			ChatID    id.ID  `json:"chat_id"`
			ProcessID string `json:"process_id"`
		}
		if err := decodeParams(params, &in); err != nil {
			return nil, err
		}
		selection := s.appSelection(clientID)
		if in.ChatID != "" {
			selection.ChatID = in.ChatID
		}
		process, err := s.controller.TerminateExecProcessForSelection(ctx, selection, in.ProcessID)
		if err != nil {
			return nil, err
		}
		return map[string]any{"process": process}, nil
	case "approve":
		var in struct {
			ToolCallID string `json:"tool_call_id"`
			Scope      string `json:"scope"`
		}
		if err := decodeParams(params, &in); err != nil {
			return nil, err
		}
		in.ToolCallID = strings.TrimSpace(in.ToolCallID)
		if in.ToolCallID == "" {
			return nil, fmt.Errorf("tool_call_id is required")
		}
		scope, err := app.ParseApprovalScope(in.Scope)
		if err != nil {
			return nil, err
		}
		return map[string]bool{"accepted": true}, s.controller.ApproveForSelection(ctx, s.appSelection(clientID), in.ToolCallID, scope)
	case "deny":
		var in struct {
			ToolCallID string `json:"tool_call_id"`
			Scope      string `json:"scope"`
		}
		if err := decodeParams(params, &in); err != nil {
			return nil, err
		}
		in.ToolCallID = strings.TrimSpace(in.ToolCallID)
		if in.ToolCallID == "" {
			return nil, fmt.Errorf("tool_call_id is required")
		}
		scope, err := app.ParseApprovalScope(in.Scope)
		if err != nil {
			return nil, err
		}
		return map[string]bool{"accepted": true}, s.controller.DenyForSelection(ctx, s.appSelection(clientID), in.ToolCallID, scope)
	case "submit_user_input":
		var in struct {
			Answers []tools.UserInputAnswer `json:"answers"`
		}
		if err := decodeParams(params, &in); err != nil {
			return nil, err
		}
		if len(in.Answers) == 0 {
			return nil, fmt.Errorf("answers are required")
		}
		return map[string]bool{"accepted": true}, s.controller.SubmitUserInputForSelection(ctx, s.appSelection(clientID), in.Answers)
	case "cancel_tool":
		var in struct {
			ToolCallID string `json:"tool_call_id"`
		}
		if err := decodeParams(params, &in); err != nil {
			return nil, err
		}
		in.ToolCallID = strings.TrimSpace(in.ToolCallID)
		if in.ToolCallID == "" {
			return nil, fmt.Errorf("tool_call_id is required")
		}
		return map[string]bool{"accepted": true}, s.controller.CancelToolForSelection(ctx, s.appSelection(clientID), in.ToolCallID)
	case "composer_completions":
		var in struct {
			Text      string `json:"text"`
			Cursor    int    `json:"cursor"`
			SessionID id.ID  `json:"session_id"`
			ChatID    id.ID  `json:"chat_id"`
		}
		if err := decodeParams(params, &in); err != nil {
			return nil, err
		}
		selection := s.appSelection(clientID)
		if in.SessionID != "" {
			selection.SessionID = in.SessionID
			selection.ChatID = in.ChatID
		}
		// Textarea selection offsets use UTF-16 units; the controller uses bytes.
		result, err := s.controller.CompleteComposerForSelection(ctx, selection, in.Text, composerByteOffset(in.Text, in.Cursor))
		if err != nil {
			return nil, err
		}
		result.Start = len(utf16.Encode([]rune(in.Text[:result.Start])))
		result.End = len(utf16.Encode([]rune(in.Text[:result.End])))
		return result, nil
	case "voice_device_list":
		if s.devices == nil {
			return nil, errors.New("voice device registry is unavailable")
		}
		return map[string]any{"devices": s.devices.List()}, nil
	case "voice_device_invite":
		var in struct {
			Origin string `json:"origin"`
		}
		if err := decodeParams(params, &in); err != nil {
			return nil, err
		}
		return s.createVoiceDeviceInvitation(in.Origin)
	case "voice_device_delete":
		var in struct {
			DeviceID string `json:"device_id"`
		}
		if err := decodeParams(params, &in); err != nil {
			return nil, err
		}
		if s.devices == nil {
			return nil, errors.New("voice device registry is unavailable")
		}
		device, err := s.devices.Delete(in.DeviceID)
		if err != nil {
			return nil, err
		}
		return map[string]any{"device": device, "devices": s.devices.List()}, nil
	case "browser_voice_ticket":
		if s.voice == nil {
			return nil, errors.New("voice service is unavailable")
		}
		ticket, expiresAt, err := s.voice.MintBrowserTicket(clientID)
		if err != nil {
			return nil, fmt.Errorf("create browser voice ticket: %w", err)
		}
		return map[string]any{"ticket": ticket, "expires_at": expiresAt}, nil
	case "preferences_state":
		preferences, err := s.controller.Preferences(ctx)
		if err != nil {
			return nil, err
		}
		preferences.Skills, err = s.controller.SkillsForSelection(ctx, s.appSelection(clientID))
		return preferences, err
	case "skills_state":
		return s.controller.SkillsForSelection(ctx, s.appSelection(clientID))
	case "skill_inspect":
		var in struct {
			Path string `json:"path"`
		}
		if err := decodeParams(params, &in); err != nil {
			return nil, err
		}
		return s.controller.InspectSkill(ctx, s.appSelection(clientID), in.Path)
	case "browser_action":
		var in struct {
			Action string `json:"action"`
		}
		if err := decodeParams(params, &in); err != nil {
			return nil, err
		}
		return s.controller.BrowserAction(ctx, s.appSelection(clientID), strings.TrimSpace(in.Action))
	case "browser_extension":
		relay := s.controller.BrowserExtension()
		if relay == nil {
			return nil, errors.New("Koder's Chrome extension is unavailable")
		}
		return map[string]any{"info": relay.Info(), "token": relay.Token(), "seen": relay.Seen(), "install_dir": relay.InstallDir(), "build": browserext.Build()}, nil
	case "browser_tabs":
		status, tabs, err := s.controller.BrowserTabs(ctx, s.appSelection(clientID))
		if err != nil {
			return nil, err
		}
		return map[string]any{"status": status, "tabs": tabs}, nil
	case "browser_tab_preview":
		var in struct {
			TabID string `json:"tab_id"`
		}
		if err := decodeParams(params, &in); err != nil {
			return nil, err
		}
		image, err := s.controller.BrowserTabScreenshot(ctx, s.appSelection(clientID), strings.TrimSpace(in.TabID))
		if err != nil {
			return nil, err
		}
		return map[string]any{
			"tab_id":       strings.TrimSpace(in.TabID),
			"mime":         image.MIME,
			"image_base64": base64.StdEncoding.EncodeToString(image.Data),
		}, nil
	case "save_preferences":
		var in app.PreferencesState
		if err := decodeParams(params, &in); err != nil {
			return nil, err
		}
		preferences, err := s.controller.SavePreferences(ctx, in)
		if err != nil {
			return nil, err
		}
		preferences.Skills, err = s.controller.SkillsForSelection(ctx, s.appSelection(clientID))
		return preferences, err
	case "test_search_provider":
		var in app.SearchProviderPreference
		if err := decodeParams(params, &in); err != nil {
			return nil, err
		}
		return s.controller.TestSearchProvider(ctx, in)
	case "test_mcp_server":
		var in app.MCPServerDraft
		if err := decodeParams(params, &in); err != nil {
			return nil, err
		}
		return s.controller.TestMCPServer(ctx, in)
	case "save_mcp_server":
		var in app.MCPServerDraft
		if err := decodeParams(params, &in); err != nil {
			return nil, err
		}
		runtime, err := s.controller.SaveMCPServer(ctx, in)
		if err != nil {
			return nil, err
		}
		return s.preferencesAndState(ctx, clientID, map[string]any{"runtime": runtime})
	case "set_mcp_server_enabled":
		var in struct {
			ServerID string `json:"server_id"`
			Enabled  bool   `json:"enabled"`
		}
		if err := decodeParams(params, &in); err != nil {
			return nil, err
		}
		if err := s.controller.SetMCPServerEnabled(ctx, in.ServerID, in.Enabled); err != nil {
			return nil, err
		}
		return s.preferencesAndState(ctx, clientID, nil)
	case "delete_mcp_server":
		var in struct {
			ServerID string `json:"server_id"`
		}
		if err := decodeParams(params, &in); err != nil {
			return nil, err
		}
		if err := s.controller.DeleteMCPServer(ctx, in.ServerID); err != nil {
			return nil, err
		}
		return s.preferencesAndState(ctx, clientID, nil)
	case "reset_prompt":
		var in struct {
			Target string `json:"target"`
		}
		if err := decodeParams(params, &in); err != nil {
			return nil, err
		}
		return s.controller.ResetPrompt(in.Target)
	case "list_models":
		options, err := s.controller.ModelOptionsForSelection(ctx, s.appSelection(clientID))
		if err != nil {
			return nil, err
		}
		return map[string]any{"models": options}, nil
	case "tts_speech":
		var in struct {
			Text string              `json:"text"`
			TTS  *app.TTSPreferences `json:"tts"`
		}
		if err := decodeParams(params, &in); err != nil {
			return nil, err
		}
		speech, err := s.controller.SynthesizeSpeechWithTTS(ctx, in.Text, in.TTS)
		if err != nil {
			return nil, err
		}
		return map[string]any{
			"provider_id":  speech.ProviderID,
			"model_id":     speech.ModelID,
			"content_type": speech.ContentType,
			"audio_base64": base64.StdEncoding.EncodeToString(speech.Audio),
		}, nil
	case "set_tts_enabled":
		var in struct {
			Enabled bool `json:"enabled"`
		}
		if err := decodeParams(params, &in); err != nil {
			return nil, err
		}
		return s.controller.SetTTSEnabled(in.Enabled)
	case "model_config":
		var in struct {
			ProviderID string `json:"provider_id"`
			ModelID    string `json:"model_id"`
		}
		if err := decodeParams(params, &in); err != nil {
			return nil, err
		}
		return s.controller.ModelConfig(ctx, in.ProviderID, in.ModelID), nil
	case "save_model_config":
		var in app.ModelConfigPreference
		if err := decodeParams(params, &in); err != nil {
			return nil, err
		}
		return s.controller.SaveModelConfig(ctx, in)
	case "delete_model_config":
		var in struct {
			ProviderID string `json:"provider_id"`
			ModelID    string `json:"model_id"`
		}
		if err := decodeParams(params, &in); err != nil {
			return nil, err
		}
		return s.controller.DeleteModelConfig(ctx, in.ProviderID, in.ModelID)
	case "set_default_model":
		var in struct {
			ProviderID string `json:"provider_id"`
			ModelID    string `json:"model_id"`
		}
		if err := decodeParams(params, &in); err != nil {
			return nil, err
		}
		return s.controller.SetDefaultModel(ctx, in.ProviderID, in.ModelID)
	case "set_model":
		var in struct {
			ProviderID string `json:"provider_id"`
			ModelID    string `json:"model_id"`
		}
		if err := decodeParams(params, &in); err != nil {
			return nil, err
		}
		modelInfo, contextWindow, err := s.controller.SetModelForSelectionResult(ctx, s.appSelection(clientID), in.ProviderID, in.ModelID)
		if err != nil {
			return nil, err
		}
		return map[string]any{
			"updated":        true,
			"context_window": contextWindow,
			"model_info":     modelInfo,
		}, nil
	case "provider_state":
		return s.controller.Providers(), nil
	case "new_provider_draft":
		return s.controller.NewProviderDraft(), nil
	case "memories":
		var in struct {
			SessionID id.ID `json:"session_id"`
		}
		if err := decodeParams(params, &in); err != nil {
			return nil, err
		}
		return s.controller.Memories(ctx, in.SessionID)
	case "save_memory":
		var in app.MemoryEdit
		if err := decodeParams(params, &in); err != nil {
			return nil, err
		}
		return s.controller.SaveMemory(ctx, in)
	case "delete_memory":
		var in struct {
			SessionID id.ID        `json:"session_id"`
			Scope     memory.Scope `json:"scope"`
			Name      string       `json:"name"`
		}
		if err := decodeParams(params, &in); err != nil {
			return nil, err
		}
		return s.controller.DeleteMemory(ctx, in.SessionID, in.Scope, in.Name)
	case "test_provider":
		var in app.ProviderDraft
		if err := decodeParams(params, &in); err != nil {
			return nil, err
		}
		return s.controller.TestProvider(ctx, in)
	case "reprobe_provider":
		var in struct {
			ProviderID string `json:"provider_id"`
		}
		if err := decodeParams(params, &in); err != nil {
			return nil, err
		}
		probe, providers, err := s.controller.ReprobeProvider(ctx, in.ProviderID)
		if err != nil {
			return nil, err
		}
		return s.preferencesAndState(ctx, clientID, map[string]any{"providers": providers, "probe": probe})
	case "save_provider":
		var in app.ProviderDraft
		if err := decodeParams(params, &in); err != nil {
			return nil, err
		}
		providers, err := s.controller.SaveProvider(ctx, in)
		if err != nil {
			return nil, err
		}
		return s.preferencesAndState(ctx, clientID, map[string]any{"providers": providers})
	case "delete_provider":
		var in struct {
			ProviderID string `json:"provider_id"`
		}
		if err := decodeParams(params, &in); err != nil {
			return nil, err
		}
		providers, err := s.controller.DeleteProvider(ctx, in.ProviderID)
		if err != nil {
			return nil, err
		}
		return s.preferencesAndState(ctx, clientID, map[string]any{"providers": providers})
	case "set_provider_enabled":
		var in struct {
			ProviderID string `json:"provider_id"`
			Enabled    bool   `json:"enabled"`
		}
		if err := decodeParams(params, &in); err != nil {
			return nil, err
		}
		providers, err := s.controller.SetProviderEnabled(in.ProviderID, in.Enabled)
		if err != nil {
			return nil, err
		}
		return s.preferencesAndState(ctx, clientID, map[string]any{"providers": providers})
	case "set_access_settings":
		var in accesssettings.Settings
		if err := decodeParams(params, &in); err != nil {
			return nil, err
		}
		if err := s.controller.SetAccessSettingsForSelection(ctx, s.appSelection(clientID), in); err != nil {
			return nil, err
		}
		state, err := s.stateForClient(ctx, clientID)
		if err != nil {
			return nil, err
		}
		return map[string]any{"access": state.Access}, nil
	default:
		return nil, fmt.Errorf("unknown method %q", method)
	}
}

func (s *Server) restartAfterShutdown(reason chat.CancelReason, hard bool) {
	started := time.Now()
	slog.Info("restart shutdown starting", "hard", hard, "reason", reason)
	done := make(chan error, 1)
	go func() {
		done <- s.controller.ShutdownWithCancelReason(context.Background(), reason)
	}()
	if hard {
		select {
		case err := <-done:
			if err != nil {
				slog.Error("shutdown for process restart", "error", err, "hard", hard)
				return
			}
			slog.Info("shutdown for process restart complete", "hard", hard, "elapsed_ms", time.Since(started).Milliseconds())
		case <-time.After(750 * time.Millisecond):
			slog.Warn("hard restart proceeding before shutdown completed", "elapsed_ms", time.Since(started).Milliseconds())
		}
	} else {
		if err := <-done; err != nil {
			slog.Error("shutdown for process restart", "error", err, "hard", hard)
			return
		}
		slog.Info("shutdown for process restart complete", "hard", hard, "elapsed_ms", time.Since(started).Milliseconds())
	}
	requestStarted := time.Now()
	if err := s.requestProcessRestart(); err != nil {
		slog.Error("request process restart", "error", err, "hard", hard)
		return
	}
	slog.Info("process restart requested", "hard", hard, "shutdown_elapsed_ms", time.Since(started).Milliseconds(), "request_elapsed_ms", time.Since(requestStarted).Milliseconds())
}

func (s *Server) requestProcessRestart() error {
	if s != nil && s.options.RequestProcessRestart != nil {
		return s.options.RequestProcessRestart()
	}
	time.AfterFunc(100*time.Millisecond, func() {
		process, err := os.FindProcess(os.Getpid())
		if err != nil {
			slog.Error("locate koder process for restart", "error", err)
			return
		}
		if err := process.Signal(syscall.SIGUSR1); err != nil {
			slog.Error("signal koder process for restart", "error", err)
		}
	})
	return nil
}

// preferencesAndState is the reply to a settings mutation: the saved
// preferences and the client's refreshed state, plus any extra fields.
func (s *Server) preferencesAndState(ctx context.Context, clientID string, extra map[string]any) (map[string]any, error) {
	preferences, err := s.controller.Preferences(ctx)
	if err != nil {
		return nil, err
	}
	state, err := s.stateForClient(ctx, clientID)
	if err != nil {
		return nil, err
	}
	reply := map[string]any{"preferences": preferences, "state": state}
	maps.Copy(reply, extra)
	return reply, nil
}

func (s *Server) stateForClient(ctx context.Context, clientID string) (app.State, error) {
	selection := s.clientSelection(clientID)
	if selection.SessionID == "" {
		return s.welcomeState(ctx, ""), nil
	}
	state, err := s.controller.StateForSelection(ctx, app.Selection{SessionID: selection.SessionID, ChatID: selection.ChatID})
	if err != nil {
		if exists, existsErr := s.sessionExists(ctx, selection.SessionID); existsErr == nil && !exists {
			s.clearClientSelection(clientID)
			return s.welcomeState(ctx, fmt.Sprintf("Session not found: %s", selection.SessionID)), nil
		}
		return app.State{}, err
	}
	s.setClientSelection(clientID, clientSelection{SessionID: state.Session.ID, ChatID: state.ActiveChatID})
	state, err = s.fillActiveTimelineForClient(ctx, state)
	if err != nil {
		return app.State{}, err
	}
	return trimStateTimelines(state, defaultTimelinePageSize), nil
}

func (s *Server) welcomeState(ctx context.Context, message string) app.State {
	sessionState, err := s.controller.Sessions(ctx)
	if err != nil {
		message = strings.TrimSpace(strings.Join([]string{message, err.Error()}, "\n"))
	}
	state := s.controller.State()
	return app.State{
		Sessions:         sessionState.Sessions,
		QuickChats:       sessionState.QuickChats,
		Theme:            state.Theme,
		TTS:              state.TTS,
		ProjectRoot:      firstNonEmpty(sessionState.ProjectRoot, state.ProjectRoot),
		Build:            state.Build,
		RestartNeeded:    state.RestartNeeded,
		RestartBuild:     state.RestartBuild,
		ScheduledJobs:    sessionState.ScheduledJobs,
		RunningProcesses: sessionState.RunningProcesses,
		Error:            strings.TrimSpace(message),
	}
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

func trimStateTimelines(state app.State, limit int) app.State {
	if limit <= 0 {
		return state
	}
	if len(state.Snapshots) > 0 {
		snapshots := make(map[id.ID]chat.Snapshot, len(state.Snapshots))
		for chatID, snapshot := range state.Snapshots {
			snapshots[chatID] = trimSnapshotTimeline(snapshot, limit)
		}
		state.Snapshots = snapshots
	}
	if state.Snapshot.Chat.ID != "" || len(state.Snapshot.Timeline) > 0 {
		state.Snapshot = trimSnapshotTimeline(state.Snapshot, limit)
	}
	if state.ActiveChatID != "" {
		if snapshot, ok := state.Snapshots[state.ActiveChatID]; ok {
			state.Snapshot = snapshot
		}
	}
	return state
}

func (s *Server) fillActiveTimelineForClient(ctx context.Context, state app.State) (app.State, error) {
	chatID := state.ActiveChatID
	if chatID == "" {
		return state, nil
	}
	snapshot, ok := state.Snapshots[chatID]
	if !ok {
		return state, nil
	}
	if len(snapshot.Timeline) > 0 || snapshot.TimelineLoadedAll {
		return state, nil
	}
	page, err := s.controller.TimelinePage(ctx, state.Session.ID, chatID, "", defaultTimelinePageSize, false)
	if err != nil {
		return app.State{}, err
	}
	snapshot = snapshotWithTimelinePage(snapshot, page)
	if snapshot.PendingUserInput > 0 {
		snapshot.Status = chat.StatusWaitingInput
		snapshot.StatusText = "Waiting for input"
		for index := range state.ChatStatuses {
			if state.ChatStatuses[index].ChatID != chatID {
				continue
			}
			state.ChatStatuses[index].Status = string(chat.StatusWaitingInput)
			state.ChatStatuses[index].StatusText = snapshot.StatusText
			state.ChatStatuses[index].Busy = true
			state.ChatStatuses[index].PendingUserInput = snapshot.PendingUserInput
			break
		}
	}
	state.Snapshots[chatID] = snapshot
	state.Snapshot = snapshot
	return state, nil
}

func snapshotWithTimelinePage(snapshot chat.Snapshot, page chat.TimelinePage) chat.Snapshot {
	snapshot.Timeline = page.Items
	snapshot.TimelineHasMore = page.HasMore
	snapshot.TimelineHasNewer = page.HasNewer
	snapshot.TimelineLoadedAll = page.LoadedAll
	snapshot.TimelineBefore = page.Before
	snapshot.TimelineAfter = page.After
	snapshot.PendingInputCalls = chat.PendingUserInputCalls(snapshot.Timeline)
	snapshot.PendingUserInput = len(snapshot.PendingInputCalls)
	return snapshot
}

func trimSnapshotTimeline(snapshot chat.Snapshot, limit int) chat.Snapshot {
	total := len(snapshot.Timeline)
	if total == 0 {
		snapshot.TimelineHasMore = snapshot.Chat.ID != "" && !snapshot.TimelineLoadedAll
		snapshot.TimelineHasNewer = false
		snapshot.TimelineBefore = ""
		snapshot.TimelineAfter = ""
		return snapshot
	}
	if limit <= 0 || total <= limit {
		snapshot.Timeline = slices.Clone(browserTimeline(snapshot.Timeline))
		if snapshot.TimelineHasMore {
			snapshot.TimelineLoadedAll = false
		} else {
			snapshot.TimelineLoadedAll = true
		}
		snapshot.TimelineBefore = snapshot.Timeline[0].ID
		snapshot.TimelineAfter = snapshot.Timeline[len(snapshot.Timeline)-1].ID
		return snapshot
	}
	start := total - limit
	snapshot.Timeline = slices.Clone(browserTimeline(snapshot.Timeline[start:]))
	snapshot.TimelineHasMore = true
	snapshot.TimelineHasNewer = false
	snapshot.TimelineLoadedAll = false
	snapshot.TimelineBefore = snapshot.Timeline[0].ID
	snapshot.TimelineAfter = snapshot.Timeline[len(snapshot.Timeline)-1].ID
	return snapshot
}

func (s *Server) sessionExists(ctx context.Context, sessionID id.ID) (bool, error) {
	state, err := s.controller.Sessions(ctx)
	if err != nil {
		return false, err
	}
	for _, session := range state.Sessions {
		if session.ID == sessionID {
			return true, nil
		}
	}
	for _, session := range state.QuickChats {
		if session.ID == sessionID {
			return true, nil
		}
	}
	return false, nil
}

func (s *Server) updateClientSelectionFromResult(clientID string, result any) {
	switch value := result.(type) {
	case app.State:
		s.setClientSelection(clientID, clientSelection{SessionID: value.Session.ID, ChatID: value.ActiveChatID})
	case rpcHello:
		if state, ok := value.State.(app.State); ok {
			s.setClientSelection(clientID, clientSelection{SessionID: state.Session.ID, ChatID: state.ActiveChatID})
		}
	}
}

func (s *Server) setClientSelection(clientID string, selection clientSelection) {
	if clientID == "" {
		return
	}
	if selection.SessionID == "" && selection.ChatID == "" {
		return
	}
	s.clientSelectionMu.Lock()
	s.clientSelections[clientID] = selection
	s.clientSelectionMu.Unlock()
}

func (s *Server) clearClientSelection(clientID string) {
	if clientID == "" {
		return
	}
	s.clientSelectionMu.Lock()
	delete(s.clientSelections, clientID)
	s.clientSelectionMu.Unlock()
}

func (s *Server) clientSelection(clientID string) clientSelection {
	s.clientSelectionMu.Lock()
	defer s.clientSelectionMu.Unlock()
	return s.clientSelections[clientID]
}

func (s *Server) appSelection(clientID string) app.Selection {
	selection := s.clientSelection(clientID)
	return app.Selection{SessionID: selection.SessionID, ChatID: selection.ChatID}
}

func (s *Server) deleteClientSelection(clientID string) {
	s.clientSelectionMu.Lock()
	delete(s.clientSelections, clientID)
	s.clientSelectionMu.Unlock()
}

type stateDelta struct {
	Session       any    `json:"session,omitempty"`
	Sessions      any    `json:"sessions,omitempty"`
	QuickChats    any    `json:"quick_chats,omitempty"`
	Chats         any    `json:"chats,omitempty"`
	ChatStatuses  any    `json:"chat_statuses,omitempty"`
	ActiveChatID  id.ID  `json:"active_chat_id,omitempty"`
	Access        any    `json:"access,omitempty"`
	Milestones    any    `json:"milestones,omitempty"`
	Tasks         any    `json:"tasks,omitempty"`
	TasksByKey    any    `json:"tasks_by_milestone,omitempty"`
	Workspace     any    `json:"workspace_status,omitempty"`
	ContextWindow int    `json:"context_window,omitempty"`
	ModelInfo     any    `json:"model_info,omitempty"`
	Theme         string `json:"theme,omitempty"`
	ProjectRoot   string `json:"project_root,omitempty"`
	Build         any    `json:"build,omitempty"`
	RestartNeeded bool   `json:"restart_needed,omitempty"`
	RestartBuild  any    `json:"restart_build,omitempty"`
	Error         string `json:"error,omitempty"`
}

type chatDelta struct {
	ChatID            id.ID                 `json:"chat_id"`
	Chat              any                   `json:"chat,omitempty"`
	Item              *domain.TimelineItem  `json:"item,omitempty"`
	ItemAppend        *assistantAppendDelta `json:"item_append,omitempty"`
	Timeline          []domain.TimelineItem `json:"timeline,omitempty"`
	Approvals         any                   `json:"approvals,omitempty"`
	PendingUserInput  *int                  `json:"pending_user_input"`
	PendingInputCalls []domain.ToolCall     `json:"pending_input_calls"`
	Queue             any                   `json:"queue,omitempty"`
	ExecProcesses     any                   `json:"exec_processes,omitempty"`
	CronJobs          any                   `json:"cron_jobs,omitempty"`
	Context           any                   `json:"context,omitempty"`
	TokenUsage        any                   `json:"token_usage,omitempty"`
	Status            string                `json:"status,omitempty"`
	StatusText        string                `json:"status_text,omitempty"`
	Retry             *chat.RetryWait       `json:"retry"`
	ModelSuggestion   *chat.ModelSuggestion `json:"model_suggestion"`
	Active            bool                  `json:"active"`
	ReplaceTimeline   bool                  `json:"replace_timeline,omitempty"`
	Error             string                `json:"error,omitempty"`
}

type assistantAppendDelta struct {
	ItemID         id.ID     `json:"item_id"`
	Seq            int64     `json:"seq,omitempty"`
	CreatedAt      time.Time `json:"created_at,omitzero"`
	UpdatedAt      time.Time `json:"updated_at,omitzero"`
	Text           string    `json:"text,omitempty"`
	Reasoning      string    `json:"reasoning,omitempty"`
	TextBytes      int       `json:"text_bytes,omitempty"`
	ReasoningBytes int       `json:"reasoning_bytes,omitempty"`
}

type websocketStreamCoalescer struct {
	interval  time.Duration
	lastWrite time.Time
	pending   *app.Event
}

func (c *websocketStreamCoalescer) add(now time.Time, event app.Event) []app.Event {
	if !isWebsocketStreamEvent(event) {
		ready := make([]app.Event, 0, 2)
		if pending, ok := c.flush(now); ok {
			ready = append(ready, pending)
		}
		return append(ready, event)
	}
	var ready []app.Event
	if c.pending != nil {
		if merged, ok := mergeWebsocketStreamEvents(*c.pending, event); ok {
			c.pending = &merged
			return nil
		}
		if pending, ok := c.flush(now); ok {
			ready = append(ready, pending)
		}
	}
	if c.lastWrite.IsZero() || now.Sub(c.lastWrite) >= c.interval {
		c.lastWrite = now
		return append(ready, event)
	}
	copyEvent := event
	c.pending = &copyEvent
	return ready
}

func (c *websocketStreamCoalescer) flush(now time.Time) (app.Event, bool) {
	if c.pending == nil {
		return app.Event{}, false
	}
	event := *c.pending
	c.pending = nil
	c.lastWrite = now
	return event, true
}

func (c *websocketStreamCoalescer) wait(now time.Time) (time.Duration, bool) {
	if c.pending == nil {
		return 0, false
	}
	wait := c.interval - now.Sub(c.lastWrite)
	if wait < 0 {
		wait = 0
	}
	return wait, true
}

func isWebsocketStreamEvent(event app.Event) bool {
	if event.Type != "chat_delta" {
		return false
	}
	delta, ok := event.Payload.(chatDelta)
	return ok && delta.ItemAppend != nil
}

func mergeWebsocketStreamEvents(current, next app.Event) (app.Event, bool) {
	currentDelta, currentOK := current.Payload.(chatDelta)
	nextDelta, nextOK := next.Payload.(chatDelta)
	if !currentOK || !nextOK || currentDelta.ItemAppend == nil || nextDelta.ItemAppend == nil ||
		currentDelta.ChatID != nextDelta.ChatID || currentDelta.ItemAppend.ItemID != nextDelta.ItemAppend.ItemID {
		return app.Event{}, false
	}
	merged := next
	mergedDelta := nextDelta
	mergedAppend := *nextDelta.ItemAppend
	mergedAppend.Text = currentDelta.ItemAppend.Text + mergedAppend.Text
	mergedAppend.Reasoning = currentDelta.ItemAppend.Reasoning + mergedAppend.Reasoning
	if mergedAppend.Seq == 0 {
		mergedAppend.Seq = currentDelta.ItemAppend.Seq
	}
	if mergedAppend.CreatedAt.IsZero() {
		mergedAppend.CreatedAt = currentDelta.ItemAppend.CreatedAt
	}
	if mergedAppend.UpdatedAt.IsZero() {
		mergedAppend.UpdatedAt = currentDelta.ItemAppend.UpdatedAt
	}
	mergedDelta.ItemAppend = &mergedAppend
	merged.Payload = mergedDelta
	return merged, true
}

func webEventFromControllerEvent(event app.Event) (app.Event, bool) {
	switch event.Type {
	case "chat_delta":
		update, ok := event.Payload.(chat.Update)
		if !ok {
			return app.Event{}, false
		}
		return app.Event{Seq: event.Seq, Type: "chat_delta", Payload: chatDeltaFromUpdate(update)}, true
	case "snapshot":
		state, ok := event.Payload.(app.State)
		if !ok {
			return app.Event{}, false
		}
		return app.Event{Seq: event.Seq, Type: "state_delta", Payload: stateDeltaFromState(state)}, true
	case "selection_delta":
		return app.Event{}, false
	default:
		return event, true
	}
}

func chatDeltaFromUpdate(update chat.Update) chatDelta {
	snapshot := update.Snapshot
	pendingUserInput := snapshot.PendingUserInput
	delta := chatDelta{
		ChatID:            snapshot.Chat.ID,
		PendingUserInput:  &pendingUserInput,
		PendingInputCalls: snapshot.PendingInputCalls,
		Status:            string(snapshot.Status),
		StatusText:        snapshot.StatusText,
		Retry:             snapshot.Retry,
		ModelSuggestion:   snapshot.ModelSuggestion,
		Active:            snapshot.Active,
		ReplaceTimeline:   update.ReplaceTimeline,
	}
	if delta.Status == "" && update.Status != "" {
		delta.Status = string(update.Status)
	}
	if delta.StatusText == "" {
		delta.StatusText = update.StatusText
	}
	if update.Event != nil && update.Event.Err != nil {
		delta.Error = update.Event.Err.Error()
	}
	if appendDelta, ok := assistantAppendFromUpdate(update); ok {
		delta.ItemAppend = &appendDelta
		return delta
	}
	delta.Chat = snapshot.Chat
	if update.ApprovalsChanged {
		delta.Approvals = snapshot.Approvals
	}
	if update.QueueChanged {
		delta.Queue = snapshot.QueuedInputs
	}
	if update.ContextChanged {
		delta.Context = snapshot.Context
	}
	if update.UsageChanged || (update.Event != nil && update.Event.Kind == domain.EventKindUsage) {
		delta.TokenUsage = snapshot.TokenUsage
	}
	if snapshot.ExecProcesses != nil {
		delta.ExecProcesses = snapshot.ExecProcesses
	}
	// An empty list is sent too, so the sidebar drops the last deleted job.
	if snapshot.CronJobs != nil {
		delta.CronJobs = snapshot.CronJobs
	}
	if update.ReplaceTimeline {
		delta.Timeline = browserTimeline(snapshot.Timeline)
	} else if item, ok := changedTimelineItem(update); ok {
		item, _ = browserTimelineItem(item)
		delta.Item = &item
	}
	return delta
}

func assistantAppendFromUpdate(update chat.Update) (assistantAppendDelta, bool) {
	if update.Event == nil {
		return assistantAppendDelta{}, false
	}
	if update.Event.Kind != domain.EventKindMessageDelta && update.Event.Kind != domain.EventKindReasoning {
		return assistantAppendDelta{}, false
	}
	item, ok := changedTimelineItem(update)
	if !ok || item.ID == "" {
		return assistantAppendDelta{}, false
	}
	delta := assistantAppendDelta{
		ItemID: item.ID, Seq: item.Seq, CreatedAt: item.CreatedAt, UpdatedAt: item.UpdatedAt,
	}
	if assistant, ok := item.Content.(domain.AssistantMessage); ok {
		delta.TextBytes = len(assistant.Text)
		delta.ReasoningBytes = len(assistant.Reasoning.Text)
	}
	if update.Event.Kind == domain.EventKindReasoning {
		delta.Reasoning = update.Event.Text
	} else {
		delta.Text = update.Event.Text
	}
	return delta, true
}

func changedTimelineItem(update chat.Update) (domain.TimelineItem, bool) {
	if update.Item.ID != "" {
		return update.Item, true
	}
	if update.Event != nil && update.Event.Item.ID != "" {
		if item, ok := snapshotTimelineItem(update.Snapshot.Timeline, update.Event.Item.ID); ok {
			return item, true
		}
		return update.Event.Item, true
	}
	if !update.TranscriptChanged {
		return domain.TimelineItem{}, false
	}
	timeline := update.Snapshot.Timeline
	if len(timeline) == 0 {
		return domain.TimelineItem{}, false
	}
	return timeline[len(timeline)-1], true
}

func snapshotTimelineItem(timeline []domain.TimelineItem, id id.ID) (domain.TimelineItem, bool) {
	for idx := len(timeline) - 1; idx >= 0; idx-- {
		if timeline[idx].ID == id {
			return timeline[idx], true
		}
	}
	return domain.TimelineItem{}, false
}

func stateDeltaFromState(state app.State) stateDelta {
	return stateDelta{
		Session:       state.Session,
		Sessions:      state.Sessions,
		QuickChats:    state.QuickChats,
		Chats:         state.Chats,
		ChatStatuses:  state.ChatStatuses,
		ActiveChatID:  state.ActiveChatID,
		Access:        state.Access,
		Milestones:    state.Milestones,
		Tasks:         state.Tasks,
		TasksByKey:    state.TasksByKey,
		Workspace:     state.Workspace,
		ContextWindow: state.ContextWindow,
		ModelInfo:     state.ModelInfo,
		Theme:         state.Theme,
		ProjectRoot:   state.ProjectRoot,
		Build:         state.Build,
		RestartNeeded: state.RestartNeeded,
		RestartBuild:  state.RestartBuild,
		Error:         state.Error,
	}
}

type projectFolderListing struct {
	Path    string   `json:"path"`
	Parent  string   `json:"parent,omitempty"`
	Folders []string `json:"folders"`
}

func browseProjectFolder(path string) (projectFolderListing, error) {
	path = strings.TrimSpace(path)
	if path == "" || path == "~" {
		home, err := os.UserHomeDir()
		if err != nil {
			return projectFolderListing{}, fmt.Errorf("resolve server home directory: %w", err)
		}
		path = home
	} else if strings.HasPrefix(path, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return projectFolderListing{}, fmt.Errorf("resolve server home directory: %w", err)
		}
		path = filepath.Join(home, strings.TrimPrefix(path, "~/"))
	}
	absPath, err := filepath.Abs(path)
	if err != nil {
		return projectFolderListing{}, fmt.Errorf("resolve project folder %q: %w", path, err)
	}
	absPath = filepath.Clean(absPath)
	entries, err := os.ReadDir(absPath)
	if err != nil {
		return projectFolderListing{}, fmt.Errorf("browse project folder %q: %w", absPath, err)
	}
	folders := make([]string, 0, len(entries))
	for _, entry := range entries {
		isDir := entry.IsDir()
		if !isDir && entry.Type()&os.ModeSymlink != 0 {
			info, statErr := os.Stat(filepath.Join(absPath, entry.Name()))
			isDir = statErr == nil && info.IsDir()
		}
		if isDir {
			folders = append(folders, entry.Name())
		}
	}
	slices.SortFunc(folders, func(a, b string) int {
		return strings.Compare(strings.ToLower(a), strings.ToLower(b))
	})
	parent := filepath.Dir(absPath)
	if parent == absPath {
		parent = ""
	}
	return projectFolderListing{Path: absPath, Parent: parent, Folders: folders}, nil
}

func rpcEstablishesSnapshotBaseline(method string, result any) bool {
	method = strings.TrimSpace(method)
	if method == "hello" || method == "get_state" {
		return true
	}
	if _, ok := result.(app.State); ok {
		return true
	}
	if hello, ok := result.(rpcHello); ok && hello.State != nil {
		return true
	}
	if value, ok := result.(map[string]any); ok {
		_, ok = value["state"]
		return ok
	}
	return false
}

func websocketUsesGlobalControllerEvent(typ string) bool {
	switch typ {
	case "chat_delta", "chats_delta", "planning_delta", "tasks_delta", "session_delta", "selection_delta", "workspace_delta", "git_delta", "snapshot":
		return false
	case "tts":
		return true
	default:
		return true
	}
}

type rpcHello struct {
	AssetHash string `json:"asset_hash"`
	ClientID  string `json:"client_id"`
	State     any    `json:"state"`
}

type rpcRequest struct {
	ID     any             `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
}

type httpRPCRequest struct {
	rpcRequest
	ClientID        string `json:"client_id"`
	SelectedSession id.ID  `json:"selected_session"`
	SelectedChat    id.ID  `json:"selected_chat"`
}

type rpcResponse struct {
	ID        any    `json:"id"`
	OK        bool   `json:"ok"`
	Result    any    `json:"result,omitempty"`
	Error     string `json:"error,omitempty"`
	ErrorCode string `json:"error_code,omitempty"`
}

const (
	websocketHeartbeatInterval = 15 * time.Second
	websocketStreamInterval    = 100 * time.Millisecond
	websocketReadLimit         = 1 << 20
)

// A write must finish within websocketWriteTimeout plus the time the
// message takes at websocketMinWriteRate. A large state on a slow link,
// such as a phone or a VPN, needs longer than a small event; with a fixed
// limit the client reconnected, asked for the state again, and never got
// it. Tests shorten both.
var (
	websocketWriteTimeout       = 5 * time.Second
	websocketMinWriteRate int64 = 128 << 10 // bytes per second
)

func websocketWriteDeadline(size int) time.Duration {
	return websocketWriteTimeout + time.Duration(int64(size)*int64(time.Second)/websocketMinWriteRate)
}

func decodeParams(raw json.RawMessage, out any) error {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	return json.Unmarshal(raw, out)
}

func decodeHTTPRPCRequest(r *http.Request) (httpRPCRequest, error) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return httpRPCRequest{}, fmt.Errorf("read rpc request: %w", err)
	}
	method := strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/rpc"), "/")
	if method != "" {
		return httpRPCRequest{
			rpcRequest: rpcRequest{Method: method, Params: paramsBody(body)},
			ClientID:   strings.TrimSpace(r.URL.Query().Get("client_id")),
			SelectedSession: id.ID(strings.TrimSpace(firstNonEmpty(
				r.URL.Query().Get("selected_session"),
				r.URL.Query().Get("session_id"),
				r.URL.Query().Get("session"),
			))),
			SelectedChat: id.ID(strings.TrimSpace(firstNonEmpty(
				r.URL.Query().Get("selected_chat"),
				r.URL.Query().Get("chat_id"),
				r.URL.Query().Get("chat"),
			))),
		}, nil
	}
	var req httpRPCRequest
	if len(bytesTrimSpace(body)) == 0 {
		return httpRPCRequest{}, fmt.Errorf("rpc request body is required")
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return httpRPCRequest{}, fmt.Errorf("decode rpc request: %w", err)
	}
	req.Method = strings.TrimSpace(req.Method)
	if req.Method == "" {
		return httpRPCRequest{}, fmt.Errorf("rpc method is required")
	}
	if len(req.Params) == 0 {
		req.Params = json.RawMessage(`{}`)
	}
	return req, nil
}

func paramsBody(body []byte) json.RawMessage {
	if len(bytesTrimSpace(body)) == 0 {
		return json.RawMessage(`{}`)
	}
	return json.RawMessage(body)
}

func bytesTrimSpace(value []byte) []byte {
	return []byte(strings.TrimSpace(string(value)))
}

func writeHTTPRPCResponse(w http.ResponseWriter, resp rpcResponse) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-cache")
	if !resp.OK {
		w.WriteHeader(http.StatusBadRequest)
	}
	_ = json.NewEncoder(w).Encode(resp)
}

func writeJSON(ctx context.Context, conn *websocket.Conn, mu *sync.Mutex, value any) (int, error) {
	mu.Lock()
	defer mu.Unlock()
	return writeJSONLocked(ctx, conn, value)
}

// writeJSONLocked writes one message; the caller holds the connection's
// write lock.
func writeJSONLocked(ctx context.Context, conn *websocket.Conn, value any) (int, error) {
	data, err := json.Marshal(value)
	if err != nil {
		return 0, err
	}
	writeCtx, cancel := context.WithTimeout(ctx, websocketWriteDeadline(len(data)))
	defer cancel()
	if err := conn.Write(writeCtx, websocket.MessageText, data); err != nil {
		return 0, err
	}
	return len(data), nil
}

func renderIndexHTML() string {
	return strings.ReplaceAll(indexHTML, assetHashPlaceholder, currentAssetHash)
}

func mustReadAsset(path string) string {
	data, err := fs.ReadFile(webAssets, path)
	if err != nil {
		panic(fmt.Sprintf("read embedded web asset %s: %v", path, err))
	}
	return string(data)
}

func computeAssetHash(assets fs.FS) string {
	h := sha256.New()
	_ = fs.WalkDir(assets, "assets", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := fs.ReadFile(assets, path)
		if err != nil {
			return err
		}
		if strings.HasSuffix(path, ".html") {
			data = []byte(strings.ReplaceAll(string(data), assetHashPlaceholder, ""))
		}
		_, _ = h.Write([]byte{0})
		_, _ = h.Write([]byte(path))
		_, _ = h.Write([]byte{0})
		_, _ = h.Write(data)
		return nil
	})
	sum := h.Sum(nil)
	return hex.EncodeToString(sum[:16])
}

// OpenBrowser opens url with the platform's default browser.
func OpenBrowser(url string) error {
	url = strings.TrimSpace(url)
	if url == "" {
		return fmt.Errorf("url is empty")
	}
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", url)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", url)
	default:
		cmd = exec.Command("xdg-open", url)
	}
	return cmd.Start()
}
