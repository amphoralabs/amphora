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
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"
)

// The subset of CycloneDX 1.6 (JSON) an inventory uses.
type cdxBOM struct {
	BOMFormat    string          `json:"bomFormat"`
	SpecVersion  string          `json:"specVersion"`
	SerialNumber string          `json:"serialNumber,omitempty"`
	Version      int             `json:"version"`
	Metadata     cdxMetadata     `json:"metadata"`
	Components   []cdxComponent  `json:"components"`
	Dependencies []cdxDependency `json:"dependencies,omitempty"`
}

type cdxMetadata struct {
	Timestamp  string        `json:"timestamp"`
	Tools      cdxTools      `json:"tools"`
	Properties []cdxProperty `json:"properties,omitempty"`
}

type cdxTools struct {
	Components []cdxComponent `json:"components"`
}

type cdxComponent struct {
	Type       string        `json:"type"`
	BOMRef     string        `json:"bom-ref,omitempty"`
	Name       string        `json:"name"`
	Version    string        `json:"version,omitempty"`
	Hashes     []cdxHash     `json:"hashes,omitempty"`
	Properties []cdxProperty `json:"properties,omitempty"`
}

type cdxHash struct {
	Alg     string `json:"alg"`
	Content string `json:"content"`
}

type cdxProperty struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

type cdxDependency struct {
	Ref       string   `json:"ref"`
	DependsOn []string `json:"dependsOn,omitempty"`
}

const (
	cdxTypeModel     = "machine-learning-model"
	cdxTypeContainer = "container"
	propPrefix       = "amphora:"
)

// props builds properties from name/value pairs, leaving out empty values.
func props(kv ...string) []cdxProperty {
	var out []cdxProperty
	for i := 0; i+1 < len(kv); i += 2 {
		if kv[i+1] != "" {
			out = append(out, cdxProperty{Name: propPrefix + kv[i], Value: kv[i+1]})
		}
	}
	return out
}

// WriteCycloneDX writes inv as a CycloneDX 1.6 ML-BOM (JSON): one
// machine-learning-model component per live period and gated pod, one
// container component per image, and each model's dependency on its images.
// Amphora's own facts are properties named "amphora:...". serial, when set,
// is the BOM's serial number (urn:uuid:...).
func WriteCycloneDX(w io.Writer, inv Inventory, serial string) error {
	bom := cdxBOM{BOMFormat: "CycloneDX", SpecVersion: "1.6", SerialNumber: serial, Version: 1,
		Metadata: cdxMetadata{Timestamp: inv.GeneratedAt.Format(time.RFC3339),
			Tools: cdxTools{Components: []cdxComponent{{Type: "application", Name: "amphora-audit"}}},
			Properties: props("record:verified", strconv.FormatBool(inv.Verified),
				"scope:namespace", inv.Scope.Namespace, "scope:deployment", inv.Scope.Deployment,
				"scope:since", timeOrEmpty(inv.Scope.Since), "scope:until", timeOrEmpty(inv.Scope.Until))},
		Components: []cdxComponent{}}
	images := map[string]bool{}
	addImage := func(ref string) string {
		bomRef := "image:" + ref
		if !images[ref] {
			images[ref] = true
			bom.Components = append(bom.Components, imageComponent(bomRef, ref))
		}
		return bomRef
	}
	for _, m := range inv.Models {
		ref := fmt.Sprintf("model:%s:%d", m.Chain, m.Seq)
		p := props("source", "ModelDeployment", "pod", m.Pod, "node", m.Node, "region", m.Region,
			"packingMode", m.PackingMode, "tenancyClass", m.TenancyClass,
			"modelFiles:digest", m.ModelFilesDigest, "modelFiles:signer", m.ModelSigner,
			"live:from", m.From, "live:until", m.Until, "live:endedBy", m.EndedBy,
			"record:entry", fmt.Sprintf("%s/%d", m.Chain, m.Seq), "record:unverified", trueOrEmpty(m.Unverified))
		for _, t := range m.Tenants {
			p = append(p, cdxProperty{Name: propPrefix + "tenant", Value: t})
		}
		bom.Components = append(bom.Components, cdxComponent{Type: cdxTypeModel, BOMRef: ref, Name: m.Deployment,
			Version: m.Generation, Properties: p})
		dep := cdxDependency{Ref: ref}
		if m.Image != "" {
			dep.DependsOn = append(dep.DependsOn, addImage(m.Image))
		}
		bom.Dependencies = append(bom.Dependencies, dep)
	}
	for _, g := range inv.GatedPods {
		ref := fmt.Sprintf("pod:%s:%d", g.Chain, g.Seq)
		bom.Components = append(bom.Components, cdxComponent{Type: cdxTypeModel, BOMRef: ref, Name: g.Pod,
			Properties: props("source", "pod gate", "owner", g.Owner, "node", g.Node,
				"modelFiles:digest", g.ModelFilesDigest, "modelFiles:signer", g.ModelSigner, "admitted", g.Admitted,
				"record:entry", fmt.Sprintf("%s/%d", g.Chain, g.Seq), "record:unverified", trueOrEmpty(g.Unverified))})
		dep := cdxDependency{Ref: ref}
		for _, img := range g.Images {
			dep.DependsOn = append(dep.DependsOn, addImage(img))
		}
		bom.Dependencies = append(bom.Dependencies, dep)
	}
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(bom)
}

// imageComponent describes an image reference; a digest-pinned one carries
// its digest as a SHA-256 hash.
func imageComponent(bomRef, ref string) cdxComponent {
	c := cdxComponent{Type: cdxTypeContainer, BOMRef: bomRef, Name: ref, Properties: props("image", ref)}
	if name, digest, ok := strings.Cut(ref, "@"); ok {
		c.Name, c.Version = name, digest
		if hex, ok := strings.CutPrefix(digest, "sha256:"); ok && len(hex) == 64 {
			c.Hashes = []cdxHash{{Alg: "SHA-256", Content: hex}}
		}
	}
	return c
}

func timeOrEmpty(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

func trueOrEmpty(b bool) string {
	if b {
		return "true"
	}
	return ""
}
