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
package proxy

import (
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/util/validation"
)

// FuzzXFCCTenant checks that a tenant is only ever read from a header that
// names it as the one common name of a whole Subject field, and that what is
// returned is always a namespace name.
func FuzzXFCCTenant(f *testing.F) {
	for _, s := range []string{
		`By=spiffe://cluster.local/ns/a/sa/b;Hash=abc;Subject="CN=team-a,O=example";URI=`,
		`Subject="CN=team-a"`,
		`Hash=x;Subject="O=x,CN=team-b";URI=spiffe://x`,
		`Subject="CN=a,CN=b"`,
		`Subject="CN=team-a\",CN=team-b"`,
		`xSubject="CN=team-a"`,
		`By=a;Subject="CN=team-a",By=b;Subject="CN=team-b"`,
	} {
		f.Add(s, "")
	}
	f.Add(`Subject="CN=team-a"`, `Subject="CN=team-b"`)
	f.Fuzz(func(t *testing.T, first, second string) {
		values := []string{first}
		if second != "" {
			values = append(values, second)
		}
		tenant, ok := xfccTenant(values)
		if !ok {
			return
		}
		if len(values) != 1 {
			t.Fatalf("tenant %q read from %d headers", tenant, len(values))
		}
		if errs := validation.IsDNS1123Label(tenant); len(errs) > 0 {
			t.Fatalf("tenant %q is not a namespace name: %v", tenant, errs)
		}
		if !strings.Contains(first, `Subject="`) || !strings.Contains(first, "CN="+tenant) ||
			strings.Contains(first, ",By=") {
			t.Fatalf("tenant %q not named by %q", tenant, first)
		}
	})
}

// FuzzBodyModel checks that a model read from a request body is always a
// single resource name: never a namespace-qualified one.
func FuzzBodyModel(f *testing.F) {
	for _, s := range []string{
		`{"model":"llm","prompt":"hi"}`,
		`{"model":"team-b/llm"}`,
		`{"model":"a.b"}`,
		`{"model":""}`,
		`{"model":1}`,
		`{"model":"llm","model":"x/y"}`,
		`{"Model":"llm"}`,
		`[]`,
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, body string) {
		model, ok := bodyModel(strings.NewReader(body))
		if !ok {
			return
		}
		if strings.Contains(model, "/") || len(validation.IsDNS1123Subdomain(model)) > 0 {
			t.Fatalf("model %q accepted from %q", model, body)
		}
	})
}

// FuzzTenantPath: a path the check lets through never starts with another
// namespace's name, and never holds something the gateway could read as a
// different path.
func FuzzTenantPath(f *testing.F) {
	for _, s := range []string{
		"/", pathCompletions, "/team-a/llm/v1/completions", "/team-b/llm",
		"/publishers/team-a/models/x/v1/completions", "/publishers/team-b/models/x",
		"/team-a/../team-b", "/team-a%2f..%2fteam-b", "//team-b", `/team-a\x`,
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, path string) {
		if !tenantPath(path, "team-a") {
			return
		}
		if strings.ContainsAny(path, `%\`) || strings.Contains(path, "//") ||
			strings.Contains(path+"/", "/../") || strings.Contains(path+"/", "/./") {
			t.Fatalf("path %q let through", path)
		}
		segments := strings.Split(strings.TrimPrefix(path, "/"), "/")
		switch first := segments[0]; {
		case path == "/", first == "v1", first == "team-a":
		case first == "publishers" && len(segments) > 1 && segments[1] == "team-a":
		default:
			t.Fatalf("path %q let through for team-a", path)
		}
	})
}
