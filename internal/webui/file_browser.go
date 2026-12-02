package webui

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"mime"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/lkarlslund/koder/internal/app"
	"github.com/lkarlslund/koder/internal/chat"
	"github.com/lkarlslund/koder/internal/id"
	"github.com/lkarlslund/koder/internal/workspace"
)

const (
	fileBrowserAssetPath     = "assets/files.html"
	maxFileTreeEntries       = 2000
	maxFileBrowserFileBytes  = 2 << 20
	fileBrowserBinaryPreview = 8192
)

var fileBrowserHTML = mustReadAsset(fileBrowserAssetPath)

type fileTreeEntry struct {
	Name     string `json:"name"`
	Path     string `json:"path"`
	Dir      bool   `json:"dir"`
	Size     int64  `json:"size,omitempty"`
	Modified string `json:"modified,omitempty"`
	// Ignored is true when git ignores this path, so the browser can dim it.
	Ignored bool `json:"ignored,omitempty"`
}

type fileTreeResponse struct {
	SessionID   id.ID           `json:"session_id"`
	ProjectRoot string          `json:"project_root"`
	Path        string          `json:"path"`
	Entries     []fileTreeEntry `json:"entries"`
	Truncated   bool            `json:"truncated,omitempty"`
}

type fileContentResponse struct {
	SessionID   id.ID  `json:"session_id"`
	ProjectRoot string `json:"project_root"`
	Path        string `json:"path"`
	Name        string `json:"name"`
	Language    string `json:"language,omitempty"`
	MIME        string `json:"mime,omitempty"`
	Size        int64  `json:"size"`
	Modified    string `json:"modified,omitempty"`
	Content     string `json:"content,omitempty"`
	Binary      bool   `json:"binary,omitempty"`
	Image       bool   `json:"image,omitempty"`
	// PDF is set for a PDF; the preview reads it from the raw endpoint.
	PDF      bool `json:"pdf,omitempty"`
	TooLarge bool `json:"too_large,omitempty"`
	Markdown bool `json:"markdown,omitempty"`
	// Wikilinks maps each [[target]] in a Markdown file to the file it opens.
	Wikilinks map[string]string `json:"wikilinks,omitempty"`
	// Obsidian is set for a note in an Obsidian vault, with its settings.
	Obsidian *obsidianNote `json:"obsidian,omitempty"`
}

type fileSendRequest struct {
	ChatID         id.ID  `json:"chat_id"`
	Path           string `json:"path"`
	Text           string `json:"text,omitempty"`
	IncludeContent bool   `json:"include_content,omitempty"`
	Steer          bool   `json:"steer,omitempty"`
}

func renderFileBrowserHTML() string {
	return strings.ReplaceAll(fileBrowserHTML, assetHashPlaceholder, currentAssetHash)
}

func fileBrowserSessionFromPath(rawPath string) (id.ID, bool) {
	parts := strings.Split(strings.Trim(strings.TrimSpace(rawPath), "/"), "/")
	if len(parts) != 3 || parts[0] != "s" || parts[2] != "files" || strings.TrimSpace(parts[1]) == "" {
		return "", false
	}
	return id.ID(strings.TrimSpace(parts[1])), true
}

func (s *Server) handleSessionFilesAPI(w http.ResponseWriter, r *http.Request, sessionID id.ID, parts []string) {
	if len(parts) != 1 {
		http.NotFound(w, r)
		return
	}
	switch parts[0] {
	case "upload", "move", "delete", "mkdir":
		s.handleSessionFileMutation(w, r, sessionID, parts[0])
	case "tree":
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		s.handleSessionFileTree(w, r, sessionID)
	case "read":
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		s.handleSessionFileRead(w, r, sessionID)
	case "raw":
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		s.handleSessionFileRaw(w, r, sessionID)
	case "download":
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		s.handleSessionFileDownload(w, r, sessionID)
	case "send":
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		s.handleSessionFileSend(w, r, sessionID)
	default:
		http.NotFound(w, r)
	}
}

func (s *Server) handleSessionFileTree(w http.ResponseWriter, r *http.Request, sessionID id.ID) {
	root, rel, full, err := s.sessionFilePath(r.Context(), sessionID, r.URL.Query().Get("path"), id.ID(r.URL.Query().Get("chat")))
	if err != nil {
		writeFileBrowserError(w, err)
		return
	}
	info, err := os.Stat(full)
	if err != nil {
		writeFileBrowserError(w, fmt.Errorf("stat path: %w", err))
		return
	}
	if !info.IsDir() {
		http.Error(w, "path is not a directory", http.StatusBadRequest)
		return
	}
	entries, truncated, err := readFileTreeEntries(full, rel)
	if err != nil {
		writeFileBrowserError(w, err)
		return
	}
	markGitIgnoredEntries(r.Context(), root, entries)
	writeFileBrowserJSON(w, r, fileTreeResponse{
		SessionID:   sessionID,
		ProjectRoot: root,
		Path:        rel,
		Entries:     entries,
		Truncated:   truncated,
	})
}

func (s *Server) handleSessionFileRead(w http.ResponseWriter, r *http.Request, sessionID id.ID) {
	root, rel, full, err := s.sessionFilePath(r.Context(), sessionID, r.URL.Query().Get("path"), id.ID(r.URL.Query().Get("chat")))
	if err != nil {
		writeFileBrowserError(w, err)
		return
	}
	info, err := os.Stat(full)
	if err != nil {
		writeFileBrowserError(w, fmt.Errorf("stat path: %w", err))
		return
	}
	if info.IsDir() {
		http.Error(w, "path is a directory", http.StatusBadRequest)
		return
	}
	resp := fileContentResponse{
		SessionID:   sessionID,
		ProjectRoot: root,
		Path:        rel,
		Name:        info.Name(),
		Language:    languageForFile(rel),
		Size:        info.Size(),
		Modified:    info.ModTime().Format(timeFormatRFC3339()),
		Markdown:    isMarkdownFile(rel),
	}
	mimeType, err := detectFileBrowserMIME(full, rel)
	if err != nil {
		writeFileBrowserError(w, err)
		return
	}
	resp.MIME = mimeType
	resp.Image = isFileBrowserImageMIME(mimeType)
	resp.PDF = isFileBrowserPDFMIME(mimeType)
	if resp.Image || resp.PDF {
		writeFileBrowserJSON(w, r, resp)
		return
	}
	if info.Size() > maxFileBrowserFileBytes {
		resp.TooLarge = true
		writeFileBrowserJSON(w, r, resp)
		return
	}
	data, err := os.ReadFile(full)
	if err != nil {
		writeFileBrowserError(w, fmt.Errorf("read file: %w", err))
		return
	}
	if looksBinary(data) {
		resp.Binary = true
		writeFileBrowserJSON(w, r, resp)
		return
	}
	resp.Content = string(data)
	if resp.Markdown {
		resp.Wikilinks = resolveWikilinks(root, rel, resp.Content)
		resp.Obsidian = detectObsidianNote(root, rel, resp.Content)
	}
	writeFileBrowserJSON(w, r, resp)
}

func (s *Server) handleSessionFileRaw(w http.ResponseWriter, r *http.Request, sessionID id.ID) {
	_, rel, full, err := s.sessionFilePath(r.Context(), sessionID, r.URL.Query().Get("path"), id.ID(r.URL.Query().Get("chat")))
	if err != nil {
		writeFileBrowserError(w, err)
		return
	}
	file, err := os.Open(full)
	if err != nil {
		writeFileBrowserError(w, fmt.Errorf("open file: %w", err))
		return
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		writeFileBrowserError(w, fmt.Errorf("stat file: %w", err))
		return
	}
	if !info.Mode().IsRegular() {
		http.Error(w, "path is not a regular file", http.StatusBadRequest)
		return
	}
	mimeType := detectOpenFileBrowserMIME(file, rel)
	if !isFileBrowserImageMIME(mimeType) && !isFileBrowserPDFMIME(mimeType) {
		http.Error(w, "file is not a supported image or PDF", http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", mimeType)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "no-cache")
	http.ServeContent(w, r, info.Name(), info.ModTime(), file)
}

func (s *Server) handleSessionFileDownload(w http.ResponseWriter, r *http.Request, sessionID id.ID) {
	_, rel, full, err := s.sessionFilePath(r.Context(), sessionID, r.URL.Query().Get("path"), id.ID(r.URL.Query().Get("chat")))
	if err != nil {
		writeFileBrowserError(w, err)
		return
	}
	file, err := os.Open(full)
	if err != nil {
		writeFileBrowserError(w, fmt.Errorf("open file: %w", err))
		return
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		writeFileBrowserError(w, fmt.Errorf("stat file: %w", err))
		return
	}
	if !info.Mode().IsRegular() {
		http.Error(w, "path is not a regular file", http.StatusBadRequest)
		return
	}
	mimeType := detectOpenFileBrowserMIME(file, rel)
	if strings.TrimSpace(mimeType) == "" {
		mimeType = "application/octet-stream"
	}
	disposition := "attachment"
	if r.URL.Query().Get("inline") == "1" {
		// Opened directly in a tab: the CSP sandbox gives the document an
		// opaque origin and no scripts, so a project's HTML or SVG cannot
		// act as Koder.
		disposition = "inline"
		w.Header().Set("Content-Security-Policy", "sandbox")
	}
	w.Header().Set("Content-Type", mimeType)
	w.Header().Set("Content-Disposition", mime.FormatMediaType(disposition, map[string]string{"filename": info.Name()}))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "no-cache")
	http.ServeContent(w, r, info.Name(), info.ModTime(), file)
}

func (s *Server) handleSessionFileSend(w http.ResponseWriter, r *http.Request, sessionID id.ID) {
	var req fileSendRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeFileBrowserError(w, fmt.Errorf("decode request: %w", err))
		return
	}
	req.Path = strings.TrimSpace(req.Path)
	if req.ChatID == "" {
		writeFileBrowserError(w, fmt.Errorf("chat_id is required"))
		return
	}
	if req.Path == "" {
		writeFileBrowserError(w, fmt.Errorf("path is required"))
		return
	}
	message, err := s.fileBrowserPromptForSend(r.Context(), sessionID, req)
	if err != nil {
		writeFileBrowserError(w, err)
		return
	}
	kind := chat.QueueKindUser
	if req.Steer {
		kind = chat.QueueKindSteer
	}
	if err := s.controller.SendPromptWithKindSelection(r.Context(), app.Selection{SessionID: sessionID, ChatID: req.ChatID}, kind, message, nil); err != nil {
		writeFileBrowserError(w, err)
		return
	}
	writeFileBrowserJSON(w, r, map[string]bool{"queued": true})
}

func (s *Server) fileBrowserPromptForSend(ctx context.Context, sessionID id.ID, req fileSendRequest) (string, error) {
	root, rel, full, err := s.sessionFilePath(ctx, sessionID, req.Path, req.ChatID)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(full)
	if err != nil {
		return "", fmt.Errorf("stat path: %w", err)
	}
	if info.IsDir() {
		return "", fmt.Errorf("path is a directory")
	}
	cleanPath := rel
	if cleanPath == "" {
		cleanPath = req.Path
	}
	if text := strings.TrimSpace(req.Text); text != "" {
		return "Use this selection from `" + cleanPath + "`:\n\n```text\n" + text + "\n```", nil
	}
	if !req.IncludeContent {
		return "Please inspect and use `" + cleanPath + "` in the session project rooted at `" + root + "`.", nil
	}
	if info.Size() > maxFileBrowserFileBytes {
		return "Please inspect and use `" + cleanPath + "`. It is too large to include inline.", nil
	}
	data, err := os.ReadFile(full)
	if err != nil {
		return "", fmt.Errorf("read file: %w", err)
	}
	if looksBinary(data) {
		return "Please inspect and use binary file `" + cleanPath + "` in the session project.", nil
	}
	lang := languageForFile(cleanPath)
	fence := "```"
	if lang != "" {
		fence += lang
	}
	return "Use this file content from `" + cleanPath + "`:\n\n" + fence + "\n" + string(data) + "\n```", nil
}

func (s *Server) sessionFilePath(ctx context.Context, sessionID id.ID, rawRel string, chatID id.ID) (string, string, string, error) {
	root, err := s.controller.CheckoutRootForSelection(ctx, app.Selection{SessionID: sessionID, ChatID: chatID})
	if err != nil {
		return "", "", "", err
	}
	root = strings.TrimSpace(root)
	if root == "" {
		return "", "", "", fmt.Errorf("session has no project root")
	}
	rel, err := cleanFileBrowserPath(rawRel)
	if err != nil {
		return "", "", "", err
	}
	full, err := resolveFileBrowserPath(root, rel)
	if err != nil {
		return "", "", "", err
	}
	return root, rel, full, nil
}

func cleanFileBrowserPath(raw string) (string, error) {
	value := strings.TrimSpace(strings.ReplaceAll(raw, "\\", "/"))
	value = strings.TrimPrefix(value, "/")
	if value == "" {
		return "", nil
	}
	clean := path.Clean(value)
	if clean == "." {
		return "", nil
	}
	if clean == ".." || strings.HasPrefix(clean, "../") {
		return "", fmt.Errorf("path escapes project root")
	}
	return clean, nil
}

func resolveFileBrowserPath(root, rel string) (string, error) {
	rootAbs, err := filepath.Abs(root)
	if err != nil {
		return "", fmt.Errorf("resolve project root: %w", err)
	}
	fullAbs, err := filepath.Abs(filepath.Join(rootAbs, filepath.FromSlash(rel)))
	if err != nil {
		return "", fmt.Errorf("resolve path: %w", err)
	}
	if evaluated, err := filepath.EvalSymlinks(fullAbs); err == nil {
		fullAbs = evaluated
	}
	rootEval := rootAbs
	if evaluated, err := filepath.EvalSymlinks(rootAbs); err == nil {
		rootEval = evaluated
	}
	relative, err := filepath.Rel(rootEval, fullAbs)
	if err != nil {
		return "", fmt.Errorf("resolve relative path: %w", err)
	}
	if relative == ".." || strings.HasPrefix(relative, ".."+string(os.PathSeparator)) || filepath.IsAbs(relative) {
		return "", fmt.Errorf("path escapes project root")
	}
	return fullAbs, nil
}

func readFileTreeEntries(dir, rel string) ([]fileTreeEntry, bool, error) {
	dirEntries, err := os.ReadDir(dir)
	if err != nil {
		return nil, false, fmt.Errorf("read directory: %w", err)
	}
	truncated := len(dirEntries) > maxFileTreeEntries
	if truncated {
		dirEntries = dirEntries[:maxFileTreeEntries]
	}
	entries := make([]fileTreeEntry, 0, len(dirEntries))
	for _, entry := range dirEntries {
		info, err := entry.Info()
		if err != nil {
			continue
		}
		entryPath := entry.Name()
		if rel != "" {
			entryPath = rel + "/" + entry.Name()
		}
		entries = append(entries, fileTreeEntry{
			Name:     entry.Name(),
			Path:     entryPath,
			Dir:      entry.IsDir(),
			Size:     info.Size(),
			Modified: info.ModTime().Format(timeFormatRFC3339()),
		})
	}
	slices.SortFunc(entries, func(a, b fileTreeEntry) int {
		if a.Dir != b.Dir {
			if a.Dir {
				return -1
			}
			return 1
		}
		return strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name))
	})
	return entries, truncated, nil
}

// markGitIgnoredEntries sets Ignored on the tree entries that git ignores,
// using one `git check-ignore` call for the whole listing. A directory that
// is not a git work tree, or a missing git, leaves every entry unmarked.
func markGitIgnoredEntries(ctx context.Context, root string, entries []fileTreeEntry) {
	if len(entries) == 0 || strings.TrimSpace(root) == "" {
		return
	}
	var input strings.Builder
	for _, entry := range entries {
		// check-ignore wants paths relative to the work tree; entry.Path
		// already is, since the browser root is the work tree.
		input.WriteString(entry.Path)
		input.WriteByte(0)
	}
	cmd := exec.CommandContext(ctx, "git", "check-ignore", "-z", "--stdin")
	cmd.Dir = root
	cmd.Env = workspace.ReadOnlyGitEnv()
	cmd.Stdin = strings.NewReader(input.String())
	output, err := cmd.Output()
	if err != nil {
		// Exit code 1 means nothing was ignored; anything else (not a repo,
		// no git) means we cannot tell, so leave every entry unmarked.
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 {
			return
		}
	}
	ignored := make(map[string]bool)
	for _, p := range strings.Split(string(output), "\x00") {
		if p != "" {
			ignored[p] = true
		}
	}
	for i := range entries {
		if ignored[entries[i].Path] {
			entries[i].Ignored = true
		}
	}
}

func looksBinary(data []byte) bool {
	if len(data) > fileBrowserBinaryPreview {
		data = data[:fileBrowserBinaryPreview]
		// The cut can split a multi-byte character; drop its first bytes.
		for i := 1; i < utf8.UTFMax && i <= len(data); i++ {
			if utf8.RuneStart(data[len(data)-i]) {
				if !utf8.FullRune(data[len(data)-i:]) {
					data = data[:len(data)-i]
				}
				break
			}
		}
	}
	if len(data) == 0 {
		return false
	}
	if strings.Contains(string(data), "\x00") {
		return true
	}
	return !utf8.Valid(data)
}

func detectFileBrowserMIME(full, rel string) (string, error) {
	file, err := os.Open(full)
	if err != nil {
		return "", fmt.Errorf("open file: %w", err)
	}
	defer func() { _ = file.Close() }()
	return detectOpenFileBrowserMIME(file, rel), nil
}

func detectOpenFileBrowserMIME(file *os.File, rel string) string {
	extMIME := strings.TrimSpace(mime.TypeByExtension(strings.ToLower(filepath.Ext(rel))))
	if isFileBrowserImageMIME(extMIME) {
		return extMIME
	}
	var sniff [512]byte
	n, _ := file.ReadAt(sniff[:], 0)
	if n == 0 {
		return extMIME
	}
	detected := http.DetectContentType(sniff[:n])
	if detected == "application/octet-stream" && extMIME != "" {
		return extMIME
	}
	if detected != "" {
		return detected
	}
	return extMIME
}

func isFileBrowserImageMIME(mimeType string) bool {
	normalized := strings.ToLower(strings.TrimSpace(strings.Split(mimeType, ";")[0]))
	return strings.HasPrefix(normalized, "image/")
}

func isFileBrowserPDFMIME(mimeType string) bool {
	return strings.EqualFold(strings.TrimSpace(strings.Split(mimeType, ";")[0]), "application/pdf")
}

func isMarkdownFile(name string) bool {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".md", ".markdown", ".mdown", ".mkd":
		return true
	default:
		return false
	}
}

func languageForFile(name string) string {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".go":
		return "go"
	case ".js", ".mjs", ".cjs":
		return "javascript"
	case ".ts", ".tsx":
		return "typescript"
	case ".jsx":
		return "javascript"
	case ".json":
		return "json"
	case ".md", ".markdown", ".mdown", ".mkd":
		return "markdown"
	case ".html", ".htm":
		return "xml"
	case ".css":
		return "css"
	case ".sh", ".bash", ".zsh":
		return "bash"
	case ".py":
		return "python"
	case ".rs":
		return "rust"
	case ".java":
		return "java"
	case ".c", ".h":
		return "c"
	case ".cc", ".cpp", ".cxx", ".hh", ".hpp":
		return "cpp"
	case ".yaml", ".yml":
		return "yaml"
	case ".toml":
		return "toml"
	case ".xml":
		return "xml"
	case ".sql":
		return "sql"
	default:
		return ""
	}
}

func writeFileBrowserJSON(w http.ResponseWriter, r *http.Request, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-cache")
	if r.Method == http.MethodHead {
		return
	}
	_ = json.NewEncoder(w).Encode(value)
}

func writeFileBrowserError(w http.ResponseWriter, err error) {
	status := http.StatusBadRequest
	if errors.Is(err, fs.ErrNotExist) {
		status = http.StatusNotFound
	}
	http.Error(w, err.Error(), status)
}

func timeFormatRFC3339() string {
	return "2006-01-02T15:04:05Z07:00"
}
