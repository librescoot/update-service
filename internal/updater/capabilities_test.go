package updater

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestV2AssetRequirements(t *testing.T) {
	caps := map[string]bool{"artifact.mender-v3": true, "payload.gzip": true, "payload.zstd": true, "delta.xdelta3-v1": true, "delta.hdiffpatch-v1": true}
	hex := strings.Repeat("a", 64)
	full := Asset{Name: "librescoot-unu-mdb-v1.4.3.mender", URL: "https://example.org/a", Size: 123, Sha256: hex, OTA: &AssetPolicy{
		Schema: 1, Kind: "full", Variant: "unu-mdb", Artifact: "release-v1.4.3", PayloadCompression: "gzip", Requires: []string{"artifact.mender-v3", "payload.gzip"},
	}}
	eligible := func(a Asset) bool { return eligibleV2Asset(a, "v1.4.3", "unu-mdb", ".mender", caps) }
	if !eligible(full) {
		t.Fatal("valid gzip asset rejected")
	}
	for _, tc := range []struct {
		name string
		edit func(*Asset)
	}{
		{"missing policy", func(a *Asset) { a.OTA = nil }},
		{"missing digest", func(a *Asset) { a.Sha256 = "" }},
		{"invalid URL", func(a *Asset) { a.URL = "http://example.org/a" }},
		{"missing size", func(a *Asset) { a.Size = 0 }},
		{"unknown schema", func(a *Asset) { a.OTA.Schema = 2 }},
		{"wrong variant", func(a *Asset) { a.OTA.Variant = "unu-dbc" }},
		{"wrong artifact", func(a *Asset) { a.OTA.Artifact = "release-v1.4.2" }},
		{"unknown compression", func(a *Asset) { a.OTA.PayloadCompression = "future" }},
		{"missing requirements", func(a *Asset) { a.OTA.Requires = nil }},
		{"unknown requirement", func(a *Asset) { a.OTA.Requires = append(a.OTA.Requires, "future.codec") }},
		{"duplicate requirement", func(a *Asset) { a.OTA.Requires = append(a.OTA.Requires, "payload.gzip") }},
		{"undeclared compression", func(a *Asset) { a.OTA.PayloadCompression = "zstd" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := full
			policy := *full.OTA
			policy.Requires = append([]string(nil), full.OTA.Requires...)
			a.OTA = &policy
			tc.edit(&a)
			if eligible(a) {
				t.Fatal("invalid asset was eligible")
			}
		})
	}
	zstd := full
	zstdPolicy := *full.OTA
	zstdPolicy.PayloadCompression = "zstd"
	zstdPolicy.Requires = []string{"artifact.mender-v3", "payload.zstd"}
	zstd.OTA = &zstdPolicy
	if !eligible(zstd) {
		t.Fatal("supported zstd asset rejected")
	}
	caps["payload.zstd"] = false
	if eligible(zstd) {
		t.Fatal("unsupported zstd asset accepted")
	}
}

func TestV2DeltaMetadataAndCapabilities(t *testing.T) {
	hex := strings.Repeat("a", 64)
	base := &AssetEndpoint{Artifact: "release-v1.4.2", RootfsSHA256: hex, PayloadCompression: "gzip"}
	target := &AssetEndpoint{Artifact: "release-v1.4.3", RootfsSHA256: hex, PayloadCompression: "zstd"}
	asset := Asset{Name: "librescoot-unu-mdb-v1.4.3.hdelta", URL: "https://example.org/a", Size: 2, Sha256: hex, OTA: &AssetPolicy{
		Schema: 1, Kind: "delta", Variant: "unu-mdb", Algorithm: "hdiffpatch", Base: base, Target: target,
		Requires: []string{"artifact.mender-v3", "payload.gzip", "payload.zstd", "delta.hdiffpatch-v1"},
	}}
	caps := map[string]bool{"artifact.mender-v3": true, "payload.gzip": true, "payload.zstd": true, "delta.hdiffpatch-v1": true}
	if !eligibleV2Asset(asset, "v1.4.3", "unu-mdb", ".delta", caps) {
		t.Fatal("valid delta rejected")
	}
	caps["payload.zstd"] = false
	if eligibleV2Asset(asset, "v1.4.3", "unu-mdb", ".delta", caps) {
		t.Fatal("delta accepted without target encoder")
	}
	caps["payload.zstd"] = true
	asset.OTA.Requires = []string{"artifact.mender-v3", "payload.gzip", "delta.hdiffpatch-v1"}
	if eligibleV2Asset(asset, "v1.4.3", "unu-mdb", ".delta", caps) {
		t.Fatal("undeclared target encoder accepted")
	}
	asset.OTA.Requires = append(asset.OTA.Requires, "payload.zstd")
	metadata := map[string]any{"old_artifact_name": base.Artifact, "new_artifact_name": target.Artifact,
		"old_payload_checksum": hex, "new_payload_checksum": hex,
		"changes": map[string]any{"data/0000.tar.zst": map[string]any{"type": "modified", "algorithm": "hdiffpatch",
			"old_meta": map[string]any{"original_name": "0000.tar.gz"}, "new_meta": map[string]any{"original_name": "0000.tar.zst"}}}}
	data, err := json.Marshal(metadata)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "delta")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{Name: "metadata.json", Mode: 0600, Size: int64(len(data))}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if err := validateV2DeltaFile(asset, path); err != nil {
		t.Fatal(err)
	}
	target.Artifact = "release-v1.4.4"
	if err := validateV2DeltaFile(asset, path); err == nil {
		t.Fatal("mismatched downloaded delta accepted")
	}
}

func TestV2SelectionDoesNotFallBackToUnannotatedAsset(t *testing.T) {
	r := Release{TagName: "v1.4.3", strictV2: true, capabilities: map[string]bool{"artifact.mender-v3": true, "payload.gzip": true}}
	r.Assets = []Asset{{Name: "librescoot-unu-mdb-v1.4.3.mender", URL: "https://example.org/a", Size: 1, Sha256: strings.Repeat("a", 64)}}
	if _, ok := releaseAsset(r, "unu-mdb", ".mender"); ok {
		t.Fatal("unannotated v2 asset selected")
	}
	r.strictV2 = false
	if _, ok := releaseAsset(r, "unu-mdb", ".mender"); !ok {
		t.Fatal("legacy asset rejected")
	}
}

func TestMarkStrictV2CoversBothDocumentShapes(t *testing.T) {
	caps := map[string]bool{"payload.gzip": true}
	list := []Release{{TagName: "v1.4.3"}}
	manifest := map[string]Release{"stable": {TagName: "v1.4.3"}}
	markStrictV2(&list, caps)
	markStrictV2(&manifest, caps)
	if !list[0].strictV2 || !manifest["stable"].strictV2 || !list[0].capabilities["payload.gzip"] || !manifest["stable"].capabilities["payload.gzip"] {
		t.Fatal("strict v2 provenance or capabilities lost")
	}
}

type capabilityTestTransport func(*http.Request) (*http.Response, error)

func (f capabilityTestTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestOfficialV2FetchAppliesStrictPolicy(t *testing.T) {
	u, _ := newPendingCommitUpdater(t)
	api := NewGitHubAPI(context.Background(), defaultReleaseFeed, u.logger)
	api.selectBaseURL = func(s string) string { return s + "/v2" }
	api.capabilities = func() map[string]bool { return map[string]bool{"artifact.mender-v3": true, "payload.gzip": true} }
	api.client.Transport = capabilityTestTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.String() != defaultReleaseFeed+"/v2/stable.json" {
			t.Fatalf("unexpected URL %s", r.URL)
		}
		body := `[{"tag_name":"v1.4.3","assets":[{"name":"librescoot-unu-mdb-v1.4.3.mender","size":1,"url":"https://example.org/a","sha256":"` + strings.Repeat("a", 64) + `"}]}]`
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
	})
	releases, err := api.GetReleases("stable")
	if err != nil || len(releases) != 1 || !releases[0].strictV2 {
		t.Fatalf("strict fetch: %v %v", releases, err)
	}
	if _, ok := releaseAsset(releases[0], "unu-mdb", ".mender"); ok {
		t.Fatal("strict fetch accepted unannotated image")
	}
}

func TestStrictV2JSONRejectsDuplicateKeys(t *testing.T) {
	for _, input := range []string{`{"a":1,"a":2}`, `{"a":{"requires":[],"requires":["future"]}}`, `{"a":1} {"b":2}`} {
		var out any
		if err := decodeStrictV2(strings.NewReader(input), &out); err == nil {
			t.Fatalf("accepted %s", input)
		}
	}
	var out map[string]json.RawMessage
	if err := decodeStrictV2(strings.NewReader(`{"a":[{"b":1}]}`), &out); err != nil {
		t.Fatal(err)
	}
}
