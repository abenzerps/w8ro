package main

import (
	"bytes"
	"errors"
	"os"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
)

func TestHiddenInputSignalsRestoreBeforeExitWithoutWriting(t *testing.T) {
	t.Parallel()
	for _, command := range []string{"verify-backup", "sign"} {
		for _, sig := range []os.Signal{syscall.SIGINT, syscall.SIGTERM} {
			t.Run(command+"/"+sig.String(), func(t *testing.T) {
				t.Parallel()
				cfg, tty, home := testConfiguration(t)
				createTestKey(t, cfg)
				*tty = terminalHarness{}
				args := []string{command}
				var outputDir string
				if command == "sign" {
					o := testOptions(t, home)
					o.backup = true
					args, outputDir = signArgs(o), o.output
				}
				secret := []byte("SENTINEL PARTIAL HIDDEN INPUT")
				defer clear(secret)
				signals := make(chan os.Signal, 1)
				exited := make(chan struct{})
				var restored atomic.Int32
				var stopped, newline atomic.Bool
				var exitCode atomic.Int32
				cfg.openTerminal = func() (terminal, error) {
					terminal, err := tty.open()
					if err != nil {
						return terminal, err
					}
					terminal.read = func() ([]byte, error) {
						return readHidden(hiddenInput{
							read: func() ([]byte, error) {
								signals <- sig
								<-exited
								return secret, errors.New("SENTINEL reader error")
							},
							restore: func() error { restored.Add(1); return nil },
							newline: func() error { newline.Store(true); return nil },
							signals: signals,
							stop:    func() { stopped.Store(true) },
							exit: func(code int) {
								if restored.Load() == 1 && newline.Load() {
									exitCode.Store(int32(code))
								}
								close(exited)
							},
						})
					}
					return terminal, nil
				}
				cfg.files.write = func(*os.File, []byte) error { t.Fatal("interrupted hidden input wrote a file"); return nil }
				var output bytes.Buffer
				err := run(args, &output, cfg)
				if err == nil || strings.Contains(err.Error()+output.String(), "SENTINEL") {
					t.Fatal("interrupt succeeded or leaked secret")
				}
				wanted := int32(143)
				if sig == syscall.SIGINT {
					wanted = 130
				}
				if exitCode.Load() != wanted || restored.Load() != 2 || !stopped.Load() || tty.closed != 1 {
					t.Fatal("interruption did not restore, exit, stop and join")
				}
				if !bytes.Equal(secret, make([]byte, len(secret))) {
					t.Fatal("partial input was not cleared")
				}
				if outputDir != "" {
					entries, err := os.ReadDir(outputDir)
					if err != nil || len(entries) != 0 {
						t.Fatal("interruption left a channel file")
					}
				}
			})
		}
	}
}

func TestHiddenInputNormalAndErrorPathsStopAndJoin(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"normal", "read error", "restore error"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			signals := make(chan os.Signal, 1)
			secret := []byte("SENTINEL hidden input")
			defer clear(secret)
			var stopped, exited atomic.Bool
			readErr := error(nil)
			if name == "read error" {
				readErr = errors.New("SENTINEL read cause")
			}
			text, err := readHidden(hiddenInput{
				read: func() ([]byte, error) { return secret, readErr },
				restore: func() error {
					if !stopped.Load() {
						t.Fatal("restoration preceded signal cleanup/join")
					}
					if name == "restore error" {
						return errors.New("SENTINEL restore cause")
					}
					return nil
				},
				newline: func() error { return nil },
				signals: signals,
				stop:    func() { stopped.Store(true) },
				exit:    func(int) { exited.Store(true) },
			})
			defer clear(text)
			if (err == nil) != (name == "normal") || !stopped.Load() || exited.Load() {
				t.Fatal("normal/error lifecycle failed")
			}
			// A notification arriving after return must have no surviving watcher.
			signals <- syscall.SIGINT
			if len(signals) != 1 {
				t.Fatal("signal watcher survived its owner")
			}
			if name == "normal" {
				if !bytes.Equal(text, secret) {
					t.Fatal("normal input changed")
				}
			} else {
				if text != nil || !bytes.Equal(secret, make([]byte, len(secret))) || strings.Contains(err.Error(), "SENTINEL") {
					t.Fatal("failed read retained or leaked input")
				}
				assertOperationCode(t, err, "hidden input failed")
			}
		})
	}
}
