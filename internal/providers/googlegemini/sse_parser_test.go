package googlegemini

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestSSEExecutionParserOrderingAndBounds(t *testing.T) {
	input := "data: one\n" +
		"data: two\n\n" +
		": heartbeat\n" +
		"data: three\n\n"
	var events []string
	if err := parseSSEExecution(context.Background(), strings.NewReader(input), func(value []byte) error {
		events = append(events, string(bytes.Clone(value)))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(events) != 2 || events[0] != "one\ntwo" || events[1] != "three" {
		t.Fatalf("SSE event ordering mismatch: %q", events)
	}

	oversize := "data: " + strings.Repeat("x", maxSSEExecutionEventBytes+1) + "\n\n"
	if err := parseSSEExecution(context.Background(), strings.NewReader(oversize), func([]byte) error { return nil }); !errors.Is(err, errSSEExecutionOversize) {
		t.Fatalf("oversize SSE line error = %v", err)
	}
	multiLineOversize := "data: " + strings.Repeat("x", maxSSEExecutionEventBytes/2) + "\n" +
		"data: " + strings.Repeat("y", maxSSEExecutionEventBytes/2+1) + "\n\n"
	if err := parseSSEExecution(context.Background(), strings.NewReader(multiLineOversize), func([]byte) error { return nil }); !errors.Is(err, errSSEExecutionOversize) {
		t.Fatalf("oversize SSE event error = %v", err)
	}
}

func TestSSEExecutionParserRejectsMalformedAndHonorsCancellation(t *testing.T) {
	for _, input := range []string{"", "event: message\n\n", "data:\n\n", "unknown\n\n"} {
		if err := parseSSEExecution(context.Background(), strings.NewReader(input), func([]byte) error { return nil }); err == nil {
			t.Fatalf("malformed SSE accepted: %q", input)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := parseSSEExecution(ctx, strings.NewReader("data: {}\n\n"), func([]byte) error { return nil }); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled SSE parse = %v", err)
	}
}

type failingSSEReader struct {
	err error
}

func (reader failingSSEReader) Read([]byte) (int, error) {
	return 0, reader.err
}

func TestSSEExecutionParserDistinguishesOversizeReadErrorAndContextState(t *testing.T) {
	rawErr := errors.New("SENTINEL_RAW_UPSTREAM_READ_FAILURE")
	err := parseSSEExecution(context.Background(), failingSSEReader{err: rawErr}, func([]byte) error { return nil })
	if !errors.Is(err, errSSEExecutionRead) {
		t.Fatalf("reader error = %v, want errSSEExecutionRead", err)
	}
	if errors.Is(err, errSSEExecutionOversize) {
		t.Fatal("reader error was misclassified as oversize")
	}
	if strings.Contains(err.Error(), "SENTINEL_RAW_UPSTREAM_READ_FAILURE") {
		t.Fatalf("reader error leaked raw cause: %v", err)
	}

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	err = parseSSEExecution(canceledCtx, failingSSEReader{err: rawErr}, func([]byte) error { return nil })
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled reader error = %v, want context.Canceled", err)
	}

	deadlineCtx, cancelDeadline := context.WithDeadline(context.Background(), time.Unix(0, 0))
	defer cancelDeadline()
	err = parseSSEExecution(deadlineCtx, failingSSEReader{err: rawErr}, func([]byte) error { return nil })
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("deadline reader error = %v, want context.DeadlineExceeded", err)
	}
}

type cancelDuringReadSSEReader struct {
	reader *strings.Reader
	cancel context.CancelFunc
	done   bool
}

func (r *cancelDuringReadSSEReader) Read(p []byte) (int, error) {
	if !r.done && r.cancel != nil {
		r.done = true
		r.cancel()
	}
	return r.reader.Read(p)
}

func TestSSEExecutionParserContextErrorPrecedesScannerTooLong(t *testing.T) {
	oversizeLine := "data: " + strings.Repeat("x", maxSSEExecutionEventBytes) + "\n\n"

	// Baseline confirms the exact input triggers bufio.ErrTooLong -> errSSEExecutionOversize.
	if err := parseSSEExecution(context.Background(), strings.NewReader(oversizeLine), func([]byte) error { return nil }); !errors.Is(err, errSSEExecutionOversize) {
		t.Fatalf("active context oversize error = %v, want errSSEExecutionOversize", err)
	}

	canceledCtx, cancel := context.WithCancel(context.Background())
	err := parseSSEExecution(
		canceledCtx,
		&cancelDuringReadSSEReader{reader: strings.NewReader(oversizeLine), cancel: cancel},
		func([]byte) error { return nil },
	)
	if !errors.Is(err, context.Canceled) || errors.Is(err, errSSEExecutionOversize) {
		t.Fatalf("canceled + ErrTooLong = %v, want context.Canceled", err)
	}

	deadlineCtx, cancelDeadline := context.WithDeadline(context.Background(), time.Unix(0, 0))
	defer cancelDeadline()
	err = parseSSEExecution(deadlineCtx, strings.NewReader(oversizeLine), func([]byte) error { return nil })
	if !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, errSSEExecutionOversize) {
		t.Fatalf("deadline + ErrTooLong = %v, want context.DeadlineExceeded", err)
	}
}
