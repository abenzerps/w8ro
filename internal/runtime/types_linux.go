//go:build linux

package runtime

import (
	"errors"
	"path/filepath"
	"time"
)

// errSnapshotUnmeasurable marks a verify snapshot that could not be measured at
// the command boundary; it is a measurement failure, not a state verdict.
var errSnapshotUnmeasurable = errors.New("runtime_snapshot_unmeasurable")

const (
	SystemctlPath    = "/usr/bin/systemctl"
	UnitName         = "w8ro.service"
	wantsDirName     = "default.target.wants"
	dropInDirName    = UnitName + ".d"
	maxCommandOutput = 64 << 10
	maxUnitBytes     = 16 << 10
)

const (
	lockAcquireDeadline       = 5 * time.Second
	lockAcquireInterval       = 50 * time.Millisecond
	statusConvergenceDeadline = 5 * time.Second
	startConvergenceDeadline  = 15 * time.Second
	startStabilityWindow      = 1 * time.Second
	stopConvergenceDeadline   = 30 * time.Second
	convergenceInterval       = 50 * time.Millisecond
	reloadTimeout             = 2 * time.Second
	verifySnapshotTimeout     = 2 * time.Second
)

const (
	systemctlUserFlag            = "--user"
	systemctlShowCommand         = "show"
	systemctlDaemonReloadCommand = "daemon-reload"
	systemctlEnableCommand       = "enable"
	systemctlDisableCommand      = "disable"
	systemctlStartCommand        = "start"
	systemctlStopCommand         = "stop"
	systemctlRestartCommand      = "restart"
	systemctlResetFailedCommand  = "reset-failed"
	propertyFlagPrefix           = "--property="

	classifyPropertyList = "LoadState,ActiveState,SubState,UnitFileState,NeedDaemonReload,FragmentPath,DropInPaths"
	verifyPropertyList   = classifyPropertyList + ",Result,ExecMainCode,ExecMainStatus,MainPID,NRestarts"

	maxSnapshotLines       = 32
	maxPropertyValueLength = 1024
	maxResultCodeLength    = 32
	maxNumericFieldLength  = 20
)

func unitDirectoryPath(home string) string {
	return filepath.Join(home, ".config", "systemd", "user")
}

func unitFilePath(home string) string {
	return filepath.Join(unitDirectoryPath(home), UnitName)
}

func wantsDirectoryPath(home string) string {
	return filepath.Join(unitDirectoryPath(home), wantsDirName)
}

func wantsEntryPath(home string) string {
	return filepath.Join(wantsDirectoryPath(home), UnitName)
}
