package gateway

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/abenzerps/w8ro/internal/app"
)

type discardFlusherWriter struct {
	header http.Header
	bytes  int64
}

func (w *discardFlusherWriter) Header() http.Header {
	if w.header == nil {
		w.header = make(http.Header)
	}
	return w.header
}

func (w *discardFlusherWriter) Write(p []byte) (int, error) {
	w.bytes += int64(len(p))
	return len(p), nil
}

func (*discardFlusherWriter) WriteHeader(int) {}

func (*discardFlusherWriter) Flush() {}

func BenchmarkChatStreamSSEFrame(b *testing.B) {
	const eventsPerStream = 24
	fixedNow := func() time.Time { return time.Unix(1700000000, 0).UTC() }

	cases := []struct {
		name         string
		contentBytes int
	}{
		{name: "SmallEvent", contentBytes: 48},
		{name: "LargeEvent512KiB", contentBytes: 512 << 10},
	}

	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			event, err := app.NewExecutionContentEvent(strings.Repeat("x", tc.contentBytes))
			if err != nil {
				b.Fatal(err)
			}
			finish, err := app.NewExecutionFinishEvent(app.ExecutionFinishStop)
			if err != nil {
				b.Fatal(err)
			}
			writer := &discardFlusherWriter{}
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				stream := &chatStream{
					now:     fixedNow,
					writer:  writer,
					flusher: writer,
					model:   "chat-host-model",
				}
				for range eventsPerStream {
					if err := stream.writeEvent(event); err != nil {
						b.Fatal(err)
					}
				}
				if err := stream.writeEvent(finish); err != nil {
					b.Fatal(err)
				}
				if err := stream.writeDone(); err != nil {
					b.Fatal(err)
				}
				stream.clearScratch()
			}
		})
	}
}
