package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image/color"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/abenzerps/w8ro/internal/app"
	"github.com/abenzerps/w8ro/internal/config"
	"github.com/abenzerps/w8ro/internal/core/accounts"
	"github.com/abenzerps/w8ro/internal/gateway"
	"github.com/abenzerps/w8ro/internal/providers"
	w8runtime "github.com/abenzerps/w8ro/internal/runtime"
	"github.com/abenzerps/w8ro/internal/tui"
)

type synchronizedBuffer struct {
	*os.File // PTY size source; rendering is captured in buf rather than written to the PTY.
	changed  chan struct{}
	mu       sync.Mutex
	buf      bytes.Buffer
}

func (s *synchronizedBuffer) Write(p []byte) (n int, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n, err = s.buf.Write(p)
	close(s.changed)
	s.changed = make(chan struct{})
	return n, err
}

func (s *synchronizedBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.String()
}

// The PTY is private to one sequential test. Setting its size before NewProgram
// makes bubbletea's own asynchronous initial WindowSizeMsg correct. We do not
// race that message with a test-injected startup size; a visible initial frame
// acknowledges that the model consumed the native startup message.
func newSentinelOutput(t *testing.T) *synchronizedBuffer {
	t.Helper()
	// Preserve the original non-TTY plain selection markers; the PTY supplies size only.
	t.Setenv("TERM", "dumb")
	t.Setenv("CLICOLOR_FORCE", "")
	master, slave, _ := openPTY(t)
	t.Cleanup(func() { _ = slave.Close(); _ = master.Close() })
	setSentinelTerminalSize(t, slave, 100, 30)
	return &synchronizedBuffer{File: slave, changed: make(chan struct{})}
}

// The timer is only a hung-fixture guard. Progress comes from actual output
// writes, not sleeps, polling intervals or a render latency budget.
func (s *synchronizedBuffer) wait(t *testing.T, done <-chan struct{}, description string, ready func(string) bool) string {
	t.Helper()
	guard := time.NewTimer(30 * time.Second)
	defer guard.Stop()
	for {
		s.mu.Lock()
		output, changed := s.buf.String(), s.changed
		s.mu.Unlock()
		if ready(output) {
			return output
		}
		select {
		case <-changed:
		case <-done:
			t.Fatalf("program exited while waiting for %s: %q", description, lastRenderedFrame(s.String()))
		case <-guard.C:
			t.Fatalf("hung fixture waiting for %s: %q", description, lastRenderedFrame(s.String()))
		}
	}
}

func (s *synchronizedBuffer) waitFrame(t *testing.T, done <-chan struct{}, description string, ready func(string) bool) string {
	t.Helper()
	return lastRenderedFrame(s.wait(t, done, description, func(output string) bool { return ready(lastRenderedFrame(output)) }))
}

func (s *synchronizedBuffer) waitText(t *testing.T, done <-chan struct{}, text string) string {
	t.Helper()
	return s.waitFrame(t, done, text, func(frame string) bool { return strings.Contains(frame, text) })
}

func startSentinelFrame(t *testing.T, program *tui.Program, output *synchronizedBuffer, done <-chan struct{}) {
	t.Helper()
	program.Send(tea.ColorProfileMsg{Profile: 1}) // NoTTY, matching TERM=dumb detection.
	program.Send(tea.BackgroundColorMsg{Color: color.Black})
	output.waitText(t, done, "Connect an account.")
}

func sentinelFrameWidth(frame string) int {
	width := 0
	for _, line := range strings.Split(frame, "\n") {
		width = max(width, len([]rune(line)))
	}
	return width
}

func lastRenderedFrame(output string) string {
	emu := newTerminalEmulator(120, 40)
	emu.feed(output)
	return emu.render()
}

type terminalEmulator struct {
	width     int
	height    int
	grid      [][]rune
	cursorRow int
	cursorCol int
	savedRow  int
	savedCol  int
}

func newTerminalEmulator(w, h int) *terminalEmulator {
	t := &terminalEmulator{width: w, height: h, grid: make([][]rune, h)}
	for r := 0; r < h; r++ {
		t.grid[r] = make([]rune, w)
		for c := 0; c < w; c++ {
			t.grid[r][c] = ' '
		}
	}
	return t
}

func (t *terminalEmulator) feed(s string) {
	runes := []rune(s)
	i := 0
	n := len(runes)
	for i < n {
		r := runes[i]
		if r == '\x1b' {
			if i+1 < n && runes[i+1] == '[' {
				// CSI sequence
				j := i + 2
				for j < n && ((runes[j] >= 0x30 && runes[j] <= 0x3F) || (runes[j] >= 0x20 && runes[j] <= 0x2F)) {
					j++
				}
				if j < n && runes[j] >= 0x40 && runes[j] <= 0x7E {
					cmd := runes[j]
					params := string(runes[i+2 : j])
					t.handleCSI(cmd, params)
					i = j + 1
					continue
				}
			}
			if i+1 < n && runes[i+1] == ']' {
				// OSC sequence
				j := i + 2
				for j < n && runes[j] != '\a' && !(runes[j] == '\x1b' && j+1 < n && runes[j+1] == '\\') {
					j++
				}
				if j < n && runes[j] == '\a' {
					i = j + 1
					continue
				}
				if j+1 < n && runes[j] == '\x1b' && runes[j+1] == '\\' {
					i = j + 2
					continue
				}
			}
			if i+1 < n {
				switch runes[i+1] {
				case '7':
					t.savedRow = t.cursorRow
					t.savedCol = t.cursorCol
					i += 2
					continue
				case '8':
					t.cursorRow = t.savedRow
					t.cursorCol = t.savedCol
					i += 2
					continue
				case 'M': // Reverse Index (RI): move cursor up 1 line
					t.cursorRow--
					if t.cursorRow < 0 {
						t.cursorRow = 0
					}
					i += 2
					continue
				case '=', '>', 'c':
					i += 2
					continue
				}
			}
			i++
			continue
		}
		if r == '\b' {
			if t.cursorCol > 0 {
				t.cursorCol--
			}
			i++
			continue
		}
		if r == '\r' {
			t.cursorCol = 0
			i++
			continue
		}
		if r == '\n' {
			t.cursorRow++
			if t.cursorRow >= t.height {
				copy(t.grid[0:t.height-1], t.grid[1:t.height])
				t.grid[t.height-1] = make([]rune, t.width)
				for c := 0; c < t.width; c++ {
					t.grid[t.height-1][c] = ' '
				}
				t.cursorRow = t.height - 1
			}
			t.cursorCol = 0
			i++
			continue
		}
		if r >= 32 {
			if t.cursorRow >= 0 && t.cursorRow < t.height && t.cursorCol >= 0 && t.cursorCol < t.width {
				t.grid[t.cursorRow][t.cursorCol] = r
				t.cursorCol++
			}
		}
		i++
	}
}

func (t *terminalEmulator) handleCSI(cmd rune, params string) {
	switch cmd {
	case 'H', 'f':
		row := 1
		col := 1
		if params != "" && params != "?" {
			parts := strings.Split(params, ";")
			if len(parts) >= 1 && parts[0] != "" {
				if v, err := strconv.Atoi(parts[0]); err == nil {
					row = v
				}
			}
			if len(parts) >= 2 && parts[1] != "" {
				if v, err := strconv.Atoi(parts[1]); err == nil {
					col = v
				}
			}
		}
		t.cursorRow = row - 1
		t.cursorCol = col - 1
		if t.cursorRow < 0 {
			t.cursorRow = 0
		}
		if t.cursorRow >= t.height {
			t.cursorRow = t.height - 1
		}
		if t.cursorCol < 0 {
			t.cursorCol = 0
		}
		if t.cursorCol >= t.width {
			t.cursorCol = t.width - 1
		}
	case 'A':
		n := 1
		if v, err := strconv.Atoi(params); err == nil && v > 0 {
			n = v
		}
		t.cursorRow -= n
		if t.cursorRow < 0 {
			t.cursorRow = 0
		}
	case 'B':
		n := 1
		if v, err := strconv.Atoi(params); err == nil && v > 0 {
			n = v
		}
		t.cursorRow += n
		if t.cursorRow >= t.height {
			t.cursorRow = t.height - 1
		}
	case 'C':
		n := 1
		if v, err := strconv.Atoi(params); err == nil && v > 0 {
			n = v
		}
		t.cursorCol += n
		if t.cursorCol >= t.width {
			t.cursorCol = t.width - 1
		}
	case 'D':
		n := 1
		if v, err := strconv.Atoi(params); err == nil && v > 0 {
			n = v
		}
		t.cursorCol -= n
		if t.cursorCol < 0 {
			t.cursorCol = 0
		}
	case 'E': // Cursor Next Line (CNL)
		n := 1
		if v, err := strconv.Atoi(params); err == nil && v > 0 {
			n = v
		}
		t.cursorRow += n
		if t.cursorRow >= t.height {
			t.cursorRow = t.height - 1
		}
		t.cursorCol = 0
	case 'F': // Cursor Previous Line (CPL)
		n := 1
		if v, err := strconv.Atoi(params); err == nil && v > 0 {
			n = v
		}
		t.cursorRow -= n
		if t.cursorRow < 0 {
			t.cursorRow = 0
		}
		t.cursorCol = 0
	case 'G': // Cursor Horizontal Absolute (CHA)
		col := 1
		if v, err := strconv.Atoi(params); err == nil && v > 0 {
			col = v
		}
		t.cursorCol = col - 1
		if t.cursorCol < 0 {
			t.cursorCol = 0
		}
		if t.cursorCol >= t.width {
			t.cursorCol = t.width - 1
		}
	case 'd': // Vertical Position Absolute (VPA)
		row := 1
		if v, err := strconv.Atoi(params); err == nil && v > 0 {
			row = v
		}
		t.cursorRow = row - 1
		if t.cursorRow < 0 {
			t.cursorRow = 0
		}
		if t.cursorRow >= t.height {
			t.cursorRow = t.height - 1
		}
	case 's': // Save cursor position
		t.savedRow = t.cursorRow
		t.savedCol = t.cursorCol
	case 'u': // Restore cursor position
		t.cursorRow = t.savedRow
		t.cursorCol = t.savedCol
	case 'J':
		if params == "2" || params == "3" {
			for r := 0; r < t.height; r++ {
				for c := 0; c < t.width; c++ {
					t.grid[r][c] = ' '
				}
			}
		} else if params == "0" || params == "" {
			// Erase from cursor to end of screen
			if t.cursorRow >= 0 && t.cursorRow < t.height {
				for c := t.cursorCol; c < t.width; c++ {
					t.grid[t.cursorRow][c] = ' '
				}
				for r := t.cursorRow + 1; r < t.height; r++ {
					for c := 0; c < t.width; c++ {
						t.grid[r][c] = ' '
					}
				}
			}
		} else if params == "1" {
			// Erase from beginning of screen to cursor
			if t.cursorRow >= 0 && t.cursorRow < t.height {
				for r := 0; r < t.cursorRow; r++ {
					for c := 0; c < t.width; c++ {
						t.grid[r][c] = ' '
					}
				}
				for c := 0; c <= t.cursorCol && c < t.width; c++ {
					t.grid[t.cursorRow][c] = ' '
				}
			}
		}
	case 'K':
		if t.cursorRow >= 0 && t.cursorRow < t.height {
			start := t.cursorCol
			end := t.width
			if params == "1" {
				start = 0
				end = t.cursorCol + 1
			} else if params == "2" {
				start = 0
				end = t.width
			}
			for c := start; c < end && c < t.width; c++ {
				t.grid[t.cursorRow][c] = ' '
			}
		}
	case 'P':
		n := 1
		if v, err := strconv.Atoi(params); err == nil && v > 0 {
			n = v
		}
		if t.cursorRow >= 0 && t.cursorRow < t.height {
			r := t.cursorRow
			for c := t.cursorCol; c+n < t.width; c++ {
				t.grid[r][c] = t.grid[r][c+n]
			}
			for c := t.width - n; c < t.width; c++ {
				if c >= 0 {
					t.grid[r][c] = ' '
				}
			}
		}
	}
}

func (t *terminalEmulator) render() string {
	var lines []string
	for r := 0; r < t.height; r++ {
		line := strings.TrimRight(string(t.grid[r]), " ")
		lines = append(lines, line)
	}
	return strings.Join(lines, "\n")
}

func sentinelFixtureHome(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if realDir, err := filepath.EvalSymlinks(dir); err == nil {
		dir = realDir
	}
	if !isParentChainSafe(dir) {
		wd, err := os.Getwd()
		if err != nil {
			t.Fatalf("getwd: %v", err)
		}
		taskDir, err := os.MkdirTemp(wd, ".sentinel-task-home-")
		if err != nil {
			t.Fatalf("mkdirtemp: %v", err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(taskDir) })
		dir = taskDir
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatalf("chmod fixture home: %v", err)
	}
	return dir
}

func isParentChainSafe(path string) bool {
	clean := filepath.Clean(path)
	current := filepath.Dir(clean)
	for current != "/" && current != "." {
		info, err := os.Stat(current)
		if err != nil {
			return false
		}
		if info.Mode()&0o022 != 0 {
			return false
		}
		parent := filepath.Dir(current)
		if parent == current {
			break
		}
		current = parent
	}
	return true
}

func setupSentinelFixtureState(t *testing.T, fixtureRoot string) (accounts.AccountID, uint64, []byte) {
	return setupSentinelFixtureStateCustom(t, fixtureRoot, true)
}

func setupSentinelFixtureStateCustom(t *testing.T, fixtureRoot string, withKeys bool) (accounts.AccountID, uint64, []byte) {
	t.Helper()
	// Seed state, catalog, and sentinel profile
	profiles := gatewayHarnessProfiles(t)
	defer profiles.Dispose()
	seededAccount := seedGatewayHarnessStateAndCatalog(t, fixtureRoot, true)

	repo, err := composeStateRepository(fixtureRoot, composeProviderRegistry())
	if err != nil {
		t.Fatalf("composeStateRepository: %v", err)
	}

	commitCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	initialSnapshot, err := repo.Load(commitCtx)
	defer initialSnapshot.Dispose()
	if err != nil {
		t.Fatalf("repo.Load initial failed: %v", err)
	}

	lastRevision := initialSnapshot.Revision
	if withKeys {
		key1 := makeTestGenericAPIKey(t, "k-sentinel-1", "Sentinel Key 1", "2026-10-10T10:00:00Z")
		key2 := makeTestGenericAPIKey(t, "k-sentinel-2", "Sentinel Key 2", "2026-10-10T11:00:00Z")

		// 1. Commit Key 1
		commit1, err := repo.Commit(commitCtx, app.CommitRequest{
			ExpectedRevision:    initialSnapshot.Revision,
			Accounts:            initialSnapshot.Accounts,
			PlatformCredentials: initialSnapshot.PlatformCredentials,
			KeyMutation: &app.KeyMutation{
				Type:       app.KeyMutationCreate,
				CreatedKey: &key1,
			},
		})
		if err != nil {
			t.Fatalf("repo.Commit key1 failed: %v", err)
		}
		defer commit1.Snapshot.Dispose()

		// 2. Commit Key 2
		commit2, err := repo.Commit(commitCtx, app.CommitRequest{
			ExpectedRevision:    commit1.Snapshot.Revision,
			Accounts:            commit1.Snapshot.Accounts,
			PlatformCredentials: commit1.Snapshot.PlatformCredentials,
			KeyMutation: &app.KeyMutation{
				Type:       app.KeyMutationCreate,
				CreatedKey: &key2,
			},
		})
		if err != nil {
			t.Fatalf("repo.Commit key2 failed: %v", err)
		}
		defer commit2.Snapshot.Dispose()
		lastRevision = commit2.Snapshot.Revision
	}

	stateFilePath := filepath.Join(fixtureRoot, config.StateDirName, config.StateFileName)
	rawBytes, err := os.ReadFile(stateFilePath)
	if err != nil {
		t.Fatalf("read fixture state file: %v", err)
	}
	initialStateBytes := bytes.Clone(rawBytes)

	return seededAccount.ID, lastRevision, initialStateBytes
}

type testErrorReporter interface {
	Errorf(format string, args ...any)
}

type spyTestErrorReporter struct {
	errors []string
}

func (s *spyTestErrorReporter) Errorf(format string, args ...any) {
	s.errors = append(s.errors, fmt.Sprintf(format, args...))
}

func cleanAndJoinGateway(
	reporter testErrorReporter,
	cancel context.CancelFunc,
	done <-chan struct{},
	errCh <-chan error,
	timeout time.Duration,
) bool {
	if cancel != nil {
		cancel()
	}
	select {
	case <-done:
		if errCh != nil {
			select {
			case err := <-errCh:
				if err != nil {
					reporter.Errorf("unexpected gateway serve failure: %v", err)
				}
			default:
			}
		}
		return true
	case <-time.After(timeout):
		reporter.Errorf("gateway cleanup join timed out")
		return false
	}
}

func cleanAndJoinMonitor(
	reporter testErrorReporter,
	stop func(),
	done <-chan struct{},
	timeout time.Duration,
) bool {
	if stop != nil {
		stop()
	}
	select {
	case <-done:
		return true
	case <-time.After(timeout):
		reporter.Errorf("monitor cleanup join timed out")
		return false
	}
}

type countingTUIAvailability struct {
	reader tui.AvailabilityReader
	calls  atomic.Int32
}

func (reader *countingTUIAvailability) AvailableAccountCount(ctx context.Context) (int, error) {
	reader.calls.Add(1)
	return reader.reader.AvailableAccountCount(ctx)
}

func TestTUIAvailabilityCompositionReadsCurrentStateOnRootReturn(t *testing.T) {
	home := sentinelFixtureHome(t)
	t.Setenv("HOME", home)
	account := seedGatewayHarnessStateAndCatalog(t, home, false)
	repository, err := composeStateRepository(home, composeProviderRegistry())
	if err != nil {
		t.Fatal(err)
	}
	management, err := app.NewAccountManagement(repository, func() time.Time {
		return account.UpdatedAt.Time().Add(time.Second)
	})
	if err != nil {
		t.Fatal(err)
	}

	availability, cleanup := composeTUIAvailability(home, &refusingRoundTripper{t: t}, func() (*providers.BoundProfiles, bool) {
		return gatewayHarnessProfiles(t), true
	})
	t.Cleanup(cleanup)
	reader := &countingTUIAvailability{reader: availability}
	header := testMainTUIHeader()
	header.Availability = reader

	input, writer := io.Pipe()
	t.Cleanup(func() { _ = input.Close(); _ = writer.Close() })
	output := newSentinelOutput(t)
	program, err := tui.NewProgram(input, output, header)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	var runErr error
	go func() {
		defer close(done)
		_, runErr = program.Run()
	}()
	t.Cleanup(func() {
		program.Kill()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("program cleanup join timed out")
		}
	})

	startSentinelFrame(t, program, output, done)
	output.waitText(t, done, "Automatic · 1 account available")
	program.Send(tea.KeyPressMsg{Code: tea.KeyDown})
	program.Send(tea.KeyPressMsg{Code: tea.KeyEnter})
	output.waitText(t, done, "No accounts are configured.")
	if calls := reader.calls.Load(); calls != 1 {
		t.Fatalf("availability reads before root return = %d, want 1", calls)
	}
	if err := management.Disable(t.Context(), account.ID); err != nil {
		t.Fatal(err)
	}

	program.Send(tea.KeyPressMsg{Code: tea.KeyEsc})
	output.waitText(t, done, "Automatic · 0 accounts available")
	if calls := reader.calls.Load(); calls != 2 {
		t.Fatalf("availability reads after root return = %d, want 2", calls)
	}

	program.Quit()
	select {
	case <-done:
		if runErr != nil {
			t.Fatal(runErr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("program did not quit")
	}
}

func TestTUISentinelHarness_LifecycleAndNavigation(t *testing.T) {
	fixtureRoot := sentinelFixtureHome(t)
	expectedAccountID, expectedRevision, initialStateBytes := setupSentinelFixtureState(t, fixtureRoot)

	fixtureClock := func() time.Time {
		return time.Date(2026, 7, 27, 10, 0, 0, 0, time.UTC)
	}
	upstreamTransport := &gatewayHarnessRoundTripper{}
	profiles := gatewayHarnessProfiles(t)
	defer profiles.Dispose()

	listenerHarness := newGatewayHarnessListener()
	activatorTracker := &trackingAccountActivator{}
	trackingServerFactory := func(
		credentialProvider gateway.GatewayCredentialProvider,
		accountAccessor gateway.ActiveAccountAccessor,
		accountActivator gateway.AccountActivator,
		hostModelResolver gateway.HostModelResolver,
		modelListResolver gateway.ModelListResolver,
		chatExecution gateway.ChatExecution,
	) (*gateway.Server, error) {
		activatorTracker.wrapped = accountActivator
		return listenerHarness.newServer(
			credentialProvider,
			accountAccessor,
			activatorTracker,
			hostModelResolver,
			modelListResolver,
			chatExecution,
		)
	}

	gatewayRuntime, err := composeGatewayServe(gatewayCompositionInput{
		ctx:                       context.Background(),
		home:                      fixtureRoot,
		profiles:                  profiles,
		roundTripper:              upstreamTransport,
		entropy:                   strings.NewReader(strings.Repeat("E", 4096)),
		clock:                     fixtureClock,
		serverFactory:             trackingServerFactory,
		clientPresentationFactory: providers.Assemble,
	})
	if err != nil {
		t.Fatalf("composeGatewayServe: %v", err)
	}

	gatewayCtx, gatewayCancel := context.WithCancel(context.Background())
	gatewayDone := make(chan struct{})
	gatewayServeErrCh := make(chan error, 1)
	go func() {
		defer close(gatewayDone)
		gatewayServeErrCh <- gatewayRuntime.Serve(gatewayCtx)
	}()
	t.Cleanup(func() {
		cleanAndJoinGateway(t, gatewayCancel, gatewayDone, gatewayServeErrCh, 5*time.Second)
	})

	gatewayAddress := listenerHarness.waitAddress(t)

	serviceStub := &tuiServiceStatusSourceStub{
		status: w8runtime.StatusReport{Lifecycle: w8runtime.StatusNotInstalled},
	}

	header, cleanup := composeTUIHeaderForRoot(
		fixtureRoot,
		http.DefaultTransport,
		serviceStub,
		gatewayAddress,
	)
	defer cleanup()

	inputReader, inputWriter := io.Pipe()
	defer inputReader.Close()
	defer inputWriter.Close()

	output := newSentinelOutput(t)
	program, err := tui.NewProgram(inputReader, output, header)
	if err != nil {
		t.Fatalf("NewProgram failed: %v", err)
	}

	programDone := make(chan struct{})
	var programRunErr error
	go func() {
		defer close(programDone)
		_, programRunErr = program.Run()
	}()
	t.Cleanup(func() {
		program.Kill()
		select {
		case <-programDone:
		case <-time.After(5 * time.Second):
			t.Error("program cleanup join timed out")
		}
	})

	startSentinelFrame(t, program, output, programDone)

	// 1. Navigate directly to root API Keys: index 5.
	for range 5 {
		program.Send(tea.KeyPressMsg{Text: "s", Code: 's'})
	}
	program.Send(tea.KeyPressMsg{Code: tea.KeyEnter})
	output.wait(t, programDone, "API Keys metadata rows", func(renderedKeys string) bool {
		return strings.Contains(renderedKeys, "Created at") &&
			strings.Contains(renderedKeys, "k-sent…el-1") && strings.Contains(renderedKeys, "Sentinel Key 1") &&
			strings.Contains(renderedKeys, "k-sent…el-2") && strings.Contains(renderedKeys, "Sentinel Key 2")
	})

	// Move selection down to second key and reload, then return to root.
	program.Send(tea.KeyPressMsg{Text: "s", Code: 's'})
	program.Send(tea.KeyPressMsg{Text: "r", Code: 'r'})
	program.Send(tea.KeyPressMsg{Code: tea.KeyEsc})
	output.waitText(t, programDone, "Create keys for OpenAI-compatible tools.")

	// 2. Navigate to Manage Accounts from root API Keys (index 5).
	for range 4 {
		program.Send(tea.KeyPressMsg{Text: "w", Code: 'w'})
	}
	program.Send(tea.KeyPressMsg{Code: tea.KeyEnter})
	output.waitFrame(t, programDone, "Accounts List loaded", func(frame string) bool {
		return !strings.Contains(frame, "View and manage your connected accounts.") &&
			(strings.Contains(frame, "Sentinel Harness") || strings.Contains(frame, "Enabled"))
	})
	program.Send(tea.KeyPressMsg{Code: tea.KeyEnter})
	output.waitFrame(t, programDone, "Account Detail Prefer ready", func(frame string) bool {
		// An available Prefer action has no " — <reason>" suffix.
		for _, line := range strings.Split(frame, "\n") {
			if strings.TrimSpace(line) == "Prefer" {
				return true
			}
		}
		return false
	})
	program.Send(tea.KeyPressMsg{Text: "s", Code: 's'})
	output.waitText(t, programDone, "Prefer [selected]")
	program.Send(tea.KeyPressMsg{Code: tea.KeyEnter})
	output.waitFrame(t, programDone, "Prefer confirmation", func(frame string) bool {
		return strings.Contains(frame, "Prefer this account") || strings.Contains(frame, "Confirm")
	})
	program.Send(tea.KeyPressMsg{Text: "s", Code: 's'})
	program.Send(tea.KeyPressMsg{Code: tea.KeyEnter})
	output.waitFrame(t, programDone, "exact Account change completed. outcome", func(frame string) bool {
		if strings.Contains(frame, "could not be completed") ||
			strings.Contains(frame, "Runtime is unavailable") || strings.Contains(frame, "Account change cancelled") {
			t.Fatalf("unexpected negative action outcome on result screen: %q", frame)
		}
		return strings.Contains(frame, "Account change completed.")
	})
	activated := activatorTracker.activatedIDs()
	if len(activated) != 1 || activated[0] != expectedAccountID {
		t.Fatalf("runtime activation calls mismatch: got %#v, want [%s]", activated, expectedAccountID)
	}
	program.Send(tea.KeyPressMsg{Code: tea.KeyEnter})
	output.waitText(t, programDone, "Prefer")

	// 3. Stop gateway and reload Account Detail availability.
	gatewayCancel()
	select {
	case <-gatewayDone:
		select {
		case err := <-gatewayServeErrCh:
			if err != nil {
				t.Errorf("unexpected gateway serve error: %v", err)
			}
		default:
		}
	case <-time.After(5 * time.Second):
		t.Fatal("gateway did not shut down in time")
	}
	program.Send(tea.KeyPressMsg{Text: "r", Code: 'r'})
	output.waitFrame(t, programDone, "Start the service first. indication", func(frame string) bool {
		lastPrefer := strings.LastIndex(frame, "Prefer")
		return lastPrefer >= 0 && strings.Contains(frame[lastPrefer:], "Start the service first.")
	})

	// 4. Keep the native size source and injected resize messages consistent.
	setSentinelTerminalSize(t, output.File, 60, 20)
	program.Send(tea.WindowSizeMsg{Width: 60, Height: 20})
	frameNarrow := output.waitFrame(t, programDone, "narrow Account frame", func(frame string) bool {
		return strings.Contains(frame, "Account") && sentinelFrameWidth(frame) <= 60
	})
	if len(frameNarrow) == 0 {
		t.Fatal("narrow frame was empty")
	}
	for idx, line := range strings.Split(frameNarrow, "\n") {
		if len([]rune(line)) > 60 {
			t.Fatalf("narrow frame line %d exceeded width 60: len=%d, line=%q", idx, len([]rune(line)), line)
		}
	}
	if !strings.Contains(frameNarrow, "Account") {
		t.Fatalf("narrow frame missing account view: %q", frameNarrow)
	}
	setSentinelTerminalSize(t, output.File, 120, 40)
	program.Send(tea.WindowSizeMsg{Width: 120, Height: 40})
	frameWide := output.waitFrame(t, programDone, "wide Account frame", func(frame string) bool {
		return strings.Contains(frame, "Account") && sentinelFrameWidth(frame) > 60
	})
	if len(frameWide) == 0 {
		t.Fatal("wide frame was empty")
	}
	for idx, line := range strings.Split(frameWide, "\n") {
		if len([]rune(line)) > 120 {
			t.Fatalf("wide frame line %d exceeded width 120: len=%d, line=%q", idx, len([]rune(line)), line)
		}
	}
	if !strings.Contains(frameWide, "Account") {
		t.Fatalf("wide frame missing account view: %q", frameWide)
	}
	setSentinelTerminalSize(t, output.File, 100, 30)
	program.Send(tea.WindowSizeMsg{Width: 100, Height: 30})
	program.Send(tea.KeyPressMsg{Code: tea.KeyEsc})
	output.waitFrame(t, programDone, "Accounts List after detail", func(frame string) bool {
		return strings.Contains(frame, "Manage Accounts") && !strings.Contains(frame, "Prefer")
	})
	program.Send(tea.KeyPressMsg{Code: tea.KeyEsc})
	output.waitText(t, programDone, "View and manage your connected accounts.")
	program.Send(tea.KeyPressMsg{Text: "q", Code: 'q'})
	select {
	case <-programDone:
		if programRunErr != nil {
			t.Fatalf("program run error: %v", programRunErr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("program did not exit in time")
	}

	// Terminal restore verification
	finalOutput := output.String()
	enterAlt := strings.Index(finalOutput, "\x1b[?1049h")
	exitAlt := strings.LastIndex(finalOutput, "\x1b[?1049l")
	if enterAlt < 0 || exitAlt < 0 || exitAlt <= enterAlt {
		t.Fatalf("terminal restore sequence missing or reversed: enter=%d, exit=%d", enterAlt, exitAlt)
	}
	if strings.LastIndex(finalOutput, "\x1b[?1049h") > exitAlt {
		t.Fatal("terminal left in alternate screen")
	}

	// 5. Verify durable state immutability (byte-for-byte on disk)
	stateFilePath := filepath.Join(fixtureRoot, config.StateDirName, config.StateFileName)
	finalStateBytes, err := os.ReadFile(stateFilePath)
	if err != nil {
		t.Fatalf("read final state file: %v", err)
	}
	if !bytes.Equal(initialStateBytes, finalStateBytes) {
		t.Fatalf("durable state file byte-for-byte mutated! initial len=%d, final len=%d", len(initialStateBytes), len(finalStateBytes))
	}

	repo, err := composeStateRepository(fixtureRoot, composeProviderRegistry())
	if err != nil {
		t.Fatalf("composeStateRepository: %v", err)
	}
	finalSnapshot, err := repo.Load(context.Background())
	defer finalSnapshot.Dispose()
	if err != nil {
		t.Fatalf("repo.Load after TUI failed: %v", err)
	}
	if finalSnapshot.Revision != expectedRevision {
		t.Fatalf("durable state mutation detected: expected revision %d, got %d", expectedRevision, finalSnapshot.Revision)
	}
	if len(finalSnapshot.GenericAPIKeys) != 2 {
		t.Fatalf("expected 2 API keys in state, got %d", len(finalSnapshot.GenericAPIKeys))
	}
}

func TestTUISentinelHarness_GatewayRefusalAvailability(t *testing.T) {
	fixtureRoot := sentinelFixtureHome(t)
	_, _, _ = setupSentinelFixtureState(t, fixtureRoot)

	// Non-listening loopback port -> ECONNREFUSED
	closedAddress := closedLoopbackAddress(t)

	repo, err := composeStateRepository(fixtureRoot, composeProviderRegistry())
	if err != nil {
		t.Fatalf("composeStateRepository: %v", err)
	}

	adapter := tuiActivationAvailabilityAdapter{
		stateSource: repo,
		httpClient:  &http.Client{Timeout: time.Second},
		address:     closedAddress,
	}

	avail, err := adapter.ReadActivationAvailability(context.Background())
	if err != nil {
		t.Fatalf("expected graceful refusal resolution without error, got: %v", err)
	}
	if avail.GatewayServing {
		t.Fatal("expected GatewayServing = false on connection refusal")
	}
	if avail.ManagementReady {
		t.Fatal("expected ManagementReady = false on connection refusal")
	}

	serviceStub := &tuiServiceStatusSourceStub{
		status: w8runtime.StatusReport{Lifecycle: w8runtime.StatusNotInstalled},
	}

	header, cleanup := composeTUIHeaderForRoot(
		fixtureRoot,
		http.DefaultTransport,
		serviceStub,
		closedAddress,
	)
	defer cleanup()

	inputReader, inputWriter := io.Pipe()
	defer inputReader.Close()
	defer inputWriter.Close()

	output := newSentinelOutput(t)
	program, err := tui.NewProgram(inputReader, output, header)
	if err != nil {
		t.Fatalf("NewProgram failed: %v", err)
	}

	programDone := make(chan struct{})
	var programRunErr error
	go func() {
		defer close(programDone)
		_, programRunErr = program.Run()
	}()
	t.Cleanup(func() {
		program.Kill()
		select {
		case <-programDone:
		case <-time.After(5 * time.Second):
			t.Error("program cleanup join timed out")
		}
	})

	startSentinelFrame(t, program, output, programDone)

	// Quit cleanly
	program.Send(tea.KeyPressMsg{Text: "q", Code: 'q'})

	select {
	case <-programDone:
		if programRunErr != nil {
			t.Fatalf("program run error: %v", programRunErr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("program did not exit in time")
	}
}

func TestTUISentinelHarness_DirectCancellationAndCompletionRelease(t *testing.T) {
	fixtureRoot := sentinelFixtureHome(t)
	_, _, _ = setupSentinelFixtureState(t, fixtureRoot)

	repo, err := composeStateRepository(fixtureRoot, composeProviderRegistry())
	if err != nil {
		t.Fatalf("composeStateRepository: %v", err)
	}

	apiKeysAdapter := tuiAPIKeysAdapter{stateSource: repo}
	availAdapter := tuiActivationAvailabilityAdapter{
		stateSource: repo,
		httpClient:  &http.Client{Timeout: time.Second},
		address:     "127.0.0.1:54321",
	}

	// 1. Direct canceled context verification
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	if _, err := apiKeysAdapter.ReadAPIKeys(canceledCtx); err == nil {
		t.Fatal("expected ReadAPIKeys to fail on pre-canceled context")
	}
	if _, err := availAdapter.ReadActivationAvailability(canceledCtx); err == nil {
		t.Fatal("expected ReadActivationAvailability to fail on pre-canceled context")
	}

	// 2. Direct rapid leave / reload cancellation measurement in real TUI
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"ready","serving":true,"compatibility_revision_floor":0,"compatibility_state":"baseline"}`))
	}))
	defer server.Close()

	serviceStub := &tuiServiceStatusSourceStub{
		status: w8runtime.StatusReport{Lifecycle: w8runtime.StatusNotInstalled},
	}

	header, cleanup := composeTUIHeaderForRoot(
		fixtureRoot,
		server.Client().Transport,
		serviceStub,
		server.Listener.Addr().String(),
	)
	defer cleanup()

	inputReader, inputWriter := io.Pipe()
	defer inputReader.Close()
	defer inputWriter.Close()

	output := newSentinelOutput(t)
	program, err := tui.NewProgram(inputReader, output, header)
	if err != nil {
		t.Fatalf("NewProgram failed: %v", err)
	}

	programDone := make(chan struct{})
	var programRunErr error
	go func() {
		defer close(programDone)
		_, programRunErr = program.Run()
	}()
	t.Cleanup(func() {
		program.Kill()
		select {
		case <-programDone:
		case <-time.After(5 * time.Second):
			t.Error("program cleanup join timed out")
		}
	})

	startSentinelFrame(t, program, output, programDone)

	// Rapid reload and immediate leave: ensures query is canceled, drained and completed
	for range 3 {
		for range 5 {
			program.Send(tea.KeyPressMsg{Text: "w", Code: 'w'})
		}
		for range 5 {
			program.Send(tea.KeyPressMsg{Text: "s", Code: 's'})
		}
		program.Send(tea.KeyPressMsg{Code: tea.KeyEnter})
		output.waitFrame(t, programDone, "API Keys before rapid reload", func(frame string) bool {
			return strings.Contains(frame, "Created at") || strings.Contains(frame, "Loading API keys…")
		})
		program.Send(tea.KeyPressMsg{Text: "r", Code: 'r'})
		program.Send(tea.KeyPressMsg{Code: tea.KeyEsc})
		output.waitText(t, programDone, "Create keys for OpenAI-compatible tools.")
	}

	program.Send(tea.KeyPressMsg{Text: "q", Code: 'q'})

	select {
	case <-programDone:
		if programRunErr != nil {
			t.Fatalf("program run error during rapid cancel/leave: %v", programRunErr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("program did not exit in time after rapid cancel/leave")
	}
}

func TestTUISentinelCheckpoint_NonTTYRejection(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	defer r.Close()
	defer w.Close()
	if isTerminalPair(r, w) {
		t.Fatal("expected isTerminalPair to return false for pipe pair")
	}
}

func TestTUISentinelCheckpoint_StopTriggerLifecycle(t *testing.T) {
	fixtureRoot := sentinelFixtureHome(t)
	setupSentinelFixtureStateCustom(t, fixtureRoot, true)

	profiles := gatewayHarnessProfiles(t)
	defer profiles.Dispose()

	fixtureClock := func() time.Time {
		return time.Date(2026, 7, 27, 10, 0, 0, 0, time.UTC)
	}
	upstreamTransport := &gatewayHarnessRoundTripper{}

	listenerHarness := newGatewayHarnessListener()
	activatorTracker := &trackingAccountActivator{}
	trackingServerFactory := func(
		credentialProvider gateway.GatewayCredentialProvider,
		accountAccessor gateway.ActiveAccountAccessor,
		accountActivator gateway.AccountActivator,
		hostModelResolver gateway.HostModelResolver,
		modelListResolver gateway.ModelListResolver,
		chatExecution gateway.ChatExecution,
	) (*gateway.Server, error) {
		activatorTracker.wrapped = accountActivator
		return listenerHarness.newServer(
			credentialProvider,
			accountAccessor,
			activatorTracker,
			hostModelResolver,
			modelListResolver,
			chatExecution,
		)
	}

	gatewayRuntime, err := composeGatewayServe(gatewayCompositionInput{
		ctx:                       context.Background(),
		home:                      fixtureRoot,
		profiles:                  profiles,
		roundTripper:              upstreamTransport,
		entropy:                   strings.NewReader(strings.Repeat("E", 4096)),
		clock:                     fixtureClock,
		serverFactory:             trackingServerFactory,
		clientPresentationFactory: providers.Assemble,
	})
	if err != nil {
		t.Fatalf("composeGatewayServe: %v", err)
	}

	gatewayCtx, gatewayCancel := context.WithCancel(context.Background())
	gatewayDone := make(chan struct{})
	gatewayServeErrCh := make(chan error, 1)
	go func() {
		defer close(gatewayDone)
		gatewayServeErrCh <- gatewayRuntime.Serve(gatewayCtx)
	}()

	t.Cleanup(func() {
		cleanAndJoinGateway(t, gatewayCancel, gatewayDone, gatewayServeErrCh, 5*time.Second)
	})

	gatewayAddress := listenerHarness.waitAddress(t)
	if gatewayAddress == "" {
		t.Fatal("expected non-empty gateway address")
	}

	stopFile := filepath.Join(fixtureRoot, "stop_gateway")
	monitorStop := make(chan struct{})
	monitorDone := make(chan struct{})
	var monitorStopOnce sync.Once
	stopMonitor := func() {
		monitorStopOnce.Do(func() {
			close(monitorStop)
		})
	}

	go func() {
		defer close(monitorDone)
		ticker := time.NewTicker(50 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-monitorStop:
				return
			case <-gatewayDone:
				return
			case <-ticker.C:
				if _, err := os.Stat(stopFile); err == nil {
					gatewayCancel()
					return
				}
			}
		}
	}()

	t.Cleanup(func() {
		cleanAndJoinMonitor(t, stopMonitor, monitorDone, 2*time.Second)
	})

	probeClient := newTUIActivationAvailabilityClient(nil)
	healthURL := fmt.Sprintf("http://%s/healthz", gatewayAddress)

	// Bounded probe before stop
	reqCtx, reqCancel := context.WithTimeout(context.Background(), 2*time.Second)
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, healthURL, nil)
	if err != nil {
		reqCancel()
		t.Fatalf("new probe request: %v", err)
	}
	resp, err := probeClient.Do(req)
	reqCancel()
	if err != nil {
		t.Fatalf("health check failed before stop trigger: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected health status 200, got %d", resp.StatusCode)
	}

	if err := os.WriteFile(stopFile, []byte("stop"), 0o600); err != nil {
		t.Fatalf("write stop_gateway: %v", err)
	}

	select {
	case <-gatewayDone:
	case <-time.After(5 * time.Second):
		t.Fatal("gateway failed to stop within 5 seconds after stop_gateway created")
	}

	select {
	case <-monitorDone:
	case <-time.After(2 * time.Second):
		t.Fatal("monitor failed to exit within 2 seconds after gateway stopped")
	}

	// Bounded probe after stop (must fail, body closed if unexpected response)
	postStopCtx, postStopCancel := context.WithTimeout(context.Background(), 2*time.Second)
	postStopReq, err := http.NewRequestWithContext(postStopCtx, http.MethodGet, healthURL, nil)
	if err != nil {
		postStopCancel()
		t.Fatalf("new post-stop probe request: %v", err)
	}
	postStopResp, err := probeClient.Do(postStopReq)
	postStopCancel()
	if err == nil {
		postStopResp.Body.Close()
		t.Fatal("expected gateway to be unreachable after stop")
	}
}

func TestTUISentinelCheckpoint_EarlyAbortGatewayAndMonitorCleanup(t *testing.T) {
	t.Run("abort_during_address_wait", func(t *testing.T) {
		fixtureRoot := sentinelFixtureHome(t)
		setupSentinelFixtureStateCustom(t, fixtureRoot, true)

		profiles := gatewayHarnessProfiles(t)
		defer profiles.Dispose()

		fixtureClock := func() time.Time {
			return time.Date(2026, 7, 27, 10, 0, 0, 0, time.UTC)
		}
		upstreamTransport := &gatewayHarnessRoundTripper{}

		listenStarted := make(chan struct{})
		var listenOnce sync.Once

		gatewayCtx, gatewayCancel := context.WithCancel(context.Background())
		blockingListener := func(network, address string) (net.Listener, error) {
			listenOnce.Do(func() {
				close(listenStarted)
			})
			<-gatewayCtx.Done()
			return nil, gatewayCtx.Err()
		}

		trackingServerFactory := func(
			credentialProvider gateway.GatewayCredentialProvider,
			accountAccessor gateway.ActiveAccountAccessor,
			accountActivator gateway.AccountActivator,
			hostModelResolver gateway.HostModelResolver,
			modelListResolver gateway.ModelListResolver,
			chatExecution gateway.ChatExecution,
		) (*gateway.Server, error) {
			return gateway.NewServer(
				credentialProvider,
				accountAccessor,
				accountActivator,
				hostModelResolver,
				modelListResolver,
				chatExecution,
				blockingListener,
			)
		}

		gatewayRuntime, err := composeGatewayServe(gatewayCompositionInput{
			ctx:                       context.Background(),
			home:                      fixtureRoot,
			profiles:                  profiles,
			roundTripper:              upstreamTransport,
			entropy:                   strings.NewReader(strings.Repeat("E", 4096)),
			clock:                     fixtureClock,
			serverFactory:             trackingServerFactory,
			clientPresentationFactory: providers.Assemble,
		})
		if err != nil {
			t.Fatalf("composeGatewayServe: %v", err)
		}

		gatewayDone := make(chan struct{})
		gatewayServeErrCh := make(chan error, 1)
		go func() {
			defer close(gatewayDone)
			gatewayServeErrCh <- gatewayRuntime.Serve(gatewayCtx)
		}()

		// Automatic cancel/join via t.Cleanup ensures early Fatal does not leave resources unowned
		t.Cleanup(func() {
			gatewayCancel()
			select {
			case <-gatewayDone:
			case <-time.After(5 * time.Second):
				t.Error("gateway cleanup join timed out")
			}
		})

		// Wait until Serve has entered listener creation (in-flight address wait)
		select {
		case <-listenStarted:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for gateway to enter address wait")
		}

		// Trigger abort while address resolution is in flight
		gatewayCancel()
		var abortErr error
		select {
		case <-gatewayDone:
			select {
			case abortErr = <-gatewayServeErrCh:
			default:
			}
		case <-time.After(5 * time.Second):
			t.Fatal("expected gateway to be cleaned up and joined on abort during address wait")
		}

		// Controlled address-wait abort explicitly verifies the expected abort outcome
		if abortErr == nil || !errors.Is(abortErr, errGatewayComposition) {
			t.Fatalf("expected errGatewayComposition on abort during address wait, got: %v", abortErr)
		}
	})

	t.Run("abort_during_health_probe_with_monitor", func(t *testing.T) {
		fixtureRoot := sentinelFixtureHome(t)
		setupSentinelFixtureStateCustom(t, fixtureRoot, true)

		profiles := gatewayHarnessProfiles(t)
		defer profiles.Dispose()

		fixtureClock := func() time.Time {
			return time.Date(2026, 7, 27, 10, 0, 0, 0, time.UTC)
		}
		upstreamTransport := &gatewayHarnessRoundTripper{}
		listenerHarness := newGatewayHarnessListener()
		activatorTracker := &trackingAccountActivator{}
		trackingServerFactory := func(
			credentialProvider gateway.GatewayCredentialProvider,
			accountAccessor gateway.ActiveAccountAccessor,
			accountActivator gateway.AccountActivator,
			hostModelResolver gateway.HostModelResolver,
			modelListResolver gateway.ModelListResolver,
			chatExecution gateway.ChatExecution,
		) (*gateway.Server, error) {
			activatorTracker.wrapped = accountActivator
			return listenerHarness.newServer(
				credentialProvider,
				accountAccessor,
				activatorTracker,
				hostModelResolver,
				modelListResolver,
				chatExecution,
			)
		}

		gatewayRuntime, err := composeGatewayServe(gatewayCompositionInput{
			ctx:                       context.Background(),
			home:                      fixtureRoot,
			profiles:                  profiles,
			roundTripper:              upstreamTransport,
			entropy:                   strings.NewReader(strings.Repeat("E", 4096)),
			clock:                     fixtureClock,
			serverFactory:             trackingServerFactory,
			clientPresentationFactory: providers.Assemble,
		})
		if err != nil {
			t.Fatalf("composeGatewayServe: %v", err)
		}

		gatewayCtx, gatewayCancel := context.WithCancel(context.Background())
		gatewayDone := make(chan struct{})
		gatewayServeErrCh := make(chan error, 1)
		go func() {
			defer close(gatewayDone)
			gatewayServeErrCh <- gatewayRuntime.Serve(gatewayCtx)
		}()

		// Automatic cancel/join via t.Cleanup ensures early Fatal does not leave resources unowned
		t.Cleanup(func() {
			cleanAndJoinGateway(t, gatewayCancel, gatewayDone, gatewayServeErrCh, 5*time.Second)
		})

		addr := listenerHarness.waitAddress(t)
		if addr == "" {
			t.Fatal("empty address")
		}
		probeClient := newTUIActivationAvailabilityClient(nil)
		waitForGatewayReady(t, probeClient, addr)

		stopFile := filepath.Join(fixtureRoot, "stop_gateway")
		monitorStop := make(chan struct{})
		monitorDone := make(chan struct{})
		var monitorStopOnce sync.Once
		stopMonitor := func() {
			monitorStopOnce.Do(func() {
				close(monitorStop)
			})
		}

		go func() {
			defer close(monitorDone)
			ticker := time.NewTicker(50 * time.Millisecond)
			defer ticker.Stop()
			for {
				select {
				case <-monitorStop:
					return
				case <-gatewayDone:
					return
				case <-ticker.C:
					if _, err := os.Stat(stopFile); err == nil {
						gatewayCancel()
						return
					}
				}
			}
		}()

		// Monitor cleanup registered after gateway cleanup -> runs FIRST in LIFO order
		t.Cleanup(func() {
			cleanAndJoinMonitor(t, stopMonitor, monitorDone, 2*time.Second)
		})

		// Simulate health probe timeout with an already expired context
		expiredCtx, cancelExpired := context.WithTimeout(context.Background(), 0)
		cancelExpired()
		req, _ := http.NewRequestWithContext(expiredCtx, http.MethodGet, fmt.Sprintf("http://%s/healthz", addr), nil)
		_, probeErr := probeClient.Do(req)
		if probeErr == nil {
			t.Fatal("expected probe to fail with expired context")
		}

		// Explicit runner cleanup path on health probe failure (LIFO: monitor first, then gateway)
		if !cleanAndJoinMonitor(t, stopMonitor, monitorDone, 2*time.Second) {
			t.Fatal("expected monitor to be cleaned up on early health failure")
		}
		if !cleanAndJoinGateway(t, gatewayCancel, gatewayDone, gatewayServeErrCh, 5*time.Second) {
			t.Fatal("expected gateway to be cleaned up on early health failure")
		}
	})

	t.Run("join_timeout_failure_detection", func(t *testing.T) {
		// Verify that a join timeout in the runner cleanup path is detected,
		// returns false, and records a failure on the error reporter.
		unjoinedCh := make(chan struct{}) // never closed
		cancelCalled := false
		cancelFn := func() { cancelCalled = true }

		spy := &spyTestErrorReporter{}
		joined := cleanAndJoinGateway(spy, cancelFn, unjoinedCh, nil, 30*time.Millisecond)
		if joined {
			t.Fatal("expected gateway cleanup join to fail on unjoined channel")
		}
		if !cancelCalled {
			t.Fatal("expected cancel function to be called")
		}
		if len(spy.errors) == 0 {
			t.Fatal("expected join timeout to record error failure on reporter")
		}
		if !strings.Contains(spy.errors[0], "gateway cleanup join timed out") {
			t.Fatalf("expected timeout error message, got %q", spy.errors[0])
		}

		// Also verify monitor join timeout detection
		stopCalled := false
		stopFn := func() { stopCalled = true }
		monitorSpy := &spyTestErrorReporter{}
		monitorJoined := cleanAndJoinMonitor(monitorSpy, stopFn, unjoinedCh, 30*time.Millisecond)
		if monitorJoined {
			t.Fatal("expected monitor cleanup join to fail on unjoined channel")
		}
		if !stopCalled {
			t.Fatal("expected stop function to be called")
		}
		if len(monitorSpy.errors) == 0 {
			t.Fatal("expected monitor join timeout to record error failure on reporter")
		}
		if !strings.Contains(monitorSpy.errors[0], "monitor cleanup join timed out") {
			t.Fatalf("expected timeout error message, got %q", monitorSpy.errors[0])
		}
	})

	t.Run("serve_error_failure_detection", func(t *testing.T) {
		// Verify that cleanAndJoinGateway reports any unexpected non-nil Serve failure,
		// including errGatewayComposition, to the error reporter.
		doneCh := make(chan struct{})
		close(doneCh) // completed gateway

		errCh := make(chan error, 1)
		errCh <- errGatewayComposition

		spy := &spyTestErrorReporter{}
		joined := cleanAndJoinGateway(spy, nil, doneCh, errCh, 50*time.Millisecond)
		if !joined {
			t.Fatal("expected gateway cleanup join to succeed for completed gateway")
		}
		if len(spy.errors) == 0 {
			t.Fatal("expected cleanAndJoinGateway to report serve failure on errGatewayComposition")
		}
		if !strings.Contains(spy.errors[0], "unexpected gateway serve failure") {
			t.Fatalf("expected unexpected gateway serve failure message, got %q", spy.errors[0])
		}
	})
}

func TestTUISentinelCheckpoint_TaskBoundaryAndIsolation(t *testing.T) {
	fixtureRoot := sentinelFixtureHome(t)
	if !filepath.IsAbs(fixtureRoot) {
		t.Fatalf("expected fixtureRoot to be absolute, got %q", fixtureRoot)
	}
	if !isParentChainSafe(fixtureRoot) {
		t.Fatalf("expected fixtureRoot parent chain to be safe: %s", fixtureRoot)
	}

	info, err := os.Stat(fixtureRoot)
	if err != nil {
		t.Fatalf("stat fixtureRoot: %v", err)
	}
	if info.Mode().Perm() != 0o700 {
		t.Fatalf("expected fixtureRoot permissions 0700, got %o", info.Mode().Perm())
	}

	accountID, revision, _ := setupSentinelFixtureStateCustom(t, fixtureRoot, true)
	if accountID.String() == "" {
		t.Fatal("expected non-empty accountID")
	}
	if revision == 0 {
		t.Fatal("expected non-zero revision")
	}

	stateFile := filepath.Join(fixtureRoot, config.StateDirName, config.StateFileName)
	stateInfo, err := os.Stat(stateFile)
	if err != nil {
		t.Fatalf("state file missing: %v", err)
	}
	if stateInfo.Mode().Perm() != 0o600 {
		t.Fatalf("expected state file permissions 0600, got %o", stateInfo.Mode().Perm())
	}

	unsafeDir := filepath.Join(fixtureRoot, "unsafe_parent", "child")
	if err := os.MkdirAll(unsafeDir, 0o777); err != nil {
		t.Fatalf("mkdir unsafeDir: %v", err)
	}
	if err := os.Chmod(filepath.Dir(unsafeDir), 0o777); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	if isParentChainSafe(unsafeDir) {
		t.Fatal("expected isParentChainSafe to return false for directory with 0777 parent")
	}

	emptyRoot := sentinelFixtureHome(t)
	setupSentinelFixtureStateCustom(t, emptyRoot, false)
	repo, err := composeStateRepository(emptyRoot, composeProviderRegistry())
	if err != nil {
		t.Fatalf("composeStateRepository: %v", err)
	}
	view, err := repo.Load(context.Background())
	if err != nil {
		t.Fatalf("repo.Load: %v", err)
	}
	defer view.Dispose()
	if len(view.GenericAPIKeys) != 0 {
		t.Fatalf("expected 0 generic API keys for empty keys fixture, got %d", len(view.GenericAPIKeys))
	}
}

func TestTUISentinel_TEATraceFailClosed(t *testing.T) {
	t.Setenv("TEA_TRACE", "/tmp/sentinel-trace.log")
	header := testMainTUIHeader()
	_, err := tui.NewProgram(strings.NewReader(""), io.Discard, header)
	if err == nil {
		t.Fatal("expected tui.NewProgram to fail closed when TEA_TRACE is non-empty")
	}
	if !strings.Contains(err.Error(), "TEA_TRACE is disallowed") {
		t.Fatalf("expected error mentioning TEA_TRACE is disallowed, got: %v", err)
	}
}

type panickingAPIKeyActionsStub struct {
	panicSecret string
	called      atomic.Bool
	callOnce    sync.Once
	calledChan  chan struct{}
}

func newPanickingAPIKeyActionsStub(secret string) *panickingAPIKeyActionsStub {
	return &panickingAPIKeyActionsStub{
		panicSecret: secret,
		calledChan:  make(chan struct{}),
	}
}

func (p *panickingAPIKeyActionsStub) recordCall() {
	p.called.Store(true)
	p.callOnce.Do(func() {
		if p.calledChan != nil {
			close(p.calledChan)
		}
	})
}

func (p *panickingAPIKeyActionsStub) ValidateKeyName(name string) error {
	return nil
}

func (p *panickingAPIKeyActionsStub) CreateAPIKey(ctx context.Context, name string) (tui.APIKeyCreationResult, error) {
	p.recordCall()
	panic("secret-panic-token: " + p.panicSecret)
}

func (p *panickingAPIKeyActionsStub) DeleteAPIKey(ctx context.Context, keyID string) error {
	p.recordCall()
	panic("secret-panic-token: " + p.panicSecret)
}

func TestTUISentinel_PanicIsolationAndRedaction(t *testing.T) {
	const sensitiveSecret = "sentinel-super-secret-key-material-99999"
	stub := newPanickingAPIKeyActionsStub(sensitiveSecret)

	header := testMainTUIHeader()
	header.APIKeyActions = stub

	inputReader, inputWriter := io.Pipe()
	defer inputReader.Close()
	defer inputWriter.Close()

	output := newSentinelOutput(t)
	program, err := tui.NewProgram(inputReader, output, header)
	if err != nil {
		t.Fatalf("NewProgram failed: %v", err)
	}

	done := make(chan struct{})
	var runErr error
	var runErrMu sync.Mutex
	go func() {
		defer close(done)
		_, err := program.Run()
		runErrMu.Lock()
		runErr = err
		runErrMu.Unlock()
	}()

	t.Cleanup(func() {
		program.Kill()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("program cleanup join timed out")
		}
	})

	startSentinelFrame(t, program, output, done)

	output.waitText(t, done, "System")

	// Navigate directly to root API Keys: index 5.
	for range 5 {
		program.Send(tea.KeyPressMsg{Text: "s", Code: 's'})
	}
	program.Send(tea.KeyPressMsg{Code: tea.KeyEnter})

	output.waitFrame(t, done, "API Keys screen", func(frame string) bool {
		return strings.Contains(frame, "No API keys have been created.") || strings.Contains(frame, "Loading API keys…")
	})

	// Trigger Create API Key
	program.Send(tea.KeyPressMsg{Text: "c", Code: 'c'})

	output.waitText(t, done, "Enter a name for the new API key:")

	program.Send(tea.KeyPressMsg{Text: "n", Code: 'n'})
	program.Send(tea.KeyPressMsg{Code: tea.KeyEnter})

	// Wait for panicking stub invocation via bounded signal
	select {
	case <-stub.calledChan:
	case <-time.After(5 * time.Second):
		t.Fatal("expected panicking stub to be called via CreateAPIKey input")
	}

	output.waitFrame(t, done, "safe error outcome after panic recovery", func(frame string) bool {
		return strings.Contains(frame, "API Key Creation Failed") || strings.Contains(frame, "API key could not be created.")
	})

	// Shutdown program and verify clean runner return
	program.Kill()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("program did not exit in time")
	}

	runErrMu.Lock()
	finalRunErr := runErr
	runErrMu.Unlock()
	if finalRunErr != nil && !errors.Is(finalRunErr, tea.ErrProgramKilled) {
		t.Fatalf("unexpected program run error: %v", finalRunErr)
	}

	captured := output.String()
	if strings.Contains(captured, sensitiveSecret) {
		t.Fatalf("sensitive panic secret leaked into program output: %q", captured)
	}
}
