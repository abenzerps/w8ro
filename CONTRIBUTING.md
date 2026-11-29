# Contributing

w8ro is open source under the [MIT License](LICENSE), but pull requests are not accepted at this time.

- Report bugs or request providers, tools, platforms, or features in [GitHub Issues](https://github.com/abenzerps/w8ro/issues).
- Report security vulnerabilities privately as described in [SECURITY.md](SECURITY.md).

## Building from source

Install the Go toolchain version declared in `go.mod`, then build the binary:

```sh
go build ./cmd/w8ro
```

A binary built from public source reports version `v0.0.0-dev` and omits the non-public compatibility profile embedded in official release builds. It compiles and can run tests and local read-only commands (`w8ro version`, `w8ro help`, `w8ro doctor`, `w8ro account list`, `w8ro models list`, `w8ro quota show`), but the following are disabled:

- installing with `w8ro install`,
- adding or reauthenticating accounts,
- running the gateway,
- refreshing model catalogs or quota snapshots, and
- checking for, installing, or rolling back updates (`w8ro update --background-check=on|off` only changes the local preference in `~/.w8ro/update-settings.json` without network access).

To use w8ro with real accounts, install an official release (see [Install](docs/user/install.md)).

## Running tests

```sh
go test ./...
```

Tests that touch home-directory paths run inside a temporary private `HOME` created under your real home directory by `internal/testhome` and removed when the test finishes; tests do not write to your real files.
