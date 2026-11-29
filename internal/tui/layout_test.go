package tui

import (
	"testing"
)

func TestCalculateLayoutMatrix(t *testing.T) {
	headerInput := loadingHeaderLayoutInput()
	tests := []struct {
		name         string
		width        int
		height       int
		mode         layoutMode
		headerMode   headerLayoutMode
		headerHeight int
		railWidth    int
	}{
		{name: "large wide", width: 120, height: 36, mode: layoutWide, headerMode: headerGrid, headerHeight: 3, railWidth: 28},
		{name: "compact wide", width: 96, height: 28, mode: layoutWide, headerMode: headerGrid, headerHeight: 3, railWidth: 28},
		{name: "large narrow", width: 72, height: 20, mode: layoutNarrow, headerMode: headerGrid, headerHeight: 3, railWidth: 72},
		{name: "minimum narrow", width: 54, height: 14, mode: layoutNarrow, headerMode: headerStacked, headerHeight: 4, railWidth: 54},
		{name: "too small", width: 40, height: 12, mode: layoutTooSmall, headerMode: headerStacked, headerHeight: 4},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			first := calculateLayout(test.width, test.height, headerInput)
			second := calculateLayout(test.width, test.height, headerInput)
			if first != second {
				t.Fatalf("layout is not deterministic: %#v != %#v", first, second)
			}
			if first.Mode != test.mode ||
				first.HeaderMode != test.headerMode ||
				first.HeaderHeight != test.headerHeight ||
				first.FooterHeight != footerHeight ||
				first.BodyHeight != test.height-test.headerHeight-footerHeight ||
				first.RailWidth != test.railWidth {
				t.Fatalf("layout = %#v", first)
			}
			assertHeaderWidthSum(t, first)
			assertPaneWidthSums(t, first)
		})
	}
}

func TestCalculateFullWidthBodyLayoutMatrix(t *testing.T) {
	headerInput := loadingHeaderLayoutInput()
	tests := []struct {
		width  int
		height int
		mode   layoutMode
	}{
		{width: 120, height: 36, mode: layoutWide},
		{width: 96, height: 28, mode: layoutWide},
		{width: 72, height: 20, mode: layoutNarrow},
		{width: 54, height: 14, mode: layoutNarrow},
		{width: 40, height: 12, mode: layoutTooSmall},
	}

	for _, test := range tests {
		t.Run(renderSizeName(test.width, test.height), func(t *testing.T) {
			geometry := calculateBodyLayout(
				test.width,
				test.height,
				headerInput,
				true,
			)
			if geometry.Mode != test.mode {
				t.Fatalf("mode = %v, want %v", geometry.Mode, test.mode)
			}
			assertHeaderWidthSum(t, geometry)
			if test.mode == layoutTooSmall {
				assertPaneWidthSums(t, geometry)
				return
			}
			assertFullWidthBodyGeometry(t, geometry)
		})
	}
}

func TestCalculateLayoutChoosesContentDrivenHeaderAndReturnsBodyGain(t *testing.T) {
	const width, height = 96, 28
	fitting := headerLayoutInput{
		LeftWidth: 28,
		Rows: [gridHeaderContentHeight]headerGridRowInput{
			{RightWidth: 24, LabelWidth: 7},
			{RightWidth: 40, LabelWidth: 7},
		},
		LabelWidth: 7,
	}
	notFitting := fitting
	notFitting.Rows[1].RightWidth = 80

	grid := calculateLayout(width, height, fitting)
	stacked := calculateLayout(width, height, notFitting)
	if grid.HeaderMode != headerGrid || stacked.HeaderMode != headerStacked {
		t.Fatalf("header modes = %v/%v", grid.HeaderMode, stacked.HeaderMode)
	}
	if grid.HeaderHeight+2 != stacked.HeaderHeight ||
		grid.BodyHeight != stacked.BodyHeight+2 {
		t.Fatalf("grid/stacked vertical allocation = %#v / %#v", grid, stacked)
	}
	headerContentWidth := width - grid.HeaderLeftPad - grid.HeaderRightPad
	for index, input := range fitting.Rows {
		row := grid.HeaderGridRows[index]
		if row.RightWidth != input.RightWidth ||
			row.LeftWidth != headerContentWidth-
				grid.HeaderColumnGap-row.RightWidth ||
			row.LabelWidth != input.LabelWidth {
			t.Fatalf(
				"grid row %d does not right-anchor its measured fact: %#v",
				index,
				grid,
			)
		}
	}
	assertHeaderWidthSum(t, grid)
	assertHeaderWidthSum(t, stacked)
}

func TestCalculateLayoutClampsInvalidDimensions(t *testing.T) {
	got := calculateLayout(-1, -1, headerLayoutInput{})
	if got.Width != 0 || got.Height != 0 ||
		got.HeaderHeight != 0 || got.BodyHeight != 0 || got.FooterHeight != 0 ||
		got.Mode != layoutTooSmall {
		t.Fatalf("negative layout = %#v", got)
	}
	assertHeaderWidthSum(t, got)
}

func loadingHeaderLayoutInput() headerLayoutInput {
	return presentHeader(
		testHeaderDependencies(),
		serviceFact{state: factLoading},
		availabilityFact{state: factLoading},
		updateNoticeFact{state: factLoading},
	).layoutInput()
}

func assertHeaderWidthSum(t *testing.T, geometry layoutGeometry) {
	t.Helper()
	if geometry.HeaderMode == headerGrid {
		for index, row := range geometry.HeaderGridRows {
			if geometry.HeaderLeftPad+row.LeftWidth+
				geometry.HeaderColumnGap+row.RightWidth+
				geometry.HeaderRightPad != geometry.Width {
				t.Fatalf(
					"grid header row %d width sum does not equal terminal: %#v",
					index,
					geometry,
				)
			}
		}
		return
	}
	if geometry.HeaderLeftPad+geometry.HeaderLabelWidth+
		geometry.HeaderGapWidth+geometry.HeaderValueWidth+
		geometry.HeaderRightPad != geometry.Width {
		t.Fatalf("stacked header width sum does not equal terminal: %#v", geometry)
	}
}

func assertPaneWidthSums(t *testing.T, geometry layoutGeometry) {
	t.Helper()
	switch geometry.Mode {
	case layoutWide:
		if geometry.RailWidth+geometry.SeparatorWidth+
			geometry.ContextWidth != geometry.Width {
			t.Fatalf("wide pane width sum does not equal terminal: %#v", geometry)
		}
		if geometry.PaneLeftPadding+geometry.RailContentWidth+
			geometry.PaneRightPadding != geometry.RailWidth {
			t.Fatalf("rail padding/content sum is invalid: %#v", geometry)
		}
		if geometry.PaneLeftPadding+geometry.ContextContentWidth+
			geometry.PaneRightPadding != geometry.ContextWidth {
			t.Fatalf("context padding/content sum is invalid: %#v", geometry)
		}
	case layoutNarrow:
		if geometry.PaneLeftPadding+geometry.RailContentWidth+
			geometry.PaneRightPadding != geometry.RailWidth ||
			geometry.RailWidth != geometry.Width ||
			geometry.SeparatorWidth != 0 ||
			geometry.ContextWidth != 0 {
			t.Fatalf("narrow pane geometry is invalid: %#v", geometry)
		}
	case layoutTooSmall:
		if geometry.RailWidth != 0 ||
			geometry.SeparatorWidth != 0 ||
			geometry.ContextWidth != 0 {
			t.Fatalf("too-small view owns pane geometry: %#v", geometry)
		}
	}
}

func assertFullWidthBodyGeometry(t *testing.T, geometry layoutGeometry) {
	t.Helper()
	if geometry.RailWidth != 0 || geometry.RailContentWidth != 0 ||
		geometry.SeparatorWidth != 0 || geometry.ContextWidth != geometry.Width {
		t.Fatalf("full-width body retained split geometry: %#v", geometry)
	}
	if geometry.PaneLeftPadding+geometry.ContextContentWidth+
		geometry.PaneRightPadding != geometry.Width {
		t.Fatalf("full-width content/padding sum is invalid: %#v", geometry)
	}
}

func calculateLayout(
	width, height int,
	headerInput headerLayoutInput,
) layoutGeometry {
	return calculateBodyLayout(width, height, headerInput, false)
}
