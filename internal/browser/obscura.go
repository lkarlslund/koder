package browser

import (
	"context"
	"fmt"
	"github.com/lkarlslund/koder/internal/config"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// obscuraExecutable is the Obscura binary name resolved on PATH when no
// explicit path is configured.
const obscuraExecutable = "obscura"

// obscuraServer is a running `obscura serve` Chrome DevTools endpoint that
// Koder attaches to like a running Chrome. Koder owns the process and stops
// it with the browser.
type obscuraServer struct {
	cmd      *exec.Cmd
	address  string
	readyDir string
	done     chan struct{} // closed once the process has been reaped
	waitErr  error
	stopOnce sync.Once
}

// startObscuraServer launches `obscura serve` on a loopback port and waits
// until it publishes its address, so the caller can attach to it. It allows
// loopback and file access so Koder can drive it the same way it drives a
// sandboxed Chrome, and binds to 127.0.0.1 so nothing off the machine can
// reach it.
func startObscuraServer(ctx context.Context, executable string, stealth bool) (*obscuraServer, error) {
	executable = strings.TrimSpace(executable)
	if executable == "" {
		executable = obscuraExecutable
	}
	resolved, err := exec.LookPath(executable)
	if err != nil {
		return nil, fmt.Errorf("obscura browser needs the %q binary: %w", executable, err)
	}
	port, err := freeLoopbackPort()
	if err != nil {
		return nil, fmt.Errorf("obscura browser: %w", err)
	}
	readyDir, err := os.MkdirTemp("", "koder-obscura-")
	if err != nil {
		return nil, fmt.Errorf("obscura browser: %w", err)
	}
	ready := filepath.Join(readyDir, "ready")
	args := []string{
		"serve",
		"--host", "127.0.0.1",
		"--port", strconv.Itoa(port),
		"--ready-file", ready,
		"--allow-private-network",
		"--allow-file-access",
		"--quiet",
	}
	if stealth {
		args = append(args, "--stealth")
	}
	cmd := exec.Command(resolved, args...)
	// Its own process group, so Stop kills the server and any worker it forks.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		_ = os.RemoveAll(readyDir)
		return nil, fmt.Errorf("start obscura serve: %w", err)
	}
	server := &obscuraServer{
		cmd:      cmd,
		address:  fmt.Sprintf("http://127.0.0.1:%d", port),
		readyDir: readyDir,
		done:     make(chan struct{}),
	}
	// One owner of cmd.Wait(): reap the process and record why it ended.
	go func() {
		server.waitErr = cmd.Wait()
		close(server.done)
	}()
	if err := server.waitUntilReady(ctx, ready); err != nil {
		server.Stop()
		return nil, err
	}
	return server, nil
}

// Address is the DevTools endpoint to attach to.
func (s *obscuraServer) Address() string { return s.address }

// Stop ends the server process group, waits for it to be reaped, and removes
// its ready file.
func (s *obscuraServer) Stop() {
	if s == nil {
		return
	}
	s.stopOnce.Do(func() {
		if s.cmd.Process != nil {
			// Negative PID signals the whole process group from Setpgid.
			_ = syscall.Kill(-s.cmd.Process.Pid, syscall.SIGKILL)
		}
		<-s.done
		_ = os.RemoveAll(s.readyDir)
	})
}

// waitUntilReady blocks until obscura writes its ready file, the context
// ends, or the process exits first.
func (s *obscuraServer) waitUntilReady(ctx context.Context, ready string) error {
	waitCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for {
		if info, err := os.Stat(ready); err == nil && info.Size() > 0 {
			return nil
		}
		select {
		case <-s.done:
			return fmt.Errorf("obscura serve exited before it was ready: %w", s.waitErr)
		case <-waitCtx.Done():
			return fmt.Errorf("obscura serve did not become ready: %w", waitCtx.Err())
		case <-ticker.C:
		}
	}
}

// freeLoopbackPort reserves and releases a loopback port, returning its
// number for obscura to bind.
func freeLoopbackPort() (int, error) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, fmt.Errorf("reserve a port: %w", err)
	}
	defer listener.Close()
	return listener.Addr().(*net.TCPAddr).Port, nil
}

// obscuraDisplayName names the Obscura engine in browser status.
const obscuraDisplayName = "Obscura"

// startObscura starts an Obscura server and attaches to it the way Koder
// attaches to a running Chrome. The manager owns the server and stops it
// with the browser.
func (m *Manager) startObscura(ctx context.Context, cfg config.Browser) error {
	server, err := startObscuraServer(ctx, cfg.Obscura.Executable, cfg.Obscura.Stealth)
	if err != nil {
		m.setError(err)
		return err
	}
	cfg.Attach = server.Address()
	// The manager owns the server before it connects, so a connection that
	// drops at once still stops it.
	m.mu.Lock()
	m.obscura = server
	m.mu.Unlock()
	if err := m.startAttached(ctx, cfg); err != nil {
		m.mu.Lock()
		if m.obscura == server {
			m.obscura = nil
		}
		m.mu.Unlock()
		server.Stop()
		return err
	}
	m.mu.Lock()
	m.executable = obscuraDisplayName
	m.mu.Unlock()
	return nil
}

// obscuraServerForTest returns the server the manager owns, if any.
func (m *Manager) obscuraServerForTest() *obscuraServer {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.obscura
}
