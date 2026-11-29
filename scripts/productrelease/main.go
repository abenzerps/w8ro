// productrelease builds offline release artifacts and signs public product channels.
package main

import (
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/abenzerps/w8ro/internal/productchannel"
	"github.com/abenzerps/w8ro/internal/providers/googlegemini/clientpresentationtrust"
	"github.com/charmbracelet/x/term"
	"golang.org/x/sys/unix"
)

const privateKeyName = "product-channel-ed25519.pem"

type operationError struct {
	code    string
	cause   error
	written []string
}

func (e *operationError) Error() string {
	message := e.code
	for _, name := range e.written {
		message += "; written: " + name
	}
	if len(e.written) != 0 {
		message += "; retry requires a new output directory"
	}
	return message
}

func (e *operationError) Unwrap() error { return e.cause }

func failure(code string, cause error) error { return &operationError{code: code, cause: cause} }

type terminal struct {
	write func([]byte) error
	read  func() ([]byte, error)
	close func() error
}

type configuration struct {
	compatibilityPin [32]byte
	statVolume       func(int, *unix.Stat_t) error
	build            buildConfiguration
	home             func() (string, error)
	now              func() time.Time
	random           io.Reader
	pins             [][32]byte
	openTerminal     func() (terminal, error)
	files            fileOperations
}

func productionConfiguration() configuration {
	return configuration{
		home: os.UserHomeDir, now: time.Now, random: rand.Reader,
		compatibilityPin: clientpresentationtrust.PublicKey(),
		pins:             productchannel.PinnedKeys(), openTerminal: openTerminal,
	}
}

func main() {
	if err := run(os.Args[1:], os.Stdout, productionConfiguration()); err != nil {
		// Never print an underlying I/O, parser, or flag error: it may contain input.
		message := "operation failed"
		var safe *operationError
		if errors.As(err, &safe) {
			message = safe.Error()
		}
		fmt.Fprintln(os.Stderr, "productrelease:", message)
		os.Exit(1)
	}
}

func run(args []string, output io.Writer, cfg configuration) error {
	if len(args) > 0 && args[0] == "preflight" {
		options, err := parsePreflight(args[1:])
		if err != nil {
			return err
		}
		return preflight(cfg, options, output)
	}

	if len(args) > 0 && args[0] == "installer" {
		options, err := parseInstaller(args[1:])
		if err != nil {
			return err
		}
		return generateInstaller(cfg, options, output)
	}
	if len(args) > 0 && args[0] == "build" {
		options, err := parseBuild(args[1:])
		if err != nil {
			return err
		}
		return buildRelease(cfg, options, output)
	}
	if len(args) == 1 {
		switch args[0] {
		case "keygen":
			return keygen(cfg, output)
		case "verify-backup":
			return verifyBackup(cfg, output)
		}
	}
	if len(args) > 0 && args[0] == "sign" {
		options, err := parseSign(args[1:])
		if err != nil {
			return err
		}
		return signChannels(cfg, options, output)
	}
	return failure("invalid arguments", nil)
}

func openTerminal() (terminal, error) {
	for _, file := range []*os.File{os.Stdin, os.Stdout, os.Stderr} {
		if !term.IsTerminal(file.Fd()) {
			return terminal{}, failure("a terminal is required", nil)
		}
	}
	file, err := os.OpenFile("/dev/tty", os.O_RDWR, 0)
	if err != nil {
		return terminal{}, failure("a terminal is required", err)
	}
	if !term.IsTerminal(file.Fd()) {
		_ = file.Close()
		return terminal{}, failure("a terminal is required", nil)
	}
	return terminal{
		write: func(data []byte) error {
			n, err := file.Write(data)
			if err == nil && n != len(data) {
				err = io.ErrShortWrite
			}
			return err
		},
		read:  func() ([]byte, error) { return readPassword(file) },
		close: file.Close,
	}, nil
}
