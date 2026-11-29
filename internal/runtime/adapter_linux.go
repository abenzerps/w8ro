//go:build linux

package runtime

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/abenzerps/w8ro/internal/fsperm"
	"github.com/abenzerps/w8ro/internal/posixacl"
	"golang.org/x/sys/unix"
)

type Adapter struct {
	home               string
	uid                int
	binaryPath         string
	unitPath           string
	canonicalUnitPath  string
	command            CommandPort
	mu                 sync.Mutex
	commandOutputLimit int
	stabilityWindow    time.Duration

	beforePublish func()
	beforeRemove  func()
}

func New(command CommandPort) (*Adapter, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, runtimeError(CodeUnavailable)
	}
	return newAdapter(home, os.Geteuid(), command)
}

func newAdapter(home string, uid int, command CommandPort) (*Adapter, error) {
	if nilPort(command) || uid < 0 || !validHomePath(home) {
		return nil, runtimeError(CodeInvalid)
	}
	binaryPath := filepath.Join(home, ".local", "bin", "w8ro")
	unitPath := unitFilePath(home)
	if !validAbsolutePath(binaryPath) || !validAbsolutePath(unitPath) {
		return nil, runtimeError(CodeInvalid)
	}
	if binder, ok := command.(commandIdentityBinder); ok {
		binder.bindCommandIdentity(home, uid)
	}
	return &Adapter{
		home:               home,
		uid:                uid,
		binaryPath:         binaryPath,
		unitPath:           unitPath,
		canonicalUnitPath:  unitPath,
		command:            command,
		commandOutputLimit: maxCommandOutput,
		stabilityWindow:    startStabilityWindow,
	}, nil
}

func (adapter *Adapter) Install(ctx context.Context) (Result, error) {
	if err := adapter.validate(ctx); err != nil {
		return Result{}, err
	}
	adapter.mu.Lock()
	defer adapter.mu.Unlock()
	return adapter.withHomeLock(ctx, true, adapter.installLocked)
}

func (adapter *Adapter) Start(ctx context.Context) (Result, error) {
	if err := adapter.validate(ctx); err != nil {
		return Result{}, err
	}
	adapter.mu.Lock()
	defer adapter.mu.Unlock()
	return adapter.withHomeLock(ctx, true, adapter.startLocked)
}

func (adapter *Adapter) Stop(ctx context.Context) (Result, error) {
	if err := adapter.validate(ctx); err != nil {
		return Result{}, err
	}
	adapter.mu.Lock()
	defer adapter.mu.Unlock()
	return adapter.withHomeLock(ctx, true, adapter.stopLocked)
}

func (adapter *Adapter) Restart(ctx context.Context) (Result, error) {
	if err := adapter.validate(ctx); err != nil {
		return Result{}, err
	}
	adapter.mu.Lock()
	defer adapter.mu.Unlock()
	return adapter.withHomeLock(ctx, true, adapter.restartLocked)
}

func (adapter *Adapter) Status(ctx context.Context) (StatusReport, error) {
	if err := adapter.validate(ctx); err != nil {
		return StatusReport{}, err
	}
	adapter.mu.Lock()
	defer adapter.mu.Unlock()
	ctx, _ = fsperm.ForOperation(ctx, uint32(adapter.uid))
	homeFD, err := adapter.openLockedHome(ctx, false)
	if err != nil {
		return StatusReport{}, err
	}
	defer func() { _ = unix.Close(homeFD) }()
	report, err := adapter.composeStatus(ctx, homeFD)
	if err != nil {
		return StatusReport{}, err
	}
	if !report.Validate() || !report.Enablement.Validate() {
		return StatusReport{}, runtimeError(CodeUncertain)
	}
	return report, nil
}

func (adapter *Adapter) Uninstall(ctx context.Context) (Result, error) {
	if err := adapter.validate(ctx); err != nil {
		return Result{}, err
	}
	adapter.mu.Lock()
	defer adapter.mu.Unlock()
	return adapter.withHomeLock(ctx, true, adapter.uninstallLocked)
}

func (adapter *Adapter) validate(ctx context.Context) error {
	if adapter == nil || ctx == nil || nilPort(adapter.command) ||
		adapter.uid < 0 || !validHomePath(adapter.home) ||
		!validAbsolutePath(adapter.binaryPath) ||
		adapter.unitPath != unitFilePath(adapter.home) ||
		adapter.commandOutputLimit <= 0 ||
		adapter.commandOutputLimit > maxCommandOutput {
		return runtimeError(CodeInvalid)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return nil
}

func (adapter *Adapter) openLockedHome(ctx context.Context, exclusive bool) (int, error) {
	timeoutCode := CodeConflict
	if !exclusive {
		timeoutCode = CodeUncertain
	}
	homeFD, canonicalHome, err := openHomeDirectoryResolved(ctx, adapter.home)
	if err != nil {
		return -1, err
	}
	_, policy := fsperm.ForOperation(ctx, uint32(adapter.uid))
	if err := withPermissionPath(validateHomeDirectory(ctx, homeFD, uint32(adapter.uid), policy), adapter.home, homeFD, policy); err != nil {
		_ = unix.Close(homeFD)
		return -1, err
	}
	if err := acquireHomeLock(ctx, homeFD, exclusive, timeoutCode); err != nil {
		_ = unix.Close(homeFD)
		return -1, err
	}
	adapter.canonicalUnitPath = unitFilePath(canonicalHome)
	return homeFD, nil
}

func (adapter *Adapter) withHomeLock(
	ctx context.Context,
	exclusive bool,
	fn func(context.Context, int) (Result, error),
) (Result, error) {
	ctx, _ = fsperm.ForOperation(ctx, uint32(adapter.uid))
	homeFD, err := adapter.openLockedHome(ctx, exclusive)
	if err != nil {
		return Result{}, err
	}
	defer func() { _ = unix.Close(homeFD) }()
	return fn(ctx, homeFD)
}

type homeTree struct {
	homeFD    int
	configFD  int
	systemdFD int
	userFD    int
}

func (tree *homeTree) close() {
	if tree == nil {
		return
	}
	for _, fd := range []int{tree.userFD, tree.systemdFD, tree.configFD} {
		if fd >= 0 {
			_ = unix.Close(fd)
		}
	}
	tree.userFD = -1
	tree.systemdFD = -1
	tree.configFD = -1
}

func (adapter *Adapter) openTree(
	ctx context.Context,
	homeFD int,
	create bool,
) (*homeTree, error) {
	tree := &homeTree{homeFD: homeFD, configFD: -1, systemdFD: -1, userFD: -1}
	_, policy := fsperm.ForOperation(ctx, uint32(adapter.uid))
	path := adapter.home
	names := []string{".config", "systemd", "user"}
	targets := []*int{&tree.configFD, &tree.systemdFD, &tree.userFD}
	parent := homeFD
	for index, name := range names {
		path = filepath.Join(path, name)
		fd, present, err := openChildDirectory(parent, name)
		if err != nil {
			tree.close()
			return nil, err
		}
		if !present {
			if !create {
				tree.close()
				return tree, nil
			}
			created := false
			if err := unix.Mkdirat(parent, name, 0o700); err == nil {
				created = true
			} else if !errors.Is(err, unix.EEXIST) {
				tree.close()
				return nil, runtimeError(CodeUnavailable)
			}
			fd, present, err = openChildDirectory(parent, name)
			if err != nil || !present {
				tree.close()
				return nil, runtimeError(CodeUnavailable)
			}
			if created {
				if err := syncDirectoryFD(parent); err != nil {
					_ = unix.Close(fd)
					tree.close()
					return nil, err
				}
			}
		}
		if err := withPermissionPath(validateRuntimeDirectory(ctx, fd, uint32(adapter.uid), policy), path, fd, policy); err != nil {
			_ = unix.Close(fd)
			tree.close()
			return nil, err
		}
		*targets[index] = fd
		parent = fd
	}
	return tree, nil
}

// openWantsDir opens the canonical wants directory read-only. The adapter
// never creates or modifies wants entries itself; enablement is owned by
// systemctl.
func (adapter *Adapter) openWantsDir(ctx context.Context, tree *homeTree) (int, bool, error) {
	if tree == nil || tree.userFD < 0 {
		return -1, false, nil
	}
	fd, present, err := openChildDirectory(tree.userFD, wantsDirName)
	if err != nil {
		return -1, false, err
	}
	if !present {
		return -1, false, nil
	}
	_, policy := fsperm.ForOperation(ctx, uint32(adapter.uid))
	if err := withPermissionPath(validateRuntimeDirectory(ctx, fd, uint32(adapter.uid), policy), filepath.Join(adapter.home, ".config", "systemd", "user", wantsDirName), fd, policy); err != nil {
		_ = unix.Close(fd)
		return -1, false, err
	}
	return fd, true, nil
}

func (adapter *Adapter) inspectWants(ctx context.Context, tree *homeTree) (bool, error) {
	fd, present, err := adapter.openWantsDir(ctx, tree)
	if err != nil || !present {
		return false, err
	}
	defer func() { _ = unix.Close(fd) }()
	return inspectWantsLink(fd, adapter.unitPath, adapter.canonicalUnitPath)
}

func inspectWantsLink(wantsFD int, canonicalPaths ...string) (bool, error) {
	var stat unix.Stat_t
	err := unix.Fstatat(wantsFD, UnitName, &stat, unix.AT_SYMLINK_NOFOLLOW)
	if err != nil {
		if errors.Is(err, unix.ENOENT) {
			return false, nil
		}
		return false, runtimeError(CodeUnavailable)
	}
	if stat.Mode&unix.S_IFMT != unix.S_IFLNK {
		return false, runtimeError(CodeConflict)
	}
	buffer := make([]byte, 4096)
	n, err := unix.Readlinkat(wantsFD, UnitName, buffer)
	if err != nil {
		return false, runtimeError(CodeUnavailable)
	}
	if n <= 0 || n > len(buffer) {
		return false, runtimeError(CodeConflict)
	}
	target := string(buffer[:n])
	if target == wantsLinkTarget {
		return true, nil
	}
	for _, allowed := range canonicalPaths {
		if allowed != "" && target == allowed {
			return true, nil
		}
	}
	return false, runtimeError(CodeConflict)
}

type unitPresence uint8

const (
	unitAbsent unitPresence = iota
	unitExact
)

type unitInspection struct {
	presence unitPresence
	identity fileIdentity
}

func (adapter *Adapter) inspectUnit(ctx context.Context, tree *homeTree) (unitInspection, error) {
	if tree == nil || tree.userFD < 0 {
		return unitInspection{presence: unitAbsent}, nil
	}
	fd, err := unix.Openat(
		tree.userFD,
		UnitName,
		unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC,
		0,
	)
	if err != nil {
		if errors.Is(err, unix.ENOENT) {
			return unitInspection{presence: unitAbsent}, nil
		}
		if errors.Is(err, unix.ELOOP) {
			return unitInspection{}, runtimeError(CodeConflict)
		}
		return unitInspection{}, runtimeError(CodeUnavailable)
	}
	defer func() { _ = unix.Close(fd) }()
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil {
		return unitInspection{}, runtimeError(CodeUnavailable)
	}
	if stat.Mode&unix.S_IFMT != unix.S_IFREG ||
		stat.Uid != uint32(adapter.uid) ||
		stat.Nlink != 1 ||
		stat.Mode&0o7777 != 0o600 ||
		stat.Size <= 0 || stat.Size > maxUnitBytes {
		return unitInspection{}, runtimeError(CodeConflict)
	}
	value := make([]byte, maxUnitBytes+1)
	total := 0
	for total < len(value) {
		n, readErr := unix.Read(fd, value[total:])
		if readErr != nil {
			if errors.Is(readErr, unix.EINTR) {
				continue
			}
			clear(value)
			return unitInspection{}, runtimeError(CodeUnavailable)
		}
		if n == 0 {
			break
		}
		total += n
	}
	if total <= 0 || total > maxUnitBytes {
		clear(value)
		return unitInspection{}, runtimeError(CodeConflict)
	}
	expected, err := buildUnitFile(adapter.home, adapter.binaryPath)
	if err != nil {
		clear(value)
		return unitInspection{}, err
	}
	equal := len(expected) == total && bytes.Equal(expected, value[:total])
	clear(expected)
	clear(value)
	if !equal {
		return unitInspection{}, runtimeError(CodeConflict)
	}
	if err := validateOwnerOnlyACL(ctx, fd, stat.Mode&0o7777); err != nil {
		return unitInspection{}, err
	}
	return unitInspection{
		presence: unitExact,
		identity: fileIdentity{device: stat.Dev, inode: stat.Ino},
	}, nil
}

func (adapter *Adapter) publishUnit(ctx context.Context, tree *homeTree) (err error) {
	if tree == nil || tree.userFD < 0 {
		return runtimeError(CodeUnavailable)
	}
	expected, buildErr := buildUnitFile(adapter.home, adapter.binaryPath)
	if buildErr != nil {
		return buildErr
	}
	defer clear(expected)
	name, tempFD, createErr := createUnitTemp(tree.userFD)
	if createErr != nil {
		return createErr
	}
	seal, sealErr := unitTempSeal(tempFD)
	tempOpen := true
	published := false
	defer func() {
		if tempOpen {
			_ = unix.Close(tempFD)
		}
		if published {
			return
		}
		discardErr := adapter.discardUnitTemp(ctx, tree.userFD, name, seal)
		if discardErr == nil {
			return
		}
		if errors.Is(discardErr, runtimeError(CodeConflict)) && err != nil {
			return
		}
		err = discardErr
	}()
	if sealErr != nil {
		return sealErr
	}
	if err := writeAllFD(tempFD, expected); err != nil {
		return err
	}
	if err := unix.Fsync(tempFD); err != nil {
		return runtimeError(CodeUncertain)
	}
	if err := unix.Close(tempFD); err != nil {
		tempOpen = false
		return runtimeError(CodeUncertain)
	}
	tempOpen = false
	if err := adapter.requireUnitTempSeal(ctx, tree, name, seal); err != nil {
		return err
	}
	if adapter.beforePublish != nil {
		adapter.beforePublish()
	}
	if err := adapter.requireUnitTempSeal(ctx, tree, name, seal); err != nil {
		return err
	}
	presence, err := adapter.inspectUnit(ctx, tree)
	if err != nil {
		return err
	}
	if presence.presence == unitExact {
		// Idempotent publish: the canonical unit is already exact, so the temp
		// is discarded through the verified seal path with errors surfaced.
		return adapter.discardUnitTemp(ctx, tree.userFD, name, seal)
	}
	err = unix.Renameat2(tree.userFD, name, tree.userFD, UnitName, unix.RENAME_NOREPLACE)
	if err != nil {
		if errors.Is(err, unix.EEXIST) {
			presence, inspectErr := adapter.inspectUnit(ctx, tree)
			if inspectErr != nil {
				return inspectErr
			}
			if presence.presence == unitExact {
				return adapter.discardUnitTemp(ctx, tree.userFD, name, seal)
			}
			return runtimeError(CodeConflict)
		}
		return runtimeError(CodeUnavailable)
	}
	published = true
	if err := syncDirectoryFD(tree.userFD); err != nil {
		return err
	}
	presence, err = adapter.inspectUnit(ctx, tree)
	if err != nil {
		return err
	}
	if presence.presence != unitExact {
		return runtimeError(CodeUncertain)
	}
	return nil
}

// requireUnitTempSeal verified the temp by name before publish; a swapped or
// unverifiable node fails closed and is never unlinked.
func (adapter *Adapter) requireUnitTempSeal(
	ctx context.Context,
	tree *homeTree,
	name string,
	seal fileIdentity,
) error {
	verified, absent, err := verifyUnitTempSeal(
		ctx,
		tree.userFD,
		name,
		seal,
		adapter.uid,
	)
	if err != nil {
		return err
	}
	if verified {
		return nil
	}
	if absent {
		return runtimeError(CodeConflict)
	}
	return runtimeError(CodeConflict)
}

// discardUnitTemp removes the verified unit temp and syncs the directory; an
// unverifiable or swapped node is reported as a conflict and left untouched,
// and unlink or fsync failures surface as an uncertain outcome instead of a
// silent success.
func (adapter *Adapter) discardUnitTemp(
	ctx context.Context,
	userFD int,
	name string,
	seal fileIdentity,
) error {
	verified, absent, err := verifyUnitTempSeal(
		ctx,
		userFD,
		name,
		seal,
		adapter.uid,
	)
	if err != nil {
		return err
	}
	if absent {
		return nil
	}
	if !verified {
		return runtimeError(CodeConflict)
	}
	if err := unix.Unlinkat(userFD, name, 0); err != nil &&
		!errors.Is(err, unix.ENOENT) {
		return runtimeError(CodeUncertain)
	}
	return syncDirectoryFD(userFD)
}

func (adapter *Adapter) removeUnit(ctx context.Context, tree *homeTree) error {
	if tree == nil || tree.userFD < 0 {
		return nil
	}
	presence, err := adapter.inspectUnit(ctx, tree)
	if err != nil {
		return err
	}
	if presence.presence == unitAbsent {
		return nil
	}
	if adapter.beforeRemove != nil {
		adapter.beforeRemove()
	}
	recheck, err := adapter.inspectUnit(ctx, tree)
	if err != nil {
		return err
	}
	if recheck.presence != unitExact || recheck.identity != presence.identity {
		return runtimeError(CodeConflict)
	}
	if err := unlinkExact(tree.userFD, UnitName); err != nil {
		return err
	}
	if err := syncDirectoryFD(tree.userFD); err != nil {
		return err
	}
	verify, err := adapter.inspectUnit(ctx, tree)
	if err != nil {
		return err
	}
	if verify.presence != unitAbsent {
		return runtimeError(CodeUncertain)
	}
	return nil
}

// validateBinary admits the installed executable through descriptor-relative
// traversal from the already-validated home descriptor; the absolute path is
// never re-resolved.
func (adapter *Adapter) validateBinary(ctx context.Context, homeFD int) error {
	if !validExecStartPath(adapter.binaryPath) {
		return runtimeError(CodeInvalid)
	}
	_, policy := fsperm.ForOperation(ctx, uint32(adapter.uid))
	localFD, present, err := openChildDirectory(homeFD, ".local")
	if err != nil {
		return err
	}
	if !present {
		return runtimeError(CodeUnavailable)
	}
	if err := withPermissionPath(validateOwnerWritableComponent(ctx, localFD, uint32(adapter.uid), policy, posixacl.DefaultOps()), filepath.Join(adapter.home, ".local"), localFD, policy); err != nil {
		_ = unix.Close(localFD)
		return err
	}
	binFD, present, err := openChildDirectory(localFD, "bin")
	_ = unix.Close(localFD)
	if err != nil {
		return err
	}
	if !present {
		return runtimeError(CodeUnavailable)
	}
	if err := withPermissionPath(validateOwnerWritableComponent(ctx, binFD, uint32(adapter.uid), policy, posixacl.DefaultOps()), filepath.Join(adapter.home, ".local", "bin"), binFD, policy); err != nil {
		_ = unix.Close(binFD)
		return err
	}
	fd, err := unix.Openat(
		binFD,
		"w8ro",
		unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC,
		0,
	)
	_ = unix.Close(binFD)
	if err != nil {
		if errors.Is(err, unix.ELOOP) {
			return runtimeError(CodeConflict)
		}
		return runtimeError(CodeUnavailable)
	}
	defer func() { _ = unix.Close(fd) }()
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil {
		return runtimeError(CodeUnavailable)
	}
	if stat.Mode&unix.S_IFMT != unix.S_IFREG ||
		stat.Uid != uint32(adapter.uid) ||
		stat.Nlink != 1 ||
		stat.Mode&0o100 == 0 ||
		!fsperm.Admit(stat.Mode, stat.Gid, fsperm.ScopeOwned, policy).Allowed {
		return withPermissionPath(runtimeError(CodeConflict), adapter.binaryPath, fd, policy)
	}
	return validateBinaryACL(ctx, fd, stat.Mode&0o7777, uint32(adapter.uid), fsperm.Admit(stat.Mode, stat.Gid, fsperm.ScopeOwned, policy).GroupWrite)
}

// AdmitBinary runs the read-only binary admission of the mutating operations
// without composing or touching the service state. It preserves the receiver
// and context validation and the descriptor ownership of the existing path,
// and it does not change the service binary-permission contract.
func (adapter *Adapter) AdmitBinary(ctx context.Context) error {
	if err := adapter.validate(ctx); err != nil {
		return err
	}
	ctx, _ = fsperm.ForOperation(ctx, uint32(adapter.uid))
	homeFD, _, err := openHomeDirectoryResolved(ctx, adapter.home)
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(homeFD) }()
	_, policy := fsperm.ForOperation(ctx, uint32(adapter.uid))
	if err := withPermissionPath(validateHomeDirectory(ctx, homeFD, uint32(adapter.uid), policy), adapter.home, homeFD, policy); err != nil {
		return err
	}
	return adapter.validateBinary(ctx, homeFD)
}

func (adapter *Adapter) runCommand(
	ctx context.Context,
	arguments ...string,
) (CommandResult, error) {
	if err := ctx.Err(); err != nil {
		return CommandResult{}, err
	}
	copied := append([]string(nil), arguments...)
	result, err := adapter.command.Run(ctx, copied)
	for index := range copied {
		copied[index] = ""
	}
	if err != nil {
		result.dispose()
		if errors.Is(err, errCommandAdmission) {
			return CommandResult{}, runtimeError(CodeUnavailable)
		}
		return CommandResult{}, mapCommandError(err)
	}
	if result.ExitCode < 0 || len(result.Output) > adapter.commandOutputLimit {
		result.dispose()
		return CommandResult{}, runtimeError(CodeCommandFailed)
	}
	return result, nil
}

func (adapter *Adapter) runMutation(ctx context.Context, arguments ...string) error {
	result, err := adapter.runCommand(ctx, arguments...)
	if err != nil {
		return err
	}
	defer result.dispose()
	if result.ExitCode != 0 {
		return runtimeError(CodeCommandFailed)
	}
	return nil
}

func (adapter *Adapter) daemonReload(ctx context.Context) error {
	reloadCtx, cancel := context.WithTimeout(ctx, reloadTimeout)
	defer cancel()
	return adapter.runMutation(
		reloadCtx,
		systemctlUserFlag,
		systemctlDaemonReloadCommand,
	)
}

// resetFailed clears a failed unit state while the unit is still loaded by the
// manager; systemd rejects reset-failed for a unit it no longer knows, so the
// step is bounded and ordered before unit removal.
func (adapter *Adapter) resetFailed(ctx context.Context) error {
	resetCtx, cancel := context.WithTimeout(ctx, reloadTimeout)
	defer cancel()
	return adapter.runMutation(
		resetCtx,
		systemctlUserFlag,
		systemctlResetFailedCommand,
		UnitName,
	)
}

// enableUnit delegates enablement to systemctl and then verifies the manager
// state and the exact wants entry post-condition descriptor-relative.
func (adapter *Adapter) enableUnit(ctx context.Context, tree *homeTree) error {
	enableCtx, cancel := context.WithTimeout(ctx, reloadTimeout)
	defer cancel()
	if err := adapter.runMutation(
		enableCtx,
		systemctlUserFlag,
		systemctlEnableCommand,
		UnitName,
	); err != nil {
		return err
	}
	classification, err := adapter.classifyOnce(enableCtx)
	if err != nil {
		return err
	}
	if classification.disposition != classifyLoaded ||
		classification.unitFileState != "enabled" {
		return runtimeError(CodeUncertain)
	}
	present, err := adapter.inspectWants(enableCtx, tree)
	if err != nil {
		return err
	}
	if !present {
		return runtimeError(CodeUncertain)
	}
	return nil
}

func (adapter *Adapter) disableUnit(ctx context.Context, tree *homeTree) error {
	disableCtx, cancel := context.WithTimeout(ctx, reloadTimeout)
	defer cancel()
	if err := adapter.runMutation(
		disableCtx,
		systemctlUserFlag,
		systemctlDisableCommand,
		UnitName,
	); err != nil {
		return err
	}
	classification, err := adapter.classifyOnce(disableCtx)
	if err != nil {
		return err
	}
	if classification.disposition == classifyLoaded &&
		classification.unitFileState != "disabled" {
		return runtimeError(CodeUncertain)
	}
	present, err := adapter.inspectWants(disableCtx, tree)
	if err != nil {
		return err
	}
	if present {
		return runtimeError(CodeUncertain)
	}
	return nil
}

func (adapter *Adapter) classifyOnce(ctx context.Context) (classifyResult, error) {
	result, err := adapter.runCommand(
		ctx,
		systemctlUserFlag,
		systemctlShowCommand,
		propertyFlagPrefix+classifyPropertyList,
		UnitName,
	)
	if err != nil {
		return classifyResult{}, err
	}
	defer result.dispose()
	if result.ExitCode != 0 {
		return classifyResult{}, runtimeError(CodeCommandFailed)
	}
	fields, err := parseSnapshotFields(result.Output, false)
	if err != nil {
		return classifyResult{}, err
	}
	return classifySnapshotFields(fields)
}

func (adapter *Adapter) readVerifySnapshot(ctx context.Context) (verifySnapshot, error) {
	snapshotCtx, cancel := context.WithTimeout(ctx, verifySnapshotTimeout)
	defer cancel()
	result, err := adapter.runCommand(
		snapshotCtx,
		systemctlUserFlag,
		systemctlShowCommand,
		propertyFlagPrefix+verifyPropertyList,
		UnitName,
	)
	if err != nil {
		// Typed command classes are precise verdicts: an admission failure stays
		// runtime_unavailable and a protocol or overflow failure stays
		// runtime_command_failed. Only a genuine transient measurement failure is
		// retried inside the operation.
		var typed *Error
		if errors.As(err, &typed) {
			return verifySnapshot{}, err
		}
		return verifySnapshot{}, errSnapshotUnmeasurable
	}
	defer result.dispose()
	if result.ExitCode != 0 {
		return verifySnapshot{}, runtimeError(CodeCommandFailed)
	}
	fields, err := parseSnapshotFields(result.Output, true)
	if err != nil {
		return verifySnapshot{}, err
	}
	base, err := classifySnapshotFields(fields)
	if err != nil {
		return verifySnapshot{}, err
	}
	return parseVerifySnapshotFields(base, fields)
}

// classifyWaitError maps a bounded wait or measurement failure: cancellation
// wins, precise typed parser/state failures keep their own class, and any
// unmeasurable outcome becomes runtime_uncertain.
func classifyWaitError(ctx context.Context, err error) error {
	if parentErr := ctx.Err(); parentErr != nil {
		if errors.Is(parentErr, context.Canceled) {
			return parentErr
		}
		return runtimeError(CodeUncertain)
	}
	var typed *Error
	if errors.As(err, &typed) {
		return err
	}
	return runtimeError(CodeUncertain)
}

func pauseBriefly(ctx context.Context) {
	timer := time.NewTimer(convergenceInterval)
	defer timer.Stop()
	select {
	case <-ctx.Done():
	case <-timer.C:
	}
}

func (adapter *Adapter) classifyConverged(
	ctx context.Context,
	deadline time.Duration,
) (classifyResult, error) {
	convergenceCtx, cancel := context.WithTimeout(ctx, deadline)
	defer cancel()
	for {
		result, err := adapter.classifyOnce(convergenceCtx)
		if err != nil {
			if errors.Is(ctx.Err(), context.Canceled) {
				return classifyResult{}, context.Canceled
			}
			var typed *Error
			if errors.As(err, &typed) {
				return classifyResult{}, err
			}
			if ctx.Err() != nil || convergenceCtx.Err() != nil {
				return classifyResult{}, runtimeError(CodeUncertain)
			}
			return classifyResult{}, err
		}
		if result.disposition != classifyTransient {
			if errors.Is(ctx.Err(), context.Canceled) {
				return classifyResult{}, context.Canceled
			}
			return result, nil
		}
		if err := adapter.waitForRuntimeStatus(convergenceCtx); err != nil {
			if errors.Is(ctx.Err(), context.Canceled) {
				return classifyResult{}, context.Canceled
			}
			var typed *Error
			if errors.As(err, &typed) {
				return classifyResult{}, err
			}
			if ctx.Err() != nil || convergenceCtx.Err() != nil {
				return classifyResult{}, runtimeError(CodeUncertain)
			}
			pauseBriefly(convergenceCtx)
		}
	}
}

func (adapter *Adapter) waitForRuntimeStatus(ctx context.Context) error {
	if waiter, ok := adapter.command.(statusConvergenceWaiter); ok {
		return waiter.waitForRuntimeStatus(ctx, convergenceInterval)
	}
	timer := time.NewTimer(convergenceInterval)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (adapter *Adapter) requireCanonicalFragment(result classifyResult) error {
	if result.fragmentPath != adapter.unitPath &&
		(adapter.canonicalUnitPath == "" || result.fragmentPath != adapter.canonicalUnitPath) {
		return runtimeError(CodeConflict)
	}
	return nil
}

// crossCheckEnablement binds the manager's unit file state to the on-disk
// wants entry before any mutation.
func crossCheckEnablement(classification classifyResult, linkPresent bool) error {
	if classification.disposition != classifyLoaded {
		return nil
	}
	switch classification.unitFileState {
	case "enabled":
		if !linkPresent {
			return runtimeError(CodeConflict)
		}
	case "disabled":
		if linkPresent {
			return runtimeError(CodeConflict)
		}
	default:
		return runtimeError(CodeConflict)
	}
	return nil
}

type classifyDisposition uint8

const (
	classifyNotFound classifyDisposition = iota + 1
	classifyLoaded
	classifyTransient
)

type steadyClass uint8

const (
	steadyNone steadyClass = iota
	steadyRunning
	steadyOff
	steadyFailed
)

type classifyResult struct {
	disposition      classifyDisposition
	steady           steadyClass
	loadState        string
	activeState      string
	subState         string
	unitFileState    string
	needDaemonReload string
	fragmentPath     string
	dropInPaths      string
}

type verifySnapshot struct {
	classifyResult
	result         string
	execMainCode   uint64
	execMainStatus uint64
	mainPID        uint64
	nRestarts      uint64
}

func parseSnapshotFields(output []byte, extended bool) (map[string]string, error) {
	if len(output) == 0 || output[len(output)-1] != '\n' || !utf8.Valid(output) {
		return nil, runtimeError(CodeCommandFailed)
	}
	trimmed := output[:len(output)-1]
	if len(trimmed) == 0 || bytes.IndexByte(trimmed, 0) >= 0 ||
		bytes.IndexByte(trimmed, '\r') >= 0 {
		return nil, runtimeError(CodeCommandFailed)
	}
	lines := strings.Split(string(trimmed), "\n")
	if len(lines) == 0 || len(lines) > maxSnapshotLines {
		return nil, runtimeError(CodeCommandFailed)
	}
	fields := make(map[string]string, len(lines))
	for _, line := range lines {
		if line == "" {
			return nil, runtimeError(CodeCommandFailed)
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok || key == "" || !validSnapshotKey(key, extended) {
			return nil, runtimeError(CodeCommandFailed)
		}
		if _, exists := fields[key]; exists {
			return nil, runtimeError(CodeCommandFailed)
		}
		if len(value) > maxPropertyValueLength ||
			strings.ContainsAny(value, "\x00\r") {
			return nil, runtimeError(CodeCommandFailed)
		}
		fields[key] = value
	}
	return fields, nil
}

func validSnapshotKey(key string, extended bool) bool {
	switch key {
	case "LoadState", "ActiveState", "SubState", "UnitFileState",
		"NeedDaemonReload", "FragmentPath", "DropInPaths":
		return true
	}
	if !extended {
		return false
	}
	switch key {
	case "Result", "ExecMainCode", "ExecMainStatus", "MainPID", "NRestarts":
		return true
	default:
		return false
	}
}

func classifySnapshotFields(fields map[string]string) (classifyResult, error) {
	loadState, present := fields["LoadState"]
	if !present || loadState == "" {
		return classifyResult{}, runtimeError(CodeCommandFailed)
	}
	result := classifyResult{loadState: loadState}
	switch loadState {
	case "loaded":
		for _, key := range []string{
			"ActiveState",
			"SubState",
			"UnitFileState",
			"NeedDaemonReload",
			"FragmentPath",
		} {
			if _, present := fields[key]; !present {
				return classifyResult{}, runtimeError(CodeCommandFailed)
			}
		}
		result.activeState = fields["ActiveState"]
		result.subState = fields["SubState"]
		result.unitFileState = fields["UnitFileState"]
		result.needDaemonReload = fields["NeedDaemonReload"]
		result.fragmentPath = fields["FragmentPath"]
		result.dropInPaths = fields["DropInPaths"]
		if result.fragmentPath == "" {
			return classifyResult{}, runtimeError(CodeConflict)
		}
		if result.unitFileState != "enabled" && result.unitFileState != "disabled" {
			return classifyResult{}, runtimeError(CodeConflict)
		}
		if result.needDaemonReload != "yes" && result.needDaemonReload != "no" {
			return classifyResult{}, runtimeError(CodeConflict)
		}
		if result.dropInPaths != "" {
			return classifyResult{}, runtimeError(CodeConflict)
		}
		switch {
		case result.activeState == "active" && result.subState == "running":
			result.disposition = classifyLoaded
			result.steady = steadyRunning
		case result.activeState == "inactive" && result.subState == "dead":
			result.disposition = classifyLoaded
			result.steady = steadyOff
		case result.activeState == "failed" && result.subState == "failed":
			result.disposition = classifyLoaded
			result.steady = steadyFailed
		case result.activeState == "activating" ||
			result.activeState == "deactivating" ||
			result.activeState == "reloading":
			result.disposition = classifyTransient
			result.steady = steadyNone
		default:
			return classifyResult{}, runtimeError(CodeConflict)
		}
		return result, nil
	case "not-found":
		if value, present := fields["ActiveState"]; present && value != "inactive" {
			return classifyResult{}, runtimeError(CodeConflict)
		}
		if value, present := fields["SubState"]; present && value != "dead" {
			return classifyResult{}, runtimeError(CodeConflict)
		}
		if value, present := fields["UnitFileState"]; present && value != "" {
			return classifyResult{}, runtimeError(CodeConflict)
		}
		if value, present := fields["FragmentPath"]; present && value != "" {
			return classifyResult{}, runtimeError(CodeConflict)
		}
		if value, present := fields["NeedDaemonReload"]; present && value != "no" {
			return classifyResult{}, runtimeError(CodeConflict)
		}
		if value, present := fields["DropInPaths"]; present && value != "" {
			return classifyResult{}, runtimeError(CodeConflict)
		}
		result.disposition = classifyNotFound
		result.steady = steadyNone
		return result, nil
	default:
		return classifyResult{}, runtimeError(CodeConflict)
	}
}

func parseVerifySnapshotFields(
	base classifyResult,
	fields map[string]string,
) (verifySnapshot, error) {
	snapshot := verifySnapshot{classifyResult: base}
	if value, present := fields["Result"]; present {
		if value != "" && !validResultCode(value) {
			return verifySnapshot{}, runtimeError(CodeConflict)
		}
		snapshot.result = value
	}
	numeric := []struct {
		key    string
		target *uint64
	}{
		{"ExecMainCode", &snapshot.execMainCode},
		{"ExecMainStatus", &snapshot.execMainStatus},
		{"MainPID", &snapshot.mainPID},
		{"NRestarts", &snapshot.nRestarts},
	}
	for _, field := range numeric {
		value, present := fields[field.key]
		if !present || value == "" {
			continue
		}
		if len(value) > maxNumericFieldLength || !allDigits(value) {
			return verifySnapshot{}, runtimeError(CodeConflict)
		}
		parsed, err := strconv.ParseUint(value, 10, 64)
		if err != nil {
			return verifySnapshot{}, runtimeError(CodeConflict)
		}
		*field.target = parsed
	}
	switch base.steady {
	case steadyRunning:
		if snapshot.result != "" && snapshot.result != "success" {
			return verifySnapshot{}, runtimeError(CodeConflict)
		}
	case steadyFailed:
		if snapshot.result == "" {
			return verifySnapshot{}, runtimeError(CodeConflict)
		}
	}
	return snapshot, nil
}

func validResultCode(value string) bool {
	if len(value) == 0 || len(value) > maxResultCodeLength {
		return false
	}
	for index := 0; index < len(value); index++ {
		character := value[index]
		if character >= 'a' && character <= 'z' {
			continue
		}
		if character >= '0' && character <= '9' {
			continue
		}
		if index > 0 && character == '-' {
			continue
		}
		return false
	}
	return true
}

func allDigits(value string) bool {
	for index := 0; index < len(value); index++ {
		if value[index] < '0' || value[index] > '9' {
			return false
		}
	}
	return len(value) > 0
}

// operationState is the shared pre-mutation state every mutating operation
// binds before writing anything.
type operationState struct {
	tree            *homeTree
	classification  classifyResult
	unit            unitInspection
	linkPresent     bool
	recoveredReload bool
}

func (adapter *Adapter) beginMutation(
	ctx context.Context,
	homeFD int,
	preflight func(context.Context, int, *operationState) error,
) (*operationState, error) {
	tree, err := adapter.openTree(ctx, homeFD, false)
	if err != nil {
		return nil, err
	}
	state := &operationState{tree: tree}
	classification, err := adapter.classifyConverged(ctx, statusConvergenceDeadline)
	if err != nil {
		tree.close()
		return nil, err
	}
	if err := adapter.bindOperationState(ctx, state, classification); err != nil {
		tree.close()
		return nil, err
	}
	if preflight != nil {
		if err := preflight(ctx, homeFD, state); err != nil {
			tree.close()
			return nil, err
		}
	}
	if classification.disposition == classifyLoaded &&
		classification.needDaemonReload == "yes" &&
		state.unit.presence == unitExact {
		// The bounded recovery reload is the only mutation that may precede the
		// operation. It runs after every fail-closed disk, identity, foreign and
		// operation-specific preflight check, and only when the canonical unit is
		// still on disk; the stale-ours shape (manager loaded, unit absent) stays
		// untouched for the operation-specific policy.
		if err := adapter.daemonReload(ctx); err != nil {
			tree.close()
			return nil, err
		}
		classification, err = adapter.classifyConverged(ctx, statusConvergenceDeadline)
		if err != nil {
			tree.close()
			return nil, err
		}
		if classification.disposition == classifyLoaded &&
			classification.needDaemonReload == "yes" {
			tree.close()
			return nil, runtimeError(CodeUncertain)
		}
		state.recoveredReload = true
		if err := adapter.bindOperationState(ctx, state, classification); err != nil {
			tree.close()
			return nil, err
		}
	}
	return state, nil
}

// bindOperationState re-runs every fail-closed disk, identity, foreign and
// enablement check against the given classification before any mutation.
func (adapter *Adapter) bindOperationState(
	ctx context.Context,
	state *operationState,
	classification classifyResult,
) error {
	if err := requireNoDropInNamespace(state.tree.userFD); err != nil {
		return err
	}
	state.classification = classification
	unit, err := adapter.inspectUnit(ctx, state.tree)
	if err != nil {
		return err
	}
	state.unit = unit
	linkPresent, err := adapter.inspectWants(ctx, state.tree)
	if err != nil {
		return err
	}
	state.linkPresent = linkPresent
	if classification.disposition == classifyLoaded {
		if err := adapter.requireCanonicalFragment(classification); err != nil {
			return err
		}
		if err := crossCheckEnablement(classification, linkPresent); err != nil {
			return err
		}
	}
	if classification.disposition == classifyNotFound &&
		unit.presence == unitAbsent && linkPresent {
		return runtimeError(CodeConflict)
	}
	return nil
}

func (state *operationState) close() {
	if state == nil {
		return
	}
	state.tree.close()
}

func (adapter *Adapter) installLocked(ctx context.Context, homeFD int) (Result, error) {
	state, err := adapter.beginMutation(ctx, homeFD, adapter.installPreflight)
	if err != nil {
		return Result{}, err
	}
	defer state.close()
	if err := adapter.validateBinary(ctx, homeFD); err != nil {
		return Result{}, err
	}
	classification := state.classification
	switch classification.disposition {
	case classifyLoaded:
		if state.unit.presence == unitAbsent {
			return Result{}, runtimeError(CodeConflict)
		}
		if !state.recoveredReload &&
			classification.steady == steadyRunning &&
			classification.unitFileState == "enabled" &&
			classification.needDaemonReload == "no" {
			stable, stableErr := adapter.confirmRunningStable(ctx)
			if stableErr != nil {
				return Result{}, stableErr
			}
			if stable {
				return Result{Outcome: OutcomeAlreadyInstalled}, nil
			}
		}
	case classifyNotFound:
	default:
		return Result{}, runtimeError(CodeConflict)
	}
	published := false
	if state.unit.presence == unitAbsent {
		if state.tree.userFD < 0 {
			state.tree.close()
			state.tree, err = adapter.openTree(ctx, homeFD, true)
			if err != nil {
				return Result{}, err
			}
		}
		if err := adapter.publishUnit(ctx, state.tree); err != nil {
			return Result{}, err
		}
		published = true
	}
	if !state.recoveredReload || published {
		if err := adapter.daemonReload(ctx); err != nil {
			return Result{}, err
		}
	}
	if err := adapter.enableUnit(ctx, state.tree); err != nil {
		return Result{}, err
	}
	if err := adapter.startUntilRunning(ctx); err != nil {
		return Result{}, err
	}
	final, err := adapter.classifyConverged(ctx, statusConvergenceDeadline)
	if err != nil {
		return Result{}, err
	}
	if final.disposition != classifyLoaded {
		return Result{}, runtimeError(CodeUncertain)
	}
	if err := adapter.requireCanonicalFragment(final); err != nil {
		return Result{}, err
	}
	finalLink, err := adapter.inspectWants(ctx, state.tree)
	if err != nil {
		return Result{}, err
	}
	if err := crossCheckEnablement(final, finalLink); err != nil {
		return Result{}, err
	}
	if final.steady != steadyRunning || final.unitFileState != "enabled" ||
		final.needDaemonReload != "no" {
		return Result{}, runtimeError(CodeUncertain)
	}
	return Result{Outcome: OutcomeInstalled}, nil
}

// installPreflight rejects a missing, unadmitted or unsafe ExecStart target and
// path before any mutation, including the bounded NeedDaemonReload recovery.
func (adapter *Adapter) installPreflight(
	ctx context.Context,
	homeFD int,
	state *operationState,
) error {
	if state == nil {
		return runtimeError(CodeInvalid)
	}
	if _, err := buildUnitFile(adapter.home, adapter.binaryPath); err != nil {
		return err
	}
	return adapter.validateBinary(ctx, homeFD)
}

func (adapter *Adapter) startLocked(ctx context.Context, homeFD int) (Result, error) {
	state, err := adapter.beginMutation(ctx, homeFD, nil)
	if err != nil {
		return Result{}, err
	}
	defer state.close()
	classification := state.classification
	switch classification.disposition {
	case classifyLoaded:
		if state.unit.presence != unitExact {
			return Result{}, runtimeError(CodeConflict)
		}
		if classification.steady == steadyRunning {
			stable, stableErr := adapter.confirmRunningStable(ctx)
			if stableErr != nil {
				return Result{}, stableErr
			}
			if stable {
				return Result{Outcome: OutcomeAlreadyRunning}, nil
			}
		}
	case classifyNotFound:
		if state.unit.presence == unitAbsent {
			return Result{}, runtimeError(CodeUnavailable)
		}
		if err := adapter.daemonReload(ctx); err != nil {
			return Result{}, err
		}
		classification, err = adapter.classifyConverged(ctx, statusConvergenceDeadline)
		if err != nil {
			return Result{}, err
		}
		if classification.disposition != classifyLoaded {
			return Result{}, runtimeError(CodeConflict)
		}
		if err := adapter.requireCanonicalFragment(classification); err != nil {
			return Result{}, err
		}
		linkPresent, linkErr := adapter.inspectWants(ctx, state.tree)
		if linkErr != nil {
			return Result{}, linkErr
		}
		if err := crossCheckEnablement(classification, linkPresent); err != nil {
			return Result{}, err
		}
		if classification.steady == steadyRunning {
			stable, stableErr := adapter.confirmRunningStable(ctx)
			if stableErr != nil {
				return Result{}, stableErr
			}
			if stable {
				return Result{Outcome: OutcomeAlreadyRunning}, nil
			}
		}
	default:
		return Result{}, runtimeError(CodeConflict)
	}
	if err := adapter.startUntilRunning(ctx); err != nil {
		return Result{}, err
	}
	return Result{Outcome: OutcomeStarted}, nil
}

func (adapter *Adapter) stopLocked(ctx context.Context, homeFD int) (Result, error) {
	state, err := adapter.beginMutation(ctx, homeFD, nil)
	if err != nil {
		return Result{}, err
	}
	defer state.close()
	switch state.classification.disposition {
	case classifyNotFound:
		return Result{Outcome: OutcomeAlreadyStopped}, nil
	case classifyLoaded:
		if state.unit.presence != unitExact {
			return Result{}, runtimeError(CodeConflict)
		}
	default:
		return Result{}, runtimeError(CodeConflict)
	}
	if state.classification.steady == steadyOff ||
		state.classification.steady == steadyFailed {
		return Result{Outcome: OutcomeAlreadyStopped}, nil
	}
	if err := adapter.stopUntilNotRunning(ctx); err != nil {
		return Result{}, err
	}
	return Result{Outcome: OutcomeStopped}, nil
}

func (adapter *Adapter) restartLocked(ctx context.Context, homeFD int) (Result, error) {
	state, err := adapter.beginMutation(ctx, homeFD, nil)
	if err != nil {
		return Result{}, err
	}
	defer state.close()
	if state.classification.disposition != classifyLoaded ||
		state.unit.presence != unitExact ||
		state.classification.steady != steadyRunning {
		return Result{}, runtimeError(CodeUnavailable)
	}
	stable, prevPID, stableErr := adapter.confirmRunningStablePID(ctx)
	if stableErr != nil {
		return Result{}, stableErr
	}
	if !stable {
		return Result{}, runtimeError(CodeUnavailable)
	}
	deadlineCtx, cancel := context.WithTimeout(ctx, startConvergenceDeadline)
	defer cancel()
	mutationErr := adapter.runMutation(
		deadlineCtx,
		systemctlUserFlag,
		systemctlRestartCommand,
		UnitName,
	)
	if err := adapter.observeRunningWithPreviousPID(deadlineCtx, mutationErr, prevPID); err != nil {
		return Result{}, err
	}
	return Result{Outcome: OutcomeRestarted}, nil
}

func (adapter *Adapter) uninstallLocked(ctx context.Context, homeFD int) (Result, error) {
	state, err := adapter.beginMutation(ctx, homeFD, nil)
	if err != nil {
		return Result{}, err
	}
	defer state.close()
	classification := state.classification
	switch classification.disposition {
	case classifyNotFound:
		if state.unit.presence == unitAbsent {
			return Result{Outcome: OutcomeAlreadyUninstalled}, nil
		}
		if err := adapter.disableUnit(ctx, state.tree); err != nil {
			return Result{}, err
		}
		if err := adapter.removeUnit(ctx, state.tree); err != nil {
			return Result{}, err
		}
		if err := adapter.daemonReload(ctx); err != nil {
			return Result{}, err
		}
	case classifyLoaded:
		if state.unit.presence == unitAbsent {
			verify, verifyErr := adapter.readVerifySnapshot(ctx)
			if verifyErr != nil {
				return Result{}, classifyWaitError(ctx, verifyErr)
			}
			recoverable := verify.steady == steadyOff &&
				verify.unitFileState == "disabled" &&
				verify.dropInPaths == "" &&
				verify.mainPID == 0 &&
				!state.linkPresent
			if !recoverable {
				return Result{}, runtimeError(CodeConflict)
			}
			if err := adapter.daemonReload(ctx); err != nil {
				return Result{}, err
			}
		} else {
			preRemovalFailed := classification.steady == steadyFailed
			if classification.steady == steadyRunning {
				if err := adapter.stopUntilNotRunning(ctx); err != nil {
					return Result{}, err
				}
			}
			if preRemovalFailed {
				if err := adapter.resetFailed(ctx); err != nil {
					return Result{}, err
				}
			}
			if err := adapter.disableUnit(ctx, state.tree); err != nil {
				return Result{}, err
			}
			if err := adapter.removeUnit(ctx, state.tree); err != nil {
				return Result{}, err
			}
			if err := adapter.daemonReload(ctx); err != nil {
				return Result{}, err
			}
		}
	default:
		return Result{}, runtimeError(CodeConflict)
	}
	final, err := adapter.classifyConverged(ctx, statusConvergenceDeadline)
	if err != nil {
		return Result{}, err
	}
	if final.disposition != classifyNotFound {
		return Result{}, runtimeError(CodeConflict)
	}
	finalUnit, err := adapter.inspectUnit(ctx, state.tree)
	if err != nil {
		return Result{}, err
	}
	if finalUnit.presence != unitAbsent {
		return Result{}, runtimeError(CodeUncertain)
	}
	finalLink, err := adapter.inspectWants(ctx, state.tree)
	if err != nil {
		return Result{}, err
	}
	if finalLink {
		return Result{}, runtimeError(CodeUncertain)
	}
	return Result{Outcome: OutcomeUninstalled}, nil
}

func (adapter *Adapter) composeStatus(ctx context.Context, homeFD int) (StatusReport, error) {
	tree, err := adapter.openTree(ctx, homeFD, false)
	if err != nil {
		return StatusReport{}, err
	}
	defer tree.close()
	classification, err := adapter.classifyConverged(ctx, statusConvergenceDeadline)
	if err != nil {
		return StatusReport{}, err
	}
	if classification.disposition == classifyLoaded &&
		classification.needDaemonReload == "yes" {
		return StatusReport{}, runtimeError(CodeUncertain)
	}
	unit, linkPresent, err := adapter.inspectServiceFiles(ctx, tree)
	if err != nil {
		return StatusReport{}, err
	}
	report := StatusReport{}
	switch classification.disposition {
	case classifyNotFound:
		if unit.presence == unitExact {
			report.Lifecycle = StatusInstalledNotLoaded
			if linkPresent {
				report.Enablement = EnablementEnabled
			} else {
				report.Enablement = EnablementDisabled
			}
			return report, nil
		}
		if linkPresent {
			return StatusReport{}, runtimeError(CodeConflict)
		}
		report.Lifecycle = StatusNotInstalled
		report.Enablement = EnablementDisabled
		return report, nil
	case classifyLoaded:
		if err := adapter.requireCanonicalFragment(classification); err != nil {
			return StatusReport{}, err
		}
		if unit.presence != unitExact {
			return StatusReport{}, runtimeError(CodeConflict)
		}
		if err := crossCheckEnablement(classification, linkPresent); err != nil {
			return StatusReport{}, err
		}
		if classification.steady == steadyRunning {
			report.Lifecycle = StatusInstalledLoadedRunning
		} else {
			report.Lifecycle = StatusInstalledLoadedNotRunning
		}
		if classification.unitFileState == "enabled" {
			report.Enablement = EnablementEnabled
		} else {
			report.Enablement = EnablementDisabled
		}
		return report, nil
	default:
		return StatusReport{}, runtimeError(CodeConflict)
	}
}

// inspectServiceFiles shares the exact on-disk proof with offline diagnostics.
func (adapter *Adapter) inspectServiceFiles(ctx context.Context, tree *homeTree) (unitInspection, bool, error) {
	if err := requireNoDropInNamespace(tree.userFD); err != nil {
		return unitInspection{}, false, err
	}
	unit, err := adapter.inspectUnit(ctx, tree)
	if err != nil {
		return unitInspection{}, false, err
	}
	linkPresent, err := adapter.inspectWants(ctx, tree)
	return unit, linkPresent, err
}

func (adapter *Adapter) startUntilRunning(ctx context.Context) error {
	deadlineCtx, cancel := context.WithTimeout(ctx, startConvergenceDeadline)
	defer cancel()
	classification, err := adapter.classifyConverged(deadlineCtx, startConvergenceDeadline)
	if err != nil {
		return err
	}
	if classification.steady == steadyRunning {
		stable, stableErr := adapter.confirmRunningStable(deadlineCtx)
		if stableErr != nil {
			return stableErr
		}
		if stable {
			return nil
		}
	}
	if classification.steady == steadyFailed {
		if err := adapter.resetFailed(deadlineCtx); err != nil {
			return err
		}
	}
	mutationErr := adapter.runMutation(
		deadlineCtx,
		systemctlUserFlag,
		systemctlStartCommand,
		UnitName,
	)
	return adapter.observeRunning(deadlineCtx, mutationErr)
}

// confirmRunningStable proves a steady running state only after observing the
// full stability window and confirming it with a final verify snapshot: the
// same non-zero MainPID and the same NRestarts must hold across the window and
// at the end. The window starts with the baseline snapshot, so retrying
// unmeasurable readings can never shorten it: success requires that baseline,
// the completed window and a successful final snapshot. Precise parser and
// state failures keep their own class, an unmeasurable final snapshot yields
// runtime_uncertain, and a parent deadline that cannot fit the full window
// after the baseline yields runtime_uncertain instead of a proof.
func (adapter *Adapter) confirmRunningStable(ctx context.Context) (bool, error) {
	stable, _, err := adapter.confirmRunningStablePID(ctx)
	return stable, err
}

func (adapter *Adapter) confirmRunningStablePID(ctx context.Context) (bool, uint64, error) {
	window := adapter.stabilityWindow
	if window <= 0 {
		window = startStabilityWindow
	}
	var baseline verifySnapshot
	for {
		snapshot, err := adapter.readVerifySnapshot(ctx)
		if err == nil {
			if snapshot.steady != steadyRunning || snapshot.mainPID == 0 {
				return false, 0, nil
			}
			baseline = snapshot
			break
		}
		var typed *Error
		if errors.As(err, &typed) {
			return false, 0, classifyWaitError(ctx, err)
		}
		if ctx.Err() != nil {
			return false, 0, classifyWaitError(ctx, err)
		}
		if err := adapter.waitForRuntimeStatus(ctx); err != nil {
			var typedWait *Error
			if errors.As(err, &typedWait) {
				return false, 0, classifyWaitError(ctx, err)
			}
			if ctx.Err() != nil {
				return false, 0, classifyWaitError(ctx, err)
			}
			pauseBriefly(ctx)
		}
	}
	windowCtx, cancel := context.WithTimeout(ctx, window)
	defer cancel()
	for {
		snapshot, err := adapter.readVerifySnapshot(windowCtx)
		if err == nil {
			if snapshot.steady != steadyRunning || snapshot.mainPID == 0 ||
				snapshot.mainPID != baseline.mainPID ||
				snapshot.nRestarts != baseline.nRestarts {
				return false, 0, nil
			}
		} else {
			var typed *Error
			if errors.As(err, &typed) {
				return false, 0, classifyWaitError(ctx, err)
			}
			if ctx.Err() != nil {
				return false, 0, classifyWaitError(ctx, err)
			}
		}
		if err := adapter.waitForRuntimeStatus(windowCtx); err != nil {
			var typed *Error
			if errors.As(err, &typed) {
				return false, 0, classifyWaitError(ctx, err)
			}
			if ctx.Err() != nil {
				return false, 0, classifyWaitError(ctx, err)
			}
			if windowCtx.Err() != nil {
				break
			}
			pauseBriefly(windowCtx)
		}
	}
	if ctx.Err() != nil {
		// The parent deadline could not fit the full window after the baseline.
		return false, 0, classifyWaitError(ctx, ctx.Err())
	}
	final, err := adapter.readVerifySnapshot(ctx)
	if err != nil {
		return false, 0, classifyWaitError(ctx, err)
	}
	if final.steady != steadyRunning || final.mainPID == 0 ||
		final.mainPID != baseline.mainPID ||
		final.nRestarts != baseline.nRestarts {
		return false, 0, nil
	}
	return true, final.mainPID, nil
}

func (adapter *Adapter) observeRunning(ctx context.Context, mutationErr error) error {
	return adapter.observeRunningWithPreviousPID(ctx, mutationErr, 0)
}

func (adapter *Adapter) observeRunningWithPreviousPID(ctx context.Context, mutationErr error, prevPID uint64) error {
	for {
		snapshot, err := adapter.readVerifySnapshot(ctx)
		if err == nil {
			switch snapshot.steady {
			case steadyRunning:
				stable, observedPID, stableErr := adapter.confirmRunningStablePID(ctx)
				if stableErr != nil {
					if mutationErr != nil {
						return mutationErr
					}
					return stableErr
				}
				if stable {
					if mutationErr != nil && prevPID > 0 && observedPID == prevPID {
						return mutationErr
					}
					return nil
				}
			case steadyFailed:
				return runtimeError(CodeCommandFailed)
			default:
				if snapshot.disposition != classifyTransient {
					if mutationErr != nil {
						return mutationErr
					}
					return runtimeError(CodeCommandFailed)
				}
			}
		} else {
			var typed *Error
			switch {
			case errors.As(err, &typed):
				if mutationErr != nil {
					return mutationErr
				}
				return err
			case mutationErr != nil:
				return mutationErr
			case ctx.Err() != nil:
				return classifyWaitError(ctx, err)
			}
		}
		if err := adapter.waitForRuntimeStatus(ctx); err != nil {
			if mutationErr != nil {
				return mutationErr
			}
			var typed *Error
			if errors.As(err, &typed) {
				return classifyWaitError(ctx, err)
			}
			if ctx.Err() != nil {
				return classifyWaitError(ctx, err)
			}
			pauseBriefly(ctx)
		}
	}
}

func (adapter *Adapter) stopUntilNotRunning(ctx context.Context) error {
	deadline := time.Now().Add(stopConvergenceDeadline)
	deadlineCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	classification, err := adapter.classifyConverged(ctx, time.Until(deadline))
	if err != nil {
		if errors.Is(ctx.Err(), context.Canceled) {
			return context.Canceled
		}
		var typed *Error
		if errors.As(err, &typed) {
			return err
		}
		if ctx.Err() != nil || deadlineCtx.Err() != nil {
			return runtimeError(CodeUncertain)
		}
		return err
	}
	if classification.steady == steadyOff || classification.steady == steadyFailed {
		if errors.Is(ctx.Err(), context.Canceled) {
			return context.Canceled
		}
		return nil
	}
	if err := adapter.runMutation(
		deadlineCtx,
		systemctlUserFlag,
		systemctlStopCommand,
		UnitName,
	); err != nil {
		if errors.Is(ctx.Err(), context.Canceled) {
			return context.Canceled
		}
		var typed *Error
		if errors.As(err, &typed) {
			return err
		}
		if ctx.Err() != nil || deadlineCtx.Err() != nil {
			return runtimeError(CodeUncertain)
		}
		return err
	}
	for {
		snapshot, err := adapter.readVerifySnapshot(deadlineCtx)
		if err == nil {
			if snapshot.steady == steadyOff || snapshot.steady == steadyFailed {
				if errors.Is(ctx.Err(), context.Canceled) {
					return context.Canceled
				}
				return nil
			}
		} else {
			if errors.Is(ctx.Err(), context.Canceled) {
				return context.Canceled
			}
			var typed *Error
			if errors.As(err, &typed) {
				return err
			}
			if ctx.Err() != nil || deadlineCtx.Err() != nil {
				return runtimeError(CodeUncertain)
			}
		}
		if err := adapter.waitForRuntimeStatus(deadlineCtx); err != nil {
			if errors.Is(ctx.Err(), context.Canceled) {
				return context.Canceled
			}
			var typed *Error
			if errors.As(err, &typed) {
				return err
			}
			if ctx.Err() != nil || deadlineCtx.Err() != nil {
				return runtimeError(CodeUncertain)
			}
			pauseBriefly(deadlineCtx)
		}
	}
}
