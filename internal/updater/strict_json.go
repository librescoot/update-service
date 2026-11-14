package updater

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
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
	return json.Unmarshal(data, out)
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
