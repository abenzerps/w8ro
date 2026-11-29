package tui

import (
	"strings"
	"testing"

	"charm.land/lipgloss/v2"
)

func TestAlignedTextRowsUseDisplayWidthAndNeutralizeFormatCharacters(t *testing.T) {
	rows := [][]string{
		{"短", "short", "ready"},
		{"long\u202elabel", "a much longer value", "ready"},
	}
	for _, width := range []int{80, 32, 16} {
		lines := alignedTextRows(rows, width, []int{1, 1, 1}, nil)
		for _, line := range lines {
			if strings.ContainsRune(line, '\u202e') {
				t.Fatalf("format character survived layout at width %d: %q", width, line)
			}
			if got := lipgloss.Width(line); got > width {
				t.Fatalf("line width = %d, want <= %d: %q", got, width, line)
			}
		}
	}
	assertAlignedColumnStarts(t, alignedTextRows(rows, 80, nil, nil))
}

func assertAlignedColumnStarts(t *testing.T, lines []string) {
	t.Helper()
	if len(lines) < 2 {
		t.Fatalf("need at least two aligned lines: %#v", lines)
	}
	want := visibleColumnStarts(t, lines[0])
	for _, line := range lines[1:] {
		if got := visibleColumnStarts(t, line); !equalInts(got, want) {
			t.Fatalf("column starts = %v, want %v: %#v", got, want, lines)
		}
	}
}

func visibleColumnStarts(t *testing.T, line string) []int {
	t.Helper()
	parts := strings.Split(line, listColumnSeparator)
	if len(parts) < 2 {
		t.Fatalf("line has no aligned columns: %q", line)
	}
	starts := make([]int, len(parts))
	position := 0
	for index, part := range parts {
		starts[index] = position
		position += lipgloss.Width(part)
		if index < len(parts)-1 {
			position += lipgloss.Width(listColumnSeparator)
		}
	}
	return starts
}

func equalInts(left, right []int) bool {
	if len(left) != len(right) {
		return false
	}
	for index := range left {
		if left[index] != right[index] {
			return false
		}
	}
	return true
}
