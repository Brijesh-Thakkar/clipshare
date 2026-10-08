package transport

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync"
	"time"

	"github.com/Brijesh-Thakkar/clipshare/pkg/protocol"
)

const (
	// DefaultTimeout is the maximum amount of time allowed for
	// connection, read, and write operations.
	DefaultTimeout = 5 * time.Second

	// ReplyTimeout bounds writing a reply (which can be a large image) and waiting for one.
	ReplyTimeout = 20 * time.Second
)

// Server receives incoming clipboard items over TCP.
type Server struct {
	addr     string
	listener net.Listener
	limits   Limits

	connsMu sync.Mutex
	conns   map[net.Conn]struct{}
	closed  bool
}

// NewServer initializes a new TCP server.
//
// The listener is not created until Listen is called.
func NewServer(addr string) *Server {
	return &Server{
		addr:   addr,
		limits: DefaultLimits(),
		conns:  make(map[net.Conn]struct{}),
	}
}

// SetLimits replaces the connection limits. Call before Serve.
func (s *Server) SetLimits(l Limits) {
	s.limits = l
}

// Listen creates the underlying TCP listener synchronously.
//
// Binding happens before Serve is started, which means callers can
// safely access Addr immediately after Listen returns successfully.
func (s *Server) Listen() error {
	listener, err := net.Listen("tcp", s.addr)
	if err != nil {
		return fmt.Errorf("listen on %q: %w", s.addr, err)
	}

	s.listener = listener

	return nil
}

// Handler receives each valid message together with the address it came from.
// The message is NOT authenticated here: the transport only guarantees that the
// header parsed and the body arrived complete and within limits.
type Handler func(remote net.Addr, msg protocol.Message)

// Replier writes the single reply message on the connection a request arrived on. It may be called at
// most once (later calls fail) and only while the handler runs.
type Replier func(protocol.Message) error

// ReplyHandler is a Handler that can answer the sender on the same connection (fetch -> data).
type ReplyHandler func(remote net.Addr, msg protocol.Message, reply Replier)

// Serve accepts incoming TCP connections and processes protocol messages
// until the context is cancelled or an unrecoverable listener error occurs.
//
// The listener must have been created by calling Listen first.
func (s *Server) Serve(
	ctx context.Context,
	handler Handler,
) error {
	if handler == nil {
		return errors.New("handler must not be nil")
	}

	return s.ServeReply(ctx, func(remote net.Addr, msg protocol.Message, _ Replier) {
		handler(remote, msg)
	})
}

// ServeReply is Serve for handlers that may answer on the connection.
func (s *Server) ServeReply(
	ctx context.Context,
	handler ReplyHandler,
) error {
	if s.listener == nil {
		return errors.New("server not listening")
	}

	if handler == nil {
		return errors.New("handler must not be nil")
	}

	guard := newConnGuard(s.limits, time.Now)

	// Closing the listener unblocks Accept when the context is cancelled;
	// closing tracked connections unblocks handlers stuck in Read.
	shutdownDone := make(chan struct{})

	go func() {
		defer close(shutdownDone)

		<-ctx.Done()
		_ = s.listener.Close()
		s.closeAllConns()
	}()

	var wg sync.WaitGroup

	// No goroutine may outlive Serve: stop accepting, force open
	// connections closed, then wait for every handler to return.
	defer func() {
		_ = s.listener.Close()
		s.closeAllConns()
		wg.Wait()
		<-shutdownDone
	}()

	for {
		conn, err := s.listener.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}

			return fmt.Errorf("accept connection: %w", err)
		}

		release, reason := guard.admit(remoteIP(conn.RemoteAddr()))
		if release == nil {
			if s.limits.OnReject != nil {
				s.limits.OnReject(conn.RemoteAddr(), reason)
			}
			_ = conn.Close()
			continue
		}

		if !s.track(conn) {
			release()
			_ = conn.Close()
			continue
		}

		wg.Add(1)
		go func() {
			defer wg.Done()
			defer release()
			defer s.untrack(conn)
			s.handleConnection(ctx, conn, handler)
		}()
	}
}

// ListenAndServe combines Listen and Serve.
//
// The listener is created synchronously before the accept loop starts.
func (s *Server) ListenAndServe(
	ctx context.Context,
	handler Handler,
) error {
	if err := s.Listen(); err != nil {
		return err
	}

	return s.Serve(ctx, handler)
}

// handleConnection reads one clipboard frame from conn and passes it
// to the supplied handler.
func (s *Server) handleConnection(
	ctx context.Context,
	conn net.Conn,
	handler ReplyHandler,
) {
	defer conn.Close()

	// Give the connection a bounded amount of time to deliver the frame.
	if err := conn.SetReadDeadline(time.Now().Add(s.limits.ReadTimeout)); err != nil {
		return
	}

	msg, err := protocol.ReadMessage(conn, s.limits.MaxPayload)
	if err != nil {
		if s.limits.OnFrameError != nil {
			s.limits.OnFrameError(conn.RemoteAddr(), err)
		}
		return
	}

	// Do not deliver newly received data after shutdown has started.
	if ctx.Err() != nil {
		return
	}

	var replied bool
	reply := func(m protocol.Message) error {
		if replied {
			return errors.New("already replied")
		}
		replied = true
		if err := conn.SetWriteDeadline(time.Now().Add(ReplyTimeout)); err != nil {
			return err
		}
		return protocol.WriteMessage(conn, m)
	}

	handler(conn.RemoteAddr(), msg, reply)
}

func (s *Server) track(c net.Conn) bool {
	s.connsMu.Lock()
	defer s.connsMu.Unlock()
	if s.closed {
		return false
	}
	s.conns[c] = struct{}{}
	return true
}

func (s *Server) untrack(c net.Conn) {
	s.connsMu.Lock()
	delete(s.conns, c)
	s.connsMu.Unlock()
}

func (s *Server) closeAllConns() {
	s.connsMu.Lock()
	defer s.connsMu.Unlock()
	s.closed = true
	for c := range s.conns {
		_ = c.Close()
	}
}

func remoteIP(a net.Addr) string {
	if a == nil {
		return ""
	}
	host, _, err := net.SplitHostPort(a.String())
	if err != nil {
		return a.String()
	}
	return host
}

// Addr returns the actual listening network address.
//
// This is particularly useful when the server is started with port :0,
// because the operating system chooses an available port dynamically.
//
// Addr is safe to call immediately after Listen returns successfully.
func (s *Server) Addr() net.Addr {
	if s.listener == nil {
		return nil
	}

	return s.listener.Addr()
}

// Send connects to targetAddr and transmits msg over TCP.
//
// The connection is established using the supplied context and a
// write deadline is applied before sending the message.
func Send(
	ctx context.Context,
	targetAddr string,
	msg protocol.Message,
) error {
	dialCtx, cancel := context.WithTimeout(ctx, DefaultTimeout)
	defer cancel()

	var dialer net.Dialer

	conn, err := dialer.DialContext(
		dialCtx,
		"tcp",
		targetAddr,
	)
	if err != nil {
		return fmt.Errorf("dial %q: %w", targetAddr, err)
	}
	defer conn.Close()

	if err := conn.SetWriteDeadline(time.Now().Add(DefaultTimeout)); err != nil {
		return fmt.Errorf("set write deadline: %w", err)
	}

	if err := protocol.WriteMessage(conn, msg); err != nil {
		return fmt.Errorf("send message: %w", err)
	}

	return nil
}

// Request sends msg to targetAddr and reads one reply message from the same connection. The reply's
// declared length is checked against maxBody before any of it is read, like any received message.
func Request(
	ctx context.Context,
	targetAddr string,
	msg protocol.Message,
	maxBody uint32,
) (protocol.Message, error) {
	dialCtx, cancel := context.WithTimeout(ctx, DefaultTimeout)
	defer cancel()

	var dialer net.Dialer

	conn, err := dialer.DialContext(dialCtx, "tcp", targetAddr)
	if err != nil {
		return protocol.Message{}, fmt.Errorf("dial %q: %w", targetAddr, err)
	}
	defer conn.Close()

	// Closing the connection on cancellation unblocks the blocking read below.
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()

	deadline := time.Now().Add(ReplyTimeout)
	if err := conn.SetDeadline(deadline); err != nil {
		return protocol.Message{}, fmt.Errorf("set deadline: %w", err)
	}

	if err := protocol.WriteMessage(conn, msg); err != nil {
		return protocol.Message{}, fmt.Errorf("send request: %w", err)
	}

	reply, err := protocol.ReadMessage(conn, maxBody)
	if err != nil {
		return protocol.Message{}, fmt.Errorf("read reply: %w", err)
	}

	return reply, nil
}

// SendExpectingReply sends msg like Send and then waits up to wait for one reply on the same connection (an ack). Failing
// to deliver is an error; a reply that does not come is NOT: a receiver that predates acks handles the message and closes
// the connection, and a slow one is not worth holding the sender for, so (nil, nil) means "delivered, unacknowledged".
// The reply's declared length is checked against maxBody before it is read.
func SendExpectingReply(
	ctx context.Context,
	targetAddr string,
	msg protocol.Message,
	maxBody uint32,
	wait time.Duration,
) (*protocol.Message, error) {
	dialCtx, cancel := context.WithTimeout(ctx, DefaultTimeout)
	defer cancel()

	var dialer net.Dialer

	conn, err := dialer.DialContext(dialCtx, "tcp", targetAddr)
	if err != nil {
		return nil, fmt.Errorf("dial %q: %w", targetAddr, err)
	}
	defer conn.Close()

	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()

	if err := conn.SetWriteDeadline(time.Now().Add(DefaultTimeout)); err != nil {
		return nil, fmt.Errorf("set write deadline: %w", err)
	}

	if err := protocol.WriteMessage(conn, msg); err != nil {
		return nil, fmt.Errorf("send message: %w", err)
	}

	if err := conn.SetReadDeadline(time.Now().Add(wait)); err != nil {
		return nil, nil
	}

	reply, err := protocol.ReadMessage(conn, maxBody)
	if err != nil {
		return nil, nil // closed without replying, timed out, or an unusable reply: delivered, unacknowledged
	}

	return &reply, nil
}
