package adbtools

import (
	"fmt"
	"loom/internal/devicetools"
	"strings"
	"testing"
)

func TestGoogleStableChannelSkipsPreview(t *testing.T) {
	entry := func(patch int, channel string) string {
		return fmt.Sprintf(`<remotePackage path="platform-tools"><revision><major>37</major><minor>0</minor><micro>%d</micro></revision><channelRef ref="%s"/><archives><archive><host-os>macosx</host-os><complete><size>16110554</size><checksum type="sha1">6ae73f4de6452dc57e62ec02b68eed92a4c21661</checksum><url>platform-tools_r37.0.%d-darwin.zip</url></complete></archive></archives></remotePackage>`, patch, channel, patch)
	}
	xml := "<repository>" + entry(2, "channel-2") + entry(1, "channel-0") + "</repository>"
	candidate, err := ParseRepository(strings.NewReader(xml), devicetools.Platform{GOOS: "darwin", GOARCH: "arm64"})
	if err != nil || candidate.Version != "37.0.1" {
		t.Fatalf("stable: %s %v", candidate.Version, err)
	}
	art, err := candidate.ArtifactFor(devicetools.Platform{GOOS: "darwin", GOARCH: "arm64"})
	if err != nil || art.SHA1 != "6ae73f4de6452dc57e62ec02b68eed92a4c21661" || art.URL != DarwinURL {
		t.Fatalf("artifact: %+v %v", art, err)
	}
	if _, err := ParseRepository(strings.NewReader(xml), devicetools.Platform{GOOS: "linux", GOARCH: "arm64"}); err == nil {
		t.Fatal("Google does not ship Linux arm64")
	}
}
