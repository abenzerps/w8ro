package lifecycle

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/abenzerps/w8ro/internal/localfs"
	"golang.org/x/sys/unix"
)

const (
	PathBlockStart   = "# >>> w8ro >>>"
	PathBlockEnd     = "# <<< w8ro <<<"
	ShellPathBlock   = PathBlockStart + "\ncase \":${PATH-}:\" in\n*\":$HOME/.local/bin:\"*) ;;\n*) export PATH=\"$HOME/.local/bin${PATH:+:$PATH}\" ;;\nesac\n" + PathBlockEnd + "\n"
	FishPathBlock    = PathBlockStart + "\nif not contains -- \"$HOME/.local/bin\" $PATH\n    set -gx PATH \"$HOME/.local/bin\" $PATH\nend\n" + PathBlockEnd + "\n"
	FishPathFileName = "w8ro.fish"
	shellPathLine    = `export PATH="$HOME/.local/bin:$PATH"`
	fishPathLine     = `set -gx PATH "$HOME/.local/bin" $PATH`
)

// PathEnvironment is captured once by composition; it never falls back to the
// process environment. ZDOTDIRSet distinguishes an empty setting from absence.
type PathEnvironment struct {
	Shell, ZDOTDIR, ConfigHome, Path, Directory string
	ZDOTDIRSet                                  bool
	// GlobalZshenv inspects only global startup-file presence, never content.
	// Tests supply this dependency to avoid consulting host shell configuration.
	GlobalZshenv func(string) (bool, error)
	// updateFile is a per-installer fault seam; production uses localfs.
	updateFile func(context.Context, string, string, func([]byte, bool) ([]byte, error)) (bool, error)
}

type PathResult struct {
	Added, Manual, InProcessPath bool
	Source                       string
}

func (result PathResult) Next() string {
	if result.Manual {
		return "add the line above, then run 'w8ro'."
	}
	if result.Added || !result.InProcessPath {
		return "run 'source " + result.Source + "' then 'w8ro'."
	}
	return "run 'w8ro'."
}

func safePathText(text string) bool {
	return utf8.ValidString(text) && !strings.ContainsFunc(text, func(r rune) bool { return unicode.IsControl(r) || unicode.In(r, unicode.Cf) })
}

func absoluteShellPath(path string) bool {
	return filepath.IsAbs(path) && filepath.Clean(path) == path && safePathText(path) && !strings.ContainsFunc(path, unicode.IsSpace)
}

func startupExists(path string) (bool, error) {
	_, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return false, nil
	}
	return err == nil, err
}

func appendPathBlock(data []byte, exists, fish bool) ([]byte, error) {
	block := []byte(ShellPathBlock)
	if fish {
		block = []byte(FishPathBlock)
		if exists {
			if bytes.Equal(data, block) {
				return data, nil
			}
			return nil, errors.New("shell file conflict")
		}
		return block, nil
	}
	start, end := -1, -1
	offset := 0
	for _, line := range bytes.SplitAfter(data, []byte{'\n'}) {
		if bytes.Contains(line, []byte(PathBlockStart)) {
			if start >= 0 || !bytes.Equal(line, []byte(PathBlockStart+"\n")) {
				return nil, errors.New("shell marker conflict")
			}
			start = offset
		}
		if bytes.Contains(line, []byte(PathBlockEnd)) {
			if end >= 0 || !bytes.Equal(line, []byte(PathBlockEnd+"\n")) {
				return nil, errors.New("shell marker conflict")
			}
			end = offset + len(line)
		}
		offset += len(line)
	}
	if start >= 0 || end >= 0 {
		if start < 0 || end <= start || !bytes.Equal(data[start:end], block) {
			return nil, errors.New("shell block conflict")
		}
		return data, nil
	}
	out := bytes.Clone(data)
	if len(out) > 0 && out[len(out)-1] != '\n' {
		out = append(out, '\n')
	}
	return append(out, block...), nil
}

func displayPath(home, path string) string {
	if strings.HasPrefix(path, home+"/") {
		return "~/" + strings.TrimPrefix(path, home+"/")
	}
	return path
}

func sourcePath(home, path string) string {
	display := displayPath(home, path)
	if !strings.ContainsAny(display, " \t'\"`$;&|()<>*?[]{}!\\") {
		return display
	}
	// An absolute single-quoted operand avoids tilde expansion inside quotes.
	return "'" + strings.ReplaceAll(path, "'", "'\\''") + "'"
}

func (installer *Installer) preparePath(ctx context.Context) {
	env := installer.PathEnvironment
	result := PathResult{}
	canonical := filepath.Join(installer.Home, ".local", "bin")
	shadow, incomplete, member := inspectPath(env, canonical)
	result.InProcessPath = member
	shell := filepath.Base(env.Shell)
	line := shellPathLine
	if shell == "fish" {
		line = fishPathLine
	}
	manual := func(message string) {
		result.Manual = true
		installer.emit("warning", message)
		installer.emit("detail", line)
	}
	var targets []string
	createFrom := ""
	switch {
	case !absoluteShellPath(env.Shell) || (shell != "zsh" && shell != "bash" && shell != "fish"):
		manual("Could not configure PATH for this shell; add ~/.local/bin to PATH manually:")
	case shell == "zsh":
		directory := installer.Home
		if env.ZDOTDIRSet {
			directory = env.ZDOTDIR
		}
		known := absoluteShellPath(directory)
		global := env.GlobalZshenv
		if global == nil {
			global = startupExists
		}
		globals := []string{"/etc/zshenv"}
		if installer.Platform == "linux/amd64" {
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
			targets = []string{filepath.Join(directory, ".zshrc")}
		} else {
			manual("Could not determine the zsh startup file; add this line to it:")
		}
	case shell == "bash":
		login := filepath.Join(installer.Home, ".profile")
		for _, name := range []string{".bash_profile", ".bash_login", ".profile"} {
			path := filepath.Join(installer.Home, name)
			present, err := startupExists(path)
			if present || err != nil {
				login = path
				break
			}
		}
		targets = []string{login, filepath.Join(installer.Home, ".bashrc")}
	case shell == "fish":
		root := env.ConfigHome
		if root == "" {
			root = filepath.Join(installer.Home, ".config")
			createFrom = installer.Home
		} else {
			createFrom = root
		}
		if !filepath.IsAbs(root) || filepath.Clean(root) != root || !safePathText(root) {
			manual("Could not determine the fish configuration file; add this line to it:")
		} else {
			targets = []string{filepath.Join(root, "fish", "conf.d", FishPathFileName)}
		}
	}
	updateFile := env.updateFile
	if updateFile == nil {
		updateFile = localfs.UpdateLifecyclePath
	}
	configured := ""
	for _, target := range targets {
		if !safePathText(target) {
			manual("Could not configure PATH for this shell; add ~/.local/bin to PATH manually:")
			continue
		}
		added, err := updateFile(ctx, target, createFrom, func(data []byte, exists bool) ([]byte, error) { return appendPathBlock(data, exists, shell == "fish") })
		if added {
			configured = target
			result.Added = true
			result.Source = sourcePath(installer.Home, target)
			installer.emit("done", "Updated PATH in "+displayPath(installer.Home, target))
		}
		if ctx.Err() != nil {
			break
		}
		if added {
			continue
		}
		if err != nil {
			manual("Could not update " + displayPath(installer.Home, target) + "; add this line to it:")
			continue
		}
		configured = target
		installer.emit("done", "PATH already configured in "+displayPath(installer.Home, target))
	}
	if result.Source == "" && configured != "" {
		result.Source = sourcePath(installer.Home, configured)
	}
	if shadow {
		installer.emit("warning", "Another w8ro appears earlier in PATH; the shell may run it instead.")
	} else if incomplete {
		installer.emit("warning", "Could not fully inspect PATH; check which w8ro your shell runs.")
	}
	installer.PathResult = result
}

func inspectPath(env PathEnvironment, canonical string) (shadow, incomplete, member bool) {
	path := env.Path
	if path == "" {
		return false, false, false
	}
	truncated := false
	if len(path) > 64<<10 {
		path = path[:64<<10]
		truncated = true
		incomplete = true
	}
	entries := strings.Split(path, ":")
	if truncated {
		entries = entries[:len(entries)-1]
	}
	if len(entries) > 256 {
		entries = entries[:256]
		incomplete = true
	}
	installed, _ := os.Stat(filepath.Join(canonical, "w8ro"))
	for _, entry := range entries {
		if len(entry) > 4096 || !safePathText(entry) {
			incomplete = true
			continue
		}
		if !filepath.IsAbs(entry) {
			if !filepath.IsAbs(env.Directory) {
				incomplete = true
				continue
			}
			entry = filepath.Join(env.Directory, entry)
		}
		entry = filepath.Clean(entry)
		if entry == canonical {
			member = true
			return shadow, incomplete, member
		}
		candidate := filepath.Join(entry, "w8ro")
		info, err := os.Stat(candidate)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			incomplete = true
			continue
		}
		if info.Mode().IsRegular() && unix.Faccessat(unix.AT_FDCWD, candidate, unix.X_OK, unix.AT_EACCESS) == nil && (installed == nil || !os.SameFile(info, installed)) {
			shadow = true
		}
	}
	return shadow, incomplete, member
}
