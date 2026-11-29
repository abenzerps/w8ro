package productchannel

import (
	"errors"

	"github.com/abenzerps/w8ro/internal/semver"
	"github.com/abenzerps/w8ro/internal/version"
)

// Availability is the update availability for a valid installed build.
type Availability string

const (
	DevelopmentBuild Availability = "development_build"
	UpToDate         Availability = "up_to_date"
	Available        Availability = "available"
)

// Decision contains availability and an advisory minimum-version warning.
type Decision struct {
	Status       Availability
	BelowMinimum bool
}

// Decide is shared by update execution and update notification callers.
// Development builds bypass channel requirements. Other invalid caller inputs return an error.
func Decide(installedVersion string, installedSHA256 [32]byte, platform string, channel Verified) (Decision, error) {
	if installedVersion == version.DevelopmentVersion {
		return Decision{Status: DevelopmentBuild}, nil
	}
	installed, err := semver.Parse(installedVersion)
	artifact, ok := channel.Artifact(platform)
	if err != nil || !ok {
		return Decision{}, errors.New("invalid update decision input")
	}
	candidate, _ := semver.Parse(channel.Version())
	minimum, _ := semver.Parse(channel.MinimumVersion())
	result := Decision{Status: UpToDate, BelowMinimum: semver.Compare(installed, minimum) < 0}
	if installedSHA256 != artifact.SHA256 && semver.Compare(candidate, installed) >= 0 {
		result.Status = Available
	}
	return result, nil
}
