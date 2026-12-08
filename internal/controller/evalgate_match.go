/*
Copyright 2026.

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

package controller

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
)

// How a canary's answer is compared with what is expected. Every matcher
// first trims surrounding whitespace from the answer.
const (
	// matchExact: the answer equals expected (or one of any_of).
	matchExact = "exact"
	// matchNormalized: equal after lower-casing, collapsing whitespace and
	// dropping surrounding quotes and trailing punctuation.
	matchNormalized = "normalized"
	// matchContains: the normalized answer contains the normalized expected
	// text (or one of any_of).
	matchContains = "contains"
	// matchRegex: expected is an RE2 pattern the whole answer must match.
	matchRegex = "regex"
	// matchNumber: the answer is a number within tolerance of expected.
	matchNumber = "number"
	// matchJSON: the answer (optionally in a ``` code fence) is JSON that
	// contains expected_json: every expected object field present and
	// matching, arrays equal element by element, numbers within tolerance.
	matchJSON = "json"

	maxCanaryPatternBytes = 1024
)

// prepare validates c and compiles what matching needs.
func (c *Canary) prepare() error {
	if c.Prompt == "" {
		return errors.New("needs a prompt")
	}
	if c.MaxTokens < 0 {
		return errors.New("max_tokens must not be negative")
	}
	if c.Tolerance < 0 || math.IsNaN(c.Tolerance) || math.IsInf(c.Tolerance, 0) {
		return errors.New("tolerance must be a non-negative number")
	}
	if c.Match == "" {
		c.Match = matchExact
	}
	if c.Tolerance != 0 && c.Match != matchNumber && c.Match != matchJSON {
		return fmt.Errorf("tolerance applies only to %q and %q matching", matchNumber, matchJSON)
	}
	if len(c.AnyOf) > 0 && c.Match != matchExact && c.Match != matchNormalized && c.Match != matchContains {
		return fmt.Errorf("any_of applies only to %q, %q and %q matching", matchExact, matchNormalized, matchContains)
	}
	if c.Match != matchJSON && len(c.ExpectedJSON) > 0 {
		return fmt.Errorf("expected_json applies only to %q matching", matchJSON)
	}
	return c.prepareMatcher()
}

// prepareMatcher checks the expected answer for c's match and compiles it.
func (c *Canary) prepareMatcher() error {
	switch c.Match {
	case matchExact, matchNormalized, matchContains:
		for _, e := range c.alternatives() {
			if strings.TrimSpace(e) == "" || (c.Match != matchExact && normalizeAnswer(e) == "") {
				return errors.New("needs a non-empty expected answer")
			}
		}
		if len(c.alternatives()) == 0 {
			return errors.New("needs an expected answer (expected or any_of)")
		}
	case matchRegex:
		if c.Expected == "" || len(c.Expected) > maxCanaryPatternBytes {
			return fmt.Errorf("needs a pattern in expected of 1 to %d bytes", maxCanaryPatternBytes)
		}
		re, err := regexp.Compile(`^(?:` + c.Expected + `)$`)
		if err != nil {
			return fmt.Errorf("invalid pattern: %w", err)
		}
		c.re = re
	case matchNumber:
		n, ok := parseNumberAnswer(c.Expected)
		if !ok {
			return errors.New("needs a number in expected")
		}
		c.number = n
	case matchJSON:
		if c.Expected != "" {
			return errors.New(`json matching takes its expected value in expected_json, not expected`)
		}
		if len(c.ExpectedJSON) == 0 {
			return errors.New("needs expected_json")
		}
		if err := json.Unmarshal(c.ExpectedJSON, &c.json); err != nil {
			return fmt.Errorf("invalid expected_json: %w", err)
		}
	default:
		return fmt.Errorf("unknown match %q", c.Match)
	}
	return nil
}

// describeExpected is the expected answer as shown in failure messages.
func (c *Canary) describeExpected() string {
	switch c.Match {
	case matchJSON:
		return string(c.ExpectedJSON)
	case matchNumber:
		if c.Tolerance > 0 {
			return fmt.Sprintf("%s ± %g", c.Expected, c.Tolerance)
		}
	}
	if len(c.AnyOf) > 0 {
		return strings.Join(c.alternatives(), " | ")
	}
	return c.Expected
}

func (c *Canary) alternatives() []string {
	if c.Expected == "" {
		return c.AnyOf
	}
	return append([]string{c.Expected}, c.AnyOf...)
}

// matches reports whether answer passes c; c must have been prepared.
func (c *Canary) matches(answer string) bool {
	answer = strings.TrimSpace(answer)
	switch c.Match {
	case matchExact:
		for _, e := range c.alternatives() {
			if answer == strings.TrimSpace(e) {
				return true
			}
		}
	case matchNormalized, matchContains:
		got := normalizeAnswer(answer)
		for _, e := range c.alternatives() {
			want := normalizeAnswer(e)
			if got == want || (c.Match == matchContains && strings.Contains(got, want)) {
				return true
			}
		}
	case matchRegex:
		return c.re.MatchString(answer)
	case matchNumber:
		n, ok := parseNumberAnswer(answer)
		return ok && withinTolerance(n, c.number, c.Tolerance)
	case matchJSON:
		var got any
		dec := json.NewDecoder(bytes.NewReader([]byte(stripCodeFence(answer))))
		if dec.Decode(&got) != nil || dec.More() {
			return false
		}
		return jsonContains(got, c.json, c.Tolerance)
	}
	return false
}

// normalizeAnswer lower-cases s, collapses whitespace and drops surrounding
// quotes and trailing sentence punctuation.
func normalizeAnswer(s string) string {
	s = strings.Join(strings.Fields(strings.ToLower(s)), " ")
	for {
		t := strings.TrimRight(s, ".!?,;:")
		t = strings.TrimSpace(strings.Trim(t, "\"'`"))
		if t == s {
			return s
		}
		s = t
	}
}

// parseNumberAnswer reads a whole answer as one number; trailing sentence
// punctuation is allowed ("42.", "42,", "42!").
func parseNumberAnswer(s string) (float64, bool) {
	s = strings.TrimRight(strings.TrimSpace(s), ".!?,;:")
	n, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
	if err != nil || math.IsNaN(n) || math.IsInf(n, 0) {
		return 0, false
	}
	return n, true
}

// stripCodeFence removes one surrounding ``` fence (with an optional
// language tag), as models often wrap JSON in one.
func stripCodeFence(s string) string {
	if !strings.HasPrefix(s, "```") || !strings.HasSuffix(s, "```") || len(s) < 6 {
		return s
	}
	body := s[3 : len(s)-3]
	if i := strings.IndexByte(body, '\n'); i >= 0 && !strings.ContainsAny(body[:i], "{[\"") {
		body = body[i+1:]
	}
	return strings.TrimSpace(body)
}

// jsonContains reports whether got contains want: objects need every field
// of want (extra fields allowed), arrays the same length with each element
// contained, numbers within tol, everything else equal.
func jsonContains(got, want any, tol float64) bool {
	switch w := want.(type) {
	case map[string]any:
		g, ok := got.(map[string]any)
		if !ok {
			return false
		}
		for k, wv := range w {
			gv, ok := g[k]
			if !ok || !jsonContains(gv, wv, tol) {
				return false
			}
		}
		return true
	case []any:
		g, ok := got.([]any)
		if !ok || len(g) != len(w) {
			return false
		}
		for i := range w {
			if !jsonContains(g[i], w[i], tol) {
				return false
			}
		}
		return true
	case float64:
		g, ok := got.(float64)
		return ok && withinTolerance(g, w, tol)
	default:
		return got == want
	}
}

// withinTolerance reports |got-want| <= tol, allowing for the rounding of
// decimal values in binary (3.14 - 3.13 is slightly more than 0.01).
func withinTolerance(got, want, tol float64) bool {
	return math.Abs(got-want) <= tol+1e-9*math.Max(1, math.Abs(want))
}
