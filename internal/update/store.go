package update

import (
	"bytes"
	"context"
	"errors"
	"time"

	"github.com/abenzerps/w8ro/internal/config"
	"github.com/abenzerps/w8ro/internal/localfs"
	"github.com/abenzerps/w8ro/internal/productchannel"
)

func stateEntry(home, name string) (*localfs.ScopedEntry, error) {
	paths, err := config.PathsForHome(home)
	if err != nil {
		return nil, err
	}
	target, err := localfs.NewEntryName(name)
	if err != nil {
		return nil, err
	}
	lock, err := localfs.NewEntryName(config.MutationLockFileName)
	if err != nil {
		return nil, err
	}
	return localfs.NewScopedEntry(paths.Root, target, lock)
}

func channelEntry(home, channel string) (*localfs.ScopedEntry, error) {
	if channel != "stable" && channel != "rc" {
		return nil, failure("channel_invalid")
	}
	name := config.StableChannelFileName
	if channel == "rc" {
		name = config.RCChannelFileName
	}
	return stateEntry(home, name)
}

// ReadFloor is lock-free and never creates even a missing state root.
func ReadFloor(ctx context.Context, home, channel string) (productchannel.Floor, error) {
	entry, err := channelEntry(home, channel)
	if err != nil {
		var known *Error
		if errors.As(err, &known) {
			return productchannel.Floor{}, err
		}
		return productchannel.Floor{}, storeFailure(err)
	}
	raw, exists, err := entry.Read(ctx, channelLimit)
	if err != nil {
		return productchannel.Floor{}, storeFailure(err)
	}
	if !exists {
		return productchannel.Floor{}, nil
	}
	floor, err := productchannel.RestoreFloor(raw, channel)
	if err != nil {
		return productchannel.Floor{}, failure("channel_invalid")
	}
	return floor, nil
}

// SaveChannel serializes every writer through the canonical state lock and
// rechecks the current floor. A stale writer can never lower or reset it.
// The caller must hold the lifecycle lease when applying a binary update.
func SaveChannel(ctx context.Context, home, channel string, verified productchannel.Verified, now func() time.Time) error {
	entry, err := channelEntry(home, channel)
	if err != nil {
		var known *Error
		if errors.As(err, &known) {
			return err
		}
		return storeFailure(err)
	}
	err = entry.WithExclusive(ctx, channelLimit, func(current []byte, exists bool, replace func([]byte) error) error {
		var floor productchannel.Floor
		if exists {
			var restoreErr error
			floor, restoreErr = productchannel.RestoreFloor(current, channel)
			if restoreErr != nil {
				return failure("channel_invalid")
			}
		}
		raw := verified.Canonical()
		if _, rejected := productchannel.Verify(raw, channel, floor, now(), productchannel.PinnedKeys()); rejected != "" {
			return channelFailure(rejected)
		}
		if bytes.Equal(current, raw) {
			return nil
		}
		return replace(raw)
	})
	if err != nil {
		var known *Error
		if errors.As(err, &known) {
			return err
		}
		return storeFailure(err)
	}
	return nil
}

func storeFailure(err error) error {
	var known *localfs.Error
	if errors.As(err, &known) && known.Code() == localfs.CodeTooLarge {
		return failure("channel_invalid")
	}
	return filesystemFailure(err)
}
