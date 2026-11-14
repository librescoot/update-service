package updater

import (
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"strings"
)

const capabilityMarker = "/usr/share/librescoot/ota-supported-capabilities"

var sha256Pattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

type AssetEndpoint struct {
	Artifact           string `json:"artifact"`
	RootfsSHA256       string `json:"rootfs_sha256"`
	PayloadCompression string `json:"payload_compression"`
}

type AssetPolicy struct {
	Schema             int            `json:"schema"`
	Kind               string         `json:"kind"`
	Variant            string         `json:"variant"`
	Artifact           string         `json:"artifact,omitempty"`
	PayloadCompression string         `json:"payload_compression,omitempty"`
	Algorithm          string         `json:"algorithm,omitempty"`
	Base               *AssetEndpoint `json:"base,omitempty"`
	Target             *AssetEndpoint `json:"target,omitempty"`
	Requires           []string       `json:"requires"`
}

func runtimeCapabilities() map[string]bool {
	caps := map[string]bool{"artifact.mender-v3": true}
	for token, tool := range map[string]string{
		"payload.gzip": "gzip", "delta.xdelta3-v1": "xdelta3", "delta.hdiffpatch-v1": "hpatchz",
	} {
		_, err := exec.LookPath(tool)
		caps[token] = err == nil
	}
	// The image declaration attests the Mender decoder, while the executable
	// is also needed by the delta applier. A CLI alone is not that attestation.
	if marker, err := os.ReadFile(capabilityMarker); err == nil {
		for _, line := range strings.Split(string(marker), "\n") {
			if line == "payload.zstd" {
				_, err := exec.LookPath("zstd")
				caps[line] = err == nil
			}
		}
	}
	return caps
}

func markStrictV2(out any, caps map[string]bool) {
	mark := func(r Release) Release {
		r.strictV2 = true
		r.capabilities = caps
		return r
	}
	switch value := out.(type) {
	case *[]Release:
		for i := range *value {
			(*value)[i] = mark((*value)[i])
		}
	case *map[string]Release:
		for channel, release := range *value {
			(*value)[channel] = mark(release)
		}
	}
}

func eligibleV2Asset(asset Asset, releaseTag, variant, ext string, caps map[string]bool) bool {
	p := asset.OTA
	if p == nil || p.Schema != 1 || p.Variant != variant || asset.Size <= 0 || !sha256Pattern.MatchString(asset.Sha256) {
		return false
	}
	u, err := url.Parse(asset.URL)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Fragment != "" {
		return false
	}
	required := map[string]bool{"artifact.mender-v3": true}
	compression := func(value string) bool {
		if value != "gzip" && value != "zstd" {
			return false
		}
		required["payload."+value] = true
		return true
	}
	switch ext {
	case ".mender":
		if p.Kind != "full" || p.Artifact != "release-"+releaseTag || !compression(p.PayloadCompression) || p.Algorithm != "" || p.Base != nil || p.Target != nil {
			return false
		}
	case ".delta":
		if p.Kind != "delta" || p.Base == nil || p.Target == nil || p.Base.Artifact == "" || p.Target.Artifact != "release-"+releaseTag ||
			!sha256Pattern.MatchString(p.Base.RootfsSHA256) || !sha256Pattern.MatchString(p.Target.RootfsSHA256) ||
			!compression(p.Base.PayloadCompression) || !compression(p.Target.PayloadCompression) || p.Artifact != "" || p.PayloadCompression != "" {
			return false
		}
		switch p.Algorithm {
		case "xdelta3":
			required["delta.xdelta3-v1"] = true
		case "hdiffpatch":
			required["delta.hdiffpatch-v1"] = true
		default:
			return false
		}
		if (strings.HasSuffix(asset.Name, ".hdelta")) != (p.Algorithm == "hdiffpatch") {
			return false
		}
	default:
		return false
	}
	seen := make(map[string]bool, len(p.Requires))
	for _, token := range p.Requires {
		if token == "" || seen[token] || !caps[token] {
			return false
		}
		seen[token] = true
	}
	for token := range required {
		if !seen[token] {
			return false
		}
	}
	return true
}
