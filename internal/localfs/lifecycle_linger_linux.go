//go:build linux

package localfs

import (
	"context"
	"io"
)

const lifecycleLingerFile = ".w8ro.linger"

func lifecycleLingerName(name string) bool  { return name == lifecycleLingerFile }
func lifecycleLingerRemovalNames() []string { return []string{lifecycleLingerFile} }

// ReadLinger admits the private record without interpreting its ownership claim.
func (lease *LifecycleLease) ReadLinger(ctx context.Context) ([]byte, error) {
	file, err := lease.openTransactionFile(ctx, lifecycleLingerFile)
	if err != nil || file == nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	raw, err := io.ReadAll(io.LimitReader(lifecycleReader{ctx, file}, 513))
	if err != nil {
		return nil, err
	}
	if len(raw) > 512 {
		return nil, localError(CodeTooLarge, nil)
	}
	if err := lease.sealTransactionFile(ctx, file, lifecycleLingerFile); err != nil {
		return nil, err
	}
	return raw, nil
}

// WriteLinger publishes only into an absent, admitted lifecycle target.
func (lease *LifecycleLease) WriteLinger(ctx context.Context, raw []byte) error {
	return lease.writeLinger(ctx, raw, syncLifecycleDescriptor)
}

func (lease *LifecycleLease) writeLinger(ctx context.Context, raw []byte, sync func(int) error) error {
	if len(raw) == 0 || len(raw) > 512 {
		return localError(CodeInvalidArgument, nil)
	}
	published, err := lease.writePrivateLifecycleFileWithSync(ctx, lifecycleLingerFile, raw, sync)
	if published && err != nil {
		// An unconfirmed publication must not authorize a later disable.
		_, cleanupErr := lease.removeTransactionFile(context.WithoutCancel(ctx), lifecycleLingerFile)
		if cleanupErr != nil {
			return localError(CodeDurability, cleanupErr)
		}
	}
	return err
}

// ClearLinger removes stale ownership before a fresh enable attempt.
func (lease *LifecycleLease) ClearLinger(ctx context.Context) error {
	_, err := lease.removeTransactionFile(ctx, lifecycleLingerFile)
	return err
}
