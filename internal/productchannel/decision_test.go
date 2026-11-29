package productchannel

import "testing"

func TestDecide(t *testing.T) {
	channel := mustVerify(t, fixtureDocument())
	artifact, _ := channel.Artifact("linux-amd64")
	for _, tc := range []struct {
		name, installed, platform string
		sha                       [32]byte
		channel                   Verified
		status                    Availability
		warning, bad              bool
	}{
		{name: "development bypass", installed: "v0.0.0-dev", status: DevelopmentBuild},
		{name: "same hash", installed: "v1.0.0", platform: "linux-amd64", sha: artifact.SHA256, channel: channel, status: UpToDate},
		{name: "same hash older installed", installed: "v0.8.0", platform: "linux-amd64", sha: artifact.SHA256, channel: channel, status: UpToDate, warning: true},
		{name: "newer channel", installed: "v0.9.0", platform: "linux-amd64", channel: channel, status: Available},
		{name: "legacy same version different hash", installed: "v1.0.0", platform: "linux-amd64", channel: channel, status: Available},
		{name: "older channel", installed: "v1.1.0", platform: "linux-amd64", channel: channel, status: UpToDate},
		{name: "below minimum warning", installed: "v0.8.0", platform: "darwin-arm64", channel: channel, status: Available, warning: true},
		{name: "prerelease installed", installed: "v1.0.0-rc.10", platform: "linux-amd64", channel: channel, status: Available},
		{name: "invalid installed", installed: "bad", platform: "linux-amd64", channel: channel, bad: true},
		{name: "invalid platform", installed: "v1.0.0", platform: "windows-amd64", channel: channel, bad: true},
		{name: "unverified channel", installed: "v1.0.0", platform: "linux-amd64", bad: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := Decide(tc.installed, tc.sha, tc.platform, tc.channel)
			if (err != nil) != tc.bad {
				t.Fatalf("error = %v", err)
			}
			if !tc.bad && (got.Status != tc.status || got.BelowMinimum != tc.warning) {
				t.Fatalf("got %+v", got)
			}
		})
	}
}
