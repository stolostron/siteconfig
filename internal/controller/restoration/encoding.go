/*
Copyright 2026 Red Hat, Inc.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package restoration

import (
	"encoding/json"
	"fmt"
	"strings"

	kjson "k8s.io/apimachinery/pkg/util/json"
)

const recordVersion = 1

// Keep the wire format separate from the working representation: an omitted
// value means absent, while explicit null and other zero values remain present.
// RawMessage preserves that distinction and avoids interpreting user data as
// bookkeeping (including objects with keys named "present" or "value").
type compactField struct {
	Path     string          `json:"path"`
	Original json.RawMessage `json:"original,omitempty"`
	Retiring bool            `json:"retiring,omitempty"`
	Implicit bool            `json:"implicit,omitempty"`
}

type compactRecord struct {
	Version    int            `json:"version"`
	Owner      string         `json:"owner"`
	APIVersion string         `json:"apiVersion"`
	Manager    string         `json:"manager,omitempty"`
	Fields     []compactField `json:"fields,omitempty"`
	Parents    []string       `json:"parents,omitempty"`
}

// encodeRecord serializes recovery state into the compact annotation format,
// using JSON Pointer paths and omitting values that were absent.
func encodeRecord(r *record) ([]byte, error) {
	wire := compactRecord{Version: recordVersion, Owner: r.Owner, APIVersion: r.APIVersion, Manager: r.Manager}
	for _, f := range r.Fields {
		original, err := encodeValue(f.Original)
		if err != nil {
			return nil, err
		}
		wire.Fields = append(wire.Fields, compactField{
			Path: pointer(f.Path), Original: original, Retiring: f.Retiring, Implicit: f.Implicit,
		})
	}
	for _, path := range r.Parents {
		wire.Parents = append(wire.Parents, pointer(path))
	}
	data, err := json.Marshal(wire)
	if err != nil {
		return nil, fmt.Errorf("encode compact record: %w", err)
	}
	return data, nil
}

// decodeRecord checks the format version and reconstructs paths and value
// presence from the annotation. readRecord validates the recovered paths before use.
func decodeRecord(data []byte) (*record, error) {
	var wire compactRecord
	if err := kjson.Unmarshal(data, &wire); err != nil {
		return nil, fmt.Errorf("decode recovery record: %w", err)
	}
	if wire.Version != recordVersion {
		return nil, fmt.Errorf("unsupported recovery version %d", wire.Version)
	}
	r := &record{Owner: wire.Owner, APIVersion: wire.APIVersion, Manager: wire.Manager}
	for _, f := range wire.Fields {
		path, err := parsePointer(f.Path)
		if err != nil {
			return nil, err
		}
		original, err := decodeValue(f.Original)
		if err != nil {
			return nil, err
		}
		r.Fields = append(r.Fields, field{Path: path, Original: original, Retiring: f.Retiring, Implicit: f.Implicit})
	}
	for _, p := range wire.Parents {
		path, err := parsePointer(p)
		if err != nil {
			return nil, err
		}
		r.Parents = append(r.Parents, path)
	}
	return r, nil
}

// encodeValue uses an omitted JSON value for absence and preserves explicit null
// and zero values as present, without wrapping resource data in bookkeeping keys.
func encodeValue(v value) (json.RawMessage, error) {
	if !v.Present {
		return nil, nil
	}
	data, err := json.Marshal(v.Value)
	if err != nil {
		return nil, fmt.Errorf("encode field value: %w", err)
	}
	return data, nil
}

// decodeValue restores presence from an optional JSON value while retaining the
// integer representation used by Kubernetes unstructured objects.
func decodeValue(data json.RawMessage) (value, error) {
	if len(data) == 0 {
		return value{}, nil
	}
	var v any
	// Use Kubernetes' decoder to retain integer precision for unstructured data.
	if err := kjson.Unmarshal(data, &v); err != nil {
		return value{}, fmt.Errorf("decode field value: %w", err)
	}
	return value{Present: true, Value: v}, nil
}

// parsePointer decodes JSON Pointer segments and rejects malformed escapes.
// It accepts the root pointer here; recovery-path validation rejects it later.
func parsePointer(path string) ([]string, error) {
	if path == "" {
		// The root is rejected by recovery-path validation.
		return nil, nil
	}
	if !strings.HasPrefix(path, "/") {
		return nil, fmt.Errorf("recovery path must be a JSON Pointer")
	}
	parts := strings.Split(path[1:], "/")
	for i, part := range parts {
		for j := 0; j < len(part); j++ {
			if part[j] == '~' {
				j++
				if j == len(part) || (part[j] != '0' && part[j] != '1') {
					return nil, fmt.Errorf("invalid JSON Pointer escape in recovery path")
				}
			}
		}
		parts[i] = strings.ReplaceAll(strings.ReplaceAll(part, "~1", "/"), "~0", "~")
	}
	return parts, nil
}
