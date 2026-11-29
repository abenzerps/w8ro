//go:build linux

package lifecycle

import (
	"bytes"
	"context"
	"encoding/json"
	"time"

	"github.com/abenzerps/w8ro/internal/localfs"
	w8runtime "github.com/abenzerps/w8ro/internal/runtime"
)

const enableLingerWarning = "Could not enable the service at boot. Run 'loginctl enable-linger \"$USER\"'."
const disableLingerWarning = "Could not disable the service at boot. Run 'loginctl disable-linger \"$USER\"'."

// BootLinger has explicit I/O seams so lifecycle tests cannot reach loginctl.
type BootLinger struct {
	Read func(context.Context) (w8runtime.LingerSnapshot, error)
	Set  func(context.Context, bool) error
}

func NewBootLinger(home string) BootLinger {
	adapter := w8runtime.NewLinger(home)
	return BootLinger{Read: adapter.Snapshot, Set: adapter.Set}
}

type lingerRecord struct {
	Schema int `json:"schema"`
	w8runtime.LingerSnapshot
}

func encodeLinger(snapshot w8runtime.LingerSnapshot) []byte {
	raw, _ := json.Marshal(lingerRecord{1, snapshot})
	return append(raw, '\n')
}

func ownsLinger(raw []byte, snapshot w8runtime.LingerSnapshot) bool {
	return snapshot.Enabled && bytes.Equal(raw, encodeLinger(snapshot))
}

func bootEvent(emit func(Event), kind, text string) {
	if emit != nil {
		emit(Event{Kind: kind, Text: text})
	}
}

func (boot BootLinger) Enable(ctx context.Context, lease *localfs.LifecycleLease, emit func(Event)) {
	before, err := boot.snapshot(ctx)
	if err == nil && before.Enabled {
		return
	}
	if err != nil {
		bootEvent(emit, "warning", enableLingerWarning)
		return
	}
	// Admission and removal of any stale claim precede the system mutation.
	if err := prepareLingerRecord(ctx, lease); err != nil {
		bootEvent(emit, "warning", enableLingerWarning)
		return
	}
	setErr := boot.set(ctx, true)
	after, err := boot.snapshot(ctx)
	if err != nil || !after.Enabled || after.UID != before.UID || after.User != before.User {
		bootEvent(emit, "warning", enableLingerWarning)
		return
	}
	bootEvent(emit, "done", "Enabled background service at boot (loginctl enable-linger)")
	// A failed command may coincide with an external enable. Never claim it.
	if setErr == nil {
		bounded, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		_ = lease.WriteLinger(bounded, encodeLinger(after))
	}
}

func (boot BootLinger) Disable(ctx context.Context, lease *localfs.LifecycleLease, emit func(Event)) {
	bounded, cancel := context.WithTimeout(ctx, 2*time.Second)
	raw, err := lease.ReadLinger(bounded)
	cancel()
	if err != nil || len(raw) == 0 {
		return
	}
	before, err := boot.snapshot(ctx)
	if err != nil || !ownsLinger(raw, before) {
		return
	}
	_ = boot.set(ctx, false)
	after, readErr := boot.snapshot(ctx)
	if readErr != nil || after.Enabled {
		bootEvent(emit, "warning", disableLingerWarning)
		return
	}
	bootEvent(emit, "done", "Disabled background service at boot (loginctl disable-linger)")
}

func (boot BootLinger) snapshot(ctx context.Context) (w8runtime.LingerSnapshot, error) {
	bounded, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	return boot.Read(bounded)
}

func (boot BootLinger) set(ctx context.Context, enabled bool) error {
	bounded, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return boot.Set(bounded, enabled)
}

func prepareLingerRecord(ctx context.Context, lease *localfs.LifecycleLease) error {
	bounded, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if _, err := lease.ReadLinger(bounded); err != nil {
		return err
	}
	return lease.ClearLinger(bounded)
}
