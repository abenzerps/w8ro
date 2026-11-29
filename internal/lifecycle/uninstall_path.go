package lifecycle

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"path/filepath"
	"strings"

	"github.com/abenzerps/w8ro/internal/localfs"
)

func removePathBlock(data []byte, exists bool) ([]byte, error) {
	if !exists {
		return nil, nil
	}
	if _, err := appendPathBlock(data, true, false); err != nil {
		return nil, err
	}
	return bytes.Replace(data, []byte(ShellPathBlock), nil, 1), nil
}

func (remover *Uninstaller) removePath(ctx context.Context) error {
	env := remover.PathEnvironment
	var targets []string
	directory := remover.Home
	if env.ZDOTDIRSet {
		directory = env.ZDOTDIR
	}
	known := absoluteShellPath(directory)
	global := env.GlobalZshenv
	if global == nil {
		global = startupExists
	}
	globals := []string{"/etc/zshenv"}
	if remover.Platform == "linux/amd64" {
		globals = append(globals, "/etc/zsh/zshenv")
	}
	for _, path := range globals {
		present, err := global(path)
		if present || err != nil {
			known = false
		}
	}
	if known {
		present, err := startupExists(filepath.Join(directory, ".zshenv"))
		known = !present && err == nil
	}
	if known {
		targets = append(targets, filepath.Join(directory, ".zshrc"))
	} else {
		remover.emit("warning", "Could not determine the zsh startup configuration; remove the w8ro PATH entry manually.")
	}
	for _, name := range []string{".bash_profile", ".bash_login", ".profile", ".bashrc"} {
		targets = append(targets, filepath.Join(remover.Home, name))
	}
	fish := ""
	root := env.ConfigHome
	if root == "" {
		root = filepath.Join(remover.Home, ".config")
	}
	if filepath.IsAbs(root) && filepath.Clean(root) == root && safePathText(root) {
		fish = filepath.Join(root, "fish", "conf.d", FishPathFileName)
		targets = append(targets, fish)
	} else {
		remover.emit("warning", "Could not determine the fish startup configuration; remove the w8ro PATH entry manually.")
	}
	for _, path := range targets {
		if err := ctx.Err(); err != nil {
			return err
		}
		release := deferSignals(ctx)
		changed, err := remover.removePathFile(ctx, path, path == fish)
		release()
		if changed {
			remover.emit("done", "Removed PATH from "+displayPath(remover.Home, path))
		}
		if changed && err != nil {
			return uninstallFilesystemFailure(err)
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		remover.warnPathFailure(path, err)
		if err := remover.point("path:" + filepath.Base(path)); err != nil {
			return err
		}
	}
	return nil
}

func (remover *Uninstaller) removePathFile(ctx context.Context, path string, fish bool) (bool, error) {
	if !safePathText(path) || strings.ContainsRune(path, 0) {
		return false, errors.New("unsafe path")
	}
	if fish {
		return localfs.RemoveLifecyclePathFile(ctx, path, []byte(FishPathBlock))
	}
	return localfs.UpdateLifecyclePath(ctx, path, "", removePathBlock)
}

func (remover *Uninstaller) warnPathFailure(path string, err error) {
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		remover.emit("warning", "Kept changed or unsafe PATH configuration in "+displayPath(remover.Home, path)+"; remove the w8ro block manually.")
	}
}
