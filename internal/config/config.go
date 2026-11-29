package config

import (
	"errors"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	StateDirName              = ".w8ro"
	PlatformConnectionName    = "w8ro.com"
	StateFileName             = "state.json"
	MutationLockFileName      = "mutation.lock"
	CatalogFileName           = "catalog.json"
	CatalogProvenanceFileName = "catalog-provenance.json"
	QuotaFileName             = "quota.json"

	GatewayHost = "127.0.0.1"
	GatewayPort = 8765

	PlatformProviderWait = 3900 * time.Second
)

var ErrInvalidHome = errors.New("invalid_home")

type Paths struct {
	Root              string
	State             string
	Catalog           string
	CatalogProvenance string
	Quota             string
}

func PathsForHome(home string) (Paths, error) {
	if strings.TrimSpace(home) == "" || !filepath.IsAbs(home) {
		return Paths{}, ErrInvalidHome
	}

	root := filepath.Join(filepath.Clean(home), StateDirName)
	return Paths{
		Root:              root,
		State:             filepath.Join(root, StateFileName),
		Catalog:           filepath.Join(root, CatalogFileName),
		CatalogProvenance: filepath.Join(root, CatalogProvenanceFileName),
		Quota:             filepath.Join(root, QuotaFileName),
	}, nil
}

func GatewayAddress() string {
	return GatewayHost + ":" + strconv.Itoa(GatewayPort)
}

func GatewayIPv6Address() string {
	return "[::1]:" + strconv.Itoa(GatewayPort)
}

func GatewayBaseURL() string {
	return "http://" + GatewayAddress() + "/v1"
}
