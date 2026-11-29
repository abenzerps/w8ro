package tui

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/colorprofile"
)

const copySentinel = "SENTINEL_RAW_KEY_cC+/=0123456789"

type copyResult struct {
	mu       sync.Mutex
	raw      []byte
	borrows  int
	disposed bool
}

func (*copyResult) KeyID() string     { return "SENTINEL_ID" }
func (*copyResult) Name() string      { return "SENTINEL_NAME" }
func (*copyResult) CreatedAt() string { return "2026-01-01T00:00:00Z" }
func (r *copyResult) UseRawKey(fn func([]byte) error) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.borrows++
	if r.disposed {
		return errors.New("SENTINEL_DISPOSED")
	}
	raw := bytes.Clone(r.raw)
	defer clear(raw)
	return fn(raw)
}
func (r *copyResult) Dispose() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.disposed = true
	clear(r.raw)
}

func copyKeyModel(width, height int) (model, *copyResult) {
	m := modelAtSize(width, height)
	m.screen = screenAPIKeys
	m.apiKeyFlow = apiKeyFlowCreated
	r := &copyResult{raw: []byte(copySentinel)}
	m.apiKeyCreatedResult = r
	return m, r
}

func awaitCopySignal(t *testing.T, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("clipboard barrier did not complete")
	}
}

func TestCreatedKeyCopyExactAndBorrowLifetime(t *testing.T) {
	for _, size := range [][2]int{{120, 36}, {80, 24}, {54, 14}, {40, 12}} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			m, r := copyKeyModel(size[0], size[1])
			var copied string
			m.header.ClipboardWriter = func(_ context.Context, raw string) error { copied = raw; return nil }
			updated, cmd := m.Update(keyText("c"))
			m = updated.(model)
			if cmd == nil || r.borrows < 1 {
				t.Fatal("copy did not borrow")
			}
			owned := m.clipboard.active.payload
			if !bytes.Equal(owned, []byte(copySentinel)) {
				t.Fatal("operation payload differs")
			}
			borrows := r.borrows
			_, duplicate := m.Update(keyText("c"))
			if duplicate != nil || r.borrows != borrows {
				t.Fatal("pending copy borrowed again")
			}
			msg := cmd()
			if copied != copySentinel {
				t.Fatal("raw key was not copied byte-exact")
			}
			if !bytes.Equal(owned, make([]byte, len(owned))) {
				t.Fatal("owned payload survived command completion")
			}
			if strings.Contains(fmt.Sprintf("%#v", msg), copySentinel) {
				t.Fatal("completion contains raw key")
			}
			updated, timer := m.Update(msg)
			m = updated.(model)
			if m.keyClipboardNotice != "key copied" || timer == nil || m.keyClipboardPending {
				t.Fatal("native success feedback missing")
			}
			m = updateModel(t, m, setupClipboardToastDismissMessage{source: clipboardKey, requestID: m.keyClipboardRequest + 1})
			if m.keyClipboardNotice != "key copied" {
				t.Fatal("stale timer dismissed toast")
			}
			m = updateModel(t, m, setupClipboardToastDismissMessage{source: clipboardKey, requestID: m.keyClipboardRequest})
			if m.keyClipboardNotice != "" {
				t.Fatal("current timer did not dismiss toast")
			}
			m = updateModel(t, m, keyCode(tea.KeyEnter))
			if !r.disposed || m.apiKeyCreatedResult != nil {
				t.Fatal("Done did not dispose authoritative result")
			}
		})
	}
}

func TestClipboardQueuedAndRunningCancellation(t *testing.T) {
	for _, key := range []tea.KeyPressMsg{keyCode(tea.KeyEnter), keyCode(tea.KeyEsc), keyText("q"), keyText("ctrl+c")} {
		for _, running := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/running=%t", key.String(), running), func(t *testing.T) {
				m, r := copyKeyModel(80, 24)
				started, returned := make(chan struct{}), make(chan struct{})
				calls := 0
				m.header.ClipboardWriter = func(ctx context.Context, _ string) error { calls++; close(started); <-ctx.Done(); return ctx.Err() }
				next, cmd := m.Update(keyText("c"))
				m = next.(model)
				owned := m.clipboard.active.payload
				var msg tea.Msg
				if running {
					go func() { msg = cmd(); close(returned) }()
					awaitCopySignal(t, started)
				}
				m = updateModel(t, m, key)
				if running {
					awaitCopySignal(t, returned)
				} else {
					msg = cmd()
				}
				if calls != map[bool]int{false: 0, true: 1}[running] {
					t.Fatal("queued command wrote after cancellation")
				}
				if !bytes.Equal(owned, make([]byte, len(owned))) || !r.disposed {
					t.Fatal("cancel failed cleanup")
				}
				next, late := m.Update(msg)
				m = next.(model)
				if late != nil || m.keyClipboardNotice != "" {
					t.Fatal("late completion changed flow")
				}
			})
		}
	}
}

func TestClipboardFallbackFinalAdmission(t *testing.T) {
	for _, action := range []string{"deliver", "Done", "reset", "close", "new-request", "disposed"} {
		t.Run(action, func(t *testing.T) {
			m, result := copyKeyModel(80, 24)
			m.header.ClipboardWriter = func(context.Context, string) error { return errors.New("SENTINEL_NATIVE_FAILURE") }
			next, cmd := m.Update(keyText("c"))
			m = next.(model)
			next, fallback := m.Update(cmd())
			m = next.(model)
			if fallback == nil || m.keyClipboardNotice != clipboardFallbackNotice || !m.keyClipboardPending {
				t.Fatal("fallback did not preserve pending/failure distinction")
			}
			owned := m.clipboard.active.payload
			originalID := m.keyClipboardRequest
			duplicateModel, duplicateCmd := m.Update(setupClipboardResultMessage{source: clipboardKey, requestID: originalID, success: true})
			if duplicateCmd != nil || duplicateModel.(model).keyClipboardNotice != clipboardFallbackNotice {
				t.Fatal("duplicate native completion changed pending fallback")
			}
			ready := fallback()
			if strings.Contains(fmt.Sprintf("%#v", ready), copySentinel) {
				t.Fatal("queued fallback contains key")
			}
			switch action {
			case "Done":
				m = updateModel(t, m, keyCode(tea.KeyEnter))
			case "reset":
				m = m.backToRoot()
			case "close":
				m.clipboard.closeAndJoin(time.Second)
			case "disposed":
				result.Dispose()
			case "new-request":
				m.cancelKeyClipboard()
				m.keyClipboardRequest++
			}
			filter := programExitFilter(programCleanupTargets{clipboard: m.clipboard})
			msg := filter(m, ready)
			if action == "deliver" {
				if msg == nil || reflect.ValueOf(msg).String() != copySentinel {
					t.Fatal("terminal execution payload differs")
				}
				m = updateModel(t, m, msg)
				if m.keyClipboardPending || m.keyClipboardNotice != clipboardFallbackNotice {
					t.Fatal("fallback claimed native success")
				}
				if filter(m, ready) != nil {
					t.Fatal("fallback delivered twice")
				}
			} else if msg != nil {
				t.Fatal("late fallback crossed final admission gate")
			}
			if !bytes.Equal(owned, make([]byte, len(owned))) {
				t.Fatal("fallback payload survived handoff/cancel")
			}
		})
	}
}

func TestCopyBindingsSeparateKeysFromPasteAndOtherInputs(t *testing.T) {
	for _, flow := range []setupFlowState{setupFlowPresentation, setupFlowInput} {
		m := modelAtSize(80, 24)
		m.setupFlow = flow
		m.setupInputMaximum = 2048
		m.setupOAuthURL = "https://sentinel.invalid/authorize?state=SENTINEL_cC"
		calls := 0
		m.header.ClipboardWriter = func(context.Context, string) error { calls++; return nil }
		for _, key := range []tea.KeyPressMsg{keyText("C"), keyText("i"), keyText("ctrl+y"), tea.KeyPressMsg(tea.Key{Code: 'c', Text: "c", Mod: tea.ModAlt}), tea.KeyPressMsg(tea.Key{Code: 'c', Text: "c", Mod: tea.ModShift})} {
			_, cmd := m.Update(key)
			if cmd != nil {
				t.Fatal("modified/alias key copied URL")
			}
		}
		next, cmd := m.Update(keyText("c"))
		if cmd == nil {
			t.Fatalf("flow=%d: plain c did not copy", flow)
		}
		m = next.(model)
		msg := cmd()
		m = updateModel(t, m, msg)
		if calls != 1 || len(m.setupInput) != 0 {
			t.Fatalf("flow=%d: plain c count=%d input=%q", flow, calls, string(m.setupInput))
		}
		if flow == setupFlowInput {
			const pasted = "https://sentinel.invalid/callback?code=SENTINEL_cC&state=SENTINEL_Cc"
			m = updateModel(t, m, tea.PasteMsg{Content: pasted})
			if string(m.setupInput) != pasted || calls != 1 || strings.Contains(m.View().Content, pasted) {
				t.Fatal("paste was interpreted as shortcut or echoed")
			}
			original := m.setupInput
			m = m.resetAccountSetup()
			if !bytes.Equal(original, make([]byte, len(original))) {
				t.Fatal("reset retained pasted bytes")
			}
		}
	}
	m := modelAtSize(80, 24)
	m.screen = screenAPIKeys
	m.apiKeyFlow = apiKeyFlowCreateInput
	m = updateModel(t, m, keyText("c"))
	if m.apiKeyInputName != "c" {
		t.Fatal("name input intercepted c")
	}
}

func TestClipboardUnavailableResultsAndNativePanicStaySafe(t *testing.T) {
	for _, kind := range []string{"missing", "empty", "disposed", "panic"} {
		t.Run(kind, func(t *testing.T) {
			m, r := copyKeyModel(80, 24)
			switch kind {
			case "missing":
				m.apiKeyCreatedResult = nil
			case "empty":
				r.raw = nil
			case "disposed":
				r.Dispose()
			case "panic":
				m.header.ClipboardWriter = func(context.Context, string) error { panic(copySentinel) }
			}
			next, cmd := m.Update(keyText("c"))
			m = next.(model)
			if kind != "panic" {
				if cmd != nil {
					t.Fatal("unavailable result copied")
				}
				return
			}
			msg := cmd()
			if msg.(setupClipboardResultMessage).success || strings.Contains(fmt.Sprint(msg), copySentinel) {
				t.Fatal("panic reached completion")
			}
			m = updateModel(t, m, keyCode(tea.KeyEsc))
			if !m.clipboard.closeAndJoin(time.Second) {
				t.Fatal("panic left operation unjoined")
			}
		})
	}
}

func TestClipboardCloseCancelsThenJoinsAndRejectsAdmission(t *testing.T) {
	owner := &clipboardOwner{}
	started, cancelled, release, returned := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
	cmd := owner.start(clipboardKey, 1, func(ctx context.Context, _ string) error {
		close(started)
		<-ctx.Done()
		close(cancelled)
		<-release
		return ctx.Err()
	}, false, func() ([]byte, error) { return []byte(copySentinel), nil })
	owned := owner.active.payload
	go func() { cmd(); close(returned) }()
	awaitCopySignal(t, started)
	owner.close()
	awaitCopySignal(t, cancelled)
	if owner.closeAndJoin(0) {
		t.Fatal("blocked writer was reported joined")
	}
	if !owner.cleanupUnverified() {
		t.Fatal("join timeout not recorded")
	}
	close(release)
	awaitCopySignal(t, returned)
	owner.closeAndJoin(time.Second)
	if !bytes.Equal(owned, make([]byte, len(owned))) {
		t.Fatal("running bytes not cleared before done")
	}
	borrowed := false
	if owner.start(clipboardKey, 2, nil, false, func() ([]byte, error) { borrowed = true; return []byte(copySentinel), nil }) != nil || borrowed {
		t.Fatal("closed owner borrowed again")
	}
}

func TestClipboardWriterExecutionUsesExactStdin(t *testing.T) {
	owner := &clipboardOwner{}
	var received bytes.Buffer
	writer := func(ctx context.Context, text string) error {
		command := exec.CommandContext(ctx, "/bin/cat")
		command.Stdin = strings.NewReader(text)
		command.Stdout = &received
		command.Stderr = io.Discard
		return command.Run()
	}
	cmd := owner.start(clipboardKey, 1, writer, false, func() ([]byte, error) { return []byte(copySentinel), nil })
	if !cmd().(setupClipboardResultMessage).success || received.String() != copySentinel {
		t.Fatal("stdin copy altered bytes")
	}
}

func TestKeyClipboardFeedbackUsesExistingColorAndSizeGates(t *testing.T) {
	for _, profile := range []colorprofile.Profile{colorprofile.TrueColor, colorprofile.ANSI, colorprofile.ANSI256, colorprofile.NoTTY} {
		for _, known := range []bool{false, true} {
			for _, size := range [][2]int{{120, 36}, {80, 24}, {54, 14}, {40, 12}} {
				m, _ := copyKeyModel(size[0], size[1])
				m.colorProfile = profile
				m.backgroundKnown = known
				m.refreshStyles()
				m.keyClipboardNotice = "key copied"
				view := m.View().Content
				assertRenderBounds(t, view, size[0], size[1])
				if size[0] >= 48 && !strings.Contains(stripRenderStyles(view), "key copied") {
					t.Fatal("toast missing")
				}
				if profile != colorprofile.TrueColor || !known {
					if strings.Contains(view, "38;2;") || strings.Contains(view, "48;2;") {
						t.Fatal("fixed color crossed capacity gate")
					}
				}
			}
		}
	}
}

// A failed re-borrow need not make the committed creation result permanently
// unavailable. Rendering and Done continue using the same authoritative result.
type copyReborrowResult struct {
	*copyResult
	failNext bool
}

func (result *copyReborrowResult) UseRawKey(use func([]byte) error) error {
	if result.failNext {
		result.failNext = false
		return errors.New("SENTINEL_BORROW_UNAVAILABLE")
	}
	return result.copyResult.UseRawKey(use)
}

func TestKeyClipboardFailureRemainsVisibleInShortViews(t *testing.T) {
	for _, size := range [][2]int{{48, 14}, {54, 14}, {80, 14}, {80, 24}, {120, 36}} {
		for _, notice := range []bool{false, true} {
			for _, profile := range []colorprofile.Profile{colorprofile.TrueColor, colorprofile.ANSI, colorprofile.ANSI256, colorprofile.NoTTY} {
				for _, known := range []bool{false, true} {
					for _, narrow := range []bool{false, true} {
						for _, unavailable := range []bool{false, true} {
							name := fmt.Sprintf("%dx%d/notice=%t/%s/known=%t/narrow=%t/unavailable=%t", size[0], size[1], notice, profile.String(), known, narrow, unavailable)
							t.Run(name, func(t *testing.T) { assertCopyFailureVisible(t, size, notice, profile, known, narrow, unavailable) })
						}
					}
				}
			}
		}
	}
}

func assertCopyFailureVisible(t *testing.T, size [2]int, notice bool, profile colorprofile.Profile, known, narrow, unavailable bool) {
	t.Helper()
	m, base := copyKeyModel(size[0], size[1])
	raw := copySentinel
	if narrow {
		raw = strings.Repeat("SENTINEL_KEY_", 10)
		base.raw = []byte(raw)
	}
	result := &copyReborrowResult{copyResult: base}
	m.apiKeyCreatedResult = result
	if notice {
		m.notice = updateNoticeFact{state: factReady, version: "v1.0.1-rc.123456789"}
	}
	m.backgroundKnown = known
	m = updateModel(t, m, tea.ColorProfileMsg{Profile: profile})
	m = m.normalized()
	before := m.apiKeysContextPresentation()
	// Normalize after entering the flow so geometry reflects this screen/notice.
	if m.contextContentWidth() <= 0 || m.contextHeight() <= 0 {
		t.Fatal("invalid created flow fixture")
	}
	calls := 0
	m.header.ClipboardWriter = func(_ context.Context, value string) error {
		calls++
		if value != raw {
			t.Fatal("native copy changed raw bytes")
		}
		result.failNext = unavailable
		return errors.New("SENTINEL_NATIVE_FAILURE")
	}
	next, cmd := m.Update(keyText("c"))
	m = next.(model)
	if cmd == nil {
		t.Fatal("copy command missing")
	}
	next, fallback := m.Update(cmd())
	m = next.(model)
	want := clipboardFallbackNotice
	if unavailable {
		want = "Could not copy key."
	}
	if calls != 1 || (fallback == nil) != unavailable || m.keyClipboardNotice != want {
		t.Fatal("native failure flow differs")
	}
	if m.apiKeyCreatedResult != result || base.disposed {
		t.Fatal("failure replaced/disposed creation result")
	}
	view := m.View().Content
	assertRenderBounds(t, view, size[0], size[1])
	plain := stripRenderStyles(view)
	joined := strings.Join(strings.Fields(plain), " ")
	if !strings.Contains(joined, want) {
		t.Fatalf("failure hidden: context=%d width=%d\n%s", m.contextHeight(), m.contextContentWidth(), plain)
	}
	if !strings.Contains(joined, "Save this key now. It will not be shown again.") {
		t.Fatal("creation warning hidden")
	}
	if narrow {
		if strings.Contains(plain, raw) || !strings.Contains(plain, "Terminal too narrow") {
			t.Fatal("narrow raw-key rule changed")
		}
	} else if !strings.Contains(plain, raw) {
		t.Fatal("full raw key hidden or truncated")
	}
	footer := strings.Split(plain, "\n")[size[1]-1]
	for _, hint := range []string{"c Copy key", "Enter Done"} {
		if !strings.Contains(footer, hint) {
			t.Fatalf("footer lost %s: %s", hint, footer)
		}
	}
	for _, line := range m.contextViewport().Lines {
		if strings.Contains(line, "clipboard") || strings.Contains(line, "fallback") || strings.Contains(line, "Could not") {
			if strings.Contains(line, "…") {
				t.Fatal("failure text ellipsized")
			}
		}
	}
	if profile != colorprofile.TrueColor || !known {
		if strings.Contains(view, "38;2;") || strings.Contains(view, "48;2;") {
			t.Fatal("failure crossed fixed-color gate")
		}
	}
	if profile == colorprofile.NoTTY && strings.Contains(view, "\x1b[") {
		t.Fatal("NoTTY failure has ANSI")
	}
	if fallback != nil {
		ready := fallback()
		payload := programExitFilter(programCleanupTargets{clipboard: m.clipboard})(m, ready)
		if payload == nil || reflect.ValueOf(payload).String() != raw {
			t.Fatal("fallback payload changed")
		}
		m = updateModel(t, m, payload)
	}
	// Removing feedback restores the exact normal creation presentation.
	m.keyClipboardNotice = ""
	if !reflect.DeepEqual(before, m.apiKeysContextPresentation()) {
		t.Fatal("normal created presentation changed")
	}
	m = updateModel(t, m, keyCode(tea.KeyEnter))
	if !base.disposed || m.apiKeyCreatedResult != nil {
		t.Fatal("Done did not dispose same result")
	}
}

type panickingCopyResult struct {
	*copyResult
	seed       byte
	panicValue any
}

func buildDynamicClipboardSecret(seed byte) []byte {
	secret := make([]byte, 64)
	for i := range secret {
		secret[i] = byte('A' + (int(seed)+i*11)%26)
	}
	return secret
}

func (result *panickingCopyResult) UseRawKey(use func([]byte) error) error {
	raw := buildDynamicClipboardSecret(result.seed)
	_ = use(raw)
	clear(raw)
	panic(result.panicValue)
}

func TestClipboardRawKeyPanicIsContainedWithoutLeaking(t *testing.T) {
	const seed byte = 13
	m, base := copyKeyModel(80, 24)
	m.apiKeyCreatedResult = &panickingCopyResult{
		copyResult: base,
		seed:       seed,
		panicValue: "SENTINEL_CLIPBOARD_PANIC",
	}

	runtime.GC()
	prevGC := debug.SetGCPercent(-1)
	payload, err := m.clipboardPayload(clipboardKey)

	dumpPath := filepath.Join(t.TempDir(), "clipboard-heap.dump")
	dumpFile, createErr := os.Create(dumpPath)
	if createErr != nil {
		debug.SetGCPercent(prevGC)
		t.Fatal(createErr)
	}
	debug.WriteHeapDump(dumpFile.Fd())
	debug.SetGCPercent(prevGC)
	if closeErr := dumpFile.Close(); closeErr != nil {
		t.Fatal(closeErr)
	}

	if payload != nil || err == nil || err.Error() != "clipboard_unavailable" {
		t.Fatalf("clipboardPayload panic result = (%q, %v), want (nil, clipboard_unavailable)", payload, err)
	}
	if strings.Contains(err.Error(), "SENTINEL") {
		t.Fatalf("clipboardPayload leaked panic value: %q", err.Error())
	}

	dumpBytes, readErr := os.ReadFile(dumpPath)
	if readErr != nil {
		t.Fatal(readErr)
	}
	needle := buildDynamicClipboardSecret(seed)
	defer clear(needle)
	if count := bytes.Count(dumpBytes, needle); count != 0 {
		t.Fatalf("panicking clipboardPayload left %d unzeroed payload copy(s) on heap", count)
	}

	if m.clipboardAccessible(clipboardKey) {
		t.Fatal("clipboardAccessible returned true on panicking borrower")
	}
}

func copyKeyModelWithNoFallbackNotice(width, height int, notice string) (model, *copyResult) {
	header := testHeaderDependencies()
	header.ClipboardNoFallbackNotice = notice
	m := newModel(header)
	m.recalculateLayout(width, height)
	m.styles = knownStyleSheet(true, false, false)
	m.screen = screenAPIKeys
	m.apiKeyFlow = apiKeyFlowCreated
	r := &copyResult{raw: []byte(copySentinel)}
	m.apiKeyCreatedResult = r
	return m, r
}

func TestCreatedKeyClipboardNoFallbackSkipsOSC52AndWraps(t *testing.T) {
	const missingNotice = "Could not copy. Install wl-clipboard to copy: sudo apt install wl-clipboard"

	if ErrClipboardNoFallback.Error() != "clipboard_unavailable" {
		t.Fatalf("ErrClipboardNoFallback.Error() = %q, want %q", ErrClipboardNoFallback.Error(), "clipboard_unavailable")
	}

	// Completion messages carry only request ID and allowlisted outcome fields (no free-text field).
	msgType := reflect.TypeOf(setupClipboardResultMessage{})
	for i := 0; i < msgType.NumField(); i++ {
		field := msgType.Field(i)
		switch field.Type.Kind() {
		case reflect.String, reflect.Slice, reflect.Interface, reflect.Map, reflect.Ptr:
			t.Fatalf("setupClipboardResultMessage.%s has disallowed free-text/reference kind %s", field.Name, field.Type.Kind())
		}
	}

	for _, size := range [][2]int{{48, 14}, {54, 14}, {80, 14}, {80, 24}, {120, 36}} {
		for _, notice := range []bool{false, true} {
			for _, narrow := range []bool{false, true} {
				name := fmt.Sprintf("%dx%d/notice=%t/narrow=%t", size[0], size[1], notice, narrow)
				t.Run(name, func(t *testing.T) {
					m, base := copyKeyModelWithNoFallbackNotice(size[0], size[1], missingNotice)
					raw := copySentinel
					if narrow {
						raw = strings.Repeat("SENTINEL_KEY_", 10)
						base.raw = []byte(raw)
					}
					if notice {
						m.notice = updateNoticeFact{state: factReady, version: "v1.0.1-rc.123456789"}
					}
					m = m.normalized()
					failMissing := true
					const writerLeakText = "SENTINEL_WRITER_ERROR_TEXT"
					m.header.ClipboardWriter = func(_ context.Context, value string) error {
						if value != raw {
							t.Fatal("native copy altered raw key")
						}
						if failMissing {
							return fmt.Errorf("%w: %s %s", ErrClipboardNoFallback, writerLeakText, value)
						}
						return nil
					}

					borrowsBeforeCopy := base.borrows
					next, cmd := m.Update(keyText("c"))
					m = next.(model)
					if cmd == nil || base.borrows <= borrowsBeforeCopy {
						t.Fatalf("copy did not borrow: cmd=%v before=%d after=%d", cmd != nil, borrowsBeforeCopy, base.borrows)
					}
					owned := m.clipboard.active.payload
					msg := cmd()
					if !bytes.Equal(owned, make([]byte, len(owned))) {
						t.Fatal("owned payload survived no-fallback completion")
					}
					formattedMsg := fmt.Sprintf("%#v", msg)
					if strings.Contains(formattedMsg, raw) || strings.Contains(formattedMsg, writerLeakText) || strings.Contains(formattedMsg, missingNotice) {
						t.Fatalf("completion message leaked secret, error text, or notice: %s", formattedMsg)
					}

					borrowsBeforeResult := base.borrows
					next, fallbackCmd := m.Update(msg)
					m = next.(model)
					if fallbackCmd != nil || m.keyClipboardPending || m.clipboard.active.fallback || base.borrows != borrowsBeforeResult+1 {
						t.Fatalf("no-fallback error triggered fallback or extra borrow: cmd=%v pending=%t fallback=%t borrows=%d->%d",
							fallbackCmd != nil, m.keyClipboardPending, m.clipboard.active.fallback, borrowsBeforeResult, base.borrows)
					}
					if m.keyClipboardNotice != missingNotice {
						t.Fatalf("keyClipboardNotice = %q, want %q", m.keyClipboardNotice, missingNotice)
					}

					view := m.View().Content
					assertRenderBounds(t, view, size[0], size[1])
					plain := stripRenderStyles(view)
					if strings.Contains(plain, writerLeakText) {
						t.Fatal("writer error text reached TUI screen")
					}
					joined := strings.Join(strings.Fields(plain), " ")
					if !strings.Contains(joined, missingNotice) {
						t.Fatalf("notice missing or truncated:\n%s", plain)
					}
					for _, line := range m.contextViewport().Lines {
						if strings.Contains(line, "wl-clipboard") && strings.Contains(line, "…") {
							t.Fatalf("no-fallback notice ellipsized: %q", line)
						}
					}
					if narrow {
						if strings.Contains(plain, raw) || !strings.Contains(plain, "Terminal too narrow") {
							t.Fatal("narrow raw-key rule changed")
						}
					} else if !strings.Contains(plain, raw) {
						t.Fatal("full raw key hidden")
					}

					// Retrying after installing the helper succeeds.
					failMissing = false
					next, retryCmd := m.Update(keyText("c"))
					m = next.(model)
					if retryCmd == nil {
						t.Fatal("retry copy did not start")
					}
					next, toastCmd := m.Update(retryCmd())
					m = next.(model)
					if toastCmd == nil || m.keyClipboardNotice != "key copied" {
						t.Fatalf("retry copy failed: toast=%v notice=%q", toastCmd != nil, m.keyClipboardNotice)
					}
				})
			}
		}
	}

	// Empty or invalid configured notices are rejected once at setup and fall back to OSC 52.
	for _, invalid := range []string{"", "   ", "line1\nline2", "\x1b[31mred\x1b[0m"} {
		m, _ := copyKeyModelWithNoFallbackNotice(80, 24, invalid)
		if m.clipboardNoFallbackNotice != "" {
			t.Fatalf("invalid configured notice %q survived setup validation: %q", invalid, m.clipboardNoFallbackNotice)
		}
		m.header.ClipboardWriter = func(context.Context, string) error {
			return fmt.Errorf("%w: SENTINEL_WRITER_ERROR_TEXT", ErrClipboardNoFallback)
		}
		next, cmd := m.Update(keyText("c"))
		m = next.(model)
		next, fallbackCmd := m.Update(cmd())
		m = next.(model)
		if fallbackCmd == nil || m.keyClipboardNotice != clipboardFallbackNotice {
			t.Fatalf("invalid configured notice %q did not fall back: cmd=%v notice=%q", invalid, fallbackCmd != nil, m.keyClipboardNotice)
		}
		if strings.Contains(m.View().Content, "SENTINEL_WRITER_ERROR_TEXT") {
			t.Fatal("writer error text reached TUI screen on fallback")
		}
	}
}

func TestClipboardOwnerRedactsLivePayloadInFormatting(t *testing.T) {
	m, _ := copyKeyModel(96, 28)
	m.header.ClipboardWriter = func(_ context.Context, _ string) error { return nil }
	next, cmd := m.Update(keyText("c"))
	m = next.(model)
	if cmd == nil || m.clipboard == nil || m.clipboard.active == nil {
		t.Fatal("expected queued clipboard operation carrying live payload")
	}
	if string(m.clipboard.active.payload) != copySentinel {
		t.Fatal("active clipboard operation did not carry expected live sentinel payload")
	}
	defer m.clipboard.close()

	const wantRedacted = "[redacted clipboard operation]"
	if got := fmt.Sprint(m.clipboard); got != wantRedacted || strings.Contains(got, copySentinel) {
		t.Fatalf("fmt.Sprint(m.clipboard) = %q, want %q", got, wantRedacted)
	}
	if got := fmt.Sprintf("%#v", m.clipboard); got != wantRedacted || strings.Contains(got, copySentinel) {
		t.Fatalf("fmt.Sprintf(%%#v, m.clipboard) = %q, want %q", got, wantRedacted)
	}
}
