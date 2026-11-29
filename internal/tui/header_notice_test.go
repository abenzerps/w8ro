package tui

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
)

type headerUpdateNoticeStub struct {
	version   string
	available bool
	block     bool
	calls     int
}

func (reader *headerUpdateNoticeStub) ReadUpdateNotice(
	ctx context.Context,
) (string, bool) {
	reader.calls++
	if reader.block {
		<-ctx.Done()
		return "", false
	}
	return reader.version, reader.available
}

func headerNoticeModel(width, height int, noticeVersion string) model {
	current := modelAtSize(width, height)
	current.header.Version = "v1.0.0"
	current.service = serviceFact{
		state:  factReady,
		status: ServiceStatusRunning,
	}
	current.availability = availabilityFact{state: factReady, count: 2}
	if noticeVersion != "" {
		current.notice = updateNoticeFact{
			state:   factReady,
			version: noticeVersion,
		}
	}
	current.recalculateLayout(width, height)
	return current.normalized()
}

func noticeLineIndex(width, height int, current model) int {
	if current.layout.HeaderMode == headerGrid {
		return gridHeaderContentHeight
	}
	return stackedHeaderContentHeight
}

func TestHeaderUpdateNoticeStates(t *testing.T) {
	baseline := headerNoticeModel(120, 36, "")
	without := renderShell(baseline)
	if strings.Contains(stripRenderStyles(without), "Update available:") {
		t.Fatalf("baseline header carries an update notice: %q", without)
	}

	for _, test := range []struct {
		name      string
		version   string
		available bool
	}{
		{name: "up to date"},
		{name: "unknown"},
		{name: "development build", version: "v1.0.1"},
		{name: "read error"},
		{name: "timeout"},
	} {
		t.Run(test.name, func(t *testing.T) {
			message := loadUpdateNotice(&headerUpdateNoticeStub{
				version:   test.version,
				available: test.available,
			}, headerFactTimeout)().(updateNoticeFactMessage)
			current := updateModel(t, baseline, message)
			if rendered := renderShell(current); rendered != without {
				t.Fatalf(
					"header changed without an available notice:\n got %q\nwant %q",
					rendered,
					without,
				)
			}
			if current.layout.HeaderNoticeInline ||
				current.layout.HeaderNoticeLines != 0 {
				t.Fatalf("layout reserved notice space: %#v", current.layout)
			}
		})
	}

	const notice = "Update available: v1.0.1 - run 'w8ro update'"
	for _, styles := range []styleSheet{
		knownStyleSheet(true, false, false),
		knownStyleSheet(true, true, true),
	} {
		if rendered := renderHeaderNotice(styles, notice); rendered != notice {
			t.Fatalf("notice carries styling with color disabled: %q", rendered)
		}
	}
	message := loadUpdateNotice(&headerUpdateNoticeStub{
		version:   "v1.0.1",
		available: true,
	}, headerFactTimeout)().(updateNoticeFactMessage)
	current := updateModel(t, baseline, message)
	rendered := stripRenderStyles(renderShell(current))
	lines := strings.Split(rendered, "\n")
	if !strings.Contains(lines[0], "w8ro.com v1.0.0  "+notice) {
		t.Fatalf("identity row does not carry the notice: %q", lines[0])
	}
	if current.layout.HeaderHeight != baseline.layout.HeaderHeight {
		t.Fatalf(
			"in-row notice changed the header height: %d != %d",
			current.layout.HeaderHeight,
			baseline.layout.HeaderHeight,
		)
	}
}

func TestHeaderUpdateNoticeFactCommandBounded(t *testing.T) {
	blocking := loadUpdateNotice(
		&headerUpdateNoticeStub{block: true},
		time.Millisecond,
	)().(updateNoticeFactMessage)
	if blocking.version != "" {
		t.Fatalf("timed-out notice = %q", blocking.version)
	}

	var typedNil *headerUpdateNoticeStub
	if message := loadUpdateNotice(typedNil, headerFactTimeout)().(updateNoticeFactMessage); message.version != "" {
		t.Fatalf("typed-nil reader produced %q", message.version)
	}
	if message := loadUpdateNotice(nil, headerFactTimeout)().(updateNoticeFactMessage); message.version != "" {
		t.Fatalf("nil reader produced %q", message.version)
	}
	if message := loadUpdateNotice(
		&headerUpdateNoticeStub{version: "v1.0.1", available: true},
		0,
	)().(updateNoticeFactMessage); message.version != "" {
		t.Fatalf("zero timeout produced %q", message.version)
	}

	for _, invalid := range []string{
		"",
		"v1 0",
		"v1.0.0\n",
		"v1.0.0\tdescription",
		"v1.0.0-é",
		strings.Repeat("v", maxUpdateNoticeVersionLength+1),
	} {
		message := loadUpdateNotice(&headerUpdateNoticeStub{
			version:   invalid,
			available: true,
		}, headerFactTimeout)().(updateNoticeFactMessage)
		if message.version != "" {
			t.Fatalf("invalid version %q was accepted", invalid)
		}
	}

	valid := loadUpdateNotice(&headerUpdateNoticeStub{
		version:   "v1.0.0-rc.1",
		available: true,
	}, headerFactTimeout)().(updateNoticeFactMessage)
	if valid.version != "v1.0.0-rc.1" {
		t.Fatalf("valid version = %q", valid.version)
	}
}

func TestHeaderUpdateNoticeNeverTruncates(t *testing.T) {
	for width := 20; width <= 160; width++ {
		for _, version := range []string{"v1.0.1", "v1.0.1-rc.1"} {
			current := headerNoticeModel(width, 30, version)
			rendered := renderShell(current)
			single := "Update available: " + version + " - run 'w8ro update'"
			first := "Update available: " + version
			second := "Run 'w8ro update'"
			for _, line := range strings.Split(rendered, "\n") {
				if lineWidth := lipgloss.Width(line); lineWidth != width {
					t.Fatalf(
						"line width = %d, terminal width = %d: %q",
						lineWidth,
						width,
						line,
					)
				}
				plain := stripRenderStyles(line)
				trimmed := strings.TrimRight(plain, " ")
				spaceless := strings.TrimSpace(plain)
				hasFirst := strings.Contains(trimmed, first)
				hasSingle := strings.Contains(trimmed, single)
				hasCommand := strings.Contains(trimmed, "'w8ro update'")
				if hasCommand && !hasSingle && spaceless != second {
					t.Fatalf(
						"notice split or truncated at width %d: %q",
						width,
						trimmed,
					)
				}
				if hasFirst && !hasSingle &&
					spaceless != first &&
					!strings.HasSuffix(trimmed, first) {
					t.Fatalf(
						"notice first line altered at width %d: %q",
						width,
						trimmed,
					)
				}
			}
		}
	}
}

func TestHeaderUpdateNoticeLayoutMatrix(t *testing.T) {
	tests := []struct {
		name        string
		width       int
		height      int
		version     string
		inline      bool
		noticeLines int
	}{
		{name: "beside identity", width: 120, height: 36, version: "v1.0.1", inline: true},
		{name: "own line", width: 100, height: 30, version: "v1.0.1", noticeLines: 1},
		{name: "eighty", width: 80, height: 24, version: "v1.0.1", noticeLines: 1},
		{name: "seventy two", width: 72, height: 20, version: "v1.0.1", noticeLines: 1},
		{name: "sixty stacked", width: 60, height: 18, version: "v1.0.1", noticeLines: 1},
		{name: "forty eight stacked", width: 48, height: 14, version: "v1.0.1", noticeLines: 1},
		{name: "forty eight split", width: 48, height: 14, version: "v1.0.1-rc.1", noticeLines: 2},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			baseline := headerNoticeModel(test.width, test.height, "")
			current := headerNoticeModel(test.width, test.height, test.version)
			if current.layout.HeaderMode != baseline.layout.HeaderMode {
				t.Fatalf(
					"notice changed the header mode: %v != %v",
					current.layout.HeaderMode,
					baseline.layout.HeaderMode,
				)
			}
			extra := test.noticeLines
			if current.layout.HeaderNoticeInline != test.inline ||
				current.layout.HeaderNoticeLines != extra {
				t.Fatalf("notice geometry = %#v", current.layout)
			}
			if current.layout.HeaderHeight !=
				baseline.layout.HeaderHeight+extra {
				t.Fatalf(
					"header height = %d, want %d",
					current.layout.HeaderHeight,
					baseline.layout.HeaderHeight+extra,
				)
			}
			if current.layout.BodyHeight !=
				baseline.layout.BodyHeight-extra {
				t.Fatalf(
					"body height = %d, want %d",
					current.layout.BodyHeight,
					baseline.layout.BodyHeight-extra,
				)
			}
			assertHeaderWidthSum(t, current.layout)

			lines := strings.Split(renderShell(current), "\n")
			start := noticeLineIndex(test.width, test.height, current)
			seen := 0
			for index, line := range lines {
				plain := strings.TrimSpace(stripRenderStyles(line))
				if !strings.Contains(plain, "Update available:") &&
					plain != "Run 'w8ro update'" {
					continue
				}
				if test.inline {
					if index != 0 {
						t.Fatalf("inline notice on row %d: %q", index, line)
					}
					continue
				}
				if index != start+seen {
					t.Fatalf("notice row %d, want %d", index, start+seen)
				}
				want := "Update available: " + test.version
				if extra == 1 {
					want += " - run 'w8ro update'"
				} else if seen == 1 {
					want = "Run 'w8ro update'"
				}
				if plain != want {
					t.Fatalf("notice row %d = %q, want %q", index, plain, want)
				}
				seen++
			}
			if !test.inline && seen != extra {
				t.Fatalf("notice rows = %d, want %d", seen, extra)
			}
		})
	}
}

func TestHeaderUpdateNoticeBoundaryShiftsWithRightBlock(t *testing.T) {
	const height = 30
	tests := []struct {
		name        string
		accounts    int
		inlineWidth int
	}{
		{name: "two accounts", accounts: 2, inlineWidth: 105},
		{name: "twelve accounts", accounts: 12, inlineWidth: 106},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			for _, width := range []int{test.inlineWidth - 1, test.inlineWidth} {
				current := headerNoticeModel(width, height, "v1.0.1")
				current.availability = availabilityFact{
					state: factReady,
					count: test.accounts,
				}
				current.recalculateLayout(width, height)
				baseline := headerNoticeModel(width, height, "")
				baseline.availability = availabilityFact{
					state: factReady,
					count: test.accounts,
				}
				baseline.recalculateLayout(width, height)
				wantInline := width == test.inlineWidth
				if current.layout.HeaderNoticeInline != wantInline {
					t.Fatalf(
						"width %d inline = %t, want %t",
						width,
						current.layout.HeaderNoticeInline,
						wantInline,
					)
				}
				wantHeight := baseline.layout.HeaderHeight
				if !wantInline {
					wantHeight++
				}
				if current.layout.HeaderHeight != wantHeight {
					t.Fatalf(
						"width %d height = %d, want %d",
						width,
						current.layout.HeaderHeight,
						wantHeight,
					)
				}
			}
		})
	}
}

func TestModelReadsUpdateNoticeOnlyAtStartup(t *testing.T) {
	reader := &headerUpdateNoticeStub{version: "v1.0.1", available: true}
	dependencies := testHeaderDependencies()
	dependencies.UpdateNotice = reader
	current := newModel(dependencies)
	command := current.Init()
	if command == nil {
		t.Fatal("Init did not return a command")
	}
	batch, ok := command().(tea.BatchMsg)
	if !ok {
		t.Fatalf("Init message = %T", command())
	}

	messages := make(chan tea.Msg, len(batch))
	for _, child := range batch {
		go func(child tea.Cmd) {
			messages <- child()
		}(child)
	}
	deadline := time.After(2 * time.Second)
	received := false
	for !received {
		select {
		case message := <-messages:
			notice, ok := message.(updateNoticeFactMessage)
			if !ok {
				continue
			}
			if notice.version != "v1.0.1" {
				t.Fatalf("startup notice = %q", notice.version)
			}
			current = updateModel(t, current, notice)
			received = true
		case <-deadline:
			t.Fatal("startup notice command was not scheduled")
		}
	}
	if reader.calls != 1 {
		t.Fatalf("startup notice reads = %d", reader.calls)
	}

	updated, resizeCommand := current.Update(
		tea.WindowSizeMsg{Width: 120, Height: 36},
	)
	if resizeCommand != nil {
		t.Fatal("resize returned a command")
	}
	current = updated.(model)
	if !current.layout.HeaderNoticeInline {
		t.Fatalf("notice not rendered beside the identity: %#v", current.layout)
	}
	updated, _ = current.Update(keyCode(tea.KeyDown))
	current = updated.(model)
	if reader.calls != 1 {
		t.Fatalf("navigation produced %d notice reads", reader.calls)
	}
}

func trimGoldenLines(rendered string) string {
	lines := strings.Split(rendered, "\n")
	for index := range lines {
		lines[index] = strings.TrimRight(lines[index], " ")
	}
	return strings.Join(lines, "\n")
}

func TestHeaderUpdateNoticeGoldens(t *testing.T) {
	scenes := []struct {
		name    string
		width   int
		height  int
		version string
	}{
		{name: "notice_120x36", width: 120, height: 36, version: "v1.0.1"},
		{name: "notice_100x30", width: 100, height: 30, version: "v1.0.1"},
		{name: "notice_80x24", width: 80, height: 24, version: "v1.0.1"},
		{name: "notice_72x20", width: 72, height: 20, version: "v1.0.1"},
		{name: "notice_60x18", width: 60, height: 18, version: "v1.0.1"},
		{name: "notice_48x14", width: 48, height: 14, version: "v1.0.1"},
		{name: "notice_rc_48x14", width: 48, height: 14, version: "v1.0.1-rc.1"},
		{name: "notice_none_80x24", width: 80, height: 24},
		{name: "notice_too_small_split_40x12", width: 40, height: 12, version: "v1.0.1-rc.1"},
		{name: "notice_too_small_compact_40x6", width: 40, height: 6, version: "v1.0.1"},
		{name: "notice_too_small_command_20x6", width: 20, height: 6, version: "v1.0.1"},
		{name: "notice_too_small_hidden_17x6", width: 17, height: 6, version: "v1.0.1"},
		{name: "notice_too_short_48x5", width: 48, height: 5, version: "v1.0.1-rc.1"},
	}
	update := os.Getenv("W8RO_UPDATE_GOLDEN") == "1"
	for _, scene := range scenes {
		t.Run(scene.name, func(t *testing.T) {
			// The golden stores the ANSI-free, right-trimmed shell so existing
			// faint labels and terminal padding do not obscure the header content
			// under test; exact widths are asserted by the matrix tests.
			rendered := trimGoldenLines(stripRenderStyles(renderShell(
				headerNoticeModel(scene.width, scene.height, scene.version),
			)))
			path := filepath.Join("testdata", "header", scene.name+".golden")
			if update {
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(rendered+"\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				return
			}
			want, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf(
					"read golden %s: %v (run W8RO_UPDATE_GOLDEN=1 go test -run TestHeaderUpdateNoticeGoldens ./internal/tui/)",
					path,
					err,
				)
			}
			if string(want) != rendered+"\n" {
				t.Fatalf(
					"golden mismatch for %s\n got: %q\nwant: %q",
					path,
					rendered+"\n",
					string(want),
				)
			}
		})
	}
}
