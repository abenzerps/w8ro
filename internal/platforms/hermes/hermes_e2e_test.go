//go:build hermes_e2e

package hermes

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/core/accounts"
	models "github.com/abenzerps/w8ro/internal/core/models"
	corerouter "github.com/abenzerps/w8ro/internal/core/router"
	"github.com/abenzerps/w8ro/internal/gateway"

	"github.com/abenzerps/w8ro/internal/config"
	"github.com/abenzerps/w8ro/internal/testhome"
)

const (
	expectedHermesVersion = "0.21.0"
	expectedHermesBanner  = "Hermes Agent v0.21.0 (2026.8.31) · upstream afc3d9d3"
	expectedHermesCommit  = "afc3d9d34c9c3b01fa2e1332d2c66a5b5fabae3f"
	testHostModelID       = "google-gemini/gemini-2.5-flash"
	correctGatewayKey     = "sentinel_test_gateway_key_hermes_021_abcdef123456"
	sanitizedPATH         = "/usr/bin:/bin:/usr/sbin:/sbin:/usr/local/bin:/opt/homebrew/bin"
	maxTapBufferSize      = 64 * 1024
)

var (
	errHermesExecutableNotFound   = errors.New("hermes executable lookup failed")
	errHermesPathResolutionFailed = errors.New("hermes path resolution failed")
	errHermesNotExecutable        = errors.New("hermes file is not executable")
	errHermesWrapperInvalid       = errors.New("hermes wrapper script invalid")
	errHermesVenvInvalid          = errors.New("hermes venv target invalid")
	errHermesPythonInvalid        = errors.New("hermes python interpreter invalid")
)

type testBoundedBuffer struct {
	buf      bytes.Buffer
	limit    int
	overflow bool
}

func newTestBoundedBuffer(limit int) *testBoundedBuffer {
	return &testBoundedBuffer{limit: limit}
}

func (b *testBoundedBuffer) Write(p []byte) (n int, err error) {
	remaining := b.limit - b.buf.Len()
	if remaining <= 0 {
		b.overflow = true
		return len(p), nil
	}
	if len(p) > remaining {
		b.overflow = true
		b.buf.Write(p[:remaining])
		return len(p), nil
	}
	return b.buf.Write(p)
}

func (b *testBoundedBuffer) Bytes() []byte {
	return b.buf.Bytes()
}

func (b *testBoundedBuffer) Len() int {
	return b.buf.Len()
}

func (b *testBoundedBuffer) String() string {
	return b.buf.String()
}

func (b *testBoundedBuffer) Dispose() {
	if b == nil {
		return
	}
	clear(b.buf.Bytes())
	b.buf.Reset()
}

type StreamOptionsOutcome int

const (
	StreamOptionsOutcomeAbsent StreamOptionsOutcome = iota
	StreamOptionsOutcomeExactUsageTrue
	StreamOptionsOutcomeUsageFalse
	StreamOptionsOutcomeInvalid
)

func (o StreamOptionsOutcome) String() string {
	switch o {
	case StreamOptionsOutcomeAbsent:
		return "absent"
	case StreamOptionsOutcomeExactUsageTrue:
		return "exact_include_usage_true"
	case StreamOptionsOutcomeUsageFalse:
		return "include_usage_false"
	case StreamOptionsOutcomeInvalid:
		return "invalid"
	default:
		return "unknown"
	}
}

type e2eGatewayFact struct {
	Method                  string
	Path                    string
	AuthPresent             bool
	AuthMatched             bool
	StatusCode              int
	ContentType             string
	StreamOptionsOutcome    StreamOptionsOutcome
	StreamOptionsExactUsage bool
}

type TapViolationKind int

const (
	TapViolationKindNone TapViolationKind = iota
	TapViolationKindFraming
	TapViolationKindBufferOverflow
)

func (k TapViolationKind) String() string {
	switch k {
	case TapViolationKindNone:
		return "none"
	case TapViolationKindFraming:
		return "framing_violation"
	case TapViolationKindBufferOverflow:
		return "buffer_overflow"
	default:
		return "unknown"
	}
}

type e2eTapViolation struct {
	Kind TapViolationKind
}

type e2eOracle struct {
	mu         sync.Mutex
	recording  bool
	facts      []e2eGatewayFact
	violations []e2eTapViolation
}

func (o *e2eOracle) startRecording() {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.recording = true
}

func (o *e2eOracle) stopRecording() {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.recording = false
}

func (o *e2eOracle) recordFact(fact e2eGatewayFact) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.recording {
		o.facts = append(o.facts, fact)
	}
}

func (o *e2eOracle) getFacts() []e2eGatewayFact {
	o.mu.Lock()
	defer o.mu.Unlock()
	copied := make([]e2eGatewayFact, len(o.facts))
	copy(copied, o.facts)
	return copied
}

func (o *e2eOracle) recordViolation(kind TapViolationKind) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.recording {
		o.violations = append(o.violations, e2eTapViolation{Kind: kind})
	}
}

func (o *e2eOracle) getViolations() []e2eTapViolation {
	o.mu.Lock()
	defer o.mu.Unlock()
	copied := make([]e2eTapViolation, len(o.violations))
	copy(copied, o.violations)
	return copied
}

func (o *e2eOracle) violationCount() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return len(o.violations)
}

type e2eTapListener struct {
	net.Listener
	oracle *e2eOracle

	mu          sync.Mutex
	isClosed    bool
	keyScratch  [128]byte
	keyLen      int
	activeConns []*e2eTapConn
}

func newE2ETapListener(inner net.Listener, oracle *e2eOracle, authKey []byte) *e2eTapListener {
	l := &e2eTapListener{
		Listener: inner,
		oracle:   oracle,
	}
	if len(authKey) > 0 && len(authKey) <= len(l.keyScratch) {
		copy(l.keyScratch[:len(authKey)], authKey)
		l.keyLen = len(authKey)
	}
	return l
}

func (l *e2eTapListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	l.mu.Lock()
	if l.isClosed {
		l.mu.Unlock()
		_ = conn.Close()
		return nil, net.ErrClosed
	}
	keySnapshot := make([]byte, l.keyLen)
	copy(keySnapshot, l.keyScratch[:l.keyLen])
	tapConn := newE2ETapConn(conn, l.oracle, keySnapshot)
	clear(keySnapshot)
	l.activeConns = append(l.activeConns, tapConn)
	l.mu.Unlock()
	return tapConn, nil
}

func (l *e2eTapListener) Close() error {
	l.mu.Lock()
	if l.isClosed {
		l.mu.Unlock()
		return nil
	}
	l.isClosed = true
	clear(l.keyScratch[:])
	l.keyLen = 0
	l.mu.Unlock()
	return l.Listener.Close()
}

func (l *e2eTapListener) verifyAllConnectionsScrubbed() (closedCount int, scrubbedCount int, allClean bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	allClean = true
	for _, c := range l.activeConns {
		c.mu.Lock()
		if c.isClosed {
			closedCount++
		} else {
			allClean = false
		}
		if c.isScrubbed {
			scrubbedCount++
		} else {
			allClean = false
		}
		c.mu.Unlock()
	}
	return closedCount, scrubbedCount, allClean && len(l.activeConns) > 0
}

type gatewayShutdownGuard struct {
	server    *gateway.Server
	reportErr func(err error)
	once      sync.Once
	closedErr error
}

func newGatewayShutdownGuard(t testing.TB, server *gateway.Server, reportErr func(err error)) *gatewayShutdownGuard {
	g := &gatewayShutdownGuard{
		server:    server,
		reportErr: reportErr,
	}
	t.Cleanup(func() {
		if err := g.Shutdown(); err != nil && g.reportErr != nil {
			g.reportErr(err)
		}
	})
	return g
}

func (g *gatewayShutdownGuard) Shutdown() error {
	ctxShutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return g.ShutdownWithContext(ctxShutdown)
}

func (g *gatewayShutdownGuard) ShutdownWithContext(ctx context.Context) error {
	g.once.Do(func() {
		if g.server == nil {
			g.closedErr = gateway.ErrInvalidServer
			return
		}
		if ctx == nil {
			g.closedErr = gateway.ErrInvalidServer
			return
		}
		g.closedErr = g.server.Shutdown(ctx)
	})
	return g.closedErr
}

type e2eTapConn struct {
	net.Conn
	oracle *e2eOracle

	mu          sync.Mutex
	overflow    bool
	isClosed    bool
	isScrubbed  bool
	inScratch   [maxTapBufferSize]byte
	inLen       int
	outScratch  [maxTapBufferSize]byte
	outLen      int
	bodyScratch [maxTapBufferSize]byte
	keyScratch  [128]byte
	keyLen      int
	pendingReqs []*e2eGatewayFact
}

func newE2ETapConn(c net.Conn, oracle *e2eOracle, expectedKeyBytes []byte) *e2eTapConn {
	t := &e2eTapConn{
		Conn:   c,
		oracle: oracle,
	}
	if len(expectedKeyBytes) > 0 && len(expectedKeyBytes) <= len(t.keyScratch) {
		copy(t.keyScratch[:len(expectedKeyBytes)], expectedKeyBytes)
		t.keyLen = len(expectedKeyBytes)
	}
	return t
}

func (c *e2eTapConn) scrubLocked() {
	clear(c.inScratch[:])
	c.inLen = 0
	clear(c.outScratch[:])
	c.outLen = 0
	clear(c.bodyScratch[:])
	clear(c.keyScratch[:])
	c.keyLen = 0
	c.pendingReqs = nil
	c.isScrubbed = true
}

func (c *e2eTapConn) Read(b []byte) (n int, err error) {
	n, err = c.Conn.Read(b)
	if n > 0 {
		c.mu.Lock()
		if c.inLen+n > maxTapBufferSize {
			c.overflow = true
			if c.oracle != nil {
				c.oracle.recordViolation(TapViolationKindBufferOverflow)
			}
			c.scrubLocked()
			c.mu.Unlock()
			return n, errors.New("tap input buffer overflow")
		}
		copy(c.inScratch[c.inLen:c.inLen+n], b[:n])
		c.inLen += n
		c.parseRequestsLocked()
		c.mu.Unlock()
	}
	return n, err
}

func (c *e2eTapConn) Write(b []byte) (n int, err error) {
	n, err = c.Conn.Write(b)
	if n > 0 {
		c.mu.Lock()
		if len(c.pendingReqs) > 0 {
			if c.outLen+n > maxTapBufferSize {
				c.overflow = true
				if c.oracle != nil {
					c.oracle.recordViolation(TapViolationKindBufferOverflow)
				}
				c.scrubLocked()
				c.mu.Unlock()
				return n, errors.New("tap output buffer overflow")
			}
			copy(c.outScratch[c.outLen:c.outLen+n], b[:n])
			c.outLen += n
			c.parseResponsesLocked()
		}
		c.mu.Unlock()
	}
	return n, err
}

func (c *e2eTapConn) Close() error {
	c.mu.Lock()
	c.scrubLocked()
	c.isClosed = true
	c.mu.Unlock()
	return c.Conn.Close()
}

func parseContentLength(val []byte, seenAlready bool, maxLimit int) (int, bool) {
	if seenAlready || len(val) == 0 {
		return 0, false
	}
	length := 0
	for _, b := range val {
		if b < '0' || b > '9' {
			return 0, false
		}
		digit := int(b - '0')
		if length > (maxLimit-digit)/10 {
			return 0, false
		}
		length = length*10 + digit
	}
	if length > maxLimit {
		return 0, false
	}
	return length, true
}

func parseRequestLineAndHeaders(rawHeader []byte, expectedKeyBytes []byte) (
	method string,
	path string,
	contentLength int,
	authPresent bool,
	authMatched bool,
	framingValid bool,
) {
	lines := bytes.Split(rawHeader, []byte("\r\n"))
	if len(lines) == 0 {
		return "", "", 0, false, false, false
	}
	firstLine := bytes.TrimSpace(lines[0])
	parts := bytes.Fields(firstLine)
	if len(parts) < 2 {
		return "", "", 0, false, false, false
	}

	if bytes.Equal(parts[0], []byte("POST")) {
		method = "POST"
	} else if bytes.Equal(parts[0], []byte("GET")) {
		method = "GET"
	} else {
		method = "OTHER"
	}

	if bytes.Equal(parts[1], []byte("/v1/chat/completions")) {
		path = "/v1/chat/completions"
	} else if bytes.Equal(parts[1], []byte("/v1/models")) {
		path = "/v1/models"
	} else {
		path = "other"
	}

	contentLengthSeen := false
	bearerPrefix := []byte("Bearer ")

	for _, line := range lines[1:] {
		colon := bytes.IndexByte(line, ':')
		if colon == -1 {
			continue
		}
		name := bytes.TrimSpace(line[:colon])
		val := bytes.TrimSpace(line[colon+1:])

		if bytes.EqualFold(name, []byte("Transfer-Encoding")) {
			return method, path, 0, false, false, false
		} else if bytes.EqualFold(name, []byte("Content-Length")) {
			var ok bool
			contentLength, ok = parseContentLength(val, contentLengthSeen, maxTapBufferSize)
			if !ok {
				return method, path, 0, false, false, false
			}
			contentLengthSeen = true
		} else if bytes.EqualFold(name, []byte("Authorization")) {
			authPresent = true
			if bytes.HasPrefix(val, bearerPrefix) {
				token := val[len(bearerPrefix):]
				if len(token) == len(expectedKeyBytes) && len(expectedKeyBytes) > 0 {
					authMatched = (subtle.ConstantTimeCompare(token, expectedKeyBytes) == 1)
				}
			}
		}
	}

	if method == "POST" {
		if !contentLengthSeen || contentLength <= 0 {
			return method, path, 0, false, false, false
		}
	} else if method == "GET" {
		if contentLengthSeen && contentLength != 0 {
			return method, path, 0, false, false, false
		}
	} else {
		return method, path, 0, false, false, false
	}

	return method, path, contentLength, authPresent, authMatched, true
}

func parseResponseLineAndHeaders(rawHeader []byte) (statusCode int, contentType string) {
	lines := bytes.Split(rawHeader, []byte("\r\n"))
	if len(lines) == 0 {
		return 0, ""
	}
	firstLine := bytes.TrimSpace(lines[0])
	parts := bytes.Fields(firstLine)
	if len(parts) >= 2 {
		for _, b := range parts[1] {
			if b >= '0' && b <= '9' {
				statusCode = statusCode*10 + int(b-'0')
			}
		}
	}

	for _, line := range lines[1:] {
		colon := bytes.IndexByte(line, ':')
		if colon == -1 {
			continue
		}
		name := bytes.TrimSpace(line[:colon])
		val := bytes.TrimSpace(line[colon+1:])
		if bytes.EqualFold(name, []byte("Content-Type")) {
			if bytes.HasPrefix(val, []byte("text/event-stream")) {
				contentType = "text/event-stream"
			} else if bytes.HasPrefix(val, []byte("application/json")) {
				contentType = "application/json"
			} else {
				contentType = "other"
			}
		}
	}
	return statusCode, contentType
}

func isDelimiterOrWhitespace(b byte) bool {
	return b == ',' || b == '}' || b == ']' || b == ' ' || b == '\t' || b == '\r' || b == '\n'
}

type jsonByteScanner struct {
	data []byte
	pos  int
	n    int
}

func (s *jsonByteScanner) skipWhitespace() {
	for s.pos < s.n {
		b := s.data[s.pos]
		if b == ' ' || b == '\t' || b == '\r' || b == '\n' {
			s.pos++
		} else {
			break
		}
	}
}

func (s *jsonByteScanner) peek() byte {
	s.skipWhitespace()
	if s.pos >= s.n {
		return 0
	}
	return s.data[s.pos]
}

func (s *jsonByteScanner) consume(b byte) bool {
	s.skipWhitespace()
	if s.pos < s.n && s.data[s.pos] == b {
		s.pos++
		return true
	}
	return false
}

func (s *jsonByteScanner) scanString() ([]byte, bool) {
	s.skipWhitespace()
	if s.pos >= s.n || s.data[s.pos] != '"' {
		return nil, false
	}
	s.pos++
	start := s.pos
	for s.pos < s.n {
		c := s.data[s.pos]
		if c == '\\' {
			if s.pos+1 >= s.n {
				return nil, false
			}
			s.pos += 2
			continue
		}
		if c == '"' {
			strBytes := s.data[start:s.pos]
			s.pos++
			return strBytes, true
		}
		if c < 0x20 {
			return nil, false
		}
		s.pos++
	}
	return nil, false
}

func (s *jsonByteScanner) skipValue() bool {
	s.skipWhitespace()
	if s.pos >= s.n {
		return false
	}
	c := s.data[s.pos]
	if c == '"' {
		_, ok := s.scanString()
		return ok
	}
	if c == '{' {
		s.pos++
		depth := 1
		for s.pos < s.n && depth > 0 {
			b := s.data[s.pos]
			if b == '\\' {
				if s.pos+1 >= s.n {
					return false
				}
				s.pos += 2
				continue
			}
			if b == '"' {
				s.pos++
				for s.pos < s.n {
					if s.data[s.pos] == '\\' {
						if s.pos+1 >= s.n {
							return false
						}
						s.pos += 2
						continue
					}
					if s.data[s.pos] == '"' {
						s.pos++
						break
					}
					s.pos++
				}
				continue
			}
			if b == '{' {
				depth++
			} else if b == '}' {
				depth--
			}
			s.pos++
		}
		return depth == 0
	}
	if c == '[' {
		s.pos++
		depth := 1
		for s.pos < s.n && depth > 0 {
			b := s.data[s.pos]
			if b == '\\' {
				if s.pos+1 >= s.n {
					return false
				}
				s.pos += 2
				continue
			}
			if b == '"' {
				s.pos++
				for s.pos < s.n {
					if s.data[s.pos] == '\\' {
						if s.pos+1 >= s.n {
							return false
						}
						s.pos += 2
						continue
					}
					if s.data[s.pos] == '"' {
						s.pos++
						break
					}
					s.pos++
				}
				continue
			}
			if b == '[' {
				depth++
			} else if b == ']' {
				depth--
			}
			s.pos++
		}
		return depth == 0
	}

	for s.pos < s.n {
		b := s.data[s.pos]
		if isDelimiterOrWhitespace(b) {
			return true
		}
		s.pos++
	}
	return true
}

func parseStreamOptionsFromJSON(scratch []byte) StreamOptionsOutcome {
	s := &jsonByteScanner{data: scratch, n: len(scratch)}
	if !s.consume('{') {
		return StreamOptionsOutcomeInvalid
	}

	found := false
	outcome := StreamOptionsOutcomeAbsent
	targetKey := []byte("stream_options")
	includeUsageKey := []byte("include_usage")

	if s.consume('}') {
		s.skipWhitespace()
		if s.pos != s.n {
			return StreamOptionsOutcomeInvalid
		}
		return StreamOptionsOutcomeAbsent
	}

	for s.pos < s.n {
		s.skipWhitespace()
		if s.peek() != '"' {
			return StreamOptionsOutcomeInvalid
		}
		keyBytes, ok := s.scanString()
		if !ok {
			return StreamOptionsOutcomeInvalid
		}
		if !s.consume(':') {
			return StreamOptionsOutcomeInvalid
		}

		if bytes.Equal(keyBytes, targetKey) {
			if found {
				return StreamOptionsOutcomeInvalid
			}
			found = true

			if !s.consume('{') {
				s.skipValue()
				outcome = StreamOptionsOutcomeInvalid
			} else {
				hasIncludeUsage := false
				includeUsageVal := false
				hasExtraKeys := false

				if s.consume('}') {
					outcome = StreamOptionsOutcomeInvalid
				} else {
					for s.pos < s.n {
						s.skipWhitespace()
						if s.peek() != '"' {
							return StreamOptionsOutcomeInvalid
						}
						subKey, ok := s.scanString()
						if !ok {
							return StreamOptionsOutcomeInvalid
						}
						if !s.consume(':') {
							return StreamOptionsOutcomeInvalid
						}

						if bytes.Equal(subKey, includeUsageKey) {
							if hasIncludeUsage {
								return StreamOptionsOutcomeInvalid
							}
							hasIncludeUsage = true
							s.skipWhitespace()
							if s.pos+4 <= s.n && bytes.Equal(s.data[s.pos:s.pos+4], []byte("true")) {
								after := s.pos + 4
								if after < s.n && !isDelimiterOrWhitespace(s.data[after]) {
									return StreamOptionsOutcomeInvalid
								}
								includeUsageVal = true
								s.pos += 4
							} else if s.pos+5 <= s.n && bytes.Equal(s.data[s.pos:s.pos+5], []byte("false")) {
								after := s.pos + 5
								if after < s.n && !isDelimiterOrWhitespace(s.data[after]) {
									return StreamOptionsOutcomeInvalid
								}
								includeUsageVal = false
								s.pos += 5
							} else {
								s.skipValue()
								hasExtraKeys = true
							}
						} else {
							hasExtraKeys = true
							if !s.skipValue() {
								return StreamOptionsOutcomeInvalid
							}
						}

						s.skipWhitespace()
						if s.consume('}') {
							break
						}
						if !s.consume(',') {
							return StreamOptionsOutcomeInvalid
						}
					}

					if hasExtraKeys || !hasIncludeUsage {
						outcome = StreamOptionsOutcomeInvalid
					} else if includeUsageVal {
						outcome = StreamOptionsOutcomeExactUsageTrue
					} else {
						outcome = StreamOptionsOutcomeUsageFalse
					}
				}
			}
		} else {
			if !s.skipValue() {
				return StreamOptionsOutcomeInvalid
			}
		}

		s.skipWhitespace()
		if s.consume('}') {
			break
		}
		if !s.consume(',') {
			return StreamOptionsOutcomeInvalid
		}
	}

	s.skipWhitespace()
	if s.pos != s.n {
		return StreamOptionsOutcomeInvalid
	}

	if !found {
		return StreamOptionsOutcomeAbsent
	}
	return outcome
}

func (c *e2eTapConn) parseRequestsLocked() {
	for {
		raw := c.inScratch[:c.inLen]
		headerEnd := bytes.Index(raw, []byte("\r\n\r\n"))
		if headerEnd == -1 {
			return
		}
		headerBytes := raw[:headerEnd]
		method, path, contentLength, authPresent, authMatched, framingValid := parseRequestLineAndHeaders(headerBytes, c.keyScratch[:c.keyLen])
		if !framingValid {
			c.overflow = true
			if c.oracle != nil {
				c.oracle.recordViolation(TapViolationKindFraming)
			}
			c.scrubLocked()
			return
		}

		totalReqLen := headerEnd + 4 + contentLength
		if c.inLen < totalReqLen {
			return
		}

		bodyBytes := raw[headerEnd+4 : totalReqLen]
		streamOutcome := StreamOptionsOutcomeAbsent
		if len(bodyBytes) > 0 && len(bodyBytes) <= len(c.bodyScratch) {
			copy(c.bodyScratch[:len(bodyBytes)], bodyBytes)
			streamOutcome = parseStreamOptionsFromJSON(c.bodyScratch[:len(bodyBytes)])
			clear(c.bodyScratch[:len(bodyBytes)])
		}

		fact := e2eGatewayFact{
			Method:                  method,
			Path:                    path,
			AuthPresent:             authPresent,
			AuthMatched:             authMatched,
			StreamOptionsOutcome:    streamOutcome,
			StreamOptionsExactUsage: streamOutcome == StreamOptionsOutcomeExactUsageTrue,
		}

		c.pendingReqs = append(c.pendingReqs, &fact)

		remainingLen := c.inLen - totalReqLen
		if remainingLen > 0 {
			copy(c.inScratch[:remainingLen], c.inScratch[totalReqLen:c.inLen])
			clear(c.inScratch[remainingLen:c.inLen])
			c.inLen = remainingLen
		} else {
			clear(c.inScratch[:c.inLen])
			c.inLen = 0
		}
	}
}

func (c *e2eTapConn) parseResponsesLocked() {
	for len(c.pendingReqs) > 0 {
		raw := c.outScratch[:c.outLen]
		idx := bytes.Index(raw, []byte("HTTP/1."))
		if idx == -1 {
			clear(c.outScratch[:c.outLen])
			c.outLen = 0
			return
		}
		if idx > 0 {
			remaining := c.outLen - idx
			copy(c.outScratch[:remaining], c.outScratch[idx:c.outLen])
			clear(c.outScratch[remaining:c.outLen])
			c.outLen = remaining
			raw = c.outScratch[:c.outLen]
		}
		headerEnd := bytes.Index(raw, []byte("\r\n\r\n"))
		if headerEnd == -1 {
			return
		}

		statusCode, contentType := parseResponseLineAndHeaders(raw[:headerEnd])

		req := c.pendingReqs[0]
		c.pendingReqs = c.pendingReqs[1:]
		req.StatusCode = statusCode
		req.ContentType = contentType

		if c.oracle != nil {
			c.oracle.recordFact(*req)
		}

		remainingLen := c.outLen - (headerEnd + 4)
		if remainingLen > 0 {
			copy(c.outScratch[:remainingLen], c.outScratch[headerEnd+4:c.outLen])
			clear(c.outScratch[remainingLen:c.outLen])
			c.outLen = remainingLen
		} else {
			clear(c.outScratch[:c.outLen])
			c.outLen = 0
		}
	}
}

type e2eGatewayCredentialProvider struct {
	key []byte
}

func (p *e2eGatewayCredentialProvider) GatewayKeySlots() int {
	return 1
}

func (p *e2eGatewayCredentialProvider) CurrentGatewayCredentials(ctx context.Context) (gateway.GatewayCredentials, error) {
	if ctx == nil || ctx.Err() != nil {
		return gateway.GatewayCredentials{}, errors.New("context_canceled")
	}
	return gateway.NewGatewayCredentials([][]byte{p.key}, nil, bytes.Repeat([]byte("m"), 32))
}

type e2eAccountAccessor struct {
	account accounts.Account
	family  models.FamilyID
}

func (a *e2eAccountAccessor) ResolveActiveAccount(
	ctx context.Context,
	id accounts.AccountID,
) (accounts.Account, bool, error) {
	if id == a.account.ID {
		return a.account, true, nil
	}
	return accounts.Account{}, false, nil
}

type e2eAccountActivator struct{}

func (*e2eAccountActivator) ApplyActivation(accounts.Account) error {
	return nil
}

type e2eHostModelResolver struct {
	mu           sync.Mutex
	calls        int
	expectedHost models.HostModelID
	resolution   gateway.HostModelResolution
}

func (r *e2eHostModelResolver) callCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.calls
}

func (r *e2eHostModelResolver) ResolveHostModel(
	ctx context.Context,
	id models.HostModelID,
) (gateway.HostModelResolution, app.ModelHostDisposition, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls++
	if id == r.expectedHost {
		return r.resolution, app.ModelHostServing, nil
	}
	return gateway.HostModelResolution{}, app.ModelHostUnknown, nil
}

type e2eModelListResolver struct {
	mu       sync.Mutex
	calls    int
	listings []gateway.HostModelListing
}

func (r *e2eModelListResolver) callCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.calls
}

func (r *e2eModelListResolver) ListHostModels(
	ctx context.Context,
) (gateway.ModelListResult, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls++
	return gateway.ModelListResult{
		Listings: r.listings,
	}, nil
}

type e2eVariantAccessor struct {
	host models.HostModelID
	vars models.ServingVariants
}

func (a *e2eVariantAccessor) HostModelID() models.HostModelID {
	return a.host
}

func (a *e2eVariantAccessor) Variants(accounts.AccountID) models.ServingVariants {
	return a.vars
}

type e2eChatExecutionSnapshot struct {
	calls                 int
	lastModelMatches      bool
	lastStreamMatches     bool
	lastUserMsgExactMatch bool
	toolsPresent          bool
	toolsCount            int
}

type e2eChatExecution struct {
	mu                    sync.Mutex
	calls                 int
	expectedHost          models.HostModelID
	lastModelMatches      bool
	lastStreamMatches     bool
	lastUserMsgExactMatch bool
	toolsPresent          bool
	toolsCount            int
}

func (e *e2eChatExecution) snapshot() e2eChatExecutionSnapshot {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e2eChatExecutionSnapshot{
		calls:                 e.calls,
		lastModelMatches:      e.lastModelMatches,
		lastStreamMatches:     e.lastStreamMatches,
		lastUserMsgExactMatch: e.lastUserMsgExactMatch,
		toolsPresent:          e.toolsPresent,
		toolsCount:            e.toolsCount,
	}
}

func (e *e2eChatExecution) Execute(
	ctx context.Context,
	req app.ExecutionRequest,
	accs []accounts.Account,
	accessor corerouter.VariantAccessor,
	consumer app.ExecutionEventConsumer,
) app.ExecutionFailure {
	e.mu.Lock()
	e.calls++
	e.lastModelMatches = req.Model().Variant().HostModelID() == e.expectedHost
	e.lastStreamMatches = req.Stream()
	msgs := req.Messages()
	if len(msgs) > 0 {
		last := msgs[len(msgs)-1]
		if last.Role() == app.ExecutionRoleUser {
			contentList := last.Content()
			if len(contentList) == 1 {
				txt, ok := contentList[0].Text()
				if ok && txt == "ping" {
					e.lastUserMsgExactMatch = true
				}
			}
		}
	}
	e.toolsPresent = len(req.Tools()) > 0
	e.toolsCount = len(req.Tools())
	e.mu.Unlock()

	contentEv, err := app.NewExecutionContentEvent("pong")
	if err != nil {
		f, _ := app.NewExecutionFailure(app.ExecutionFailureResponseStarted)
		return f
	}
	if err := consumer(contentEv); err != nil {
		f, _ := app.NewExecutionFailure(app.ExecutionFailureResponseStarted)
		return f
	}
	finishEv, err := app.NewExecutionFinishEvent(app.ExecutionFinishStop)
	if err != nil {
		f, _ := app.NewExecutionFailure(app.ExecutionFailureResponseStarted)
		return f
	}
	if err := consumer(finishEv); err != nil {
		f, _ := app.NewExecutionFailure(app.ExecutionFailureResponseStarted)
		return f
	}
	return app.NoExecutionFailure()
}

func createE2EChatFixture(t *testing.T, hostModel string) (
	accounts.Account,
	models.FamilyID,
	gateway.HostModelResolution,
) {
	t.Helper()
	accountID, _ := accounts.ParseAccountID("e2e-account")
	providerID, _ := accounts.ParseProviderID("google-gemini")
	kind, _ := accounts.ParseAccountKind("personal")
	scope, _ := accounts.ParseScopeKey("personal")
	label, _ := accounts.ParseDisplayLabel("E2E Gemini")
	generation, _ := accounts.NewGeneration(1)
	now := time.Now().UTC()
	timestamp, _ := accounts.ParseTimestamp(now.Format(time.RFC3339Nano))
	account := accounts.Account{
		ID:                   accountID,
		ProviderID:           providerID,
		Kind:                 kind,
		ScopeKey:             scope,
		DisplayLabel:         label,
		ManualInactive:       false,
		AuthenticationState:  accounts.AuthenticationReady,
		SetupState:           accounts.SetupReady,
		CredentialGeneration: generation,
		CreatedAt:            timestamp,
		UpdatedAt:            timestamp,
	}
	if err := account.Validate(); err != nil {
		t.Fatalf("account fixture invalid: %v", err)
	}

	familyID, _ := models.ParseFamilyID("gemini-flash")
	host, err := models.ParseHostModelID(hostModel)
	if err != nil {
		t.Fatalf("host model parse failed: %v", err)
	}
	providerModel, _ := models.ParseProviderModelID("gemini-2.5-flash")
	upstream, _ := models.ParseUpstreamExecutionModelID("gemini-2.5-flash")
	display, _ := models.ParseDisplayName("Gemini 2.5 Flash")
	contextLimit, _ := models.NewTokenLimit(1048576)
	outputLimit, _ := models.NewTokenLimit(65536)

	variant, err := models.NewServingVariant(models.ServingVariantInput{
		HostModelID:              host,
		ProviderModelID:          providerModel,
		UpstreamExecutionModelID: upstream,
		FamilyID:                 familyID,
		DisplayName:              display,
		Capabilities:             []models.Capability{models.CapabilityText},
		ContextTokenLimit:        contextLimit,
		OutputTokenLimit:         outputLimit,
		Freshness:                models.FreshnessFresh,
	})
	if err != nil {
		t.Fatalf("serving variant invalid: %v", err)
	}

	identity, err := app.NewExecutionModelIdentity(account.ProviderID, variant)
	if err != nil {
		t.Fatalf("execution model identity invalid: %v", err)
	}

	variants, err := models.NewServingVariants([]models.ServingVariant{variant})
	if err != nil {
		t.Fatalf("serving variants collection invalid: %v", err)
	}

	resolution := gateway.HostModelResolution{
		Identity:          identity,
		AvailableAccounts: []accounts.Account{account},
		Variants:          &e2eVariantAccessor{host: host, vars: variants},
	}
	return account, familyID, resolution
}

func isCanonicalVenvBin(p string) bool {
	clean := filepath.Clean(p)
	if filepath.Base(clean) != "hermes" {
		return false
	}
	binDir := filepath.Dir(clean)
	if filepath.Base(binDir) != "bin" {
		return false
	}
	venvDir := filepath.Dir(binDir)
	return filepath.Base(venvDir) == "venv"
}

func resolveHermesEnvironment() (venvBin string, installDir string, pythonBin string, pythonRuntimeDir string, err error) {
	return resolveHermesEnvironmentFromPath(os.Getenv("W8RO_HERMES_BINARY"))
}

func resolveHermesEnvironmentFromPath(raw string) (venvBin string, installDir string, pythonBin string, pythonRuntimeDir string, err error) {
	if raw == "" {
		raw = "hermes"
	}
	var clean string
	if strings.Contains(raw, string(filepath.Separator)) {
		var statErr error
		clean, statErr = filepath.Abs(filepath.Clean(raw))
		if statErr != nil {
			return "", "", "", "", errHermesPathResolutionFailed
		}
		info, err := os.Stat(clean)
		if err != nil {
			return "", "", "", "", errHermesExecutableNotFound
		}
		if info.IsDir() || info.Mode()&0o111 == 0 {
			return "", "", "", "", errHermesNotExecutable
		}
	} else {
		resolved, err := exec.LookPath(raw)
		if err != nil {
			return "", "", "", "", errHermesExecutableNotFound
		}
		var cleanErr error
		clean, cleanErr = filepath.Abs(filepath.Clean(resolved))
		if cleanErr != nil {
			return "", "", "", "", errHermesPathResolutionFailed
		}
		info, err := os.Stat(clean)
		if err != nil || info.IsDir() || info.Mode()&0o111 == 0 {
			return "", "", "", "", errHermesNotExecutable
		}
	}

	if isCanonicalVenvBin(clean) {
		venvBin = clean
	} else {
		data, err := os.ReadFile(clean)
		if err != nil || len(data) > 4096 {
			return "", "", "", "", errHermesWrapperInvalid
		}
		defer clear(data)

		if !bytes.HasPrefix(data, []byte("#!")) {
			return "", "", "", "", errHermesWrapperInvalid
		}

		lines := strings.Split(string(data), "\n")
		var targetCandidate string
		for _, line := range lines {
			line = strings.TrimSpace(line)
			if strings.HasPrefix(line, "exec ") {
				fields := strings.Fields(line)
				if len(fields) >= 2 {
					target := strings.Trim(fields[1], `"`)
					targetCandidate = target
					break
				}
			}
		}
		if targetCandidate == "" || !filepath.IsAbs(targetCandidate) {
			return "", "", "", "", errHermesWrapperInvalid
		}
		cleanTarget := filepath.Clean(targetCandidate)
		if !isCanonicalVenvBin(cleanTarget) {
			return "", "", "", "", errHermesVenvInvalid
		}
		tInfo, err := os.Stat(cleanTarget)
		if err != nil || tInfo.IsDir() || tInfo.Mode()&0o111 == 0 {
			return "", "", "", "", errHermesVenvInvalid
		}
		venvBin = cleanTarget
	}

	venvDir := filepath.Dir(filepath.Dir(venvBin))
	installDir = filepath.Dir(venvDir)

	pythonBin = filepath.Join(venvDir, "bin", "python3")
	pyInfo, err := os.Stat(pythonBin)
	if err != nil || pyInfo.IsDir() || pyInfo.Mode()&0o111 == 0 {
		return "", "", "", "", errHermesPythonInvalid
	}

	evalPython, err := filepath.EvalSymlinks(pythonBin)
	if err != nil {
		return "", "", "", "", errHermesPythonInvalid
	}
	pythonRuntimeDir = filepath.Dir(filepath.Dir(evalPython))

	return venvBin, installDir, pythonBin, pythonRuntimeDir, nil
}

func setupIsolatedE2EProfile(t *testing.T, venvDir string) (string, []string) {
	t.Helper()
	taskBase := filepath.Clean(os.TempDir())
	info, err := os.Stat(taskBase)
	if err != nil || !info.IsDir() {
		t.Fatalf("invalid taskBase: exit_code=1")
	}

	taskRoot, err := os.MkdirTemp(taskBase, "w8ro-hermes-e2e-*")
	if err != nil {
		t.Fatalf("failed to create taskRoot: exit_code=1")
	}

	t.Cleanup(func() {
		if filepath.Dir(taskRoot) != taskBase || !strings.HasPrefix(filepath.Base(taskRoot), "w8ro-hermes-e2e-") {
			t.Fatalf("cleanup aborted: path outside expected prefix")
		}
		lstat, err := os.Lstat(taskRoot)
		if err != nil {
			t.Fatalf("cleanup lstat failed")
		}
		if lstat.Mode()&os.ModeSymlink != 0 || !lstat.IsDir() {
			t.Fatalf("cleanup aborted: invalid taskRoot mode")
		}
		if lstat.Sys().(*syscall.Stat_t).Uid != uint32(os.Getuid()) {
			t.Fatalf("cleanup aborted: taskRoot not owned by current user")
		}
		if err := os.RemoveAll(taskRoot); err != nil {
			t.Fatalf("cleanup RemoveAll failed")
		}
		if _, err := os.Stat(taskRoot); !os.IsNotExist(err) {
			t.Fatalf("cleanup physical retention zero failure: taskRoot still exists")
		}
	})

	if err := os.Chmod(taskRoot, 0o700); err != nil {
		t.Fatalf("failed to chmod taskRoot")
	}

	hermesHome := filepath.Join(taskRoot, ".hermes")
	if err := os.MkdirAll(hermesHome, 0o700); err != nil {
		t.Fatalf("failed to create .hermes dir")
	}

	taskTmp := filepath.Join(taskRoot, "tmp")
	if err := os.MkdirAll(taskTmp, 0o700); err != nil {
		t.Fatalf("failed to create tmp dir")
	}

	env := []string{
		"HOME=" + taskRoot,
		"HERMES_HOME=" + hermesHome,
		"TMPDIR=" + taskTmp,
		"PATH=" + filepath.Join(venvDir, "bin") + ":" + sanitizedPATH,
		"PYTHONDONTWRITEBYTECODE=1",
		"PYTHONNOUSERSITE=1",
		"NO_COLOR=1",
	}

	return taskRoot, env
}

func compileDarwinSeatbelt(
	t *testing.T,
	taskRoot string,
	allowedPort int,
	venvBin string,
	installDir string,
	pythonRuntimeDir string,
) string {
	t.Helper()
	seatbeltDir := filepath.Join(taskRoot, "seatbelt")
	if err := os.MkdirAll(seatbeltDir, 0o700); err != nil {
		t.Fatalf("failed to create seatbelt dir")
	}

	evalTaskRoot, err := filepath.EvalSymlinks(taskRoot)
	if err != nil {
		evalTaskRoot = taskRoot
	}

	venvDir := filepath.Dir(filepath.Dir(venvBin))

	home := testhome.RealHome(t)

	seatbeltTemplate := `(version 1)
(deny default)
(import "system.sb")
(allow process-exec (literal "%s"))
(allow process-exec (subpath "%s"))
(allow process-exec (subpath "%s"))
(allow process-fork)
(allow sysctl-read)
(deny network-outbound)
(allow network-outbound (remote ip "localhost:%d"))
(deny file-write*)
(allow file-write* (subpath "%s"))
(allow file-write* (subpath "%s"))
(allow file-write* (literal "/dev/null") (literal "/dev/zero") (literal "/dev/dtracehelper"))
(deny file-read* (literal "%s/.env"))
(deny file-read* (literal "%s/.hermes/config.yaml"))
(deny file-read* (literal "%s/.hermes/.env"))
(deny file-read* (literal "%s/.hermes/auth.json"))
(deny file-read* (literal "%s/.hermes/SOUL.md"))
(deny file-read* (literal "%s/.hermes/state.db"))
(deny file-read* (literal "%s/.hermes/state.db-wal"))
(deny file-read* (literal "%s/.hermes/state.db-shm"))
(deny file-read* (subpath "%s/.hermes/sessions"))
(deny file-read* (subpath "%s/.hermes/profiles"))
(deny file-read* (subpath "%s/.hermes/cache"))
(deny file-read* file-write* (subpath %q) (subpath %q))
(allow default)
`
	profile := fmt.Sprintf(
		seatbeltTemplate,
		venvBin,
		venvDir,
		pythonRuntimeDir,
		allowedPort,
		taskRoot,
		evalTaskRoot,
		installDir,
		home,
		home,
		home,
		home,
		home,
		home,
		home,
		home,
		home,
		home,
		filepath.Join(home, config.StateDirName),
		filepath.Join(home, "."+"w8router"),
	)

	seatbeltPath := filepath.Join(seatbeltDir, "profile.sb")
	if err := os.WriteFile(seatbeltPath, []byte(profile), 0o600); err != nil {
		t.Fatalf("failed to write seatbelt profile")
	}

	ctxCompile, cancelCompile := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelCompile()
	cmd := exec.CommandContext(ctxCompile, "sandbox-exec", "-f", seatbeltPath, "/usr/bin/true")
	cmd.Dir = taskRoot
	if err := cmd.Run(); err != nil {
		t.Fatalf("sandbox profile verification failed on host: exit_code=1")
	}

	return seatbeltPath
}

func TestHermesHermeticE2E(t *testing.T) {
	venvBin, installDir, pythonBin, pythonRuntimeDir, err := resolveHermesEnvironment()
	if err != nil {
		t.Fatalf("acceptance invocation requires hermes binary: %v", err)
	}

	venvDir := filepath.Dir(filepath.Dir(venvBin))
	taskRoot, baseEnv := setupIsolatedE2EProfile(t, venvDir)
	taskBase := filepath.Clean(os.TempDir())

	// 1. Verify exact git commit in installDir
	ctxCommit, cancelCommit := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelCommit()
	cmdCommit := exec.CommandContext(ctxCommit, "git", "-C", installDir, "rev-parse", "HEAD")
	cmdCommit.Dir = taskRoot
	commitOut, err := cmdCommit.Output()
	if err != nil {
		t.Fatalf("git rev-parse HEAD check failed: exit_code=1")
	}
	actualCommit := strings.TrimSpace(string(commitOut))
	if actualCommit != expectedHermesCommit {
		t.Fatalf("acceptance invocation requires exact pinned hermes commit (matched=false)")
	}

	// 2. Setup Production Gateway Seam with Injected Ephemeral Listener & Tapping Oracle
	ephemeralListener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("failed to listen on ephemeral loopback: %v", err)
	}
	t.Cleanup(func() {
		_ = ephemeralListener.Close()
	})
	allowedPort := ephemeralListener.Addr().(*net.TCPAddr).Port

	keyBytes := []byte(correctGatewayKey)
	t.Cleanup(func() { clear(keyBytes) })

	oracle := &e2eOracle{}
	tapListener := newE2ETapListener(ephemeralListener, oracle, keyBytes)

	account, familyID, resolution := createE2EChatFixture(t, testHostModelID)
	host, _ := models.ParseHostModelID(testHostModelID)

	providerKey := make([]byte, len(keyBytes))
	copy(providerKey, keyBytes)
	t.Cleanup(func() { clear(providerKey) })
	keyProv := &e2eGatewayCredentialProvider{key: providerKey}
	accAccessor := &e2eAccountAccessor{account: account, family: familyID}
	accActivator := &e2eAccountActivator{}
	hostResolver := &e2eHostModelResolver{
		expectedHost: host,
		resolution:   resolution,
	}
	modelListResolver := &e2eModelListResolver{
		listings: []gateway.HostModelListing{{Primary: host}},
	}
	chatExec := &e2eChatExecution{
		expectedHost: host,
	}

	gwServer, err := gateway.NewServer(
		keyProv,
		accAccessor,
		accActivator,
		hostResolver,
		modelListResolver,
		chatExec,
		func(network, _ string) (net.Listener, error) {
			if network == "tcp6" {
				return nil, syscall.EAFNOSUPPORT
			}
			return tapListener, nil
		},
	)
	if err != nil {
		t.Fatalf("failed to create gateway server: %v", err)
	}
	shutdownGuard := newGatewayShutdownGuard(t, gwServer, func(err error) {
		t.Errorf("gateway server cleanup shutdown error: %v", err)
	})

	if err := gwServer.Start(); err != nil {
		t.Fatalf("gateway server start failed: %v", err)
	}
	if err := gwServer.MarkReady(); err != nil {
		t.Fatalf("gateway server mark ready failed: %v", err)
	}

	fakeURL := fmt.Sprintf("http://127.0.0.1:%d/v1", allowedPort)

	// 3. Compile Seatbelt Profile
	seatbeltPath := compileDarwinSeatbelt(t, taskRoot, allowedPort, venvBin, installDir, pythonRuntimeDir)

	// 4. Verify Python interpreter linkage in single chain under sandbox
	ctxPy, cancelPy := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelPy()
	cmdPy := exec.CommandContext(
		ctxPy,
		"sandbox-exec", "-f", seatbeltPath,
		pythonBin, "-c", "import sys; print(sys.prefix)",
	)
	cmdPy.Dir = taskRoot
	cmdPy.Env = baseEnv
	pyOut, err := cmdPy.Output()
	if err != nil {
		t.Fatalf("python interpreter check failed: stage=python_probe exit_code=1")
	}
	if strings.TrimSpace(string(pyOut)) != venvDir {
		t.Fatalf("python interpreter venv mismatch: stage=python_probe matched=false")
	}

	// 5. Sandbox Self-Tests
	deniedListener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("failed to listen for negative probe: %v", err)
	}
	deniedPort := deniedListener.Addr().(*net.TCPAddr).Port
	defer deniedListener.Close()

	// Probe 1: Allowed loopback probe
	ctxAllowed, cancelAllowed := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelAllowed()
	cmdAllowed := exec.CommandContext(
		ctxAllowed,
		"sandbox-exec", "-f", seatbeltPath,
		pythonBin, "-c",
		fmt.Sprintf("import socket, sys; s = socket.socket(); s.settimeout(1.0); s.connect(('127.0.0.1', %d)); sys.exit(0)", allowedPort),
	)
	cmdAllowed.Dir = taskRoot
	cmdAllowed.Env = baseEnv
	if err := cmdAllowed.Run(); err != nil {
		t.Fatalf("sandbox self-test allowed loopback probe failed: stage=sandbox_self_test probe=allowed_loopback exit_code=1")
	}

	// Probe 2: Denied loopback probe
	ctxDenied, cancelDenied := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelDenied()
	cmdDenied := exec.CommandContext(
		ctxDenied,
		"sandbox-exec", "-f", seatbeltPath,
		pythonBin, "-c",
		fmt.Sprintf("import socket, sys; s = socket.socket(); s.settimeout(1.0); s.connect(('127.0.0.1', %d)); sys.exit(0)", deniedPort),
	)
	cmdDenied.Dir = taskRoot
	cmdDenied.Env = baseEnv
	if err := cmdDenied.Run(); err == nil {
		t.Fatalf("sandbox self-test denied loopback probe unexpectedly succeeded: stage=sandbox_self_test probe=denied_loopback")
	}

	// Probe 3: Denied non-loopback probe (IANA TEST-NET-1 192.0.2.1:80)
	ctxNonLoopback, cancelNonLoopback := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelNonLoopback()
	cmdNonLoopback := exec.CommandContext(
		ctxNonLoopback,
		"sandbox-exec", "-f", seatbeltPath,
		pythonBin, "-c",
		"import socket, sys; s = socket.socket(); s.settimeout(0.5); s.connect(('192.0.2.1', 80)); sys.exit(0)",
	)
	cmdNonLoopback.Dir = taskRoot
	cmdNonLoopback.Env = baseEnv
	if err := cmdNonLoopback.Run(); err == nil {
		t.Fatalf("sandbox self-test denied non-loopback probe unexpectedly succeeded: stage=sandbox_self_test probe=denied_non_loopback")
	}

	// Probe 4: Allowed write probe inside taskRoot
	probeWriteFile := filepath.Join(taskRoot, "allowed_write_test.txt")
	ctxWriteAllowed, cancelWriteAllowed := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelWriteAllowed()
	cmdWriteAllowed := exec.CommandContext(
		ctxWriteAllowed,
		"sandbox-exec", "-f", seatbeltPath,
		"/bin/sh", "-c",
		fmt.Sprintf("echo 'test' > %q", probeWriteFile),
	)
	cmdWriteAllowed.Dir = taskRoot
	cmdWriteAllowed.Env = baseEnv
	if err := cmdWriteAllowed.Run(); err != nil {
		t.Fatalf("sandbox self-test allowed write probe failed inside taskRoot: stage=sandbox_self_test probe=allowed_write exit_code=1")
	}

	// Probe 5: Denied write probe outside taskRoot in sibling directory
	siblingDir, err := os.MkdirTemp(taskBase, "w8ro-sibling-deny-*")
	if err != nil {
		t.Fatalf("failed to create sibling dir for write test: %v", err)
	}
	siblingCleaned := false
	cleanupSibling := func() {
		if !siblingCleaned {
			siblingCleaned = true
			if err := os.RemoveAll(siblingDir); err != nil {
				t.Fatalf("sibling dir cleanup failed: %v", err)
			}
			if _, err := os.Stat(siblingDir); !os.IsNotExist(err) {
				t.Fatalf("sibling dir physical retention_zero failed")
			}
		}
	}
	defer cleanupSibling()

	probeDeniedFile := filepath.Join(siblingDir, "denied_write_test.txt")
	ctxWriteDenied, cancelWriteDenied := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelWriteDenied()
	cmdWriteDenied := exec.CommandContext(
		ctxWriteDenied,
		"sandbox-exec", "-f", seatbeltPath,
		"/bin/sh", "-c",
		fmt.Sprintf("echo 'test' > %q", probeDeniedFile),
	)
	cmdWriteDenied.Dir = taskRoot
	cmdWriteDenied.Env = baseEnv
	errWriteDenied := cmdWriteDenied.Run()
	if errWriteDenied == nil {
		t.Fatalf("sandbox self-test denied write probe unexpectedly succeeded outside taskRoot: stage=sandbox_self_test probe=denied_write")
	}
	var exitErr *exec.ExitError
	if !errors.As(errWriteDenied, &exitErr) || exitErr.ExitCode() == 0 {
		t.Fatalf("sandbox self-test denied write probe did not exit with concrete non-zero code: stage=sandbox_self_test probe=denied_write")
	}
	cleanupSibling()

	// 6. Test hermes --version under sandbox
	stdoutVer := newTestBoundedBuffer(4096)
	defer stdoutVer.Dispose()
	ctxVer, cancelVer := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelVer()
	cmdVer := exec.CommandContext(ctxVer, "sandbox-exec", "-f", seatbeltPath, venvBin, "--version")
	cmdVer.Dir = taskRoot
	cmdVer.Env = baseEnv
	cmdVer.Stdout = stdoutVer
	if err := cmdVer.Run(); err != nil || stdoutVer.overflow {
		t.Fatalf("hermes --version under sandbox failed: stage=version_probe exit_code=1 overflow=%v", stdoutVer.overflow)
	}

	parsedVer, ok := parseEvidenceVersion(stdoutVer.Bytes())
	if !ok || parsedVer != expectedHermesVersion {
		t.Fatalf("hermes --version banner mismatch: stage=version_parse ok=%v version_matches=%v", ok, parsedVer == expectedHermesVersion)
	}

	// 7. Write task-owned config.yaml with canonical providers.w8ro entry
	hermesHome := filepath.Join(taskRoot, ".hermes")
	taskConfig := fmt.Sprintf(`providers:
  `+config.PlatformConnectionName+`:
    api: %s
    api_key: '%s'
    transport: chat_completions
agent:
  disabled_toolsets:
    - terminal
model:
  context_length: 1048576
auxiliary:
  title_generation:
    enabled: false
`, fakeURL, correctGatewayKey)

	configPath := filepath.Join(hermesHome, "config.yaml")
	configBytes := []byte(taskConfig)
	if err := os.WriteFile(configPath, configBytes, 0o600); err != nil {
		t.Fatalf("failed to write task config.yaml: %v", err)
	}
	clear(configBytes)

	// Write cache/local_endpoint_probes.json to suppress local server discovery waterfalls
	cacheDir := filepath.Join(hermesHome, "cache")
	if err := os.MkdirAll(cacheDir, 0o700); err != nil {
		t.Fatalf("failed to create cache dir: %v", err)
	}
	serverRoot := fmt.Sprintf("http://127.0.0.1:%d", allowedPort)
	cacheKey := fmt.Sprintf("server_type:%s", serverRoot)
	cacheData := map[string]any{
		cacheKey: map[string]any{
			"value": "generic_openai",
			"ts":    float64(time.Now().Unix()),
		},
	}
	cacheBytes, err := json.Marshal(cacheData)
	if err != nil {
		t.Fatalf("failed to marshal cacheData: %v", err)
	}
	cachePath := filepath.Join(cacheDir, "local_endpoint_probes.json")
	if err := os.WriteFile(cachePath, cacheBytes, 0o600); err != nil {
		t.Fatalf("failed to write local_endpoint_probes.json: %v", err)
	}

	// 8. Execute hermes chat invocation (exact single client process)
	ctxChat, cancelChat := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancelChat()

	stdoutChat := newTestBoundedBuffer(64 * 1024)
	stderrChat := newTestBoundedBuffer(64 * 1024)
	defer stdoutChat.Dispose()
	defer stderrChat.Dispose()

	cmdChat := exec.CommandContext(
		ctxChat,
		"sandbox-exec", "-f", seatbeltPath,
		venvBin, "chat",
		"-q", "ping",
		"--provider", config.PlatformConnectionName,
		"-m", testHostModelID,
		"--oneshot",
		"-Q",
		"--ignore-rules",
	)
	cmdChat.Dir = taskRoot
	cmdChat.Env = baseEnv
	cmdChat.Stdout = stdoutChat
	cmdChat.Stderr = stderrChat

	oracle.startRecording()
	errChat := cmdChat.Run()
	oracle.stopRecording()

	exitCode := 0
	if errChat != nil {
		var exitErr *exec.ExitError
		if errors.As(errChat, &exitErr) {
			exitCode = exitErr.ExitCode()
		} else {
			exitCode = 1
		}
	}

	hasPong := bytes.Contains(stdoutChat.Bytes(), []byte("pong"))

	if errChat != nil || exitCode != 0 || !hasPong || stdoutChat.overflow || stderrChat.overflow {
		t.Fatalf("hermes chat execution failed: stage=chat_invocation exit_code=%d stdout_bytes=%d stderr_bytes=%d overflow=%v pong_matched=%v",
			exitCode, stdoutChat.Len(), stderrChat.Len(), stdoutChat.overflow || stderrChat.overflow, hasPong)
	}

	// 9. Verify Recorded Gateway Facts & Zero Violations from Real Client Execution
	violations := oracle.getViolations()
	if len(violations) != 0 {
		t.Fatalf("expected 0 tap violations, got %d (first=%s)", len(violations), violations[0].Kind)
	}

	facts := oracle.getFacts()
	for i, f := range facts {
		t.Logf("FACT[%d]: %s %s status=%d", i, f.Method, f.Path, f.StatusCode)
	}
	if len(facts) != 1 {
		t.Fatalf("expected exact 1 gateway request (POST /v1/chat/completions), got %d", len(facts))
	}

	// Fact 0: POST /v1/chat/completions
	f0 := facts[0]
	if f0.Method != http.MethodPost || f0.Path != "/v1/chat/completions" || !f0.AuthPresent || !f0.AuthMatched || f0.StatusCode != http.StatusOK || !strings.HasPrefix(f0.ContentType, "text/event-stream") {
		t.Fatalf("fact 0 transport mismatch: stage=fact_check_chat status=%d method=%s path=%s auth_matched=%v content_type=%s",
			f0.StatusCode, f0.Method, f0.Path, f0.AuthMatched, f0.ContentType)
	}
	if !f0.StreamOptionsExactUsage || f0.StreamOptionsOutcome != StreamOptionsOutcomeExactUsageTrue {
		t.Fatalf("fact 0 stream_options mismatch: stage=fact_check_stream_options outcome=%s exact=%v",
			f0.StreamOptionsOutcome, f0.StreamOptionsExactUsage)
	}

	// 10. Verify Production Seam Resolver and Executor Invocations
	if modelListResolver.callCount() != 0 {
		t.Fatalf("expected 0 modelListResolver calls, got %d", modelListResolver.callCount())
	}
	if hostResolver.callCount() != 1 {
		t.Fatalf("expected 1 hostResolver call, got %d", hostResolver.callCount())
	}
	snap := chatExec.snapshot()
	if snap.calls != 1 {
		t.Fatalf("expected 1 chatExec call, got %d", snap.calls)
	}
	if !snap.lastModelMatches || !snap.lastStreamMatches || !snap.lastUserMsgExactMatch || !snap.toolsPresent || snap.toolsCount <= 0 {
		t.Fatalf("chatExecution assertion failed: lastModel=%v lastStream=%v lastUserMsg=%v toolsPresent=%v toolsCount=%d",
			snap.lastModelMatches, snap.lastStreamMatches, snap.lastUserMsgExactMatch, snap.toolsPresent, snap.toolsCount)
	}

	// 11. Shutdown Gateway Server and Verify Tap Connection Lifecycle & Scrubbing
	if err := shutdownGuard.Shutdown(); err != nil {
		t.Fatalf("gateway server explicit shutdown failed: %v", err)
	}

	closedCount, scrubbedCount, allClean := tapListener.verifyAllConnectionsScrubbed()
	if !allClean || closedCount == 0 || closedCount != scrubbedCount {
		t.Fatalf("tap listener connection lifecycle failed: closed=%d scrubbed=%d allClean=%v",
			closedCount, scrubbedCount, allClean)
	}
}

func TestResolveHermesEnvironmentNegativeCases(t *testing.T) {
	tempDir := t.TempDir()

	// 1. Non-existent path
	_, _, _, _, err := resolveHermesEnvironmentFromPath(filepath.Join(tempDir, "nonexistent"))
	if !errors.Is(err, errHermesExecutableNotFound) {
		t.Fatalf("expected errHermesExecutableNotFound, got %v", err)
	}
	if strings.Contains(err.Error(), tempDir) {
		t.Fatalf("error leaked private path: %v", err)
	}

	// 2. Non-executable file
	nonExec := filepath.Join(tempDir, "regular_file")
	if err := os.WriteFile(nonExec, []byte("echo hello"), 0o600); err != nil {
		t.Fatalf("write failed: %v", err)
	}
	_, _, _, _, err = resolveHermesEnvironmentFromPath(nonExec)
	if !errors.Is(err, errHermesNotExecutable) {
		t.Fatalf("expected errHermesNotExecutable, got %v", err)
	}
	if strings.Contains(err.Error(), tempDir) {
		t.Fatalf("error leaked private path: %v", err)
	}

	// 3. Wrapper without shebang
	noShebang := filepath.Join(tempDir, "no_shebang")
	if err := os.WriteFile(noShebang, []byte("exec /foo/bar \"$@\""), 0o700); err != nil {
		t.Fatalf("write failed: %v", err)
	}
	_, _, _, _, err = resolveHermesEnvironmentFromPath(noShebang)
	if !errors.Is(err, errHermesWrapperInvalid) {
		t.Fatalf("expected errHermesWrapperInvalid, got %v", err)
	}

	// 4. Wrapper without exec line
	noExec := filepath.Join(tempDir, "no_exec")
	if err := os.WriteFile(noExec, []byte("#!/bin/sh\necho hello"), 0o700); err != nil {
		t.Fatalf("write failed: %v", err)
	}
	_, _, _, _, err = resolveHermesEnvironmentFromPath(noExec)
	if !errors.Is(err, errHermesWrapperInvalid) {
		t.Fatalf("expected errHermesWrapperInvalid, got %v", err)
	}

	// 5. Wrapper pointing to invalid target structure
	badTarget := filepath.Join(tempDir, "bad_target")
	if err := os.WriteFile(badTarget, []byte("#!/bin/sh\nexec \"/bin/sh\" \"$@\""), 0o700); err != nil {
		t.Fatalf("write failed: %v", err)
	}
	_, _, _, _, err = resolveHermesEnvironmentFromPath(badTarget)
	if !errors.Is(err, errHermesVenvInvalid) {
		t.Fatalf("expected errHermesVenvInvalid, got %v", err)
	}
}

func TestStreamOptionsNegativeControl(t *testing.T) {
	cases := []struct {
		name        string
		body        string
		wantOutcome StreamOptionsOutcome
		wantExact   bool
	}{
		{
			name:        "exact include_usage true",
			body:        `{"model":"test","stream":true,"stream_options":{"include_usage":true}}`,
			wantOutcome: StreamOptionsOutcomeExactUsageTrue,
			wantExact:   true,
		},
		{
			name:        "exact include_usage true with formatting spaces",
			body:        `{ "model": "test", "stream": true, "stream_options": { "include_usage": true } }`,
			wantOutcome: StreamOptionsOutcomeExactUsageTrue,
			wantExact:   true,
		},
		{
			name:        "stream_options absent",
			body:        `{"model":"test","stream":true}`,
			wantOutcome: StreamOptionsOutcomeAbsent,
			wantExact:   false,
		},
		{
			name:        "include_usage false",
			body:        `{"model":"test","stream":true,"stream_options":{"include_usage":false}}`,
			wantOutcome: StreamOptionsOutcomeUsageFalse,
			wantExact:   false,
		},
		{
			name:        "empty stream_options object",
			body:        `{"model":"test","stream":true,"stream_options":{}}`,
			wantOutcome: StreamOptionsOutcomeInvalid,
			wantExact:   false,
		},
		{
			name:        "stream_options extra key",
			body:        `{"model":"test","stream":true,"stream_options":{"include_usage":true,"extra":1}}`,
			wantOutcome: StreamOptionsOutcomeInvalid,
			wantExact:   false,
		},
		{
			name:        "stream_options string value instead of boolean",
			body:        `{"model":"test","stream":true,"stream_options":{"include_usage":"true"}}`,
			wantOutcome: StreamOptionsOutcomeInvalid,
			wantExact:   false,
		},
		{
			name:        "stream_options non-object value",
			body:        `{"model":"test","stream":true,"stream_options":"invalid"}`,
			wantOutcome: StreamOptionsOutcomeInvalid,
			wantExact:   false,
		},
		{
			name:        "prompt mentions stream_options inside messages",
			body:        `{"model":"test","messages":[{"role":"user","content":"what is stream_options?"}],"stream":true,"stream_options":{"include_usage":true}}`,
			wantOutcome: StreamOptionsOutcomeExactUsageTrue,
			wantExact:   true,
		},
		{
			name:        "prompt mentions stream_options inside messages but stream_options absent at root",
			body:        `{"model":"test","messages":[{"role":"user","content":"what is stream_options?"}],"stream":true}`,
			wantOutcome: StreamOptionsOutcomeAbsent,
			wantExact:   false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			scratch := []byte(tc.body)
			defer clear(scratch)
			outcome := parseStreamOptionsFromJSON(scratch)
			isExact := (outcome == StreamOptionsOutcomeExactUsageTrue)
			if outcome != tc.wantOutcome || isExact != tc.wantExact {
				t.Fatalf("case %q mismatch: got outcome=%s exact=%v, want outcome=%s exact=%v",
					tc.name, outcome, isExact, tc.wantOutcome, tc.wantExact)
			}
			if !tc.wantExact {
				acceptancePassed := isExact && outcome == StreamOptionsOutcomeExactUsageTrue
				if acceptancePassed {
					t.Fatalf("negative control unexpectedly satisfied acceptance: case=%q", tc.name)
				}
			}
		})
	}
}

func TestTapZeroLeakHeaderAndBodyParsing(t *testing.T) {
	keyBytes := []byte("sentinel_secret_gateway_key_9876543210")
	t.Cleanup(func() { clear(keyBytes) })

	oracle := &e2eOracle{}
	oracle.startRecording()
	defer oracle.stopRecording()

	clientConn, serverConn := net.Pipe()
	t.Cleanup(func() { _ = clientConn.Close() })

	tap := newE2ETapConn(serverConn, oracle, keyBytes)
	t.Cleanup(func() { _ = tap.Close() })

	reqData := []byte("POST /v1/chat/completions HTTP/1.1\r\n" +
		"Host: localhost\r\n" +
		"Authorization: Bearer sentinel_secret_gateway_key_9876543210\r\n" +
		"Content-Length: 72\r\n" +
		"\r\n" +
		`{"model":"gemini","stream":true,"stream_options":{"include_usage":true}}`)
	t.Cleanup(func() { clear(reqData) })

	readBuf := make([]byte, 1024)
	t.Cleanup(func() { clear(readBuf) })

	// Capture backing storage aliases before Close to verify physical zeroing
	inBacking := tap.inScratch[:]
	outBacking := tap.outScratch[:]
	bodyBacking := tap.bodyScratch[:]
	keyBacking := tap.keyScratch[:]

	go func() {
		_, _ = clientConn.Write(reqData)
	}()

	n, err := tap.Read(readBuf)
	if err != nil && !errors.Is(err, io.EOF) {
		t.Fatalf("tap read failed: %v", err)
	}
	if n == 0 {
		t.Fatalf("expected positive read bytes")
	}

	// 1. Verify that bodyScratch was zeroed immediately after parseRequestsLocked
	for i, b := range tap.bodyScratch {
		if b != 0 {
			t.Fatalf("tap.bodyScratch was not zeroed at index %d: byte=%d", i, b)
		}
	}

	// 2. Verify pending request fact in tap
	tap.mu.Lock()
	pendingCount := len(tap.pendingReqs)
	var pending *e2eGatewayFact
	if pendingCount == 1 {
		pending = tap.pendingReqs[0]
	}
	tap.mu.Unlock()

	if pendingCount != 1 || pending == nil {
		t.Fatalf("expected 1 pending request in tap, got %d", pendingCount)
	}
	if pending.Method != "POST" || pending.Path != "/v1/chat/completions" || !pending.AuthPresent || !pending.AuthMatched {
		t.Fatalf("pending fact mismatch: %+v", pending)
	}
	if pending.StreamOptionsOutcome != StreamOptionsOutcomeExactUsageTrue || !pending.StreamOptionsExactUsage {
		t.Fatalf("stream_options mismatch: %+v", pending)
	}

	// 3. Write response through tap
	respData := []byte("HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\n\r\n")
	go func() {
		drain := make([]byte, 1024)
		_, _ = clientConn.Read(drain)
		clear(drain)
	}()
	_, err = tap.Write(respData)
	if err != nil {
		t.Fatalf("tap write failed: %v", err)
	}

	// 4. Verify fact completed and recorded in oracle
	facts := oracle.getFacts()
	if len(facts) != 1 {
		t.Fatalf("expected 1 recorded fact, got %d", len(facts))
	}
	if facts[0].StatusCode != 200 || facts[0].ContentType != "text/event-stream" {
		t.Fatalf("fact status/content-type mismatch: %+v", facts[0])
	}

	// 5. Verify Close() cleans up and physically zeroes backing buffers and secret keys
	if err := tap.Close(); err != nil {
		t.Fatalf("tap close failed: %v", err)
	}

	if !tap.isClosed || !tap.isScrubbed {
		t.Fatalf("tap not marked closed and scrubbed after Close()")
	}
	if tap.inLen != 0 || tap.outLen != 0 || tap.keyLen != 0 {
		t.Fatalf("lengths not reset after Close(): inLen=%d outLen=%d keyLen=%d", tap.inLen, tap.outLen, tap.keyLen)
	}

	// Physical byte-zeroing verification on captured backing arrays
	for i, b := range inBacking {
		if b != 0 {
			t.Fatalf("inBacking was not physically zeroed after Close() at byte %d: %d", i, b)
		}
	}
	for i, b := range outBacking {
		if b != 0 {
			t.Fatalf("outBacking was not physically zeroed after Close() at byte %d: %d", i, b)
		}
	}
	for i, b := range bodyBacking {
		if b != 0 {
			t.Fatalf("bodyBacking was not physically zeroed after Close() at byte %d: %d", i, b)
		}
	}
	for i, b := range keyBacking {
		if b != 0 {
			t.Fatalf("keyBacking was not physically zeroed after Close() at byte %d: %d", i, b)
		}
	}

	// Explicitly zero test request and read buffers
	clear(reqData)
	clear(readBuf)
}

func TestContentLengthFramingNegativeControls(t *testing.T) {
	keyBytes := []byte("test_key")
	t.Cleanup(func() { clear(keyBytes) })

	// 1. parseContentLength unit tests
	unitCases := []struct {
		name     string
		val      string
		seen     bool
		maxLimit int
		wantLen  int
		wantOk   bool
	}{
		{name: "valid small", val: "42", seen: false, maxLimit: 65536, wantLen: 42, wantOk: true},
		{name: "valid zero", val: "0", seen: false, maxLimit: 65536, wantLen: 0, wantOk: true},
		{name: "valid max limit", val: "65536", seen: false, maxLimit: 65536, wantLen: 65536, wantOk: true},
		{name: "duplicate header", val: "42", seen: true, maxLimit: 65536, wantLen: 0, wantOk: false},
		{name: "empty string", val: "", seen: false, maxLimit: 65536, wantLen: 0, wantOk: false},
		{name: "non-digit letters", val: "10a", seen: false, maxLimit: 65536, wantLen: 0, wantOk: false},
		{name: "non-digit prefix", val: "a10", seen: false, maxLimit: 65536, wantLen: 0, wantOk: false},
		{name: "negative sign", val: "-5", seen: false, maxLimit: 65536, wantLen: 0, wantOk: false},
		{name: "positive sign", val: "+5", seen: false, maxLimit: 65536, wantLen: 0, wantOk: false},
		{name: "embedded whitespace", val: "1 2", seen: false, maxLimit: 65536, wantLen: 0, wantOk: false},
		{name: "exceeding max limit", val: "65537", seen: false, maxLimit: 65536, wantLen: 0, wantOk: false},
		{name: "overflow huge number", val: "999999999999999999999999999999999999", seen: false, maxLimit: 65536, wantLen: 0, wantOk: false},
	}

	for _, tc := range unitCases {
		t.Run("unit_"+tc.name, func(t *testing.T) {
			gotLen, gotOk := parseContentLength([]byte(tc.val), tc.seen, tc.maxLimit)
			if gotLen != tc.wantLen || gotOk != tc.wantOk {
				t.Fatalf("case %q: got (%d, %v), want (%d, %v)", tc.name, gotLen, gotOk, tc.wantLen, tc.wantOk)
			}
		})
	}

	// 2. parseRequestLineAndHeaders framing integration
	headerCases := []struct {
		name      string
		header    string
		wantValid bool
		wantLen   int
	}{
		{
			name:      "valid content-length on POST",
			header:    "POST /v1/chat/completions HTTP/1.1\r\nHost: localhost\r\nContent-Length: 50\r\n\r\n",
			wantValid: true,
			wantLen:   50,
		},
		{
			name:      "missing content-length on POST (fail-closed)",
			header:    "POST /v1/chat/completions HTTP/1.1\r\nHost: localhost\r\n\r\n",
			wantValid: false,
			wantLen:   0,
		},
		{
			name:      "content-length zero on POST (fail-closed)",
			header:    "POST /v1/chat/completions HTTP/1.1\r\nHost: localhost\r\nContent-Length: 0\r\n\r\n",
			wantValid: false,
			wantLen:   0,
		},
		{
			name:      "transfer-encoding chunked on POST (fail-closed)",
			header:    "POST /v1/chat/completions HTTP/1.1\r\nHost: localhost\r\nTransfer-Encoding: chunked\r\n\r\n",
			wantValid: false,
			wantLen:   0,
		},
		{
			name:      "transfer-encoding and content-length on POST (fail-closed)",
			header:    "POST /v1/chat/completions HTTP/1.1\r\nHost: localhost\r\nTransfer-Encoding: chunked\r\nContent-Length: 50\r\n\r\n",
			wantValid: false,
			wantLen:   0,
		},
		{
			name:      "duplicate content-length header on POST",
			header:    "POST /v1/chat/completions HTTP/1.1\r\nHost: localhost\r\nContent-Length: 50\r\nContent-Length: 50\r\n\r\n",
			wantValid: false,
			wantLen:   0,
		},
		{
			name:      "non-digit content-length on POST",
			header:    "POST /v1/chat/completions HTTP/1.1\r\nHost: localhost\r\nContent-Length: 50a\r\n\r\n",
			wantValid: false,
			wantLen:   0,
		},
		{
			name:      "overflow content-length on POST",
			header:    "POST /v1/chat/completions HTTP/1.1\r\nHost: localhost\r\nContent-Length: 9999999999999999999999999999999999\r\n\r\n",
			wantValid: false,
			wantLen:   0,
		},
		{
			name:      "over buffer limit content-length on POST",
			header:    "POST /v1/chat/completions HTTP/1.1\r\nHost: localhost\r\nContent-Length: 70000\r\n\r\n",
			wantValid: false,
			wantLen:   0,
		},
		{
			name:      "valid absent content-length on GET",
			header:    "GET /v1/models HTTP/1.1\r\nHost: localhost\r\n\r\n",
			wantValid: true,
			wantLen:   0,
		},
		{
			name:      "valid content-length zero on GET",
			header:    "GET /v1/models HTTP/1.1\r\nHost: localhost\r\nContent-Length: 0\r\n\r\n",
			wantValid: true,
			wantLen:   0,
		},
		{
			name:      "positive content-length on GET (fail-closed)",
			header:    "GET /v1/models HTTP/1.1\r\nHost: localhost\r\nContent-Length: 10\r\n\r\n",
			wantValid: false,
			wantLen:   0,
		},
		{
			name:      "transfer-encoding on GET (fail-closed)",
			header:    "GET /v1/models HTTP/1.1\r\nHost: localhost\r\nTransfer-Encoding: chunked\r\n\r\n",
			wantValid: false,
			wantLen:   0,
		},
		{
			name:      "unknown method (fail-closed)",
			header:    "DELETE /v1/models HTTP/1.1\r\nHost: localhost\r\n\r\n",
			wantValid: false,
			wantLen:   0,
		},
	}

	for _, tc := range headerCases {
		t.Run("header_"+tc.name, func(t *testing.T) {
			_, _, cl, _, _, valid := parseRequestLineAndHeaders([]byte(tc.header), keyBytes)
			if valid != tc.wantValid || cl != tc.wantLen {
				t.Fatalf("case %q: got valid=%v cl=%d, want valid=%v cl=%d",
					tc.name, valid, cl, tc.wantValid, tc.wantLen)
			}
		})
	}

	// 3. Machine-enforced check: tap fails-closed on invalid framing
	t.Run("tap_fail_closed_on_bad_framing", func(t *testing.T) {
		clientConn, serverConn := net.Pipe()
		t.Cleanup(func() { _ = clientConn.Close() })

		oracle := &e2eOracle{}
		oracle.startRecording()
		defer oracle.stopRecording()

		tap := newE2ETapConn(serverConn, oracle, keyBytes)
		t.Cleanup(func() { _ = tap.Close() })

		badReq := []byte("POST /v1/chat/completions HTTP/1.1\r\n" +
			"Host: localhost\r\n" +
			"Content-Length: 10\r\n" +
			"Content-Length: 20\r\n\r\n" +
			"0123456789")
		t.Cleanup(func() { clear(badReq) })

		go func() {
			_, _ = clientConn.Write(badReq)
		}()

		buf := make([]byte, 1024)
		t.Cleanup(func() { clear(buf) })
		_, _ = tap.Read(buf)

		if !tap.overflow {
			t.Fatalf("expected tap.overflow to be true on framing violation")
		}
		tap.mu.Lock()
		pLen := len(tap.pendingReqs)
		tap.mu.Unlock()
		if pLen != 0 {
			t.Fatalf("expected 0 pending requests on framing violation, got %d", pLen)
		}
		if oracle.violationCount() != 1 {
			t.Fatalf("expected oracle to record 1 framing violation, got %d", oracle.violationCount())
		}
	})
}

func TestMalformedFirstConnectionThenValidPostFailsAcceptance(t *testing.T) {
	keyBytes := []byte("sentinel_test_key_123")
	t.Cleanup(func() { clear(keyBytes) })

	oracle := &e2eOracle{}
	oracle.startRecording()
	defer oracle.stopRecording()

	// 1. First connection: send malformed framing (POST with duplicate Content-Length)
	client1, server1 := net.Pipe()
	tap1 := newE2ETapConn(server1, oracle, keyBytes)
	t.Cleanup(func() { _ = tap1.Close(); _ = client1.Close() })

	badReq := []byte("POST /v1/chat/completions HTTP/1.1\r\n" +
		"Host: localhost\r\n" +
		"Content-Length: 10\r\n" +
		"Content-Length: 20\r\n\r\n" +
		"0123456789")
	t.Cleanup(func() { clear(badReq) })

	go func() {
		_, _ = client1.Write(badReq)
	}()

	buf1 := make([]byte, 1024)
	t.Cleanup(func() { clear(buf1) })
	_, _ = tap1.Read(buf1)
	_ = tap1.Close()

	if oracle.violationCount() == 0 {
		t.Fatalf("expected tap violation on malformed framing")
	}

	// 2. Second connection: send valid POST /v1/chat/completions with exact stream_options
	client2, server2 := net.Pipe()
	tap2 := newE2ETapConn(server2, oracle, keyBytes)
	t.Cleanup(func() { _ = tap2.Close(); _ = client2.Close() })

	validReq := []byte("POST /v1/chat/completions HTTP/1.1\r\n" +
		"Host: localhost\r\n" +
		"Authorization: Bearer sentinel_test_key_123\r\n" +
		"Content-Length: 72\r\n\r\n" +
		`{"model":"gemini","stream":true,"stream_options":{"include_usage":true}}`)
	t.Cleanup(func() { clear(validReq) })

	go func() {
		_, _ = client2.Write(validReq)
	}()

	buf2 := make([]byte, 1024)
	t.Cleanup(func() { clear(buf2) })
	_, _ = tap2.Read(buf2)

	respData := []byte("HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\n\r\n")
	go func() {
		drain := make([]byte, 1024)
		_, _ = client2.Read(drain)
		clear(drain)
	}()
	_, _ = tap2.Write(respData)
	_ = tap2.Close()

	facts := oracle.getFacts()
	if len(facts) != 1 {
		t.Fatalf("expected 1 recorded fact from second connection, got %d", len(facts))
	}

	// 3. Machine-enforced acceptance check:
	// A naive acceptance check looking only at len(facts) == 1 would pass erroneously.
	// The required strict acceptance contract is: len(facts) == 1 && oracle.violationCount() == 0.
	acceptancePassed := (len(facts) == 1 && oracle.violationCount() == 0)
	if acceptancePassed {
		t.Fatalf("machine-enforced check failed: malformed first connection unexpectedly passed acceptance!")
	}
}

func TestGatewayServerShutdownErrorHandlingNegativeControl(t *testing.T) {
	// Subtest 1: Explicit shutdown and machine-enforced behavior proof
	t.Run("explicit_shutdown_sentinel_error", func(subT *testing.T) {
		rawListener, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			subT.Fatalf("failed to listen on ephemeral port: %v", err)
		}
		subT.Cleanup(func() { _ = rawListener.Close() })

		keyBytes := []byte("sentinel_shutdown_test_key_123")
		subT.Cleanup(func() { clear(keyBytes) })

		providerKey := make([]byte, len(keyBytes))
		copy(providerKey, keyBytes)
		subT.Cleanup(func() { clear(providerKey) })

		oracle := &e2eOracle{}
		tapListener := newE2ETapListener(rawListener, oracle, keyBytes)

		account, familyID, resolution := createE2EChatFixture(subT, testHostModelID)
		host, _ := models.ParseHostModelID(testHostModelID)

		keyProv := &e2eGatewayCredentialProvider{key: providerKey}
		accAccessor := &e2eAccountAccessor{account: account, family: familyID}
		accActivator := &e2eAccountActivator{}
		hostResolver := &e2eHostModelResolver{expectedHost: host, resolution: resolution}
		modelListResolver := &e2eModelListResolver{listings: []gateway.HostModelListing{{Primary: host}}}
		chatExec := &e2eChatExecution{expectedHost: host}

		gwServer, err := gateway.NewServer(
			keyProv,
			accAccessor,
			accActivator,
			hostResolver,
			modelListResolver,
			chatExec,
			func(network, _ string) (net.Listener, error) {
				if network == "tcp6" {
					return nil, syscall.EAFNOSUPPORT
				}
				return tapListener, nil
			},
		)
		if err != nil {
			subT.Fatalf("failed to create gateway server: %v", err)
		}

		if err := gwServer.Start(); err != nil {
			subT.Fatalf("gateway server start failed: %v", err)
		}
		if err := gwServer.MarkReady(); err != nil {
			subT.Fatalf("gateway server mark ready failed: %v", err)
		}

		// Ensure server is always cleanly closed on subtest exit, checking clean shutdown error
		subT.Cleanup(func() {
			cleanCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			if cleanErr := gwServer.Shutdown(cleanCtx); cleanErr != nil && !errors.Is(cleanErr, http.ErrServerClosed) {
				subT.Errorf("fallback server shutdown failed: %v", cleanErr)
			}
		})

		guard := newGatewayShutdownGuard(subT, gwServer, nil)

		// 1. Explicit shutdown with nil context triggers sentinel ErrInvalidServer
		errExplicit := guard.ShutdownWithContext(nil)
		if errExplicit == nil {
			subT.Fatalf("expected non-nil error when shutting down with nil context, got nil")
		}
		if !errors.Is(errExplicit, gateway.ErrInvalidServer) {
			subT.Fatalf("expected ErrInvalidServer error, got %v", errExplicit)
		}

		// 2. Behavior proof: compare a naive error-swallowing closure against the fail-closed guard
		swallowedHandler := func() error {
			_ = gwServer.Shutdown(nil)
			return nil
		}
		swallowedResult := swallowedHandler()
		guardResult := guard.ShutdownWithContext(nil)

		if swallowedResult != nil {
			subT.Fatalf("swallowedHandler falsely returned non-nil error: %v", swallowedResult)
		}
		if guardResult == nil || !errors.Is(guardResult, gateway.ErrInvalidServer) {
			subT.Fatalf("guardResult failed to preserve sentinel ErrInvalidServer: %v", guardResult)
		}
		if swallowedResult == guardResult {
			subT.Fatalf("machine-enforced proof failed: swallowed result unexpectedly matched guard result")
		}
	})

	// Subtest 2: Real t.Cleanup execution captures sentinel error when explicit shutdown is skipped
	var cleanupReportedErr error
	t.Run("cleanup_reporter_path", func(subT *testing.T) {
		// Nil server in newGatewayShutdownGuard triggers sentinel ErrInvalidServer when subT's t.Cleanup runs
		_ = newGatewayShutdownGuard(subT, nil, func(err error) {
			cleanupReportedErr = err
		})
		// Explicit shutdown is NOT called here; subT exits and subT's t.Cleanup MUST run
	})

	// Once subT has finished, its t.Cleanup has executed!
	if cleanupReportedErr == nil {
		t.Fatalf("expected cleanup reporter to capture non-nil error from t.Cleanup execution, got nil")
	}
	if !errors.Is(cleanupReportedErr, gateway.ErrInvalidServer) {
		t.Fatalf("expected cleanup reporter to capture ErrInvalidServer, got %v", cleanupReportedErr)
	}
}

func TestTapListenerConcurrentAcceptCloseDoesNotMutateProviderKey(t *testing.T) {
	providerKey := []byte("sentinel_concurrent_provider_key_secure_456")
	expectedKeyCopy := make([]byte, len(providerKey))
	copy(expectedKeyCopy, providerKey)
	t.Cleanup(func() {
		clear(providerKey)
		clear(expectedKeyCopy)
	})

	keyProv := &e2eGatewayCredentialProvider{key: providerKey}

	rawListener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("failed to create listener: %v", err)
	}
	addr := rawListener.Addr().String()

	oracle := &e2eOracle{}
	tapListener := newE2ETapListener(rawListener, oracle, providerKey)
	// Immediate cleanup registration upon creation
	t.Cleanup(func() {
		if err := tapListener.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			t.Errorf("tapListener cleanup close failed: %v", err)
		}
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)

	var wg sync.WaitGroup
	var acceptedCount atomic.Int64
	var dialsAttempted atomic.Int64
	triggerClose := make(chan struct{})
	var closeOnce sync.Once

	// Server goroutine: accept connections until listener is closed
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			conn, err := tapListener.Accept()
			if err != nil {
				return
			}
			_ = conn.Close()
			if acceptedCount.Add(1) >= 5 {
				closeOnce.Do(func() { close(triggerClose) })
			}
		}
	}()

	// Closer goroutine: deterministic event-driven trigger after active accepts begin
	var closeErr error
	wg.Add(1)
	go func() {
		defer wg.Done()
		select {
		case <-triggerClose:
		case <-ctx.Done():
		}
		closeErr = tapListener.Close()
	}()

	// Client goroutines: repeatedly dial with timeout
	const numClients = 4
	const dialsPerClient = 25
	dialer := &net.Dialer{Timeout: 500 * time.Millisecond}

	for i := 0; i < numClients; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < dialsPerClient; j++ {
				if ctx.Err() != nil {
					return
				}
				dialsAttempted.Add(1)
				conn, err := dialer.DialContext(ctx, "tcp4", addr)
				if err == nil {
					_ = conn.Close()
				}
			}
		}()
	}

	// Bounded wait: maximum 5 seconds
	waitDone := make(chan struct{})
	go func() {
		wg.Wait()
		close(waitDone)
	}()

	select {
	case <-waitDone:
	case <-time.After(5 * time.Second):
		t.Fatalf("concurrent lifecycle test timed out after 5s (accepted=%d dials=%d)",
			acceptedCount.Load(), dialsAttempted.Load())
	}

	// Fail-closed verification on closer error
	if closeErr != nil && !errors.Is(closeErr, net.ErrClosed) {
		t.Fatalf("tapListener.Close returned unexpected error: %v", closeErr)
	}
	if acceptedCount.Load() < 5 {
		t.Fatalf("expected at least 5 accepts before close to prove active race window, got %d", acceptedCount.Load())
	}

	// 1. Zero-leak verify provider key was NOT mutated or zeroed (only closed boolean and lengths reported)
	keysMatch := bytes.Equal(keyProv.key, expectedKeyCopy)
	if !keysMatch || len(keyProv.key) != len(expectedKeyCopy) {
		t.Fatalf("keyProv.key was mutated by tapListener lifecycle: matched=%v got_len=%d want_len=%d",
			keysMatch, len(keyProv.key), len(expectedKeyCopy))
	}

	// 2. Verify tapListener's internal keyScratch was safely wiped
	tapListener.mu.Lock()
	if tapListener.keyLen != 0 {
		t.Fatalf("expected tapListener.keyLen to be 0, got %d", tapListener.keyLen)
	}
	for i, b := range tapListener.keyScratch {
		if b != 0 {
			t.Fatalf("tapListener.keyScratch was not zeroed after Close() at byte %d: %d", i, b)
		}
	}
	tapListener.mu.Unlock()
}

func parseEvidenceVersion(raw []byte) (string, bool) {
	value := bytes.TrimSpace(raw)
	for _, accepted := range [][]byte{
		[]byte("0.19.0"),
		[]byte("v0.19.0"),
		[]byte("hermes 0.19.0"),
		[]byte("hermes v0.19.0"),
		[]byte("Hermes Agent 0.19.0"),
		[]byte("Hermes Agent v0.19.0"),
	} {
		if bytes.Equal(value, accepted) ||
			bytes.HasPrefix(value, accepted) &&
				validEvidenceVersionSuffixBoundary(value[len(accepted)]) {
			return "0.19.0", true
		}
	}
	firstLine := value
	if idx := bytes.IndexByte(firstLine, '\n'); idx != -1 {
		firstLine = bytes.TrimSpace(firstLine[:idx])
	}
	if bytes.Equal(firstLine, []byte(expectedHermesBanner)) {
		return expectedHermesVersion, true
	}
	return "", false
}

func validEvidenceVersionSuffixBoundary(value byte) bool {
	switch value {
	case ' ', '\t', '(', '/':
		return true
	default:
		return false
	}
}
