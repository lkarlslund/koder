package exttest

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"time"
)

// devtoolsPipe is Chrome's --remote-debugging-pipe: Chrome reads commands
// from file descriptor 3 and writes to 4, each message ending in a NUL byte.
type devtoolsPipe struct {
	toChrome, fromChrome      *os.File
	chromeReads, chromeWrites *os.File
}

func newDevtoolsPipe(cmd *exec.Cmd) (*devtoolsPipe, error) {
	chromeReads, toChrome, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	fromChrome, chromeWrites, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	cmd.ExtraFiles = []*os.File{chromeReads, chromeWrites}
	return &devtoolsPipe{toChrome: toChrome, fromChrome: fromChrome, chromeReads: chromeReads, chromeWrites: chromeWrites}, nil
}

// started closes Chrome's ends in this process once Chrome has them.
func (p *devtoolsPipe) started() {
	_ = p.chromeReads.Close()
	_ = p.chromeWrites.Close()
}

// loadUnpacked asks Chrome to load the unpacked extension in dir.
func (p *devtoolsPipe) loadUnpacked(dir string) error {
	request, err := json.Marshal(map[string]any{"id": 1, "method": "Extensions.loadUnpacked", "params": map[string]string{"path": dir}})
	if err != nil {
		return err
	}
	if _, err := p.toChrome.Write(append(request, 0)); err != nil {
		return err
	}
	type reply struct {
		ID    int             `json:"id"`
		Error json.RawMessage `json:"error"`
	}
	done := make(chan error, 1)
	go func() {
		reader := bufio.NewReader(p.fromChrome)
		for {
			message, err := reader.ReadBytes(0)
			if err != nil {
				done <- err
				return
			}
			var r reply
			if json.Unmarshal(message[:len(message)-1], &r) == nil && r.ID == 1 {
				if len(r.Error) > 0 {
					done <- fmt.Errorf("%s", r.Error)
				} else {
					done <- nil
				}
				// Keep draining, so Chrome never blocks writing to the pipe.
				go func() { _, _ = reader.WriteTo(discard{}) }()
				return
			}
		}
	}()
	select {
	case err := <-done:
		return err
	case <-time.After(20 * time.Second):
		return fmt.Errorf("Chrome did not answer Extensions.loadUnpacked")
	}
}

type discard struct{}

func (discard) Write(p []byte) (int, error) { return len(p), nil }
