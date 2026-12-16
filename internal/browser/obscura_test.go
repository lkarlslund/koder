package browser

import (
	"context"
	"net/http"
	"os/exec"
	"testing"
	"time"
)

// TestObscuraServerStartsAndStops starts a real obscura serve endpoint,
// confirms it answers DevTools discovery, and confirms Stop ends it.
func TestObscuraServerStartsAndStops(t *testing.T) {
	if _, err := exec.LookPath(obscuraExecutable); err != nil {
		t.Skip("obscura binary not on PATH")
	}
	server, err := startObscuraServer(context.Background(), "", false)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.Get(server.Address() + "/json/version")
	if err != nil {
		server.Stop()
		t.Fatalf("obscura DevTools endpoint unreachable: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		server.Stop()
		t.Fatalf("obscura /json/version status = %d", resp.StatusCode)
	}

	server.Stop()
	// After Stop the endpoint must stop answering.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		client := http.Client{Timeout: 300 * time.Millisecond}
		if _, err := client.Get(server.Address() + "/json/version"); err != nil {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatal("obscura endpoint still answered after Stop")
}

// TestObscuraServerMissingBinaryErrors reports a clear error when the named
// binary does not exist, instead of hanging.
func TestObscuraServerMissingBinaryErrors(t *testing.T) {
	if _, err := startObscuraServer(context.Background(), "obscura-does-not-exist", false); err == nil {
		t.Fatal("expected an error for a missing obscura binary")
	}
}
