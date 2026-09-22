package transport

import (
	"context"
	"errors"
	"fmt"
	"net"
	"time"

	"github.com/Brijesh-Thakkar/clipshare/pkg/clipboard"
	"github.com/Brijesh-Thakkar/clipshare/pkg/protocol"
)

const (
	// DefaultTimeout is the maximum amount of time allowed for
	// connection, read, and write operations.
	DefaultTimeout = 5 * time.Second
)

// Server receives incoming clipboard items over TCP.
type Server struct {
	addr     string
	listener net.Listener
}

// NewServer initializes a new TCP server.
//
// The listener is not created until Listen is called.
func NewServer(addr string) *Server {
	return &Server{
		addr: addr,
	}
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

// Serve accepts incoming TCP connections and processes clipboard frames
// until the context is cancelled or an unrecoverable listener error occurs.
//
// The listener must have been created by calling Listen first.
func (s *Server) Serve(
	ctx context.Context,
	handler func(item clipboard.Item),
) error {
	if s.listener == nil {
		return errors.New("server not listening")
	}

	if handler == nil {
		return errors.New("handler must not be nil")
	}

	// Closing the listener unblocks Accept when the context is cancelled.
	shutdownDone := make(chan struct{})

	go func() {
		defer close(shutdownDone)

		<-ctx.Done()
		_ = s.listener.Close()
	}()

	defer func() {
		_ = s.listener.Close()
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

		go s.handleConnection(ctx, conn, handler)
	}
}

// ListenAndServe combines Listen and Serve.
//
// The listener is created synchronously before the accept loop starts.
func (s *Server) ListenAndServe(
	ctx context.Context,
	handler func(item clipboard.Item),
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
	handler func(item clipboard.Item),
) {
	defer conn.Close()

	// Give the connection a bounded amount of time to deliver the frame.
	if err := conn.SetReadDeadline(time.Now().Add(DefaultTimeout)); err != nil {
		return
	}

	item, err := protocol.ReadFrame(conn)
	if err != nil {
		return
	}

	// Do not deliver newly received data after shutdown has started.
	if ctx.Err() != nil {
		return
	}

	handler(item)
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

// Send connects to targetAddr and transmits item over TCP.
//
// The connection is established using the supplied context and a
// write deadline is applied before sending the protocol frame.
func Send(
	ctx context.Context,
	targetAddr string,
	item clipboard.Item,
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

	if err := protocol.WriteFrame(conn, item); err != nil {
		return fmt.Errorf("send clipboard frame: %w", err)
	}

	return nil
}
