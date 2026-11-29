package version

import "strings"

// DevelopmentVersion is reported by build products that were not given a
// release version at build time.
const DevelopmentVersion = "v0.0.0-dev"

// buildVersion carries the product version supplied by the build definition.
var buildVersion string

// buildRevision carries the source revision supplied by the build definition.
var buildRevision = "dev"

func Product() string {
	product := strings.TrimSpace(buildVersion)
	if product == "" {
		return DevelopmentVersion
	}
	return product
}

func Revision() string {
	return normalize(buildRevision)
}

func normalize(value string) string {
	revision := strings.TrimSpace(value)
	if revision == "" {
		return "dev"
	}
	return revision
}
