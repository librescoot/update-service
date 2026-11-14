package updater

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"strings"
)

const maxV2IndexBytes = 16 << 20

func decodeStrictV2(r io.Reader, out any) error {
	data, err := io.ReadAll(io.LimitReader(r, maxV2IndexBytes+1))
	if err != nil {
		return err
	}
	if len(data) > maxV2IndexBytes {
		return fmt.Errorf("index exceeds %d bytes", maxV2IndexBytes)
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	if err := checkJSONValue(dec, 0); err != nil {
		return err
	}
	if err := checkV2CanonicalFields(data, out); err != nil {
		return err
	}
	return json.Unmarshal(data, out)
}

type v2ObjectKind int

const (
	v2Release v2ObjectKind = iota
	v2Asset
	v2Policy
	v2Endpoint
)

var v2Fields = map[v2ObjectKind][]string{
	v2Release:  {"tag_name", "name", "published_at", "prerelease", "assets"},
	v2Asset:    {"name", "size", "url", "sha256", "ota"},
	v2Policy:   {"schema", "kind", "variant", "artifact", "payload_compression", "algorithm", "base", "target", "requires"},
	v2Endpoint: {"artifact", "rootfs_sha256", "payload_compression"},
}

// encoding/json matches struct fields case-insensitively, even when a JSON tag
// specifies an exact spelling. Reject aliases before unmarshalling so a second
// spelling cannot replace security-critical metadata or supply a missing field.
func checkV2CanonicalFields(data []byte, out any) error {
	var releases []json.RawMessage
	switch out.(type) {
	case *[]Release:
		if err := json.Unmarshal(data, &releases); err != nil {
			return err
		}
	case *map[string]Release:
		var channels map[string]json.RawMessage
		if err := json.Unmarshal(data, &channels); err != nil {
			return err
		}
		for _, raw := range channels {
			releases = append(releases, raw)
		}
	default:
		return nil
	}
	for _, raw := range releases {
		if err := checkV2Object(raw, v2Release); err != nil {
			return err
		}
	}
	return nil
}

func checkV2Object(raw json.RawMessage, kind v2ObjectKind) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return err
	}
	for key := range fields {
		for _, canonical := range v2Fields[kind] {
			if key != canonical && strings.EqualFold(key, canonical) {
				return fmt.Errorf("noncanonical v2 JSON key %q; expected %q", key, canonical)
			}
		}
	}
	if kind == v2Release {
		if rawAssets, ok := fields["assets"]; ok {
			var assets []json.RawMessage
			if err := json.Unmarshal(rawAssets, &assets); err != nil {
				return err
			}
			for _, asset := range assets {
				if err := checkV2Object(asset, v2Asset); err != nil {
					return err
				}
			}
		}
	}
	if kind == v2Asset {
		if policy, ok := fields["ota"]; ok {
			if err := checkV2Object(policy, v2Policy); err != nil {
				return err
			}
		}
	}
	if kind == v2Policy {
		for _, key := range []string{"base", "target"} {
			if endpoint, ok := fields[key]; ok {
				if err := checkV2Object(endpoint, v2Endpoint); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func checkJSONValue(dec *json.Decoder, depth int) error {
	if depth > 100 {
		return fmt.Errorf("JSON nesting too deep")
	}
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	delim, ok := tok.(json.Delim)
	if !ok {
		return nil
	}
	switch delim {
	case '{':
		seen := make(map[string]bool)
		for dec.More() {
			keyToken, err := dec.Token()
			if err != nil {
				return err
			}
			key, ok := keyToken.(string)
			if !ok || seen[key] {
				return fmt.Errorf("duplicate or invalid JSON object key %q", key)
			}
			seen[key] = true
			if err := checkJSONValue(dec, depth+1); err != nil {
				return err
			}
		}
	case '[':
		for dec.More() {
			if err := checkJSONValue(dec, depth+1); err != nil {
				return err
			}
		}
	default:
		return fmt.Errorf("unexpected JSON delimiter %q", delim)
	}
	_, err = dec.Token()
	return err
}
