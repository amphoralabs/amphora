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

package audit

import (
	"fmt"
	"io"
	"sort"
	"strings"
	"time"
)

// WriteMarkdown renders r for people: whether the record verified first,
// then each deployment's decisions, requests per model and the pod gate.
func WriteMarkdown(w io.Writer, r ActivityReport) error {
	p := &mdWriter{w: w}
	p.line("# Amphora activity report")
	p.line("")
	p.line("Generated %s from the audit record. Scope: %s.", r.GeneratedAt.Format(time.RFC3339), scopeText(r.Scope))
	p.line("")
	p.verification(r)
	p.deployments(r.Deployments)
	p.access(r.Access)
	p.pods(r.PodAdmissions)
	return p.err
}

type mdWriter struct {
	w   io.Writer
	err error
}

func (p *mdWriter) line(format string, args ...any) {
	if p.err != nil {
		return
	}
	_, p.err = fmt.Fprintf(p.w, format+"\n", args...)
}

func scopeText(s ReportScope) string {
	var parts []string
	switch {
	case s.Deployment != "":
		parts = append(parts, "deployment "+s.Deployment)
	case s.Namespace != "":
		parts = append(parts, "namespace "+s.Namespace)
	default:
		parts = append(parts, "all namespaces")
	}
	switch {
	case !s.Since.IsZero() && !s.Until.IsZero():
		parts = append(parts, fmt.Sprintf("from %s to %s", s.Since.Format(time.RFC3339), s.Until.Format(time.RFC3339)))
	case !s.Since.IsZero():
		parts = append(parts, "from "+s.Since.Format(time.RFC3339))
	case !s.Until.IsZero():
		parts = append(parts, "until "+s.Until.Format(time.RFC3339))
	default:
		parts = append(parts, "the whole record")
	}
	return strings.Join(parts, ", ")
}

func (p *mdWriter) verification(r ActivityReport) {
	p.line("## Record verification")
	p.line("")
	if r.Verified {
		p.line("**Verified.** Every chain is intact: each entry links to the one before it, every segment is " +
			"signed by a trusted key, and no segment is missing.")
	} else {
		p.line("**FAILED.** The record does not verify, so this report cannot be relied on. Decisions read " +
			"from chains with problems are marked *unverified*.")
		for _, pr := range r.Verification.Problems {
			p.line("- %s", cell(pr))
		}
	}
	p.line("")
	p.line("| Chain | Entries | First entry | Last entry | Ended | Problems |")
	p.line("|---|---|---|---|---|---|")
	for _, c := range r.Verification.Chains {
		ended := "cleanly"
		if !c.Stopped {
			ended = "still running, or stopped without its final entry"
		}
		p.line("| %s | %d | %s | %s | %s | %s |", cell(c.Chain), c.Entries, c.FirstTime, c.LastTime, ended,
			cell(strings.Join(c.Problems, "; ")))
	}
	p.line("")
	p.line("%d entries fall in the scope. A component that is still running has entries it has not written "+
		"yet; they are not in this report.", r.Entries)
	p.line("")
}

func (p *mdWriter) deployments(ds []DeploymentHistory) {
	p.line("## Model deployments")
	p.line("")
	if len(ds) == 0 {
		p.line("No deployment decisions in the scope.")
		p.line("")
		return
	}
	p.line("| Deployment | Versions promoted | Versions stopped | Approvals |")
	p.line("|---|---|---|---|")
	for _, d := range ds {
		p.line("| %s | %d | %d | %d |", cell(d.Deployment), d.Promotions, d.Stopped, d.Approvals)
	}
	p.line("")
	for _, d := range ds {
		p.line("### %s", d.Deployment)
		p.line("")
		p.events(d.Events, false)
	}
}

func (p *mdWriter) events(evs []ReportEvent, withSubject bool) {
	if withSubject {
		p.line("| Time | Subject | Decision | Details |")
		p.line("|---|---|---|---|")
	} else {
		p.line("| Time | Decision | Version | Details |")
		p.line("|---|---|---|---|")
	}
	for _, e := range evs {
		what := e.What
		if e.Unverified {
			what += " (*unverified*)"
		}
		if withSubject {
			p.line("| %s | %s | %s | %s |", e.Time, cell(e.Subject), cell(what), cell(e.Summary))
			continue
		}
		version := ""
		if e.Generation != "" {
			version = "generation " + e.Generation
		}
		if e.Image != "" {
			version += " `" + strings.ReplaceAll(e.Image, "`", "") + "`"
		}
		p.line("| %s | %s | %s | %s |", e.Time, cell(what), cell(strings.TrimSpace(version)), cell(e.Summary))
	}
	p.line("")
}

func (p *mdWriter) access(as []AccessSummary) {
	p.line("## Requests through the proxy")
	p.line("")
	if len(as) == 0 {
		p.line("No request decisions in the scope.")
		p.line("")
		return
	}
	p.line("| Model | Allowed | Refused | Callers | Tenant not from a certificate |")
	p.line("|---|---|---|---|---|")
	for _, a := range as {
		reasons := make([]string, 0, len(a.Denied))
		for reason, n := range a.Denied {
			reasons = append(reasons, fmt.Sprintf("%d %s", n, reason))
		}
		sort.Strings(reasons)
		refused := "0"
		if len(reasons) > 0 {
			refused = strings.Join(reasons, ", ")
		}
		p.line("| %s | %d | %s | %s | %d |", cell(a.Model), a.Allowed, cell(refused), cell(strings.Join(a.Tenants, ", ")),
			a.AssertedTenant)
	}
	p.line("")
	p.line("Refused requests are counted under the model the caller asked for, which may not exist.")
	p.line("")
}

func (p *mdWriter) pods(s PodSummary) {
	p.line("## Pods checked by the pod gate")
	p.line("")
	p.line("%d pods allowed, %d refused; %d model file checks passed.", s.Allowed, s.Refused, s.ModelFilesPassed)
	p.line("")
	if len(s.Events) > 0 {
		p.events(s.Events, true)
	}
}

// cell makes s safe inside a Markdown table cell.
func cell(s string) string {
	s = strings.ReplaceAll(s, "|", "\\|")
	return strings.ReplaceAll(strings.ReplaceAll(s, "\r", " "), "\n", " ")
}
