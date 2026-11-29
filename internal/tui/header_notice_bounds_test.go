package tui

import (
	"strings"
	"testing"
)

func TestHeaderNoticeChoosesCompleteVariantWithinBothDimensions(t *testing.T) {
	for _, test := range []struct {
		width, height int
		variant       headerNoticeVariant
		text          string
	}{
		{120, 36, headerNoticeFull, "Update available: v1.0.1-rc.1 - run 'w8ro update'"},
		{48, 14, headerNoticeSplit, "Update available: v1.0.1-rc.1\nRun 'w8ro update'"},
		{48, 6, headerNoticeCompact, "Update v1.0.1-rc.1: run 'w8ro update'"},
		{20, 6, headerNoticeCommand, "Run 'w8ro update'"},
		{17, 6, headerNoticeNone, ""},
		{48, 5, headerNoticeNone, ""},
		{48, 0, headerNoticeNone, ""},
	} {
		current := headerNoticeModel(test.width, test.height, "v1.0.1-rc.1")
		if current.layout.HeaderNoticeVariant != test.variant {
			t.Fatalf("%dx%d variant=%d, want %d", test.width, test.height, current.layout.HeaderNoticeVariant, test.variant)
		}
		actual := visibleNoticeLines(current)
		if strings.Join(actual, "\n") != test.text {
			t.Fatalf("%dx%d notice=%q, want %q", test.width, test.height, actual, test.text)
		}
	}
	for width := 0; width <= 125; width++ {
		for height := 0; height <= 18; height++ {
			current := headerNoticeModel(width, height, "v1.0.1-rc.1")
			assertRenderBounds(t, current.View().Content, width, height)
			lines := visibleNoticeLines(current)
			wantLines := current.layout.HeaderNoticeLines
			if current.layout.HeaderNoticeInline {
				wantLines = 1
			}
			if len(lines) != wantLines {
				t.Fatalf("%dx%d notice has %d/%d rows: %q", width, height, len(lines), wantLines, lines)
			}
			for _, line := range lines {
				switch line {
				case "Update available: v1.0.1-rc.1 - run 'w8ro update'",
					"Update available: v1.0.1-rc.1", "Update v1.0.1-rc.1: run 'w8ro update'", "Run 'w8ro update'":
				default:
					t.Fatalf("%dx%d partial notice: %q", width, height, line)
				}
			}
		}
	}
}

func visibleNoticeLines(current model) []string {
	var notices []string
	for _, line := range strings.Split(stripRenderStyles(current.View().Content), "\n") {
		if index := strings.Index(line, "Update "); index >= 0 {
			text := line[index:]
			if end := strings.Index(text, "  "); end >= 0 {
				text = text[:end]
			}
			notices = append(notices, strings.TrimSpace(text))
		} else if strings.Contains(line, "Run '") {
			notices = append(notices, strings.TrimSpace(line))
		}
	}
	return notices
}
