// Command mcp-dap-router runs the formally guided multi-session DAP router as
// either an MCP stdio server (default) or a Unix-socket daemon for dapctl.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/pngdeity/mcp-dap-router/internal/shell/daemon"
	mcpserver "github.com/pngdeity/mcp-dap-router/internal/shell/mcp"
	"github.com/pngdeity/mcp-dap-router/internal/shell/router"
	"github.com/pngdeity/mcp-dap-router/internal/shell/workflow"
)

func main() {
	daemonMode := flag.Bool("daemon", false, "run as a Unix-socket JSON-RPC daemon for dapctl instead of MCP stdio")
	socketPath := flag.String("socket", daemon.DefaultSocketPath(), "Unix socket path when --daemon is set")
	flag.Parse()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	r := router.New()
	svc := workflow.New(r, nil)
	defer r.CloseAll(context.Background())

	if *daemonMode {
		srv := daemon.New(svc, *socketPath)
		if err := srv.Listen(); err != nil {
			fmt.Fprintf(os.Stderr, "mcp-dap-router daemon listen error: %v\n", err)
			os.Exit(1)
		}
		fmt.Fprintf(os.Stderr, "mcp-dap-router daemon listening at %s\n", srv.SocketPath())
		if err := srv.Serve(ctx); err != nil {
			fmt.Fprintf(os.Stderr, "mcp-dap-router daemon error: %v\n", err)
			os.Exit(1)
		}
		return
	}

	srv := mcpserver.New(svc)
	if err := srv.Run(ctx, &mcp.StdioTransport{}); err != nil {
		fmt.Fprintf(os.Stderr, "mcp-dap-router MCP error: %v\n", err)
		os.Exit(1)
	}
}
