package tui

import (
	"reflect"
	"testing"
)

func TestCalculateViewportClampsOffsetsAndDirections(t *testing.T) {
	content := []string{"zero", "one", "two", "three", "four"}
	tests := []struct {
		name      string
		height    int
		offset    int
		wantLines []string
		want      viewportWindow
	}{
		{
			name:      "negative offset",
			height:    2,
			offset:    -3,
			wantLines: []string{"zero", "one"},
			want: viewportWindow{
				Height: 2, MaxOffset: 3, Scrollable: true, HasBelow: true,
			},
		},
		{
			name:      "middle",
			height:    2,
			offset:    2,
			wantLines: []string{"two", "three"},
			want: viewportWindow{
				Height: 2, Offset: 2, MaxOffset: 3,
				Scrollable: true, HasAbove: true, HasBelow: true,
			},
		},
		{
			name:      "past end",
			height:    2,
			offset:    99,
			wantLines: []string{"three", "four"},
			want: viewportWindow{
				Height: 2, Offset: 3, MaxOffset: 3,
				Scrollable: true, HasAbove: true,
			},
		},
		{
			name:      "content fits",
			height:    5,
			offset:    4,
			wantLines: content,
			want:      viewportWindow{Height: 5},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := calculateViewport(content, test.height, test.offset)
			if !reflect.DeepEqual(got.Lines, test.wantLines) {
				t.Fatalf("lines = %#v, want %#v", got.Lines, test.wantLines)
			}
			got.Lines = nil
			if !reflect.DeepEqual(got, test.want) {
				t.Fatalf("viewport = %#v, want %#v", got, test.want)
			}
		})
	}
}

func TestCalculateViewportResetsWhenContentShrinks(t *testing.T) {
	long := calculateViewport([]string{"0", "1", "2", "3"}, 2, 2)
	if long.Offset != 2 {
		t.Fatalf("long offset = %d", long.Offset)
	}
	short := calculateViewport([]string{"0"}, 2, long.Offset)
	if short.Offset != 0 || short.Scrollable || short.HasAbove || short.HasBelow {
		t.Fatalf("short viewport retained stale state: %#v", short)
	}
}

func TestCalculateViewportOwnsZeroHeightWithoutIndicators(t *testing.T) {
	got := calculateViewport([]string{"hidden"}, 0, 9)
	if len(got.Lines) != 0 || got.Height != 0 || got.Offset != 0 || got.MaxOffset != 0 ||
		got.Scrollable || got.HasAbove || got.HasBelow {
		t.Fatalf("zero-height viewport = %#v", got)
	}
}
