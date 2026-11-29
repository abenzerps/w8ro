package tui

import (
	"strings"

	"charm.land/lipgloss/v2"
)

// renderBodyLines preserves the live frame's clipping and wraps only after the
// renderer has stopped. Styling is applied to byte ranges after cell measurement.
func (view *InlineView) renderBodyLines(indent, continuation int, segments []inlineSegment, limit int) []string {
	if !view.closed {
		return []string{view.renderLine(indent, segments, limit)}
	}
	var text strings.Builder
	for _, segment := range segments {
		text.WriteString(segment.text)
	}
	ranges := inlineWrapRanges(text.String(), limit, indent, continuation)
	lines := make([]string, 0, len(ranges))
	for index, span := range ranges {
		padding := continuation
		if index == 0 {
			padding = indent
		}
		var line strings.Builder
		line.WriteString(strings.Repeat(" ", padding))
		offset := 0
		for _, segment := range segments {
			start, end := max(span.start-offset, 0), min(span.end-offset, len(segment.text))
			if start < end {
				line.WriteString(view.styles.segment(segment.style, segment.text[start:end]))
			}
			offset += len(segment.text)
		}
		lines = append(lines, line.String())
	}
	return lines
}

type inlineWrapRange struct{ start, end int }

func inlineWrapRanges(text string, limit, indent, continuation int) []inlineWrapRange {
	if limit <= 0 || text == "" {
		return []inlineWrapRange{{0, len(text)}}
	}
	var lines []inlineWrapRange
	for start := 0; start < len(text); {
		budget := limit - continuation
		if len(lines) == 0 {
			budget = limit - indent
		}
		remaining := text[start:]
		// Lipgloss's hard maximum truncates at grapheme boundaries without an
		// ellipsis. Increasing an empty budget admits only the first grapheme
		// when that one unit cannot fit beside the continuation indentation.
		width := max(budget, 1)
		prefix := lipgloss.NewStyle().MaxWidth(width).Render(remaining)
		for prefix == "" {
			width++
			prefix = lipgloss.NewStyle().MaxWidth(width).Render(remaining)
		}
		if open := strings.LastIndexByte(prefix, '('); open >= 0 {
			if codeEnd := inlineCodeEnd(remaining, open); codeEnd > len(prefix) {
				if open == 0 {
					prefix = remaining[:codeEnd]
				} else {
					prefix = remaining[:open]
				}
			}
		}
		end := len(prefix)
		next := end
		if end < len(remaining) {
			if remaining[end] == ' ' {
				next++
			} else if space := strings.LastIndexByte(prefix, ' '); space > 0 {
				end, next = space, space+1
			}
		}
		lines = append(lines, inlineWrapRange{start, start + end})
		start += next
	}
	return lines
}

// inlineCodeEnd recognizes a standalone (code), including when a duration follows.
func inlineCodeEnd(text string, start int) int {
	if text[start] != '(' || (start > 0 && text[start-1] != ' ') {
		return start
	}
	for end := start + 1; end < len(text); end++ {
		character := text[end]
		if character == ')' && end > start+1 && (end+1 == len(text) || text[end+1] == ' ') {
			return end + 1
		}
		if (character < 'a' || character > 'z') && (character < '0' || character > '9') && character != '_' {
			break
		}
	}
	return start
}
