package update

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"
	"time"

	"github.com/abenzerps/w8ro/internal/config"
	"github.com/abenzerps/w8ro/internal/localfs"
	"github.com/abenzerps/w8ro/internal/productchannel"
	"github.com/abenzerps/w8ro/internal/version"
)

const (
	// NotificationInterval bounds authenticated channel reads to one per day.
	NotificationInterval = 24 * time.Hour
	checkStampLimit      = 256
)

var errBackgroundCheckSkipped = errors.New("background_update_check_skipped")

// NoticeStatus is the offline availability result shown to the user.
type NoticeStatus uint8

const (
	// NoticeUnknown means no trustworthy conclusion can be reported.
	NoticeUnknown NoticeStatus = iota
	// NoticeUpToDate means the installed binary matches the last good channel.
	NoticeUpToDate
	// NoticeAvailable means the last good channel announces a different artifact.
	NoticeAvailable
)

// Notice is the offline update availability derived from the last good channel.
type Notice struct {
	Status  NoticeStatus
	Version string
}

type checkStamp struct {
	Schema    int64  `json:"schema"`
	Channel   string `json:"channel"`
	CheckedAt int64  `json:"checked_at"`
}

type checkState struct {
	checkedAt time.Time
	rootReady bool
	known     bool
}

// readCheckState observes the persisted check stamp without creating the state
// root or taking the exclusive lock. A missing, corrupt or unsafe stamp is
// reported as "no prior check" and is never repaired here.
func readCheckState(ctx context.Context, home, channel string) checkState {
	entry, err := stateEntry(home, config.ChannelCheckFileName)
	if err != nil {
		return checkState{}
	}
	euid := os.Geteuid()
	inspection, err := entry.Inspect(ctx, checkStampLimit)
	if err != nil || !inspection.ParentSafe || !inspection.Root.Exists ||
		inspection.Root.Type != localfs.EntryTypeDirectory ||
		inspection.Root.UID != uint32(euid) || //nolint:gosec // The effective UID is nonnegative and matches native stat ownership.
		inspection.Root.Mode&0o7777 != 0o700 {
		return checkState{}
	}
	state := checkState{rootReady: true}
	if inspection.Stability == localfs.InspectionRaced || inspection.TargetState != localfs.TargetStateRead {
		return state
	}
	checkedAt, ok := decodeCheckStamp(inspection.TargetContent, channel)
	if !ok {
		return state
	}
	state.checkedAt = checkedAt
	state.known = true
	return state
}

func decodeCheckStamp(raw []byte, channel string) (time.Time, bool) {
	var stamp checkStamp
	if err := json.Unmarshal(raw, &stamp); err != nil {
		return time.Time{}, false
	}
	if stamp.Schema != 1 || stamp.Channel != channel || stamp.CheckedAt <= 0 {
		return time.Time{}, false
	}
	checkedAt := time.Unix(stamp.CheckedAt, 0)
	canonical, err := encodeCheckStamp(stamp.Channel, checkedAt)
	if err != nil || !bytes.Equal(canonical, raw) {
		return time.Time{}, false
	}
	return checkedAt, true
}

func encodeCheckStamp(channel string, at time.Time) ([]byte, error) {
	raw, err := json.MarshalIndent(checkStamp{
		Schema:    1,
		Channel:   channel,
		CheckedAt: at.Unix(),
	}, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(raw, '\n'), nil
}

// saveCheckStamp records the attempt before the network request so that no
// restart can issue a second request inside the interval. A safe but corrupt or
// oversized stamp is replaced atomically instead of silencing checks forever;
// an unsafe target still blocks the write.
func saveCheckStamp(ctx context.Context, home, channel string, at time.Time) error {
	entry, err := stateEntry(home, config.ChannelCheckFileName)
	if err != nil {
		return err
	}
	raw, err := encodeCheckStamp(channel, at)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return entry.WithExclusiveRecovery(ctx, checkStampLimit, func(current []byte, exists, oversize bool, replace func([]byte) error) error {
		// Serialize admission with preference changes, including clock repair.
		// The short state lock is released before any network request.
		enabled, err := ReadBackgroundChecks(ctx, home)
		if err != nil {
			return err
		}
		if !enabled {
			return errBackgroundCheckSkipped
		}
		if exists && !oversize && bytes.Equal(current, raw) {
			return nil
		}
		return replace(raw)
	})
}

// RefreshChannel performs at most one silent authenticated channel read per
// NotificationInterval and returns how long the caller should wait next. The
// attempt is recorded before the request; when the stamp cannot be written or
// the state root is missing or unsafe no request is made.
func (updater *Updater) RefreshChannel(ctx context.Context) time.Duration {
	if updater == nil || ctx == nil || ctx.Err() != nil {
		return NotificationInterval
	}
	if updater.Version == version.DevelopmentVersion {
		return NotificationInterval
	}
	if updater.Home == "" || updater.Do == nil {
		return NotificationInterval
	}
	if enabled, err := ReadBackgroundChecks(ctx, updater.Home); err != nil || !enabled {
		return NotificationInterval
	}
	now := updater.Now
	if now == nil {
		now = time.Now
	}
	state := readCheckState(ctx, updater.Home, Channel())
	if !state.rootReady {
		return NotificationInterval
	}
	current := now()
	if state.known {
		if state.checkedAt.After(current) {
			// A clock moved backwards: rewrite the stamp without a request so the
			// next check can never wait longer than one interval.
			_ = saveCheckStamp(ctx, updater.Home, Channel(), current)
			return NotificationInterval
		}
		if remaining := NotificationInterval - current.Sub(state.checkedAt); remaining > 0 {
			return min(remaining, NotificationInterval)
		}
	}
	if err := saveCheckStamp(ctx, updater.Home, Channel(), current); err != nil {
		return NotificationInterval
	}
	updater.refreshChannel(ctx, now)
	return NotificationInterval
}

func (updater *Updater) refreshChannel(ctx context.Context, now func() time.Time) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	channel, _, err := updater.readChannelWithNow(ctx, now)
	if err != nil {
		return
	}
	_ = SaveChannel(ctx, updater.Home, Channel(), channel, now)
}

// readChannel reads the persisted floor and performs one authenticated channel
// fetch. It is shared by the applied update decision and the gateway check.
func (updater *Updater) readChannel(ctx context.Context) (productchannel.Verified, productchannel.Floor, error) {
	return updater.readChannelWithNow(ctx, updater.Now)
}

func (updater *Updater) readChannelWithNow(ctx context.Context, now func() time.Time) (productchannel.Verified, productchannel.Floor, error) {
	floor, err := ReadFloor(ctx, updater.Home, Channel())
	if err != nil {
		return productchannel.Verified{}, productchannel.Floor{}, err
	}
	if updater.Do == nil {
		return productchannel.Verified{}, productchannel.Floor{}, failure("channel_unavailable")
	}
	if now == nil {
		now = time.Now
	}
	raw, err := updater.channel(ctx)
	if err != nil {
		return productchannel.Verified{}, productchannel.Floor{}, err
	}
	channel, rejected := productchannel.Verify(raw, Channel(), floor, now(), productchannel.PinnedKeys())
	if rejected != "" {
		return channel, floor, channelFailure(rejected)
	}
	return channel, floor, nil
}

// ReadNotice derives the offline update availability from the last good
// channel. It never uses the network, never locks and never creates state.
func ReadNotice(
	ctx context.Context,
	home, channel, platform, installedVersion string,
	installedDigest [32]byte,
	now func() time.Time,
) Notice {
	if ctx == nil || ctx.Err() != nil {
		return Notice{}
	}
	entry, err := channelEntry(home, channel)
	if err != nil {
		return Notice{}
	}
	raw, exists, err := entry.Read(ctx, channelLimit)
	if err != nil || !exists {
		return Notice{}
	}
	at := time.Now
	if now != nil {
		at = now
	}
	verified, rejected := productchannel.Verify(raw, channel, productchannel.Floor{}, at(), productchannel.PinnedKeys())
	if rejected != "" {
		return Notice{}
	}
	decision, err := productchannel.Decide(
		installedVersion,
		installedDigest,
		strings.ReplaceAll(platform, "/", "-"),
		verified,
	)
	if err != nil {
		return Notice{}
	}
	switch decision.Status {
	case productchannel.Available:
		return Notice{Status: NoticeAvailable, Version: verified.Version()}
	case productchannel.UpToDate:
		return Notice{Status: NoticeUpToDate}
	default:
		return Notice{}
	}
}

// InstalledDigest hashes the canonical installed binary when the running
// executable is that same file. The comparison and the hash use one descriptor,
// so a path changed during measurement is never measured.
func InstalledDigest(ctx context.Context, home, executable string) ([32]byte, bool) {
	var digest [32]byte
	if ctx == nil || home == "" || executable == "" || strings.IndexByte(executable, 0) >= 0 {
		return digest, false
	}
	file, valid, _, pending, err := localfs.ReadInstalled(ctx, home)
	if file != nil {
		defer func() { _ = file.Close() }()
	}
	if err != nil || file == nil || !valid || pending {
		return digest, false
	}
	measured, err := file.Stat()
	if err != nil {
		return digest, false
	}
	running, err := os.Stat(executable)
	if err != nil || !os.SameFile(measured, running) {
		return digest, false
	}
	hash := sha256.New()
	if _, err := io.Copy(hash, &contextReader{ctx: ctx, source: file}); err != nil {
		return digest, false
	}
	copy(digest[:], hash.Sum(nil))
	return digest, true
}
