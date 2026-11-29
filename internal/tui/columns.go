package tui

import (
	"strings"
	"unicode"

	"charm.land/lipgloss/v2"
)

const listColumnSeparator = " · "

// alignedTextRows measures one screen's rows together so each logical column
// starts at the same display cell. Callers choose minimum widths and the order
// in which columns give up space; the final truncation is a defensive bound.
func alignedTextRows(
	rows [][]string,
	width int,
	minimumWidths []int,
	shrinkOrder []int,
) []string {
	lines := make([]string, len(rows))
	if len(rows) == 0 || width <= 0 {
		return lines
	}
	columnCount := len(rows[0])
	if columnCount == 0 {
		return lines
	}

	safeRows := make([][]string, len(rows))
	columnWidths := make([]int, columnCount)
	for rowIndex, row := range rows {
		if len(row) != columnCount {
			for index, fallback := range rows {
				lines[index] = truncateModelText(
					layoutSafeText(strings.Join(fallback, listColumnSeparator)),
					width,
				)
			}
			return lines
		}
		safeRows[rowIndex] = make([]string, columnCount)
		for columnIndex, value := range row {
			value = layoutSafeText(value)
			safeRows[rowIndex][columnIndex] = value
			columnWidths[columnIndex] = max(
				columnWidths[columnIndex],
				lipgloss.Width(value),
			)
		}
	}

	minimums := make([]int, columnCount)
	for index, natural := range columnWidths {
		minimum := 1
		if index < len(minimumWidths) {
			minimum = max(minimumWidths[index], 0)
		}
		minimums[index] = min(minimum, natural)
	}

	separatorWidth := lipgloss.Width(listColumnSeparator)
	totalWidth := separatorWidth * (columnCount - 1)
	for _, columnWidth := range columnWidths {
		totalWidth += columnWidth
	}

	order := normalizedShrinkOrder(columnCount, shrinkOrder)
	for totalWidth > width {
		changed := false
		for _, index := range order {
			if totalWidth <= width {
				break
			}
			if columnWidths[index] <= minimums[index] {
				continue
			}
			columnWidths[index]--
			totalWidth--
			changed = true
		}
		if !changed {
			break
		}
	}

	if totalWidth > width {
		for index, row := range safeRows {
			lines[index] = truncateModelText(
				strings.Join(row, listColumnSeparator),
				width,
			)
		}
		return lines
	}

	for rowIndex, row := range safeRows {
		columns := make([]string, columnCount)
		for columnIndex, value := range row {
			value = truncateModelText(value, columnWidths[columnIndex])
			if columnIndex < columnCount-1 {
				value += strings.Repeat(
					" ",
					max(columnWidths[columnIndex]-lipgloss.Width(value), 0),
				)
			}
			columns[columnIndex] = value
		}
		lines[rowIndex] = truncateModelText(
			joinAlignedColumns(columns, row),
			width,
		)
	}
	return lines
}

func joinAlignedColumns(columns, raw []string) string {
	var line strings.Builder
	separatorPadding := strings.Repeat(" ", lipgloss.Width(listColumnSeparator))
	for index, column := range columns {
		line.WriteString(column)
		if index >= len(columns)-1 {
			continue
		}
		if (raw[index] == "" && index == 0) || raw[index+1] == "" {
			line.WriteString(separatorPadding)
		} else {
			line.WriteString(listColumnSeparator)
		}
	}
	return line.String()
}

func normalizedShrinkOrder(columnCount int, requested []int) []int {
	order := make([]int, 0, columnCount)
	seen := make([]bool, columnCount)
	for _, index := range requested {
		if index < 0 || index >= columnCount || seen[index] {
			continue
		}
		seen[index] = true
		order = append(order, index)
	}
	for index := range columnCount {
		if !seen[index] {
			order = append(order, index)
		}
	}
	return order
}

func layoutSafeText(value string) string {
	return strings.Map(func(character rune) rune {
		if unicode.Is(unicode.Cf, character) {
			return '\ufffd'
		}
		return character
	}, value)
}
