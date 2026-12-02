package webui

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// The file tree marks git-ignored entries so the browser can dim them.
// Tracked and untracked-but-not-ignored entries stay unmarked, and a nested
// listing inside an ignored directory marks its children too.
func TestFileTreeMarksGitIgnoredEntries(t *testing.T) {
	workdir := t.TempDir()
	runGit(t, workdir, "init")
	write := func(rel, body string) {
		full := filepath.Join(workdir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("mkdir for %s: %v", rel, err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}
	write(".gitignore", "node_modules/\n*.log\n")
	write("keep.go", "package main\n")
	write("debug.log", "noise\n")
	write("node_modules/dep/index.js", "module.exports = {}\n")

	ctrl := newTestControllerWithWorkdir(t, workdir)
	state := selectedTestState(t, ctrl)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	srv, err := Start(ctx, ctrl, Options{Bind: "127.0.0.1:0", NoOpenBrowser: true})
	if err != nil {
		t.Fatalf("start server: %v", err)
	}

	base := srv.URL() + "/api/sessions/" + string(state.Session.ID) + "/files/tree"
	ignored := func(path string) map[string]bool {
		resp, err := http.Get(base + path)
		if err != nil {
			t.Fatalf("get tree%s: %v", path, err)
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("tree%s status %d", path, resp.StatusCode)
		}
		var tree fileTreeResponse
		if err := json.NewDecoder(resp.Body).Decode(&tree); err != nil {
			t.Fatalf("decode tree%s: %v", path, err)
		}
		out := make(map[string]bool, len(tree.Entries))
		for _, e := range tree.Entries {
			out[e.Name] = e.Ignored
		}
		return out
	}

	root := ignored("")
	for _, name := range []string{"debug.log", "node_modules"} {
		if !root[name] {
			t.Fatalf("expected %q marked ignored at root: %#v", name, root)
		}
	}
	for _, name := range []string{"keep.go", ".gitignore"} {
		if root[name] {
			t.Fatalf("expected %q not ignored at root: %#v", name, root)
		}
	}
	if _, ok := root["keep.go"]; !ok {
		t.Fatalf("root listing missing keep.go: %#v", root)
	}

	// A listing inside the ignored directory marks its children too.
	nested := ignored("?path=node_modules/dep")
	if !nested["index.js"] {
		t.Fatalf("expected node_modules/dep/index.js marked ignored: %#v", nested)
	}

	// Sanity: a non-git directory leaves every entry unmarked.
	plain := t.TempDir()
	if err := os.WriteFile(filepath.Join(plain, "a.log"), []byte("x"), 0o644); err != nil {
		t.Fatalf("write plain: %v", err)
	}
	plainEntries := []fileTreeEntry{{Name: "a.log", Path: "a.log"}}
	markGitIgnoredEntries(context.Background(), plain, plainEntries)
	if slices.ContainsFunc(plainEntries, func(e fileTreeEntry) bool { return e.Ignored }) {
		t.Fatalf("non-git dir should mark nothing ignored: %#v", plainEntries)
	}
}
