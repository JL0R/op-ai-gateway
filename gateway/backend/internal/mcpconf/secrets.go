// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package mcpconf

import (
	"bytes"
	"encoding/json"
	"strings"
)

// SecretFields names the settings keys of kind that hold secrets: they are
// stored sealed, never returned by the API and reported only as <key>_set.
func SecretFields(kind string) []string {
	if kind == KindWebSearch {
		return []string{"searxng_auth_header", "brave_api_key"}
	}
	return nil
}

func decodeObject(raw json.RawMessage) (map[string]json.RawMessage, error) {
	if t := bytes.TrimSpace(raw); len(t) == 0 || string(t) == "null" {
		return map[string]json.RawMessage{}, nil
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil || m == nil {
		return nil, ErrSettingsInvalid
	}
	return m, nil
}

// MergeSecrets turns the settings req of a write into the document to store:
// a secret key absent in req keeps its value from current, "" clears it and any
// other value is sealed with seal. The other keys pass through unchanged. A
// secret that is not a string, or holds a line break or more than 4096 bytes,
// is ErrSettingsInvalid. An error from seal is returned as it is.
func MergeSecrets(kind string, current, req json.RawMessage, seal func(string) (string, error)) (json.RawMessage, error) {
	out, err := decodeObject(req)
	if err != nil {
		return nil, err
	}
	cur, err := decodeObject(current)
	if err != nil {
		return nil, err
	}
	for _, key := range SecretFields(kind) {
		if err := mergeSecret(out, cur, key, seal); err != nil {
			return nil, err
		}
	}
	return json.Marshal(out)
}

// mergeSecret applies the MergeSecrets rule for one secret key to out: absent
// keeps the value from cur, "" removes it, anything else is validated and
// sealed.
func mergeSecret(out, cur map[string]json.RawMessage, key string, seal func(string) (string, error)) error {
	v, present := out[key]
	if !present {
		if old, ok := cur[key]; ok {
			out[key] = old
		}
		return nil
	}
	var plain string
	if json.Unmarshal(v, &plain) != nil {
		return ErrSettingsInvalid
	}
	if plain == "" {
		delete(out, key)
		return nil
	}
	if len(plain) > maxSecretLen || strings.ContainsAny(plain, "\r\n") {
		return ErrSettingsInvalid
	}
	sealed, err := seal(plain)
	if err != nil {
		return err
	}
	enc, _ := json.Marshal(sealed)
	out[key] = enc
	return nil
}

// MaskSecrets is the document the API returns: the secret keys are removed and
// each is replaced by <key>_set, whether a value is stored.
func MaskSecrets(kind string, stored json.RawMessage) json.RawMessage {
	m, err := decodeObject(stored)
	if err != nil {
		m = map[string]json.RawMessage{}
	}
	for _, key := range SecretFields(kind) {
		var v string
		set := json.Unmarshal(m[key], &v) == nil && v != ""
		delete(m, key)
		m[key+"_set"] = json.RawMessage(boolJSON(set))
	}
	out, _ := json.Marshal(m)
	return out
}

func boolJSON(b bool) string {
	if b {
		return "true"
	}
	return "false"
}

// OpenSecrets returns stored with every secret value opened by open, for use
// at call time. Nothing returned from here may reach an API response or a log.
func OpenSecrets(kind string, stored json.RawMessage, open func(string) (string, error)) (json.RawMessage, error) {
	m, err := decodeObject(stored)
	if err != nil {
		return nil, err
	}
	for _, key := range SecretFields(kind) {
		var v string
		if json.Unmarshal(m[key], &v) != nil || v == "" {
			continue
		}
		plain, err := open(v)
		if err != nil {
			return nil, err
		}
		enc, _ := json.Marshal(plain)
		m[key] = enc
	}
	return json.Marshal(m)
}
