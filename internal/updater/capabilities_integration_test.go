package updater

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/librescoot/update-service/internal/mender/delta"
)

func TestV2PublishedGzipImagesIntegration(t *testing.T) {
	dir := os.Getenv("OTA_BACKFILL_DIR")
	if dir == "" {
		t.Skip("set OTA_BACKFILL_DIR")
	}
	paths, err := filepath.Glob(filepath.Join(dir, "*.mender"))
	if err != nil || len(paths) != 6 {
		t.Fatalf("expected six images: %v %v", paths, err)
	}
	for _, path := range paths {
		name := filepath.Base(path)
		variant := "unu-mdb"
		if strings.HasPrefix(name, "librescoot-unu-dbc-") {
			variant = "unu-dbc"
		}
		tag := strings.TrimSuffix(strings.TrimPrefix(name, "librescoot-"+variant+"-"), ".mender")
		f, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		h := sha256.New()
		if _, err := io.Copy(h, f); err != nil {
			t.Fatal(err)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		a := Asset{Name: name, Size: info.Size(), URL: "https://github.com/example/a", Sha256: hex.EncodeToString(h.Sum(nil)), OTA: &AssetPolicy{
			Schema: 1, Kind: "full", Variant: variant, Artifact: "release-" + tag, PayloadCompression: "gzip", Requires: []string{"artifact.mender-v3", "payload.gzip"},
		}}
		caps := map[string]bool{"artifact.mender-v3": true, "payload.gzip": true}
		if !eligibleV2Asset(a, tag, variant, ".mender", caps) {
			t.Fatalf("%s: ineligible", name)
		}
		if err := validateV2FullFile(a, path); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
}

func TestV2RealDeltaTransitionIntegration(t *testing.T) {
	tool, releaseDir := os.Getenv("MENDER_ARTIFACT"), os.Getenv("LIBRESCOOT_RELEASE_DIR")
	if tool == "" || releaseDir == "" {
		t.Skip("set MENDER_ARTIFACT and LIBRESCOOT_RELEASE_DIR")
	}
	for _, executable := range []string{"python3", "zstd", "xdelta3"} {
		if _, err := exec.LookPath(executable); err != nil {
			t.Skipf("missing %s", executable)
		}
	}
	dir := t.TempDir()
	run := func(name string, args ...string) {
		t.Helper()
		if out, err := exec.Command(name, args...).CombinedOutput(); err != nil {
			t.Fatalf("%s: %v\n%s", name, err, out)
		}
	}
	oldRoot, newRoot := filepath.Join(dir, "old.ext4"), filepath.Join(dir, "new.ext4")
	if err := os.WriteFile(oldRoot, []byte(strings.Repeat("old rootfs", 10000)), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(newRoot, []byte(strings.Repeat("new rootfs", 10000)), 0600); err != nil {
		t.Fatal(err)
	}
	old, gz, zst, patch := filepath.Join(dir, "old.mender"), filepath.Join(dir, "new.mender"), filepath.Join(dir, "new-zstd.mender"), filepath.Join(dir, "delta")
	run(tool, "write", "rootfs-image", "--no-progress", "-n", "release-v1.4.2", "-c", "unu-mdb", "-f", oldRoot, "-o", old)
	run(tool, "write", "rootfs-image", "--no-progress", "-n", "release-v1.4.3", "-c", "unu-mdb", "-f", newRoot, "-o", gz)
	run("python3", filepath.Join(releaseDir, "mender-recompress-zstd.py"), gz, zst)
	run("python3", filepath.Join(releaseDir, "mender-delta-create.py"), old, zst, patch)
	meta, err := delta.ReadMetadata(patch)
	if err != nil {
		t.Fatal(err)
	}
	asset := Asset{Name: "librescoot-unu-mdb-v1.4.3.delta", URL: "https://example.org/a", Size: 1, Sha256: strings.Repeat("a", 64), OTA: &AssetPolicy{
		Schema: 1, Kind: "delta", Variant: "unu-mdb", Algorithm: "xdelta3",
		Base:     &AssetEndpoint{Artifact: meta.OldArtifactName, RootfsSHA256: meta.OldPayloadChecksum, PayloadCompression: "gzip"},
		Target:   &AssetEndpoint{Artifact: meta.NewArtifactName, RootfsSHA256: meta.NewPayloadChecksum, PayloadCompression: "zstd"},
		Requires: []string{"artifact.mender-v3", "payload.gzip", "payload.zstd", "delta.xdelta3-v1"},
	}}
	caps := map[string]bool{"artifact.mender-v3": true, "payload.gzip": true, "payload.zstd": true, "delta.xdelta3-v1": true}
	chain := []Release{{TagName: "v1.4.3", strictV2: true, capabilities: caps, Assets: []Asset{asset}}}
	if err := validateV2Chain(old, "unu-mdb", chain); err != nil {
		t.Fatal(err)
	}
	if err := validateV2DeltaFile(asset, patch); err != nil {
		t.Fatal(err)
	}
}
