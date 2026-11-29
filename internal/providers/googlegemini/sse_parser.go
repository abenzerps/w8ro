package googlegemini

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
)

const maxSSEExecutionEventBytes = 1 << 20

var (
	errSSEExecutionMalformed = errors.New("google_execution_sse_malformed")
	errSSEExecutionOversize  = errors.New("google_execution_sse_oversize")
	errSSEExecutionRead      = errors.New("google_execution_sse_read")
)

// parseSSEExecution keeps at most one bounded provider event in memory. The
// callback must consume the borrowed event bytes synchronously.
func parseSSEExecution(
	ctx context.Context,
	reader io.Reader,
	consume func([]byte) error,
) error {
	if ctx == nil || reader == nil || consume == nil {
		return errSSEExecutionMalformed
	}
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 4096), maxSSEExecutionEventBytes+1)
	event := make([]byte, 0, 4096)
	defer func() { clear(event[:cap(event)]) }()
	hasData := false
	sawEvent := false

	dispatch := func() error {
		if !hasData {
			return nil
		}
		if len(event) == 0 {
			return errSSEExecutionMalformed
		}
		sawEvent = true
		if err := consume(event); err != nil {
			return err
		}
		clear(event)
		event = event[:0]
		hasData = false
		return nil
	}

	for scanner.Scan() {
		if err := ctx.Err(); err != nil {
			return err
		}
		line := scanner.Bytes()
		if len(line) > maxSSEExecutionEventBytes {
			return errSSEExecutionOversize
		}
		if len(line) == 0 {
			if err := dispatch(); err != nil {
				return err
			}
			continue
		}
		if line[0] == ':' {
			continue
		}
		if !bytes.HasPrefix(line, []byte("data:")) {
			return errSSEExecutionMalformed
		}
		data := line[len("data:"):]
		if len(data) > 0 && data[0] == ' ' {
			data = data[1:]
		}
		additional := len(data)
		if hasData {
			additional++
		}
		if additional > maxSSEExecutionEventBytes-len(event) {
			return errSSEExecutionOversize
		}
		if hasData {
			event = append(event, '\n')
		}
		event = append(event, data...)
		hasData = true
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := scanner.Err(); err != nil {
		if errors.Is(err, bufio.ErrTooLong) {
			return errSSEExecutionOversize
		}
		return errSSEExecutionRead
	}
	if err := dispatch(); err != nil {
		return err
	}
	if !sawEvent {
		return errSSEExecutionMalformed
	}
	return nil
}
