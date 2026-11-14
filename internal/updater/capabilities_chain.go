package updater

import (
	"fmt"
	"strings"

	"github.com/librescoot/update-service/internal/mender"
	"github.com/librescoot/update-service/internal/mender/delta"
)

func validateV2Chain(basePath, variant string, chain []Release) error {
	if len(chain) == 0 || !chain[0].strictV2 {
		return nil
	}
	info, err := mender.ReadArtifactInfo(basePath)
	if err != nil {
		return fmt.Errorf("read delta base identity: %w", err)
	}
	checksum, err := delta.BaseRootfsChecksum(basePath)
	if err != nil {
		return fmt.Errorf("read delta base checksum: %w", err)
	}
	format, err := delta.BasePayloadFormat(basePath)
	if err != nil {
		return fmt.Errorf("read delta base format: %w", err)
	}
	if !chain[0].capabilities["payload."+string(format)] {
		return fmt.Errorf("retained delta base compression is unsupported")
	}
	current := AssetEndpoint{Artifact: info.ArtifactName, RootfsSHA256: checksum}
	for _, release := range chain {
		if !release.strictV2 {
			return fmt.Errorf("mixed legacy and v2 delta chain")
		}
		asset, ok := releaseAsset(release, variant, ".delta")
		if !ok || asset.OTA == nil || asset.OTA.Base == nil || asset.OTA.Base.Artifact != current.Artifact || asset.OTA.Base.RootfsSHA256 != current.RootfsSHA256 {
			return fmt.Errorf("delta base does not match retained artifact or previous target")
		}
		current = *asset.OTA.Target
	}
	return nil
}

func validateV2FullFile(asset Asset, path string) error {
	if asset.OTA == nil {
		return fmt.Errorf("missing full-image policy")
	}
	format, err := delta.BasePayloadFormat(path)
	if err != nil {
		return err
	}
	if string(format) != asset.OTA.PayloadCompression {
		return fmt.Errorf("downloaded payload compression differs from v2 index")
	}
	info, err := mender.ReadArtifactInfo(path)
	if err != nil {
		return err
	}
	if info.ArtifactName != asset.OTA.Artifact {
		return fmt.Errorf("downloaded artifact identity differs from v2 index")
	}
	for _, variant := range info.DeviceTypes {
		if variant == asset.OTA.Variant {
			return nil
		}
	}
	return fmt.Errorf("downloaded artifact does not support indexed variant")
}

func validateV2DeltaFile(asset Asset, path string) error {
	if asset.OTA == nil || asset.OTA.Base == nil || asset.OTA.Target == nil {
		return fmt.Errorf("missing delta policy")
	}
	meta, err := delta.ReadMetadata(path)
	if err != nil {
		return err
	}
	base, target := asset.OTA.Base, asset.OTA.Target
	if meta.OldArtifactName != base.Artifact || meta.NewArtifactName != target.Artifact ||
		meta.OldPayloadChecksum != base.RootfsSHA256 || meta.NewPayloadChecksum != target.RootfsSHA256 {
		return fmt.Errorf("downloaded delta identities do not match index")
	}
	payloads := 0
	for name, change := range meta.Changes {
		if change.Type != "modified" {
			continue
		}
		algorithm := change.Algorithm
		if algorithm == "" {
			algorithm = "xdelta3"
		}
		if algorithm != asset.OTA.Algorithm {
			return fmt.Errorf("downloaded delta algorithm does not match index")
		}
		if strings.HasPrefix(name, "data/") {
			payloads++
			if payloadCompressionFromName(change.OldMeta.OriginalName) != base.PayloadCompression ||
				payloadCompressionFromName(change.NewMeta.OriginalName) != target.PayloadCompression {
				return fmt.Errorf("downloaded delta payload formats do not match index")
			}
		}
	}
	if payloads != 1 {
		return fmt.Errorf("delta must contain exactly one modified payload")
	}
	return nil
}

func payloadCompressionFromName(name string) string {
	switch {
	case strings.HasSuffix(name, ".tar.gz"):
		return "gzip"
	case strings.HasSuffix(name, ".tar.zst"):
		return "zstd"
	default:
		return ""
	}
}
