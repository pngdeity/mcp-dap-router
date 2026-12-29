//go:build unix

package main

import (
	"bytes"
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/pngdeity/mcp-dap-router/internal/shell/daemon"
)

func TestRunDaemonStartsPingsAndShutsDown(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "router.sock")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var stderr bytes.Buffer
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, []string{"--daemon", "--socket", sock}, &stderr)
	}()

	deadline := time.Now().Add(2 * time.Second)
	var pingErr error
	for time.Now().Before(deadline) {
		pctx, pcancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		pingErr = daemon.Call(pctx, sock, "ping", nil, nil)
		pcancel()
		if pingErr == nil {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if pingErr != nil {
		t.Fatalf("daemon did not answer ping: %v (stderr=%q)", pingErr, stderr.String())
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("run returned error on clean shutdown: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("daemon did not exit on context cancellation")
	}
	if !strings.Contains(stderr.String(), "listening at") {
		t.Fatalf("expected listening message on stderr, got %q", stderr.String())
	}
}
