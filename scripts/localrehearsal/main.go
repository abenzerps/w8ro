// Command localrehearsal serves a private, sentinel-signed loopback test channel.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
)

type options struct {
	dir, listen, version, darwin, linux, origin, ca string
	sequence                                        uint64
}

func parse(args []string) (string, options, error) {
	var o options
	if len(args) == 0 {
		return "", o, errors.New("command required")
	}
	f := flag.NewFlagSet(args[0], flag.ContinueOnError)
	f.SetOutput(io.Discard)
	switch args[0] {
	case "init":
		f.StringVar(&o.dir, "dir", "", "")
		f.StringVar(&o.listen, "listen", "127.0.0.1:18443", "")
	case "publish":
		f.StringVar(&o.dir, "dir", "", "")
		f.StringVar(&o.version, "version", "", "")
		f.Uint64Var(&o.sequence, "sequence", 0, "")
		f.StringVar(&o.darwin, "darwin-arm64", "", "")
		f.StringVar(&o.linux, "linux-amd64", "", "")
	case "serve", "clean":
		f.StringVar(&o.dir, "dir", "", "")
	case "validate":
		f.StringVar(&o.version, "version", "", "")
		f.StringVar(&o.origin, "origin", "", "")
		f.StringVar(&o.ca, "ca", "", "")
	default:
		return "", o, errors.New("unknown command")
	}
	seen := map[string]bool{}
	for _, arg := range args[1:] {
		if len(arg) > 0 && arg[0] == '-' {
			name := arg
			for i, c := range name {
				if c == '=' {
					name = name[:i]
					break
				}
			}
			if seen[name] {
				return "", o, errors.New("duplicate argument")
			}
			seen[name] = true
		}
	}
	if err := f.Parse(args[1:]); err != nil || f.NArg() != 0 {
		return "", o, errors.New("invalid arguments")
	}
	if args[0] != "validate" && o.dir == "" {
		return "", o, errors.New("directory required")
	}
	return args[0], o, nil
}

func run(ctx context.Context, args []string, output io.Writer) error {
	command, o, err := parse(args)
	if err != nil {
		return err
	}
	switch command {
	case "init":
		return initialize(o)
	case "publish":
		return publish(o)
	case "serve":
		return serve(ctx, o, output)
	case "clean":
		return clean(o.dir)
	case "validate":
		return validateBuild(o)
	}
	return errors.New("unknown command")
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "localrehearsal: rehearsal_failed")
		os.Exit(1)
	}
}
