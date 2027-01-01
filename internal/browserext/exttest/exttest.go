// Package exttest starts Chromium with Koder's Chrome extension for tests.
package exttest

import (
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/lkarlslund/koder/internal/browserext"
)

// Token is the pairing token of the relay Chromium returns.
const Token = "test-token"

// Browser is a Chromium started by Chromium.
type Browser struct {
	// DevToolsPort is a DevTools port of Chromium's own, for tests to see
	// its tabs independently of the extension.
	DevToolsPort string
	// RestartKoder stands for Koder restarting: it stops serving the relay
	// and serves next at the same address, where the extension must find
	// it again.
	RestartKoder func(next *browserext.Relay)
}

// Chromium starts Chromium with its own throwaway profile and the extension
// loaded, pointed at relay through an HTTP test server, and waits until the
// extension has connected. It skips the test unless KODER_BROWSER_TEST is
// set. Branded Chrome no longer loads extensions from the command line;
// Chromium does, so it runs Chromium, or KODER_EXTENSION_CHROMIUM.
// startURL is the tab Chromium opens with, standing for the user's own tab.
func Chromium(t *testing.T, relay *browserext.Relay, startURL string) Browser {
	t.Helper()
	if os.Getenv("KODER_BROWSER_TEST") == "" {
		t.Skip("set KODER_BROWSER_TEST=1 to run the Chromium extension test")
	}
	executable := os.Getenv("KODER_EXTENSION_CHROMIUM")
	if executable == "" {
		executable = "chromium"
	}
	executable, err := exec.LookPath(executable)
	if err != nil {
		t.Skip("Chromium is not installed")
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := listener.Addr().String()
	server := &http.Server{Handler: relay}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })
	koderURL := "http://" + addr

	// Chromium's helper processes can still be writing to the profile just
	// after the browser is killed, so it is removed with retries rather than
	// by t.TempDir.
	root, err := os.MkdirTemp("", "koder-extension-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for range 20 {
			if os.RemoveAll(root) == nil {
				return
			}
			time.Sleep(100 * time.Millisecond)
		}
	})
	extDir := filepath.Join(root, "extension")
	if err := browserext.WriteDir(extDir, koderURL, Token); err != nil {
		t.Fatal(err)
	}
	// Branded Chrome ignores --load-extension; it loads an unpacked
	// extension only when asked over a DevTools pipe.
	branded := strings.Contains(filepath.Base(executable), "google-chrome")
	args := []string{
		"--user-data-dir=" + filepath.Join(root, "profile"),
		"--no-first-run", "--no-default-browser-check", "--disable-sync",
		"--no-sandbox", "--disable-dev-shm-usage", "--disable-popup-blocking",
		"--remote-debugging-port=0",
	}
	if branded {
		args = append(args, "--remote-debugging-pipe", "--enable-unsafe-extension-debugging")
	} else {
		args = append(args, "--load-extension="+extDir, "--disable-extensions-except="+extDir)
	}
	if os.Getenv("KODER_EXTENSION_HEADED") == "" {
		args = append(args, "--headless=new")
	}
	if startURL == "" {
		startURL = "about:blank"
	}
	args = append(args, startURL)
	cmd := exec.Command(executable, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if os.Getenv("KODER_EXTENSION_CHROME_LOG") != "" {
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	}
	var pipe *devtoolsPipe
	if branded {
		var err error
		pipe, err = newDevtoolsPipe(cmd)
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		_, _ = cmd.Process.Wait()
	})
	if pipe != nil {
		pipe.started()
		if err := pipe.loadUnpacked(extDir); err != nil {
			t.Fatalf("load the extension into Chrome: %v", err)
		}
		// Chrome quits when its end of the pipe closes, which would happen
		// when the files are collected.
		t.Cleanup(func() { _ = pipe.toChrome.Close() })
	}
	deadline := time.Now().Add(30 * time.Second)
	for !relay.Info().Connected {
		if time.Now().After(deadline) {
			t.Fatalf("the extension did not connect: %+v", relay.Info())
		}
		time.Sleep(100 * time.Millisecond)
	}
	current := relay
	browser := Browser{RestartKoder: func(next *browserext.Relay) {
		t.Helper()
		// Closing the server leaves its WebSockets open; a Koder that
		// exits closes them.
		_ = server.Close()
		current.Close()
		current = next
		var listener net.Listener
		var err error
		for range 50 {
			if listener, err = net.Listen("tcp", addr); err == nil {
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
		if err != nil {
			t.Fatalf("listen at %s again: %v", addr, err)
		}
		server = &http.Server{Handler: next}
		go func() { _ = server.Serve(listener) }()
	}}
	for browser.DevToolsPort == "" {
		data, err := os.ReadFile(filepath.Join(root, "profile", "DevToolsActivePort"))
		if err == nil {
			browser.DevToolsPort, _, _ = strings.Cut(string(data), "\n")
		}
		if time.Now().After(deadline) {
			t.Fatal("Chromium did not write DevToolsActivePort")
		}
		time.Sleep(50 * time.Millisecond)
	}
	return browser
}
