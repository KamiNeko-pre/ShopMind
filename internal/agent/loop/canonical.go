package loop

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sort"
	"strconv"
)

// CanonicalArgsHash recursively sorts JSON object keys into canonical JSON and
// returns its lowercase SHA-256 hex digest. Equivalent JSON objects with different
// key ordering or whitespace produce identical hashes. Invalid JSON falls back to
// hashing the trimmed raw input.
func CanonicalArgsHash(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if !json.Valid(trimmed) {
		sum := sha256.Sum256(trimmed)
		return hex.EncodeToString(sum[:])
	}

	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()

	var val any
	if err := dec.Decode(&val); err != nil {
		sum := sha256.Sum256(trimmed)
		return hex.EncodeToString(sum[:])
	}

	var buf bytes.Buffer
	if err := writeCanonicalJSON(&buf, val); err != nil {
		sum := sha256.Sum256(trimmed)
		return hex.EncodeToString(sum[:])
	}

	sum := sha256.Sum256(buf.Bytes())
	return hex.EncodeToString(sum[:])
}

func writeCanonicalJSON(buf *bytes.Buffer, v any) error {
	switch val := v.(type) {
	case nil:
		buf.WriteString("null")
	case bool:
		if val {
			buf.WriteString("true")
		} else {
			buf.WriteString("false")
		}
	case json.Number:
		buf.WriteString(val.String())
	case string:
		encoded, err := encodeJSONString(val)
		if err != nil {
			return err
		}
		buf.Write(encoded)
	case []any:
		buf.WriteByte('[')
		for i, elem := range val {
			if i > 0 {
				buf.WriteByte(',')
			}
			if err := writeCanonicalJSON(buf, elem); err != nil {
				return err
			}
		}
		buf.WriteByte(']')
	case map[string]any:
		keys := make([]string, 0, len(val))
		for k := range val {
			keys = append(keys, k)
		}
		sort.Strings(keys)

		buf.WriteByte('{')
		for i, k := range keys {
			if i > 0 {
				buf.WriteByte(',')
			}
			encodedKey, err := encodeJSONString(k)
			if err != nil {
				return err
			}
			buf.Write(encodedKey)
			buf.WriteByte(':')
			if err := writeCanonicalJSON(buf, val[k]); err != nil {
				return err
			}
		}
		buf.WriteByte('}')
	default:
		encoded, err := json.Marshal(val)
		if err != nil {
			return err
		}
		buf.Write(encoded)
	}
	return nil
}

func encodeJSONString(s string) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(s); err != nil {
		return nil, err
	}
	out := buf.Bytes()
	// json.Encoder.Encode always appends a trailing newline.
	if len(out) > 0 && out[len(out)-1] == '\n' {
		out = out[:len(out)-1]
	}
	return out, nil
}

// makeToolCallID ensures a tool call always has a deterministic non-empty ID.
func makeToolCallID(stepNo, idx int) string {
	return "call_" + strconv.Itoa(stepNo) + "_" + strconv.Itoa(idx)
}
