package adbtools

import (
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"strings"

	"loom/internal/devicetools"
)

const RepositoryURL = "https://dl.google.com/android/repository/repository2-3.xml"

// Latest reads Google's stable SDK channel. Preview channels never replace
// a stable install. The SDK repository supplies its own per-archive checksum.
func Latest(ctx context.Context, client *http.Client, platform devicetools.Platform) (devicetools.Spec, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", RepositoryURL, nil)
	if err != nil {
		return spec, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return spec, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return spec, fmt.Errorf("Google SDK 清单返回 HTTP %d", resp.StatusCode)
	}
	return ParseRepository(io.LimitReader(resp.Body, 4<<20), platform)
}

func ParseRepository(reader io.Reader, platform devicetools.Platform) (devicetools.Spec, error) {
	if _, err := spec.ArtifactFor(platform); err != nil {
		return spec, err
	}
	var repository struct {
		Packages []struct {
			Path     string `xml:"path,attr"`
			Revision struct {
				Major int `xml:"major"`
				Minor int `xml:"minor"`
				Micro int `xml:"micro"`
			} `xml:"revision"`
			Channel struct {
				Ref string `xml:"ref,attr"`
			} `xml:"channelRef"`
			Archives []struct {
				HostOS   string `xml:"host-os"`
				Complete struct {
					URL      string `xml:"url"`
					Size     int64  `xml:"size"`
					Checksum struct {
						Kind  string `xml:"type,attr"`
						Value string `xml:",chardata"`
					} `xml:"checksum"`
				} `xml:"complete"`
			} `xml:"archives>archive"`
		} `xml:"remotePackage"`
	}
	if err := xml.NewDecoder(reader).Decode(&repository); err != nil {
		return spec, fmt.Errorf("Google SDK 清单无效：%w", err)
	}
	host := platform.GOOS
	if host == "darwin" {
		host = "macosx"
	}
	for _, p := range repository.Packages {
		if p.Path != "platform-tools" || p.Channel.Ref != "channel-0" {
			continue
		}
		version := fmt.Sprintf("%d.%d.%d", p.Revision.Major, p.Revision.Minor, p.Revision.Micro)
		for _, archive := range p.Archives {
			if archive.HostOS != host {
				continue
			}
			a := archive.Complete
			if a.URL != "platform-tools_r"+version+"-"+map[string]string{"linux": "linux", "darwin": "darwin"}[platform.GOOS]+".zip" || a.Size <= 0 || a.Size > 128<<20 || a.Checksum.Kind != "sha1" || len(strings.TrimSpace(a.Checksum.Value)) != 40 {
				return spec, fmt.Errorf("Google SDK 归档元数据无效")
			}
			candidate := spec
			candidate.Version = version
			candidate.Platforms = map[devicetools.Platform]devicetools.Artifact{platform: {URL: "https://dl.google.com/android/repository/" + a.URL, SHA1: strings.TrimSpace(a.Checksum.Value), Size: a.Size}}
			return candidate, nil
		}
	}
	return spec, fmt.Errorf("Google SDK 稳定渠道没有当前平台的 platform-tools")
}
