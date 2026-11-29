package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/config"
	"github.com/abenzerps/w8ro/internal/version"
)

const defaultShutdownTimeout = 5 * time.Second

const (
	defaultChatBodyReadTimeout    = 30 * time.Second
	defaultControlBodyReadTimeout = 10 * time.Second
)

var (
	ErrAlreadyStarted    = errors.New("gateway_already_started")
	ErrBindConflict      = errors.New("gateway_bind_conflict")
	ErrInvalidServer     = errors.New("gateway_invalid_server")
	ErrInvalidTransition = errors.New("gateway_invalid_lifecycle_transition")
	ErrNotStarted        = errors.New("gateway_not_started")
)

type Status string

const (
	StatusStarting Status = "starting"
	StatusReady    Status = "ready"
	StatusDegraded Status = "degraded"
	StatusStopping Status = "stopping"
)

type Server struct {
	lifecycleMu              sync.RWMutex
	status                   Status
	admissionClosed          bool
	listen                   func(string, string) (net.Listener, error)
	credentialProvider       GatewayCredentialProvider
	gatewayKeySlots          int
	accountAccessor          ActiveAccountAccessor
	accountActivator         AccountActivator
	hostModelResolver        HostModelResolver
	modelListResolver        ModelListResolver
	chatExecution            ChatExecution
	executionObservations    app.ExecutionObservationAccessor
	gatewayObservations      *gatewayExecutionObservationStore
	compatibilityDiagnostics CompatibilityDiagnosticsAccessor
	platformModelSyncStatus  func(string) (app.PlatformModelSyncStatus, app.PlatformSyncCodeAllowlist, bool)
	logger                   *slog.Logger
	now                      func() time.Time
	location                 *time.Location
	chatBodyReadTimeout      time.Duration
	controlBodyReadTimeout   time.Duration
	started                  bool
	listener                 net.Listener
	allowedHosts             [3]string
	httpServer               *http.Server
	serveDone                chan struct{}
	serveRemaining           int
	serveErr                 error
	stopping                 chan struct{}

	shutdownMu   sync.Mutex
	shutdownDone chan struct{}
	shutdownErr  error
}

type CompatibilityDiagnosticsAccessor interface {
	CompatibilityDiagnostics() (revisionFloor uint64, state string)
}

type healthResponse struct {
	Status                     Status `json:"status"`
	Serving                    bool   `json:"serving"`
	CompatibilityRevisionFloor uint64 `json:"compatibility_revision_floor"`
	CompatibilityState         string `json:"compatibility_state"`
	Version                    string `json:"version"`
	Revision                   string `json:"revision"`
}

type notifyingListener struct {
	net.Listener
	once      sync.Once
	accepting chan struct{}
}

func (l *notifyingListener) Accept() (net.Conn, error) {
	l.once.Do(func() { close(l.accepting) })
	return l.Listener.Accept()
}

type bindConflictError struct{ cause error }

func (e *bindConflictError) Error() string { return ErrBindConflict.Error() }
func (e *bindConflictError) Unwrap() error { return e.cause }
func (e *bindConflictError) Is(target error) bool {
	return target == ErrBindConflict
}

func NewServer(
	credentialProvider GatewayCredentialProvider,
	accountAccessor ActiveAccountAccessor,
	accountActivator AccountActivator,
	hostModelResolver HostModelResolver,
	modelListResolver ModelListResolver,
	chatExecution ChatExecution,
	listen func(string, string) (net.Listener, error),
) (*Server, error) {
	if nilDependency(credentialProvider) || nilDependency(accountAccessor) || nilDependency(accountActivator) ||
		nilDependency(hostModelResolver) || nilDependency(modelListResolver) ||
		nilDependency(chatExecution) || listen == nil {
		return nil, ErrInvalidServer
	}
	gatewayKeySlots := credentialProvider.GatewayKeySlots()
	if gatewayKeySlots <= 0 || gatewayKeySlots > maxGatewayKeySlots {
		return nil, ErrInvalidServer
	}
	server := &Server{
		status:                 StatusStarting,
		listen:                 listen,
		credentialProvider:     credentialProvider,
		gatewayKeySlots:        gatewayKeySlots,
		accountAccessor:        accountAccessor,
		accountActivator:       accountActivator,
		hostModelResolver:      hostModelResolver,
		modelListResolver:      modelListResolver,
		chatExecution:          chatExecution,
		gatewayObservations:    newGatewayExecutionObservationStore(),
		logger:                 slog.New(slog.DiscardHandler),
		now:                    time.Now,
		chatBodyReadTimeout:    defaultChatBodyReadTimeout,
		controlBodyReadTimeout: defaultControlBodyReadTimeout,
		allowedHosts:           loopbackAuthorities(strconv.Itoa(config.GatewayPort)),
		stopping:               make(chan struct{}),
	}
	if observations, ok := chatExecution.(app.ExecutionObservationAccessor); ok &&
		!nilDependency(observations) {
		server.executionObservations = observations
	}
	for _, dep := range []any{
		hostModelResolver,
		accountAccessor,
		credentialProvider,
		chatExecution,
		accountActivator,
		modelListResolver,
	} {
		if accessor, ok := dep.(CompatibilityDiagnosticsAccessor); ok && !nilDependency(accessor) {
			server.compatibilityDiagnostics = accessor
			break
		}
	}
	server.httpServer = &http.Server{
		Handler:           server.newHTTPHandler(),
		ErrorLog:          newHTTPServerErrorLogger(server.logger),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	return server, nil
}

type httpServerErrorLogWriter struct {
	logger *slog.Logger
}

func (w httpServerErrorLogWriter) Write(p []byte) (int, error) {
	// Discard raw net/http error text; transient Accept/panic details are private.
	w.logger.Error("http_server_error", slog.String("component", "gateway_server"))
	return len(p), nil
}

func newHTTPServerErrorLogger(logger *slog.Logger) *log.Logger {
	return log.New(httpServerErrorLogWriter{logger: logger}, "", 0)
}

func (s *Server) newHTTPHandler() http.Handler {
	mux := http.NewServeMux()
	mux.Handle("/healthz", s.protectGatewayRoute(http.HandlerFunc(s.handleHealth)))
	mux.Handle(
		internalActiveAccountPath,
		s.protect(http.HandlerFunc(s.handleActiveAccount)),
	)
	mux.Handle(
		internalExecutionObservationsPath,
		s.protect(http.HandlerFunc(s.handleExecutionObservations)),
	)
	mux.Handle(
		chatCompletionsPath,
		s.protectOpenAI(http.HandlerFunc(s.handleChatCompletions)),
	)
	mux.Handle(
		modelsPath,
		s.protectOpenAI(http.HandlerFunc(s.handleModels)),
	)
	modelSyncHandler := s.protect(http.HandlerFunc(s.handlePlatformModelSync))
	unsupportedEndpointHandler := s.protectOpenAI(http.HandlerFunc(s.handleUnsupportedEndpoint))
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rawPath := r.URL.Path
		// Dispatch before ServeMux path cleaning so malformed control paths
		// receive a closed error instead of a redirect reflecting request bytes.
		if strings.HasPrefix(rawPath, internalPlatformModelSyncPrefix) {
			modelSyncHandler.ServeHTTP(w, r)
			return
		}
		cleaned := cleanMuxPath(rawPath)
		escaped := r.URL.EscapedPath()
		cleanedEscaped := cleanMuxPath(escaped)
		unescapedCleanedEscaped := unescapePathSegments(cleanedEscaped)
		cleanedUnescapedEscaped := cleanMuxPath(unescapedCleanedEscaped)
		// Reject unclean aliases that clean into the control prefix before auth
		// so ServeMux cannot redirect or reflect request bytes.
		if isUncleanPlatformModelSyncAlias(
			rawPath,
			cleaned,
			escaped,
			cleanedEscaped,
			unescapedCleanedEscaped,
			cleanedUnescapedEscaped,
		) {
			writeGatewayResponse(w, http.StatusBadRequest, gatewayResponse{Error: codeGatewayInvalid})
			return
		}
		if r.URL.RawPath == "" && (rawPath == modelsPath || rawPath == chatCompletionsPath) {
			mux.ServeHTTP(w, r)
			return
		}
		if isV1Route(
			rawPath,
			cleaned,
			escaped,
			cleanedEscaped,
			unescapedCleanedEscaped,
			cleanedUnescapedEscaped,
		) {
			unsupportedEndpointHandler.ServeHTTP(w, r)
			return
		}
		mux.ServeHTTP(w, r)
	})
	return s.guardUnreadBody(s.guardHost(s.admit(handler)))
}

// cleanMuxPath mirrors net/http.ServeMux canonicalization while preserving
// a trailing slash on non-root paths.
func cleanMuxPath(p string) string {
	if p == "" {
		return "/"
	}
	if p[0] != '/' {
		p = "/" + p
	}
	np := path.Clean(p)
	if p[len(p)-1] == '/' && np != "/" {
		if len(p) == len(np)+1 && strings.HasPrefix(p, np) {
			np = p
		} else {
			np += "/"
		}
	}
	return np
}

// unescapePathSegments decodes each slash-delimited segment once without
// double-unescaping, keeping malformed percent sequences verbatim.
func unescapePathSegments(p string) string {
	if !strings.ContainsRune(p, '%') {
		return p
	}
	parts := strings.Split(p, "/")
	for i, seg := range parts {
		if !strings.ContainsRune(seg, '%') {
			continue
		}
		if unescaped, err := url.PathUnescape(seg); err == nil {
			parts[i] = unescaped
		}
	}
	return strings.Join(parts, "/")
}

func hasPlatformModelSyncTarget(p string) bool {
	return strings.HasPrefix(p, internalPlatformModelSyncPrefix) ||
		strings.HasPrefix(p+"/", internalPlatformModelSyncPrefix)
}

func isUncleanPlatformModelSyncAlias(
	rawPath, cleaned, escaped, cleanedEscaped, unescapedCleanedEscaped, cleanedUnescapedEscaped string,
) bool {
	if cleaned != rawPath && hasPlatformModelSyncTarget(cleaned) {
		return true
	}
	if cleanedEscaped != escaped &&
		(hasPlatformModelSyncTarget(cleanedEscaped) ||
			hasPlatformModelSyncTarget(unescapedCleanedEscaped) ||
			hasPlatformModelSyncTarget(cleanedUnescapedEscaped)) {
		return true
	}
	return false
}

func isV1Path(p string) bool {
	return p == "/v1" || strings.HasPrefix(p, "/v1/")
}

func isV1Route(
	rawPath, cleaned, escaped, cleanedEscaped, unescapedCleanedEscaped, cleanedUnescapedEscaped string,
) bool {
	return isV1Path(rawPath) ||
		isV1Path(cleaned) ||
		isV1Path(escaped) ||
		isV1Path(cleanedEscaped) ||
		isV1Path(unescapedCleanedEscaped) ||
		isV1Path(cleanedUnescapedEscaped)
}

func (s *Server) handleUnsupportedEndpoint(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	writeOpenAIError(w, codeUnsupportedEndpoint)
}

// SetLogger binds the service logger before serving starts.
func (s *Server) SetLogger(logger *slog.Logger) error {
	if s == nil {
		return ErrInvalidServer
	}
	s.lifecycleMu.Lock()
	defer s.lifecycleMu.Unlock()
	if s.started || logger == nil {
		return ErrInvalidServer
	}
	s.logger = logger
	if s.httpServer != nil {
		s.httpServer.ErrorLog = newHTTPServerErrorLogger(logger)
	}
	return nil
}

// SetPlatformModelSyncStatus binds the existing lifecycle's read-only snapshot
// before serving starts. It adds neither a writer nor a worker to the server.
func (s *Server) SetPlatformModelSyncStatus(read func(string) (app.PlatformModelSyncStatus, app.PlatformSyncCodeAllowlist, bool)) error {
	if s == nil {
		return ErrInvalidServer
	}
	s.lifecycleMu.Lock()
	defer s.lifecycleMu.Unlock()
	if s.started || read == nil {
		return ErrInvalidServer
	}
	s.platformModelSyncStatus = read
	return nil
}

func (s *Server) withBodyReadDeadline(
	w http.ResponseWriter,
	timeout, fallback time.Duration,
	readBody func(),
) error {
	if timeout <= 0 {
		timeout = fallback
	}
	controller := http.NewResponseController(w)
	if err := controller.SetReadDeadline(time.Now().Add(timeout)); err != nil {
		if !errors.Is(err, http.ErrNotSupported) {
			return err
		}
		readBody()
		return nil
	}
	defer func() { _ = controller.SetReadDeadline(time.Time{}) }()
	readBody()
	return nil
}

// abortUnreadRequestBody expires the read deadline so closing an unconsumed
// request body cannot block waiting for net/http's post-handler drain.
func abortUnreadRequestBody(w http.ResponseWriter) {
	_ = http.NewResponseController(w).SetReadDeadline(time.Unix(1, 0))
}

type unreadBodyState struct {
	rawWriter http.ResponseWriter
	sawEOF    atomic.Bool
	aborted   atomic.Bool
	abortOnce sync.Once
}

func (st *unreadBodyState) abortIfUnread() {
	if st.sawEOF.Load() {
		return
	}
	st.abortOnce.Do(func() {
		if !st.sawEOF.Load() {
			st.aborted.Store(true)
			abortUnreadRequestBody(st.rawWriter)
		}
	})
}

type unreadTrackingBody struct {
	inner io.ReadCloser
	state *unreadBodyState
}

func (b *unreadTrackingBody) Read(p []byte) (int, error) {
	n, err := b.inner.Read(p)
	if errors.Is(err, io.EOF) {
		b.state.sawEOF.Store(true)
	}
	return n, err
}

func (b *unreadTrackingBody) Close() error {
	b.state.abortIfUnread()
	return b.inner.Close()
}

type unreadBodyResponseWriter struct {
	writer http.ResponseWriter
	state  *unreadBodyState
}

func (w *unreadBodyResponseWriter) Header() http.Header {
	return w.writer.Header()
}

func (w *unreadBodyResponseWriter) WriteHeader(status int) {
	w.state.abortIfUnread()
	w.writer.WriteHeader(status)
}

func (w *unreadBodyResponseWriter) Write(value []byte) (int, error) {
	w.state.abortIfUnread()
	return w.writer.Write(value)
}

func (w *unreadBodyResponseWriter) Unwrap() http.ResponseWriter {
	return w.writer
}

func (w *unreadBodyResponseWriter) SetReadDeadline(deadline time.Time) error {
	if deadline.IsZero() && w.state.aborted.Load() {
		return nil
	}
	return http.NewResponseController(w.writer).SetReadDeadline(deadline)
}

type unreadBodyFlushingResponseWriter struct {
	*unreadBodyResponseWriter
	flusher http.Flusher
}

func (w *unreadBodyFlushingResponseWriter) Flush() {
	w.state.abortIfUnread()
	w.flusher.Flush()
}

func wrapUnreadBodyResponseWriter(w http.ResponseWriter, state *unreadBodyState) http.ResponseWriter {
	wrapped := &unreadBodyResponseWriter{writer: w, state: state}
	flusher, ok := w.(http.Flusher)
	if !ok {
		return wrapped
	}
	return &unreadBodyFlushingResponseWriter{unreadBodyResponseWriter: wrapped, flusher: flusher}
}

func (s *Server) guardUnreadBody(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r == nil || r.Body == nil || r.Body == http.NoBody ||
			(r.ContentLength == 0 && len(r.TransferEncoding) == 0) {
			next.ServeHTTP(w, r)
			return
		}
		state := &unreadBodyState{rawWriter: w}
		r.Body = &unreadTrackingBody{inner: r.Body, state: state}
		wrappedWriter := wrapUnreadBodyResponseWriter(w, state)
		defer state.abortIfUnread()
		next.ServeHTTP(wrappedWriter, r)
	})
}

func (s *Server) Start() error {
	if s == nil || s.httpServer == nil || s.listen == nil {
		return ErrInvalidServer
	}

	notifying, done, err := s.bindAndRegisterListeners()
	if err != nil {
		return err
	}

	for _, bound := range notifying {
		go s.serve(bound)
	}

	for _, bound := range notifying {
		select {
		case <-bound.accepting:
		case <-done:
			return s.startError()
		}
	}
	s.lifecycleMu.RLock()
	stopping := s.status == StatusStopping
	s.lifecycleMu.RUnlock()
	if stopping {
		_ = s.httpServer.Close()
		<-done
		return s.startError()
	}
	return nil
}

func (s *Server) bindAndRegisterListeners() ([]*notifyingListener, chan struct{}, error) {
	s.lifecycleMu.Lock()
	defer s.lifecycleMu.Unlock()
	if s.started {
		return nil, nil, ErrAlreadyStarted
	}
	if s.status == StatusStopping {
		return nil, nil, ErrInvalidTransition
	}

	var listeners []net.Listener
	registered := false
	defer func() {
		if !registered {
			for _, bound := range listeners {
				if !nilDependency(bound) {
					_ = bound.Close()
				}
			}
		}
	}()

	listener, err := s.listen("tcp4", config.GatewayAddress())
	if err != nil {
		return nil, nil, gatewayBindError(err)
	}
	listeners = append(listeners, listener)
	ipv6, bindErr := s.listen("tcp6", config.GatewayIPv6Address())
	if bindErr == nil {
		listeners = append(listeners, ipv6)
	} else if !ipv6BindUnavailable(bindErr) {
		return nil, nil, gatewayBindError(bindErr)
	}
	port, ok := loopbackListenerPort(listeners)
	if !ok {
		return nil, nil, ErrInvalidServer
	}

	tokens := make(chan struct{}, maxConnections)
	notifying := make([]*notifyingListener, 0, len(listeners))
	for _, bound := range listeners {
		notifying = append(notifying, &notifyingListener{
			Listener:  &limitedListener{Listener: bound, tokens: tokens},
			accepting: make(chan struct{}),
		})
	}
	s.allowedHosts = loopbackAuthorities(port)
	s.started = true
	s.listener = listener
	s.serveDone = make(chan struct{})
	s.serveRemaining = len(listeners)
	done := s.serveDone
	registered = true
	return notifying, done, nil
}

func loopbackListenerPort(listeners []net.Listener) (string, bool) {
	var sharedPort string
	for _, listener := range listeners {
		if nilDependency(listener) {
			return "", false
		}
		addr := listener.Addr()
		if addr == nil {
			return "", false
		}
		host, port, err := net.SplitHostPort(addr.String())
		if err != nil || (host != "127.0.0.1" && host != "::1") {
			return "", false
		}
		parsedPort, err := strconv.Atoi(port)
		if err != nil || parsedPort < 1 || parsedPort > 65535 || strconv.Itoa(parsedPort) != port {
			return "", false
		}
		if sharedPort == "" {
			sharedPort = port
		} else if port != sharedPort {
			return "", false
		}
	}
	return sharedPort, true
}

func (s *Server) startError() error {
	s.lifecycleMu.RLock()
	defer s.lifecycleMu.RUnlock()
	if s.serveErr != nil {
		return s.serveErr
	}
	return ErrInvalidServer
}

func gatewayBindError(err error) error {
	if errors.Is(err, syscall.EADDRINUSE) {
		return &bindConflictError{cause: err}
	}
	return fmt.Errorf("gateway_bind_failed: %w", err)
}

func ipv6BindUnavailable(err error) bool {
	return errors.Is(err, syscall.EAFNOSUPPORT) ||
		errors.Is(err, syscall.EPROTONOSUPPORT) ||
		errors.Is(err, syscall.EADDRNOTAVAIL)
}

func (s *Server) MarkReady() error {
	return s.transition(StatusReady)
}

func (s *Server) MarkDegraded() error {
	return s.transition(StatusDegraded)
}

func (s *Server) transition(status Status) error {
	if s == nil || (status != StatusReady && status != StatusDegraded) {
		return ErrInvalidServer
	}
	s.lifecycleMu.Lock()
	defer s.lifecycleMu.Unlock()
	if s.status == StatusStopping {
		return ErrInvalidTransition
	}
	s.status = status
	return nil
}

// Done returns a channel that is closed when all server listeners have stopped.
func (s *Server) Done() <-chan struct{} {
	if s != nil {
		s.lifecycleMu.RLock()
		started, done := s.started, s.serveDone
		s.lifecycleMu.RUnlock()
		if started && done != nil {
			return done
		}
	}
	closed := make(chan struct{})
	close(closed)
	return closed
}

func (s *Server) Wait() error {
	if s == nil {
		return ErrInvalidServer
	}
	s.lifecycleMu.RLock()
	if !s.started {
		s.lifecycleMu.RUnlock()
		return ErrNotStarted
	}
	done := s.serveDone
	s.lifecycleMu.RUnlock()

	<-done
	s.lifecycleMu.RLock()
	defer s.lifecycleMu.RUnlock()
	return s.serveErr
}

func (s *Server) Shutdown(ctx context.Context) error {
	if s == nil || ctx == nil {
		return ErrInvalidServer
	}

	s.shutdownMu.Lock()
	if s.shutdownDone != nil {
		done := s.shutdownDone
		s.shutdownMu.Unlock()
		select {
		case <-done:
			s.shutdownMu.Lock()
			err := s.shutdownErr
			s.shutdownMu.Unlock()
			return err
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	s.shutdownDone = make(chan struct{})
	done := s.shutdownDone
	s.shutdownMu.Unlock()

	err := s.shutdown(ctx)

	s.shutdownMu.Lock()
	s.shutdownErr = err
	close(done)
	s.shutdownMu.Unlock()
	return err
}

func (s *Server) shutdown(ctx context.Context) error {
	s.lifecycleMu.Lock()
	s.markStoppingLocked()
	started := s.started
	serveDone := s.serveDone
	s.lifecycleMu.Unlock()
	if !started {
		return nil
	}

	boundedCtx, cancel := context.WithTimeout(ctx, defaultShutdownTimeout)
	defer cancel()
	shutdownErr := s.httpServer.Shutdown(boundedCtx)
	if shutdownErr != nil {
		_ = s.httpServer.Close()
	}
	<-serveDone

	s.lifecycleMu.RLock()
	serveErr := s.serveErr
	s.lifecycleMu.RUnlock()
	if shutdownErr != nil {
		return shutdownErr
	}
	return serveErr
}

func (s *Server) serve(listener net.Listener) {
	err := s.httpServer.Serve(listener)
	if errors.Is(err, http.ErrServerClosed) {
		err = nil
	}

	firstErr := false
	s.lifecycleMu.Lock()
	if err != nil && s.serveErr == nil {
		s.serveErr = err
		s.markStoppingLocked()
		firstErr = true
	}
	s.lifecycleMu.Unlock()
	if err != nil {
		_ = s.httpServer.Close()
	}
	s.lifecycleMu.Lock()
	s.serveRemaining--
	if s.serveRemaining == 0 {
		close(s.serveDone)
	}
	s.lifecycleMu.Unlock()
	if firstErr {
		s.logger.Error("gateway_listener_error", slog.String("component", "gateway_server"))
	}
}

func (s *Server) markStoppingLocked() {
	if s.status == StatusStopping {
		return
	}
	s.status = StatusStopping
	s.admissionClosed = true
	close(s.stopping)
}

func (s *Server) admit(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.lifecycleMu.RLock()
		closed := s.admissionClosed
		s.lifecycleMu.RUnlock()
		if closed {
			if (r.Method == http.MethodGet && r.URL.Path == "/healthz") ||
				r.URL.Path == internalActiveAccountPath ||
				r.URL.Path == internalExecutionObservationsPath ||
				strings.HasPrefix(r.URL.Path, internalPlatformModelSyncPrefix) ||
				(r.URL.RawPath == "" && (r.URL.Path == chatCompletionsPath || r.URL.Path == modelsPath)) {
				next.ServeHTTP(w, r)
				return
			}
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) compatibility() (uint64, string) {
	if s == nil || s.compatibilityDiagnostics == nil {
		return 0, "unavailable"
	}
	floor, state := s.compatibilityDiagnostics.CompatibilityDiagnostics()
	switch state {
	case "baseline", "unavailable":
		if floor != 0 {
			return 0, "unavailable"
		}
		return 0, state
	case "active", "fallback":
		if floor == 0 {
			return 0, "unavailable"
		}
		return floor, state
	default:
		return 0, "unavailable"
	}
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}

	s.lifecycleMu.RLock()
	status := s.status
	s.lifecycleMu.RUnlock()
	floor, compState := s.compatibility()
	response := healthResponse{
		Status:                     status,
		Serving:                    status == StatusReady || status == StatusDegraded,
		CompatibilityRevisionFloor: floor,
		CompatibilityState:         compState,
		Version:                    version.Product(),
		Revision:                   version.Revision(),
	}
	body, err := json.Marshal(response)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	if status == StatusStopping {
		w.WriteHeader(http.StatusServiceUnavailable)
	} else {
		w.WriteHeader(http.StatusOK)
	}
	_, _ = w.Write(append(body, '\n'))
}
