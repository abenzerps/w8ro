package gateway

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/abenzerps/w8ro/internal/config"
)

type pipeAccept struct {
	connection net.Conn
	err        error
}

type pipeListener struct {
	address net.Addr
	accepts chan pipeAccept
	closed  chan struct{}
	once    sync.Once
}

func newPipeListener(t *testing.T, address string) *pipeListener {
	t.Helper()
	addr, err := net.ResolveTCPAddr("tcp", address)
	if err != nil {
		t.Fatal(err)
	}
	return &pipeListener{address: addr, accepts: make(chan pipeAccept), closed: make(chan struct{})}
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case result := <-l.accepts:
		return result.connection, result.err
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *pipeListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (l *pipeListener) Addr() net.Addr { return l.address }

type observedConnection struct {
	net.Conn
	closed chan struct{}
	once   sync.Once
}

func (c *observedConnection) Close() error {
	err := c.Conn.Close()
	c.once.Do(func() { close(c.closed) })
	return err
}

func (l *pipeListener) connect(t *testing.T) (net.Conn, *observedConnection) {
	t.Helper()
	server, client := net.Pipe()
	observed := &observedConnection{Conn: server, closed: make(chan struct{})}
	t.Cleanup(func() { _ = client.Close() })
	select {
	case l.accepts <- pipeAccept{connection: observed}:
	case <-l.closed:
		_ = observed.Close()
		t.Fatal("connection attempted after listener closed")
	}
	return client, observed
}

func pipeHTTPRequest(t *testing.T, listener *pipeListener, target, host string) (*http.Response, net.Conn, *observedConnection) {
	t.Helper()
	client, observed := listener.connect(t)
	if _, err := fmt.Fprintf(client, "GET %s HTTP/1.1\r\nHost: %s\r\n\r\n", target, host); err != nil {
		t.Fatal(err)
	}
	response, err := http.ReadResponse(bufio.NewReader(client), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = response.Body.Close() })
	return response, client, observed
}

func startDualPipeServer(t *testing.T, server *Server) (*pipeListener, *pipeListener) {
	t.Helper()
	first := newPipeListener(t, config.GatewayAddress())
	second := newPipeListener(t, config.GatewayIPv6Address())
	calls := 0
	server.listen = func(network, address string) (net.Listener, error) {
		calls++
		switch calls {
		case 1:
			if network != "tcp4" || address != config.GatewayAddress() {
				t.Errorf("first bind = %s %s", network, address)
			}
			return first, nil
		case 2:
			if network != "tcp6" || address != config.GatewayIPv6Address() {
				t.Errorf("second bind = %s %s", network, address)
			}
			return second, nil
		default:
			t.Error("unexpected bind")
			return nil, ErrInvalidServer
		}
	}
	err := server.Start()
	if err != nil || calls != 2 {
		t.Fatalf("dual start = %v, calls = %d", err, calls)
	}
	return first, second
}

func TestDualListenersServeHealthAndJoin(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server := productionGatewayTestServer(t)
		first, second := startDualPipeServer(t, server)
		if err := server.MarkReady(); err != nil {
			t.Fatal(err)
		}
		for _, listener := range []*pipeListener{first, second} {
			response, client, _ := pipeHTTPRequest(t, listener, "/healthz", listener.Addr().String())
			body, err := io.ReadAll(response.Body)
			if err != nil || response.StatusCode != http.StatusOK || string(body) != "{\"status\":\"ready\",\"serving\":true,\"compatibility_revision_floor\":0,\"compatibility_state\":\"unavailable\",\"version\":\"v0.0.0-dev\",\"revision\":\"dev\"}\n" {
				t.Fatalf("health = %d %q / %v", response.StatusCode, body, err)
			}
			_ = client.Close()
		}
		if err := server.Shutdown(t.Context()); err != nil {
			t.Fatal(err)
		}
		if err := server.Wait(); err != nil || server.serveRemaining != 0 {
			t.Fatalf("join = %v, remaining = %d", err, server.serveRemaining)
		}
		for _, listener := range []*pipeListener{first, second} {
			select {
			case <-listener.closed:
			default:
				t.Fatal("listener remained open")
			}
		}
	})
}

func TestIPv6UnavailableFallsBack(t *testing.T) {
	for _, cause := range []error{syscall.EAFNOSUPPORT, syscall.EPROTONOSUPPORT, syscall.EADDRNOTAVAIL} {
		t.Run(cause.Error(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				first := newPipeListener(t, config.GatewayAddress())
				server := gatewayTestServerWithListener(t, func(network, _ string) (net.Listener, error) {
					if network == "tcp4" {
						return first, nil
					}
					return nil, fmt.Errorf("ipv6: %w", cause)
				})
				err := server.Start()
				if err != nil || server.serveRemaining != 1 {
					t.Fatalf("fallback = %v", err)
				}
				if err := server.MarkReady(); err != nil {
					t.Fatal(err)
				}
				for _, host := range []string{config.GatewayAddress(), "localhost:8765", config.GatewayIPv6Address()} {
					response, client, _ := pipeHTTPRequest(t, first, "/healthz", host)
					body, err := io.ReadAll(response.Body)
					if err != nil || response.StatusCode != http.StatusOK || !server.started || len(body) == 0 {
						t.Fatalf("IPv4 health (%s) = %d / %v", host, response.StatusCode, err)
					}
					_ = client.Close()
				}
				if err := server.Shutdown(t.Context()); err != nil {
					t.Fatal(err)
				}
				if err := server.Wait(); err != nil {
					t.Fatal(err)
				}
			})
		})
	}
}

func TestIPv6BindConflictClosesIPv4(t *testing.T) {
	for _, cause := range []error{syscall.EADDRINUSE, syscall.EACCES, syscall.EPERM, syscall.EMFILE, syscall.ENETUNREACH} {
		t.Run(cause.Error(), func(t *testing.T) {
			first := newPipeListener(t, config.GatewayAddress())
			server := gatewayTestServerWithListener(t, func(network, _ string) (net.Listener, error) {
				if network == "tcp4" {
					return first, nil
				}
				return nil, fmt.Errorf("ipv6: %w", cause)
			})
			err := server.Start()
			if !errors.Is(err, cause) || server.started || server.serveDone != nil || server.listener != nil {
				t.Fatalf("bind failure = %v, started = %v", err, server.started)
			}
			if cause == syscall.EADDRINUSE && (!errors.Is(err, ErrBindConflict) || err.Error() != "gateway_bind_conflict") {
				t.Fatalf("conflict = %v", err)
			}
			if waitErr := server.Wait(); !errors.Is(waitErr, ErrNotStarted) {
				t.Fatalf("failed start Wait = %v", waitErr)
			}
			select {
			case <-first.closed:
			default:
				t.Fatal("partial IPv4 bind was not rolled back")
			}
		})
	}
	calls := 0
	server := gatewayTestServerWithListener(t, func(string, string) (net.Listener, error) {
		calls++
		return nil, syscall.EAFNOSUPPORT
	})
	err := server.Start()
	if !errors.Is(err, syscall.EAFNOSUPPORT) || calls != 1 || server.started {
		t.Fatal("IPv4 failure incorrectly fell back", err, calls)
	}
}

func TestServeFailureClosesPeerAndJoins(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server := productionGatewayTestServer(t)
		first, second := startDualPipeServer(t, server)
		failure := errors.New("SENTINEL_ACCEPT_FAILURE")
		first.accepts <- pipeAccept{err: failure}
		if err := server.Wait(); !errors.Is(err, failure) {
			t.Fatalf("first failure lost: %v", err)
		}
		if server.serveRemaining != 0 || server.status != StatusStopping || !server.admissionClosed {
			t.Fatal("peer Serve was not joined while stopping")
		}
		select {
		case <-second.closed:
		default:
			t.Fatal("peer listener remained open")
		}
		if err := server.Shutdown(t.Context()); !errors.Is(err, failure) {
			t.Fatalf("shutdown lost failure: %v", err)
		}
	})
}

func TestStartFailureJoinsBothServeCalls(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		listeners := []*pipeListener{newPipeListener(t, config.GatewayAddress()), newPipeListener(t, config.GatewayIPv6Address())}
		index := 0
		server := gatewayTestServerWithListener(t, func(string, string) (net.Listener, error) {
			listener := listeners[index]
			index++
			return listener, nil
		})
		if err := server.httpServer.Close(); err != nil {
			t.Fatal(err)
		}
		err := server.Start()
		if !errors.Is(err, ErrInvalidServer) || server.serveRemaining != 0 {
			t.Fatalf("start failure = %v, remaining = %d", err, server.serveRemaining)
		}
		for _, listener := range listeners {
			select {
			case <-listener.closed:
			default:
				t.Fatal("failed start left listener open")
			}
		}
	})
}

func TestConnectionTokenReleasedOnce(t *testing.T) {
	server, client := net.Pipe()
	defer client.Close()
	tokens := make(chan struct{}, 1)
	tokens <- struct{}{}
	connection := &limitedConnection{Conn: server, tokens: tokens}
	var group sync.WaitGroup
	for range 8 {
		group.Go(func() {
			if err := connection.Close(); err != nil {
				t.Error(err)
			}
		})
	}
	group.Wait()
	if len(tokens) != 0 {
		t.Fatal("connection token leaked")
	}
}

func TestConnectionLimitIsSharedAndPreservesStream(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		server := productionGatewayTestServer(t)
		server.httpServer.Handler = server.guardHost(server.admit(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: first\n\n")
			w.(http.Flusher).Flush()
			<-release
			_, _ = io.WriteString(w, "data: second\n\n")
		})))
		first, second := startDualPipeServer(t, server)
		response, stream, _ := pipeHTTPRequest(t, first, "/stream", config.GatewayAddress())
		frame := make([]byte, len("data: first\n\n"))
		if _, err := io.ReadFull(response.Body, frame); err != nil || string(frame) != "data: first\n\n" {
			t.Fatalf("first frame = %q / %v", frame, err)
		}
		clients := []net.Conn{stream}
		for index := 1; index < maxConnections; index++ {
			listener := first
			if index%2 != 0 {
				listener = second
			}
			client, _ := listener.connect(t)
			clients = append(clients, client)
		}
		synctest.Wait()
		for _, listener := range []*pipeListener{first, second} {
			_, refused := listener.connect(t)
			synctest.Wait()
			select {
			case <-refused.closed:
			default:
				t.Fatal("connection above the shared limit was admitted")
			}
		}
		time.Sleep(61 * time.Second)
		synctest.Wait()
		close(release)
		body, err := io.ReadAll(response.Body)
		if err != nil || string(body) != "data: second\n\n" {
			t.Fatalf("ongoing stream changed at capacity: %q / %v", body, err)
		}
		for _, client := range clients {
			_ = client.Close()
		}
		synctest.Wait()
		if err := server.Shutdown(t.Context()); err != nil {
			t.Fatal(err)
		}
		if err := server.Wait(); err != nil {
			t.Fatal(err)
		}
	})
}

func TestShutdownAtConnectionLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server := productionGatewayTestServer(t)
		first, second := startDualPipeServer(t, server)
		connections := make([]*observedConnection, 0, maxConnections)
		for index := range maxConnections {
			listener := first
			if index%2 != 0 {
				listener = second
			}
			_, connection := listener.connect(t)
			connections = append(connections, connection)
		}
		synctest.Wait()
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if err := server.Shutdown(ctx); !errors.Is(err, context.Canceled) {
			t.Fatalf("bounded shutdown = %v", err)
		}
		if err := server.Wait(); err != nil {
			t.Fatal(err)
		}
		for _, connection := range connections {
			select {
			case <-connection.closed:
			default:
				t.Fatal("capacity shutdown left connection open")
			}
		}
	})
}

func TestLimitedListenerRejectsWithoutConsumingTokenAndReturnsAcceptError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		underlying := newPipeListener(t, config.GatewayAddress())
		tokens := make(chan struct{}, 1)
		listener := &limitedListener{Listener: underlying, tokens: tokens}
		failure := errors.New("SENTINEL_ACCEPT_ERROR")
		closed := make(chan struct{})
		go func() {
			connection, err := listener.Accept()
			if err != nil {
				t.Error(err)
				return
			}
			defer connection.Close()
			if _, err := listener.Accept(); !errors.Is(err, failure) {
				t.Errorf("underlying Accept error changed: %v", err)
			}
			close(closed)
		}()
		_, admitted := underlying.connect(t)
		_, refused := underlying.connect(t)
		synctest.Wait()
		if len(tokens) != 1 {
			t.Fatal("refusal consumed an additional token")
		}
		select {
		case <-refused.closed:
		default:
			t.Fatal("overflow socket remained open")
		}
		select {
		case <-admitted.closed:
			t.Fatal("admitted socket was closed by overflow")
		default:
		}
		underlying.accepts <- pipeAccept{err: failure}
		<-closed
		synctest.Wait()
		if len(tokens) != 0 {
			t.Fatal("admitted token not released")
		}
	})
}

func TestIdleTimeoutClosesKeepAliveWithVirtualTime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		listener := newPipeListener(t, "127.0.0.1:43210")
		server := gatewayTestServerWithListener(t, singleIPv4GatewayListener(func(string, string) (net.Listener, error) { return listener, nil }))
		if err := server.Start(); err != nil {
			t.Fatal(err)
		}
		response, _, connection := pipeHTTPRequest(t, listener, "/healthz", listener.Addr().String())
		if _, err := io.ReadAll(response.Body); err != nil || response.StatusCode != http.StatusOK {
			t.Fatalf("initial health = %d / %v", response.StatusCode, err)
		}
		synctest.Wait()
		time.Sleep(59 * time.Second)
		synctest.Wait()
		select {
		case <-connection.closed:
			t.Fatal("idle connection closed before 60 seconds")
		default:
		}
		time.Sleep(time.Second)
		synctest.Wait()
		select {
		case <-connection.closed:
		default:
			t.Fatal("idle connection survived 60 seconds")
		}
		if err := server.Shutdown(t.Context()); err != nil {
			t.Fatal(err)
		}
		if err := server.Wait(); err != nil {
			t.Fatal(err)
		}
	})
}

func TestServerDoneClosesOnShutdownAndListenerFailure(t *testing.T) {
	t.Run("nil and unstarted server Done is closed", func(t *testing.T) {
		var nilServer *Server
		select {
		case <-nilServer.Done():
		default:
			t.Fatal("nil server Done() must be closed")
		}
		unstarted := productionGatewayTestServer(t)
		select {
		case <-unstarted.Done():
		default:
			t.Fatal("unstarted server Done() must be closed")
		}
	})

	t.Run("Done stays open while serving and closes on Shutdown", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			listener := newPipeListener(t, "127.0.0.1:43210")
			server := gatewayTestServerWithListener(t, singleIPv4GatewayListener(func(string, string) (net.Listener, error) { return listener, nil }))
			if err := server.Start(); err != nil {
				t.Fatal(err)
			}
			select {
			case <-server.Done():
				t.Fatal("server Done() closed while still serving")
			default:
			}
			if err := server.Shutdown(t.Context()); err != nil {
				t.Fatal(err)
			}
			<-server.Done()
			if err := server.Wait(); err != nil {
				t.Fatalf("Wait() = %v, want nil", err)
			}
		})
	})

	t.Run("Done closes and Wait returns error on permanent listener failure", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			listener := newPipeListener(t, "127.0.0.1:43210")
			server := gatewayTestServerWithListener(t, singleIPv4GatewayListener(func(string, string) (net.Listener, error) { return listener, nil }))
			if err := server.Start(); err != nil {
				t.Fatal(err)
			}
			select {
			case <-server.Done():
				t.Fatal("server Done() closed before failure")
			default:
			}
			permanentErr := errors.New("permanent accept error")
			listener.accepts <- pipeAccept{err: permanentErr}
			<-server.Done()
			if err := server.Wait(); !errors.Is(err, permanentErr) {
				t.Fatalf("Wait() = %v, want %v", err, permanentErr)
			}
		})
	})
}
