// Package daemon exposes workflow.Service over a private Unix domain socket
// using newline-delimited JSON-RPC 2.0, enabling the zero-context-tax dapctl CLI
// to drive the exact same verified router engine as the MCP frontend.
package daemon

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"

	"github.com/pngdeity/mcp-dap-router/internal/shell/workflow"
)

// DefaultSocketPath returns the default per-user Unix socket path.
func DefaultSocketPath() string {
	if dir := os.Getenv("XDG_RUNTIME_DIR"); dir != "" {
		return filepath.Join(dir, "dapctl.sock")
	}
	return filepath.Join(os.TempDir(), fmt.Sprintf("dapctl-%d.sock", os.Getuid()))
}

// Request is one newline-delimited JSON-RPC 2.0 request frame.
type Request struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      int64           `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

// Response is one newline-delimited JSON-RPC 2.0 response frame.
type Response struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      int64           `json:"id"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *RPCError       `json:"error,omitempty"`
}

// RPCError carries a JSON-RPC error code and message.
type RPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// Server serves workflow.Service methods over a Unix domain socket.
type Server struct {
	svc        *workflow.Service
	socketPath string

	mu       sync.Mutex
	listener net.Listener
	done     chan struct{}
	once     sync.Once
}

// New creates a daemon Server listening at socketPath.
func New(svc *workflow.Service, socketPath string) *Server {
	if socketPath == "" {
		socketPath = DefaultSocketPath()
	}
	return &Server{
		svc:        svc,
		socketPath: socketPath,
		done:       make(chan struct{}),
	}
}

// SocketPath returns the configured Unix socket path.
func (s *Server) SocketPath() string { return s.socketPath }

// Listen binds the Unix socket with mode 0600 (removing any stale socket file).
func (s *Server) Listen() error {
	if err := os.MkdirAll(filepath.Dir(s.socketPath), 0o700); err != nil {
		return err
	}
	_ = os.Remove(s.socketPath)
	ln, err := net.Listen("unix", s.socketPath)
	if err != nil {
		return err
	}
	if err := os.Chmod(s.socketPath, 0o600); err != nil {
		_ = ln.Close()
		return err
	}
	s.mu.Lock()
	s.listener = ln
	s.mu.Unlock()
	return nil
}

// Serve accepts connections until Shutdown or ctx cancellation.
func (s *Server) Serve(ctx context.Context) error {
	s.mu.Lock()
	ln := s.listener
	s.mu.Unlock()
	if ln == nil {
		if err := s.Listen(); err != nil {
			return err
		}
		s.mu.Lock()
		ln = s.listener
		s.mu.Unlock()
	}
	go func() {
		select {
		case <-ctx.Done():
			_ = s.Shutdown()
		case <-s.done:
		}
	}()

	var wg sync.WaitGroup
	for {
		conn, err := ln.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				break
			}
			select {
			case <-s.done:
				wg.Wait()
				return nil
			default:
				wg.Wait()
				return err
			}
		}
		wg.Add(1)
		go func(c net.Conn) {
			defer wg.Done()
			defer c.Close()
			s.handleConn(ctx, c)
		}(conn)
	}
	wg.Wait()
	return nil
}

// Shutdown closes the listener, removes the socket file, and stops active sessions.
func (s *Server) Shutdown() error {
	var err error
	s.once.Do(func() {
		close(s.done)
		s.mu.Lock()
		ln := s.listener
		s.mu.Unlock()
		if ln != nil {
			err = ln.Close()
		}
		_ = os.Remove(s.socketPath)
		s.svc.Router().CloseAll(context.Background())
	})
	return err
}

func (s *Server) handleConn(ctx context.Context, conn net.Conn) {
	scanner := bufio.NewScanner(conn)
	scanner.Buffer(make([]byte, 64*1024), 16*1024*1024)
	enc := json.NewEncoder(conn)
	for scanner.Scan() {
		var req Request
		if err := json.Unmarshal(scanner.Bytes(), &req); err != nil {
			_ = enc.Encode(Response{JSONRPC: "2.0", Error: &RPCError{Code: -32700, Message: err.Error()}})
			continue
		}
		res, rpcErr := s.dispatch(ctx, req.Method, req.Params)
		resp := Response{JSONRPC: "2.0", ID: req.ID}
		if rpcErr != nil {
			resp.Error = rpcErr
		} else {
			raw, err := json.Marshal(res)
			if err != nil {
				resp.Error = &RPCError{Code: -32603, Message: err.Error()}
			} else {
				resp.Result = raw
			}
		}
		if err := enc.Encode(resp); err != nil {
			return
		}
		if req.Method == "shutdown" {
			go func() { _ = s.Shutdown() }()
			return
		}
	}
}

func decodeParams[T any](raw json.RawMessage) (T, error) {
	var v T
	if len(raw) == 0 || string(raw) == "null" {
		return v, nil
	}
	err := json.Unmarshal(raw, &v)
	return v, err
}

func (s *Server) dispatch(ctx context.Context, method string, raw json.RawMessage) (any, *RPCError) {
	switch method {
	case "ping":
		return map[string]string{"status": "ok"}, nil
	case "shutdown":
		return map[string]string{"status": "shutting_down"}, nil
	case "sessions":
		return s.svc.ListSessions(), nil
	case "launch":
		p, err := decodeParams[workflow.LaunchParams](raw)
		if err != nil {
			return nil, &RPCError{Code: -32602, Message: err.Error()}
		}
		res, err := s.svc.Launch(ctx, p)
		if err != nil {
			return nil, &RPCError{Code: -32000, Message: err.Error()}
		}
		return res, nil
	case "attach":
		p, err := decodeParams[workflow.AttachParams](raw)
		if err != nil {
			return nil, &RPCError{Code: -32602, Message: err.Error()}
		}
		res, err := s.svc.Attach(ctx, p)
		if err != nil {
			return nil, &RPCError{Code: -32000, Message: err.Error()}
		}
		return res, nil
	case "context":
		p, err := decodeParams[workflow.ContextParams](raw)
		if err != nil {
			return nil, &RPCError{Code: -32602, Message: err.Error()}
		}
		res, err := s.svc.Context(ctx, p)
		if err != nil {
			return nil, &RPCError{Code: -32000, Message: err.Error()}
		}
		return res, nil
	case "step":
		p, err := decodeParams[workflow.StepParams](raw)
		if err != nil {
			return nil, &RPCError{Code: -32602, Message: err.Error()}
		}
		res, err := s.svc.Step(ctx, p)
		if err != nil {
			return nil, &RPCError{Code: -32000, Message: err.Error()}
		}
		return res, nil
	case "continue":
		p, err := decodeParams[workflow.ContinueParams](raw)
		if err != nil {
			return nil, &RPCError{Code: -32602, Message: err.Error()}
		}
		res, err := s.svc.Continue(ctx, p)
		if err != nil {
			return nil, &RPCError{Code: -32000, Message: err.Error()}
		}
		return res, nil
	case "pause":
		p, err := decodeParams[workflow.PauseParams](raw)
		if err != nil {
			return nil, &RPCError{Code: -32602, Message: err.Error()}
		}
		msg, err := s.svc.Pause(ctx, p)
		if err != nil {
			return nil, &RPCError{Code: -32000, Message: err.Error()}
		}
		return map[string]string{"message": msg}, nil
	case "evaluate":
		p, err := decodeParams[workflow.EvaluateParams](raw)
		if err != nil {
			return nil, &RPCError{Code: -32602, Message: err.Error()}
		}
		res, err := s.svc.Evaluate(ctx, p)
		if err != nil {
			return nil, &RPCError{Code: -32000, Message: err.Error()}
		}
		return res, nil
	case "breakpoint":
		p, err := decodeParams[workflow.BreakpointParams](raw)
		if err != nil {
			return nil, &RPCError{Code: -32602, Message: err.Error()}
		}
		res, err := s.svc.SetBreakpoints(ctx, p)
		if err != nil {
			return nil, &RPCError{Code: -32000, Message: err.Error()}
		}
		return res, nil
	case "stop":
		p, err := decodeParams[workflow.StopParams](raw)
		if err != nil {
			return nil, &RPCError{Code: -32602, Message: err.Error()}
		}
		msg, err := s.svc.Stop(ctx, p)
		if err != nil {
			return nil, &RPCError{Code: -32000, Message: err.Error()}
		}
		return map[string]string{"message": msg}, nil
	default:
		return nil, &RPCError{Code: -32601, Message: fmt.Sprintf("unknown method %q", method)}
	}
}

// Call sends one JSON-RPC request to the daemon socket at socketPath and decodes
// its result into out.
func Call(ctx context.Context, socketPath, method string, params, out any) error {
	if socketPath == "" {
		socketPath = DefaultSocketPath()
	}
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", socketPath)
	if err != nil {
		return fmt.Errorf("connect daemon %s: %w", socketPath, err)
	}
	defer conn.Close()

	var rawParams json.RawMessage
	if params != nil {
		b, err := json.Marshal(params)
		if err != nil {
			return err
		}
		rawParams = b
	}
	req := Request{JSONRPC: "2.0", ID: 1, Method: method, Params: rawParams}
	if err := json.NewEncoder(conn).Encode(req); err != nil {
		return err
	}
	line, err := bufio.NewReader(conn).ReadBytes('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	if len(line) == 0 {
		return fmt.Errorf("daemon closed connection without replying")
	}
	var resp Response
	if err := json.Unmarshal(line, &resp); err != nil {
		return err
	}
	if resp.Error != nil {
		return fmt.Errorf("%s (code %d)", resp.Error.Message, resp.Error.Code)
	}
	if out != nil && len(resp.Result) > 0 {
		return json.Unmarshal(resp.Result, out)
	}
	return nil
}
