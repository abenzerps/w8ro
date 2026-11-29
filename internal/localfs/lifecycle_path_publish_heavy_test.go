//go:build heavy && (darwin || linux)

package localfs

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestLifecyclePathInterruptedChild(t *testing.T) {
	root := os.Getenv("W8RO_TEST_PATH_HOME")
	if root == "" {
		return
	}
	point := os.Getenv("W8RO_TEST_PATH_POINT")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(signals)
	_, err := updateLifecyclePath(ctx, filepath.Join(root, "rc"), "", pathAppend, func(at string) error {
		if at != point {
			return nil
		}
		fmt.Fprintln(os.Stderr, "ready")
		<-signals
		signal.Stop(signals)
		cancel()
		if os.Getenv("W8RO_TEST_PATH_SECOND") == "yes" {
			fmt.Fprintln(os.Stderr, "first signal handled")
			select {
			case <-time.After(5 * time.Second):
				return fmt.Errorf("second signal missing")
			}
		}
		return nil
	})
	if err == nil {
		t.Fatal("cancellation lost")
	}
}

func TestLifecyclePathInterruptedPublish(t *testing.T) {
	for _, point := range []string{"write", "published"} {
		for _, second := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/second=%v", point, second), func(t *testing.T) {
				root := pathScratch(t)
				path := filepath.Join(root, "rc")
				if err := os.WriteFile(path, []byte("user\n"), 0600); err != nil {
					t.Fatal(err)
				}
				ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
				defer cancel()
				command := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestLifecyclePathInterruptedChild$")
				command.Env = []string{"HOME=" + root, "ZDOTDIR=" + root, "XDG_CONFIG_HOME=" + filepath.Join(root, ".config"), "PATH=/usr/bin:/bin", "LANG=C", "LC_ALL=C", "W8RO_TEST_PATH_HOME=" + root, "W8RO_TEST_PATH_POINT=" + point}
				if second {
					command.Env = append(command.Env, "W8RO_TEST_PATH_SECOND=yes")
				}
				stderr, err := command.StderrPipe()
				if err != nil {
					t.Fatal(err)
				}
				if err := command.Start(); err != nil {
					t.Fatal(err)
				}
				defer command.Process.Kill()
				lines := bufio.NewScanner(stderr)
				if !lines.Scan() || lines.Text() != "ready" {
					t.Fatal("checkpoint missing")
				}
				if err := command.Process.Signal(syscall.SIGINT); err != nil {
					t.Fatal(err)
				}
				if second {
					if !lines.Scan() || lines.Text() != "first signal handled" {
						t.Fatal("handler not released")
					}
					if err := command.Process.Signal(syscall.SIGTERM); err != nil {
						t.Fatal(err)
					}
				}
				err = command.Wait()
				if (err != nil) != second {
					t.Fatalf("child result: %v", err)
				}
				data, err := os.ReadFile(path)
				want := "user\n"
				if point == "published" {
					want += "# sentinel\n"
				}
				if err != nil || string(data) != want {
					t.Fatalf("partial file: %q %v", data, err)
				}
				if !second || point == "published" {
					noPathTemps(t, root)
				} else {
					names, _ := filepath.Glob(filepath.Join(root, ".w8ro.path.*"))
					for _, name := range names {
						if !strings.HasPrefix(filepath.Base(name), ".w8ro.path.") {
							t.Fatal("foreign cleanup")
						}
					}
				}
			})
		}
	}
}
