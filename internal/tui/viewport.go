package tui

type viewportWindow struct {
	Lines      []string
	Height     int
	Offset     int
	MaxOffset  int
	Scrollable bool
	HasAbove   bool
	HasBelow   bool
}

func calculateViewport(content []string, height, offset int) viewportWindow {
	height = max(height, 0)
	if height == 0 {
		return viewportWindow{}
	}
	if len(content) <= height {
		return viewportWindow{
			Lines:  append([]string(nil), content...),
			Height: height,
		}
	}

	maxOffset := len(content) - height
	offset = clamp(offset, 0, maxOffset)
	return viewportWindow{
		Lines:      append([]string(nil), content[offset:offset+height]...),
		Height:     height,
		Offset:     offset,
		MaxOffset:  maxOffset,
		Scrollable: true,
		HasAbove:   offset > 0,
		HasBelow:   offset < maxOffset,
	}
}
