//go:build unix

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
	"math"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/pngdeity/mcp-dap-router/internal/shell/workflow"
)

// ErrAlreadyListening indicates another live daemon owns the Unix socket.
var ErrAlreadyListening = errors.New("daemon: socket already in use by live daemon")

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
	lockFile *os.File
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

func fileFD(f *os.File) (int, error) {
	fd := f.Fd()
	if fd > math.MaxInt {
		return 0, fmt.Errorf("file descriptor %d exceeds int range", fd)
	}
	return int(fd), nil
}

func acquireFlock(path string, nonBlock bool) (*os.File, error) {
	// #nosec G304 -- lockfile path is derived from the configured private socket path.
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	fd, err := fileFD(f)
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	flags := syscall.LOCK_EX
	if nonBlock {
		flags |= syscall.LOCK_NB
	}
	if err := syscall.Flock(fd, flags); err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

// Listen binds the Unix socket with mode 0600 using an advisory lockfile and
// live-socket probe so concurrent daemon startups can never unlink a live socket.
func (s *Server) Listen() error {
	if err := os.MkdirAll(filepath.Dir(s.socketPath), 0o700); err != nil {
		return err
	}
	lockPath := s.socketPath + ".lock"
	lf, err := acquireFlock(lockPath, true)
	if err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return fmt.Errorf("%w: %s", ErrAlreadyListening, s.socketPath)
		}
		return err
	}
	// Probe any existing socket file before removing it in case a non-lockfile
	// daemon is already serving this path.
	var d net.Dialer
	pctx, pcancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	conn, dialErr := d.DialContext(pctx, "unix", s.socketPath)
	pcancel()
	if dialErr == nil {
		_ = conn.Close()
		_ = lf.Close()
		return fmt.Errorf("%w: %s", ErrAlreadyListening, s.socketPath)
	}
	_ = os.Remove(s.socketPath)
	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "unix", s.socketPath)
	if err != nil {
		_ = lf.Close()
		return err
	}
	if err := os.Chmod(s.socketPath, 0o600); err != nil {
		_ = ln.Close()
		_ = lf.Close()
		return err
	}
	s.mu.Lock()
	s.listener = ln
	s.lockFile = lf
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
			defer func() { _ = c.Close() }()
			s.handleConn(ctx, c)
		}(conn)
	}
	wg.Wait()
	return nil
}

// Shutdown closes the listener, removes the socket file, releases the lockfile,
// and stops active sessions.
func (s *Server) Shutdown() error {
	var err error
	s.once.Do(func() {
		close(s.done)
		s.mu.Lock()
		ln := s.listener
		lf := s.lockFile
		s.lockFile = nil
		s.mu.Unlock()
		if ln != nil {
			err = ln.Close()
		}
		_ = os.Remove(s.socketPath)
		if lf != nil {
			_ = os.Remove(s.socketPath + ".lock")
			if fd, fdErr := fileFD(lf); fdErr == nil {
				_ = syscall.Flock(fd, syscall.LOCK_UN)
			}
			_ = lf.Close()
		}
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

func rpcCall[P any, R any](ctx context.Context, raw json.RawMessage, fn func(context.Context, P) (R, error)) (any, *RPCError) {
	p, err := decodeParams[P](raw)
	if err != nil {
		return nil, &RPCError{Code: -32602, Message: err.Error()}
	}
	res, err := fn(ctx, p)
	if err != nil {
		return nil, &RPCError{Code: -32000, Message: err.Error()}
	}
	return res, nil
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
		return rpcCall(ctx, raw, s.svc.Launch)
	case "attach":
		return rpcCall(ctx, raw, s.svc.Attach)
	case "core":
		return rpcCall(ctx, raw, s.svc.Core)
	case "context":
		return rpcCall(ctx, raw, s.svc.Context)
	case "variables":
		return rpcCall(ctx, raw, s.svc.Variables)
	case "step":
		return rpcCall(ctx, raw, s.svc.Step)
	case "continue":
		return rpcCall(ctx, raw, s.svc.Continue)
	case "pause":
		return rpcCall(ctx, raw, func(c context.Context, p workflow.PauseParams) (map[string]string, error) {
			msg, err := s.svc.Pause(c, p)
			return map[string]string{"message": msg}, err
		})
	case "evaluate":
		return rpcCall(ctx, raw, s.svc.Evaluate)
	case "breakpoint":
		return rpcCall(ctx, raw, s.svc.SetBreakpoints)
	case "set_variable":
		return rpcCall(ctx, raw, s.svc.SetVariable)
	case "info":
		return rpcCall(ctx, raw, func(c context.Context, p workflow.InfoParams) (map[string]string, error) {
			msg, err := s.svc.Info(c, p)
			return map[string]string{"message": msg}, err
		})
	case "exception_breakpoints":
		return rpcCall(ctx, raw, s.svc.SetExceptionBreakpoints)
	case "exception_info":
		return rpcCall(ctx, raw, s.svc.ExceptionInfo)
	case "disassemble":
		return rpcCall(ctx, raw, s.svc.Disassemble)
	case "data_breakpoint_info":
		return rpcCall(ctx, raw, s.svc.DataBreakpointInfo)
	case "data_breakpoints":
		return rpcCall(ctx, raw, s.svc.SetDataBreakpoints)
	case "read_memory":
		return rpcCall(ctx, raw, s.svc.ReadMemory)
	case "restart":
		return rpcCall(ctx, raw, s.svc.Restart)
	case "stop":
		return rpcCall(ctx, raw, func(c context.Context, p workflow.StopParams) (map[string]string, error) {
			msg, err := s.svc.Stop(c, p)
			return map[string]string{"message": msg}, err
		})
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
	defer func() { _ = conn.Close() }()
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}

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

// EnsureRunning pings the daemon at socketPath and, if unreachable, acquires an
// advisory spawn lock, re-checks ping, spawns at most one detached daemon
// process using spawnCmd, and waits until it responds to ping.
func EnsureRunning(ctx context.Context, socketPath string, spawnCmd func(socketPath string) (*exec.Cmd, error)) error {
	if socketPath == "" {
		socketPath = DefaultSocketPath()
	}
	pingOnce := func() error {
		pingCtx, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
		defer cancel()
		return Call(pingCtx, socketPath, "ping", nil, nil)
	}
	if err := pingOnce(); err == nil {
		return nil
	}
	if spawnCmd == nil {
		return fmt.Errorf("daemon not running at %s: %w", socketPath, pingOnce())
	}
	if err := os.MkdirAll(filepath.Dir(socketPath), 0o700); err != nil {
		return fmt.Errorf("prepare daemon directory: %w", err)
	}
	spawnLock, err := acquireFlock(socketPath+".spawn.lock", false)
	if err != nil {
		return fmt.Errorf("lock daemon spawn: %w", err)
	}
	defer func() {
		if fd, fdErr := fileFD(spawnLock); fdErr == nil {
			_ = syscall.Flock(fd, syscall.LOCK_UN)
		}
		_ = spawnLock.Close()
	}()

	// Re-check under the spawn lock so concurrent callers converge on the winner.
	if err := pingOnce(); err == nil {
		return nil
	}

	cmd, err := spawnCmd(socketPath)
	if err != nil {
		return fmt.Errorf("prepare daemon spawn: %w", err)
	}
	devNull, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
	if err == nil {
		cmd.Stdin = devNull
		cmd.Stdout = devNull
		cmd.Stderr = devNull
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		if devNull != nil {
			_ = devNull.Close()
		}
		return fmt.Errorf("spawn daemon: %w", err)
	}
	if devNull != nil {
		_ = devNull.Close()
	}
	// Release child so the CLI can exit immediately while the daemon stays alive.
	_ = cmd.Process.Release()

	waitCtx, waitCancel := context.WithTimeout(ctx, 3*time.Second)
	defer waitCancel()
	backoff := 25 * time.Millisecond
	for {
		pctx, pcancel := context.WithTimeout(waitCtx, 250*time.Millisecond)
		perr := Call(pctx, socketPath, "ping", nil, nil)
		pcancel()
		if perr == nil {
			return nil
		}
		select {
		case <-waitCtx.Done():
			return fmt.Errorf("daemon did not become ready at %s: %w", socketPath, perr)
		case <-time.After(backoff):
			if backoff < 150*time.Millisecond {
				backoff += 25 * time.Millisecond
			}
		}
	}
}
