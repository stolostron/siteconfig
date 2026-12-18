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

package v1alpha1

import (
	"fmt"
	"regexp"
	"strings"

	"k8s.io/apimachinery/pkg/util/validation"
)

var restorationKindPattern = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9]*$`)

// ValidateRestorationExclusions validates selectors and wildcard JSON Pointer filters.
func ValidateRestorationExclusions(rules []RestorationExclusion) error {
	for i, rule := range rules {
		if rule.Group != "" && len(validation.IsDNS1123Subdomain(rule.Group)) != 0 {
			return fmt.Errorf("restorationExclusions[%d]: invalid API group", i)
		}
		if !restorationKindPattern.MatchString(rule.Kind) {
			return fmt.Errorf("restorationExclusions[%d]: invalid Kind", i)
		}
		if rule.Paths != nil && len(rule.Paths) == 0 {
			return fmt.Errorf("restorationExclusions[%d]: paths must be omitted or nonempty", i)
		}
		for _, filter := range rule.Paths {
			if _, err := restorationFilterSegments(filter); err != nil {
				return fmt.Errorf("restorationExclusions[%d]: %w", i, err)
			}
		}
	}
	return nil
}

func restorationFilterSegments(filter string) ([]string, error) {
	if !strings.HasPrefix(filter, "/") {
		return nil, fmt.Errorf("path filter must start with /: %q", filter)
	}
	segments := strings.Split(filter[1:], "/")
	for i, segment := range segments {
		if strings.Contains(segment, "**") && segment != "**" {
			return nil, fmt.Errorf("** must be a complete path segment: %q", filter)
		}
		for j := 0; j < len(segment); j++ {
			if segment[j] == '~' {
				j++
				if j == len(segment) || (segment[j] != '0' && segment[j] != '1') {
					return nil, fmt.Errorf("invalid JSON Pointer escape in path filter: %q", filter)
				}
			}
		}
		segments[i] = strings.ReplaceAll(strings.ReplaceAll(segment, "~1", "/"), "~0", "~")
	}
	return segments, nil
}

// MatchesResource matches an API group and Kind, independently of API version.
func (r RestorationExclusion) MatchesResource(group, kind string) bool {
	return r.Group == group && r.Kind == kind
}

// ExcludesPath matches a tracked value or any ancestor/descendant of that value.
// Descendant matches exclude whole lists and atomic maps, which cannot be
// restored partially. Callers pass granular maps' individual tracked entries.
func (r RestorationExclusion) ExcludesPath(path []string, wholeValue bool) bool {
	if r.Paths == nil {
		return true
	}
	for _, filter := range r.Paths {
		segments, err := restorationFilterSegments(filter)
		if err == nil && restorationPathOverlaps(segments, path, wholeValue) {
			return true
		}
	}
	return false
}

func restorationPathOverlaps(filter, path []string, wholeValue bool) bool {
	// Each state is a reachable filter position after consuming a path segment.
	// ** can consume no segments or remain active across any number of them.
	states := make([]bool, len(filter)+1)
	states[0] = true
	for _, segment := range path {
		for i, pattern := range filter {
			if states[i] && pattern == "**" {
				states[i+1] = true
			}
		}
		if states[len(filter)] {
			return true // The filter matched an ancestor of the tracked value.
		}
		next := make([]bool, len(states))
		for i, pattern := range filter {
			if !states[i] {
				continue
			}
			if pattern == "**" {
				next[i] = true
			} else if restorationSegmentMatches(pattern, segment) {
				next[i+1] = true
			}
		}
		states = next
	}
	for i, pattern := range filter {
		if states[i] && pattern == "**" {
			states[i+1] = true
		}
	}
	if !wholeValue {
		return states[len(filter)]
	}
	// Any reachable state can match a descendant of a whole map/list value.
	for _, reachable := range states {
		if reachable {
			return true
		}
	}
	return false
}

func restorationSegmentMatches(pattern, segment string) bool {
	parts := strings.Split(pattern, "*")
	if len(parts) == 1 {
		return pattern == segment
	}
	if !strings.HasPrefix(segment, parts[0]) {
		return false
	}
	segment = segment[len(parts[0]):]
	for _, part := range parts[1 : len(parts)-1] {
		i := strings.Index(segment, part)
		if i < 0 {
			return false
		}
		segment = segment[i+len(part):]
	}
	return strings.HasSuffix(segment, parts[len(parts)-1])
}
