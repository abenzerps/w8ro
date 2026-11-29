package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/abenzerps/w8ro/internal/productchannel"
	"github.com/abenzerps/w8ro/internal/semver"
	"golang.org/x/sys/unix"
)

type signOptions struct {
	channel, version, minimum, darwin, linux, root, notesURL, output string
	previousStable, previousRC                                       string
	firstStable, firstRC, stableOnly, backup, approveMajor           bool
	validFor                                                         time.Duration
	notices                                                          []string
}

type onceStringFlag struct {
	target *string
	set    bool
}

func (f *onceStringFlag) String() string {
	if f.target == nil {
		return ""
	}
	return *f.target
}

func (f *onceStringFlag) Set(value string) error {
	if f.set {
		return fmt.Errorf("duplicate flag")
	}
	f.set = true
	*f.target = value
	return nil
}

type onceBoolFlag struct {
	target *bool
	set    bool
}

func (f *onceBoolFlag) String() string {
	if f.target == nil || !*f.target {
		return "false"
	}
	return "true"
}

func (f *onceBoolFlag) Set(value string) error {
	if f.set {
		return fmt.Errorf("duplicate flag")
	}
	parsed, err := strconv.ParseBool(value)
	if err != nil {
		return err
	}
	f.set = true
	*f.target = parsed
	return nil
}

func (f *onceBoolFlag) IsBoolFlag() bool { return true }

type onceDurationFlag struct {
	target *time.Duration
	set    bool
}

func (f *onceDurationFlag) String() string {
	if f.target == nil {
		return "0s"
	}
	return f.target.String()
}

func (f *onceDurationFlag) Set(value string) error {
	if f.set {
		return fmt.Errorf("duplicate flag")
	}
	parsed, err := time.ParseDuration(value)
	if err != nil {
		return err
	}
	f.set = true
	*f.target = parsed
	return nil
}

func parseSign(args []string) (signOptions, error) {
	var o signOptions
	flags := flag.NewFlagSet("sign", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	for name, destination := range map[string]*string{
		"channel": &o.channel, "version": &o.version, "minimum-version": &o.minimum,
		"darwin-arm64": &o.darwin, "linux-amd64": &o.linux, "artifact-root": &o.root,
		"notes-url": &o.notesURL, "output-dir": &o.output,
		"previous-stable": &o.previousStable, "previous-rc": &o.previousRC,
	} {
		flags.Var(&onceStringFlag{target: destination}, name, "")
	}
	for name, destination := range map[string]*bool{
		"first-stable": &o.firstStable, "first-rc": &o.firstRC, "stable-only": &o.stableOnly,
		"backup": &o.backup, "approve-major-increase": &o.approveMajor,
	} {
		flags.Var(&onceBoolFlag{target: destination}, name, "")
	}
	flags.Var(&onceDurationFlag{target: &o.validFor}, "valid-for", "")
	flags.Func("notice", "", func(value string) error {
		if len(o.notices) >= 3 {
			return fmt.Errorf("too many notices")
		}
		o.notices = append(o.notices, value)
		return nil
	})
	if err := flags.Parse(args); err != nil || flags.NArg() != 0 {
		return signOptions{}, failure("invalid arguments", err)
	}
	if err := o.validate(); err != nil {
		return signOptions{}, err
	}
	return o, nil
}

func (o signOptions) validate() error {
	if (o.channel != "stable" && o.channel != "rc") || !semver.IsRelease(o.version) || !semver.IsRelease(o.minimum) ||
		o.validFor <= 0 || o.validFor > 720*time.Hour || len(o.notices) > 3 ||
		o.darwin == "" || o.linux == "" || o.notesURL == "" || o.output == "" {
		return failure("invalid signing options", nil)
	}
	if strings.Contains(o.version, "-") {
		if o.channel != "rc" || o.stableOnly || o.firstStable || o.previousStable != "" {
			return failure("prereleases require only rc history", nil)
		}
		if o.firstRC == (o.previousRC != "") {
			return failure("exactly one rc history source is required", nil)
		}
		return nil
	}
	if o.channel != "stable" {
		return failure("final releases require stable channel", nil)
	}
	if o.stableOnly {
		if o.firstStable || o.previousStable == "" || o.firstRC || o.previousRC == "" {
			return failure("stable-only signing requires previous stable and rc history", nil)
		}
		return nil
	}
	if o.firstRC == (o.previousRC != "") {
		return failure("exactly one rc history source is required", nil)
	}
	if o.firstStable == (o.previousStable != "") {
		return failure("exactly one stable history source is required", nil)
	}
	return nil
}

func artifactFromFile(path, address string) (productchannel.Artifact, error) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return productchannel.Artifact{}, failure("artifact unavailable", err)
	}
	file := os.NewFile(uintptr(fd), path)
	defer func() { _ = file.Close() }()
	return artifactFromOpenFile(file, address)
}

func artifactFromOpenFile(file *os.File, address string) (productchannel.Artifact, error) {
	return artifactFromOpenFileWithStat(file, address, unix.Fstat)
}

func artifactFromOpenFileWithStat(
	file *os.File,
	address string,
	fstat func(int, *unix.Stat_t) error,
) (productchannel.Artifact, error) {
	if fstat == nil {
		fstat = unix.Fstat
	}
	fd := int(file.Fd())
	var before unix.Stat_t
	if err := fstat(fd, &before); err != nil || before.Mode&unix.S_IFMT != unix.S_IFREG || before.Size < 1 || before.Size > 128<<20 {
		return productchannel.Artifact{}, failure("invalid artifact file", err)
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return productchannel.Artifact{}, failure("artifact read failed", err)
	}
	if err := rejectTestArtifact(file); err != nil {
		return productchannel.Artifact{}, err
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return productchannel.Artifact{}, failure("artifact read failed", err)
	}
	hash := sha256.New()
	n, err := io.Copy(hash, io.LimitReader(file, (128<<20)+1))
	if err != nil {
		return productchannel.Artifact{}, failure("artifact read failed", err)
	}
	var after unix.Stat_t
	if err := fstat(fd, &after); err != nil || n != before.Size || !sameRegularStat(before, after) {
		return productchannel.Artifact{}, failure("artifact changed during read", err)
	}
	artifact := productchannel.Artifact{URL: address, Size: n}
	copy(artifact.SHA256[:], hash.Sum(nil))
	return artifact, nil
}

func artifactRoot(root string) (string, error) {
	parsed, err := url.Parse(root)
	if err != nil || parsed.Scheme != "https" || parsed.Hostname() == "" || parsed.User != nil || parsed.Opaque != "" ||
		strings.ContainsAny(root, "?#%") {
		return "", failure("invalid artifact root", err)
	}
	for _, segment := range strings.Split(parsed.Path, "/") {
		if segment == "." || segment == ".." {
			return "", failure("invalid artifact root", nil)
		}
	}
	return strings.TrimRight(root, "/"), nil
}

func artifactURL(root, version, name string) string { return root + "/" + version + "/" + name }

func previousChannel(path, channel string, now time.Time, pins [][32]byte) (productchannel.Verified, error) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return productchannel.Verified{}, failure("previous channel unavailable", err)
	}
	file := os.NewFile(uintptr(fd), path)
	defer func() { _ = file.Close() }()
	stat, err := file.Stat()
	if err != nil || !stat.Mode().IsRegular() || stat.Size() > 16384 {
		return productchannel.Verified{}, failure("invalid previous channel", err)
	}
	raw, err := io.ReadAll(io.LimitReader(file, 16385))
	if err != nil || len(raw) > 16384 {
		return productchannel.Verified{}, failure("previous channel read failed", err)
	}
	verified, reason := productchannel.Verify(raw, channel, productchannel.Floor{}, now, pins)
	if reason == productchannel.Expired {
		var timestamp struct {
			Issued int64 `json:"issued"`
		}
		if err := json.Unmarshal(raw, &timestamp); err != nil {
			return productchannel.Verified{}, failure("invalid previous channel", err)
		}
		verified, reason = productchannel.Verify(raw, channel, productchannel.Floor{}, time.Unix(timestamp.Issued, 0), pins)
	}
	if reason != "" {
		return productchannel.Verified{}, failure("previous channel verification failed", nil)
	}
	return verified, nil
}

type channelOutput struct {
	name     string
	raw      []byte
	prepared *preparedFile
}

func signChannels(cfg configuration, o signOptions, output io.Writer) error {
	if err := o.validate(); err != nil {
		return err
	}
	if len(cfg.pins) == 0 || len(cfg.pins) > 2 || (len(cfg.pins) == 2 && cfg.pins[0] == cfg.pins[1]) {
		return failure("valid signing pins are required", nil)
	}
	rootURL, err := artifactRoot(o.root)
	if err != nil {
		return err
	}
	darwin, err := artifactFromFile(o.darwin, artifactURL(rootURL, o.version, "w8ro-darwin-arm64"))
	if err != nil {
		return err
	}
	linux, err := artifactFromFile(o.linux, artifactURL(rootURL, o.version, "w8ro-linux-amd64"))
	if err != nil {
		return err
	}
	dir, err := openDirectory(o.output)
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	var stat unix.Stat_t
	if unix.Fstat(int(dir.Fd()), &stat) != nil || stat.Uid != uint32(os.Geteuid()) { //nolint:gosec // Native UID conversion.
		return failure("unsafe output directory", nil)
	}
	channels := []string{"rc"}
	if o.stableOnly {
		channels = []string{"stable"}
	} else if !strings.Contains(o.version, "-") {
		channels = append(channels, "stable")
	}
	if err := signingInstallerInventory(o, rootURL, darwin, linux); err != nil {
		return err
	}
	now := cfg.now()
	if o.stableOnly {
		verifiedRC, err := previousChannel(o.previousRC, "rc", now, cfg.pins)
		if err != nil {
			return err
		}
		currentVersion, err := semver.Parse(o.version)
		if err != nil {
			return failure("invalid signing options", err)
		}
		previousRCVersion, err := semver.Parse(verifiedRC.Version())
		if err != nil {
			return failure("previous channel verification failed", err)
		}
		if semver.Compare(currentVersion, previousRCVersion) >= 0 {
			return failure("stable_only_requires_newer_rc", nil)
		}
	}
	type history struct {
		floor    productchannel.Floor
		sequence uint64
	}
	histories := make([]history, len(channels))
	majorIncrease := false
	for i, channel := range channels {
		if err := absent(dir, channel+".json"); err != nil {
			return err
		}
		histories[i].sequence = 1
		previous := o.previousRC
		if channel == "stable" {
			previous = o.previousStable
		}
		if previous == "" {
			continue
		}
		verified, err := previousChannel(previous, channel, now, cfg.pins)
		if err != nil {
			return err
		}
		if verified.Sequence() == math.MaxUint64 {
			return failure("channel sequence exhausted", nil)
		}
		histories[i] = history{verified.Floor(), verified.Sequence() + 1}
		majorIncrease = majorIncrease || majorIncreased(o.version, verified.Version())
	}
	if majorIncrease && !o.approveMajor {
		return failure("major_increase_approval_required", nil)
	}
	if !majorIncrease && o.approveMajor {
		return failure("major_increase_approval_unused", nil)
	}
	releaseRoot, err := keyRoot(cfg)
	if err != nil {
		return err
	}
	defer func() { _ = releaseRoot.Close() }()
	if err := checkPinRecord(cfg, releaseRoot); err != nil {
		return err
	}
	var outputs []channelOutput
	key, err := signingKey(cfg, o.backup)
	if err != nil {
		return err
	}
	defer clear(key)
	for i, channel := range channels {
		name := channel + ".json"
		floor, sequence := histories[i].floor, histories[i].sequence
		// Wire timestamps use whole seconds. Round a positive fractional lifetime
		// upward after checking the exact duration against the thirty-day bound.
		lifetimeSeconds := int64((o.validFor + time.Second - 1) / time.Second)
		input := productchannel.SigningInput{
			Channel: channel, Sequence: sequence, Issued: now.Unix(), Expires: now.Unix() + lifetimeSeconds,
			Version: o.version, MinimumVersion: o.minimum, DarwinARM64: darwin, LinuxAMD64: linux,
			Notices: append([]string{}, o.notices...), NotesURL: o.notesURL,
		}
		raw, err := productchannel.Sign(input, key)
		if err != nil {
			return failure("channel signing failed", err)
		}
		if _, reason := productchannel.Verify(raw, channel, floor, now, cfg.pins); reason != "" {
			return failure("new channel verification failed", nil)
		}
		outputs = append(outputs, channelOutput{name: name, raw: raw})
	}
	defer func() {
		for _, item := range outputs {
			if item.prepared != nil {
				item.prepared.cleanup()
			}
		}
	}()
	for i := range outputs {
		outputs[i].prepared, err = prepareFile(dir, outputs[i].raw, 0o644, cfg.files)
		if err != nil {
			return err
		}
	}
	var written []string
	for _, item := range outputs {
		committed, err := item.prepared.commit(item.name)
		if committed {
			written = append(written, item.name)
		}
		if err != nil {
			return &operationError{code: "channel write failed", cause: err, written: written}
		}
	}
	if _, err := fmt.Fprintln(output, "Signed channels:", strings.Join(written, ", ")); err != nil {
		return &operationError{code: "status output failed", cause: err, written: written}
	}
	return nil
}

// Both versions have passed the release grammar, including no leading zeroes.
// Compare decimal major components without imposing another integer bound.
func majorIncreased(current, previous string) bool {
	currentMajor, _, _ := strings.Cut(strings.TrimPrefix(current, "v"), ".")
	previousMajor, _, _ := strings.Cut(strings.TrimPrefix(previous, "v"), ".")
	return len(currentMajor) > len(previousMajor) || len(currentMajor) == len(previousMajor) && currentMajor > previousMajor
}

func signingInstallerInventory(o signOptions, root string, darwin, linux productchannel.Artifact) error {
	if !canonicalAbsolute(o.darwin) || !canonicalAbsolute(o.linux) || filepath.Dir(o.darwin) != filepath.Dir(o.linux) {
		return failure("signing_release_directory_invalid", nil)
	}
	if !semver.IsRelease(o.version) {
		return failure("signing_installer_inventory_invalid", nil)
	}
	dir, err := openDirectory(filepath.Join(filepath.Dir(o.darwin), "installer"))
	if err != nil {
		return failure("signing_installer_inventory_invalid", nil)
	}
	defer func() { _ = dir.Close() }()
	if !ownedDirectory(dir, 0o755) {
		return failure("signing_installer_inventory_invalid", nil)
	}
	raw, err := readInstallerInput(dir, "installer-inventory.json", 0o644, 16384)
	if err != nil {
		return failure("signing_installer_inventory_invalid", nil)
	}
	var inventory installerInventory
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&inventory) != nil {
		return failure("signing_installer_inventory_invalid", nil)
	}
	canonical, err := json.Marshal(inventory)
	if err != nil || !bytes.Equal(raw, append(canonical, '\n')) || inventory.Version != o.version ||
		!lowerHex(inventory.Commit, 40) || len(inventory.Artifacts) != 2 || len(inventory.Scripts) != 2 {
		return failure("signing_installer_inventory_invalid", nil)
	}
	for i, artifact := range []productchannel.Artifact{darwin, linux} {
		want := inventory.Artifacts[i]
		if want.Name != releaseTargets[i].name || want.Size != artifact.Size || want.SHA256 != fmt.Sprintf("%x", artifact.SHA256) {
			return failure("signing_installer_inventory_invalid", nil)
		}
	}
	for i, name := range []string{"install.sh", o.version + "/install.sh"} {
		script := inventory.Scripts[i]
		if script.Name != name || script.Size < 1 || script.Size > 32768 || !lowerHex(script.SHA256, 64) ||
			script.Size != inventory.Scripts[0].Size || script.SHA256 != inventory.Scripts[0].SHA256 {
			return failure("signing_installer_inventory_invalid", nil)
		}
	}
	rootScript, err := readInstallerInput(dir, "install.sh", 0o644, 32768)
	if err != nil {
		return failure("signing_installer_inventory_invalid", nil)
	}
	versionFD, err := unix.Openat(int(dir.Fd()), o.version, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return failure("signing_installer_inventory_invalid", nil)
	}
	versionDir := os.NewFile(uintptr(versionFD), o.version)
	defer func() { _ = versionDir.Close() }()
	if !ownedDirectory(versionDir, 0o755) {
		return failure("signing_installer_inventory_invalid", nil)
	}
	versionScript, err := readInstallerInput(versionDir, "install.sh", 0o644, 32768)
	if err != nil {
		return failure("signing_installer_inventory_invalid", nil)
	}
	if !bytes.Equal(rootScript, versionScript) {
		return failure("signing_installer_inventory_invalid", nil)
	}
	sum := sha256.Sum256(rootScript)
	if int64(len(rootScript)) != inventory.Scripts[0].Size || fmt.Sprintf("%x", sum) != inventory.Scripts[0].SHA256 {
		return failure("signing_installer_inventory_invalid", nil)
	}
	canonicalRoot, err := artifactRoot(inventory.Root)
	if err != nil || canonicalRoot != inventory.Root {
		return failure("signing_installer_inventory_invalid", nil)
	}
	if inventory.Root != root {
		return failure("signing_installer_root_mismatch", nil)
	}
	return nil
}
