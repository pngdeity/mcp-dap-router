//go:build unix

// Command mcp-dap-router runs the multi-session DAP router as either an MCP
// stdio server (default) or a Unix-socket daemon for dapctl.
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/pngdeity/mcp-dap-router/internal/shell/daemon"
	mcpserver "github.com/pngdeity/mcp-dap-router/internal/shell/mcp"
	"github.com/pngdeity/mcp-dap-router/internal/shell/router"
	"github.com/pngdeity/mcp-dap-router/internal/shell/workflow"
	"github.com/pngdeity/mcp-dap-router/internal/version"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Stdout, os.Stderr); err != nil {
		fmt.Fprintf(os.Stderr, "%v\n", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("mcp-dap-router", flag.ContinueOnError)
	fs.SetOutput(stderr)
	showVersion := fs.Bool("version", false, "print version information and exit")
	daemonMode := fs.Bool("daemon", false, "run as a Unix-socket JSON-RPC daemon for dapctl instead of MCP stdio")
	socketPath := fs.String("socket", daemon.DefaultSocketPath(), "Unix socket path when --daemon is set")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *showVersion {
		_, err := fmt.Fprintf(stdout, "mcp-dap-router %s\n", version.Info())
		return err
	}

	r := router.New()
	svc := workflow.New(r, nil)
	defer r.CloseAll(context.Background())

	if *daemonMode {
		srv := daemon.New(svc, *socketPath)
		if err := srv.Listen(); err != nil {
			return fmt.Errorf("mcp-dap-router daemon listen error: %w", err)
		}
		_, _ = fmt.Fprintf(stderr, "mcp-dap-router daemon listening at %s\n", srv.SocketPath())
		if err := srv.Serve(ctx); err != nil {
			return fmt.Errorf("mcp-dap-router daemon error: %w", err)
		}
		return nil
	}

	srv := mcpserver.New(svc)
	if err := srv.Run(ctx, &mcp.StdioTransport{}); err != nil {
		return fmt.Errorf("mcp-dap-router MCP error: %w", err)
	}
	return nil
}
