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
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

const (
	invReleased = "team-a/released"
	invFailed   = "team-b/failed"
	invOld      = "team-b/old"
	invEvicted  = "team-a/evicted"
	podV1       = "p-1"
	podV2       = "p-2"
	regionEU    = "eu-west"
	signerNGC   = "NVIDIA NGC"
	tenantA     = "team-a"
	tenantC     = "team-c"
	imageDigest = "registry.example/vllm@sha256:" +
		"0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
)

// recordLives writes the lives of several deployments and one gated pod as
// the controller, proxy and pod gate record them. It returns the store and
// the time between the first deployment's deletion and the rest.
func recordLives(t *testing.T, priv ed25519.PrivateKey) (DirStore, time.Time) {
	t.Helper()
	store := DirStore{Root: t.TempDir()}
	r, err := NewRecorder(Config{Chain: testChain, Key: priv, Store: store, MaxSegmentEntries: 4})
	if err != nil {
		t.Fatal(err)
	}
	rec := func(evs ...Event) {
		t.Helper()
		for _, ev := range evs {
			if err := r.Record(ev); err != nil {
				t.Fatal(err)
			}
			time.Sleep(time.Millisecond) // distinct entry times
		}
	}
	promote := func(subject, gen, pod, replaces string, current bool) Event {
		d := map[string]string{DetailGeneration: gen, DetailImage: imageDigest, DetailPod: pod, DetailNode: "gpu-1",
			DetailPackingMode: "MIG", DetailTenancyClass: "SingleTenant", DetailModelFilesDigest: "sha256:files" + gen}
		if current {
			d[DetailRegion] = regionEU
		}
		if replaces != "" {
			d[DetailReplaces] = replaces
		}
		return Event{Kind: KindDeploymentPhase, Subject: subject, Decision: phaseServing,
			Reason: ReasonEvalGatePassed, Details: d}
	}
	access := func(subject, tenant string) Event {
		return Event{Kind: KindAccess, Subject: subject, Actor: tenant, Decision: decisionAllow}
	}

	// A release that completes, then a deletion.
	rec(Event{Kind: KindModelFilesVerification, Subject: invReleased, Decision: decisionPass,
		Details: map[string]string{DetailGeneration: "1", DetailPod: podV1, DetailModelSigner: signerNGC}},
		promote(invReleased, "1", podV1, "", true),
		access(invReleased, tenantA),
		promote(invReleased, "2", podV2, podV1, true),
		access(invReleased, tenantC),
		Event{Kind: KindDeploymentRelease, Subject: invReleased, Decision: DecisionReleaseComplete,
			Details: map[string]string{DetailPod: podV2, DetailReplaces: podV1}},
		Event{Kind: KindDeploymentPhase, Subject: invReleased, Decision: PhaseDeleted,
			Details: map[string]string{DetailFrom: phaseServing, DetailPod: podV2}})
	between := time.Now()
	time.Sleep(time.Millisecond)
	// A release whose new version fails: the old one keeps serving.
	rec(promote(invFailed, "1", podV1, "", true),
		promote(invFailed, "2", podV2, podV1, true),
		Event{Kind: KindDeploymentRelease, Subject: invFailed, Decision: decisionFail,
			Details: map[string]string{DetailCandidate: podV2, DetailPod: podV1}},
		// Recorded before releases were marked complete: the new version's
		// promotion ends the old one.
		promote(invOld, "1", podV1, "", false),
		promote(invOld, "2", podV2, podV1, false),
		// Evicted from its region: no longer serving.
		promote(invEvicted, "1", podV1, "", true),
		Event{Kind: KindDeploymentPhase, Subject: invEvicted, Decision: "Pending",
			Details: map[string]string{DetailFrom: phaseServing}},
		Event{Kind: KindPodAdmission, Subject: gatedPod, Decision: decisionAllow,
			Details: map[string]string{"images": imageDigest + ",registry.example/sidecar:v1", "owner": "StatefulSet/srv"}},
		Event{Kind: KindPodAdmission, Subject: "team-a/rogue", Decision: decisionDeny},
		Event{Kind: KindModelFilesVerification, Subject: gatedPod, Decision: decisionPass,
			Details: map[string]string{DetailModelFilesDigest: "sha256:gated", DetailModelSigner: signerNGC,
				DetailNode: "gpu-2"}})
	if err := r.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	return store, between
}

func buildInventory(t *testing.T, store Store, pub ed25519.PublicKey, scope ReportScope) Inventory {
	t.Helper()
	inv, err := BuildInventory(context.Background(), store, []ed25519.PublicKey{pub}, scope, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return inv
}

// lives returns "<deployment> <pod> <endedBy>" for each live period.
func lives(inv Inventory) []string {
	out := make([]string, 0, len(inv.Models))
	for _, m := range inv.Models {
		out = append(out, strings.TrimSpace(m.Deployment+" "+m.Pod+" "+m.EndedBy))
	}
	return out
}

func TestInventoryListsWhatRan(t *testing.T) {
	priv, pub := newKey(t)
	store, _ := recordLives(t, priv)
	inv := buildInventory(t, store, pub, ReportScope{})
	if !inv.Verified {
		t.Fatalf("verification %+v", inv.Verification)
	}
	want := []string{
		invEvicted + " p-1 phase Pending",
		invReleased + " p-1 replaced",
		invReleased + " p-2 deleted",
		invFailed + " p-1",
		invFailed + " p-2 release failed",
		invOld + " p-1 replaced",
		invOld + " p-2",
	}
	if got := lives(inv); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("live periods:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	v1, v2 := inv.Models[1], inv.Models[2]
	if v1.ModelSigner != signerNGC || v1.ModelFilesDigest != "sha256:files1" || v1.Region != regionEU ||
		v1.Node != "gpu-1" || v1.Image != imageDigest || v1.Generation != "1" || v1.Until == "" {
		t.Errorf("first version %+v", v1)
	}
	// Both versions served while the second took over.
	if strings.Join(v1.Tenants, ",") != "team-a,team-c" || strings.Join(v2.Tenants, ",") != tenantC {
		t.Errorf("tenants %v and %v", v1.Tenants, v2.Tenants)
	}
	if v2.ModelSigner != "" {
		t.Errorf("no verified files were recorded for the second pod, signer %q", v2.ModelSigner)
	}
	if inv.Models[3].Until != "" {
		t.Errorf("the version kept after a failed release must still serve: %+v", inv.Models[3])
	}
	if len(inv.GatedPods) != 1 {
		t.Fatalf("gated pods %+v (a refused pod never ran)", inv.GatedPods)
	}
	g := inv.GatedPods[0]
	if g.Pod != gatedPod || len(g.Images) != 2 || g.ModelSigner != signerNGC || g.ModelFilesDigest != "sha256:gated" ||
		g.Node != "gpu-2" || g.Owner != "StatefulSet/srv" {
		t.Errorf("gated pod %+v", g)
	}
}

func TestInventoryScope(t *testing.T) {
	priv, pub := newKey(t)
	store, between := recordLives(t, priv)

	inv := buildInventory(t, store, pub, ReportScope{Namespace: teamB})
	if len(inv.Models) != 4 || len(inv.GatedPods) != 0 {
		t.Errorf("namespace team-b: %v, %d gated pods", lives(inv), len(inv.GatedPods))
	}
	inv = buildInventory(t, store, pub, ReportScope{Deployment: invReleased})
	if len(inv.Models) != 2 {
		t.Errorf("one deployment: %v", lives(inv))
	}
	// After the deletion, the deleted deployment no longer ran.
	inv = buildInventory(t, store, pub, ReportScope{Since: between})
	for _, m := range inv.Models {
		if m.Deployment == invReleased {
			t.Errorf("since %v lists %+v", between, m)
		}
	}
	// Before anything else was promoted, only the first deployment ran, and
	// tenants count only inside the window.
	inv = buildInventory(t, store, pub, ReportScope{Until: between})
	if len(inv.Models) != 2 || len(inv.GatedPods) != 0 {
		t.Errorf("until %v: %v", between, lives(inv))
	}
}

// Fail closed: an inventory from a record that does not verify says so,
// and marks what came from the broken chain.
func TestInventoryOfATamperedRecord(t *testing.T) {
	priv, pub := newKey(t)
	store, _ := recordLives(t, priv)
	rewrite(t, store, 0, func(s *Segment) { s.Entries[1].Subject = "team-z/forged" })
	inv := buildInventory(t, store, pub, ReportScope{})
	if inv.Verified {
		t.Fatal("a tampered record verified")
	}
	for _, m := range inv.Models {
		if !m.Unverified {
			t.Errorf("not marked unverified: %+v", m)
		}
	}
	var buf bytes.Buffer
	if err := WriteCycloneDX(&buf, inv, ""); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), `"name": "amphora:record:verified",
        "value": "false"`) {
		t.Errorf("BOM does not say the record failed:\n%s", buf.String())
	}
}

func TestCycloneDX(t *testing.T) {
	priv, pub := newKey(t)
	store, _ := recordLives(t, priv)
	inv := buildInventory(t, store, pub, ReportScope{})
	var buf bytes.Buffer
	if err := WriteCycloneDX(&buf, inv, "urn:uuid:3e671687-395b-41f5-a30f-a58921a69b79"); err != nil {
		t.Fatal(err)
	}
	var bom cdxBOM
	if err := json.Unmarshal(buf.Bytes(), &bom); err != nil {
		t.Fatal(err)
	}
	if bom.BOMFormat != "CycloneDX" || bom.SpecVersion != "1.6" || bom.SerialNumber == "" {
		t.Fatalf("header %+v", bom)
	}
	types := map[string]int{}
	refs := map[string]bool{}
	for _, c := range bom.Components {
		types[c.Type]++
		if refs[c.BOMRef] {
			t.Errorf("duplicate bom-ref %s", c.BOMRef)
		}
		refs[c.BOMRef] = true
	}
	// 7 live periods + 1 gated pod; 2 distinct images.
	if types[cdxTypeModel] != 8 || types[cdxTypeContainer] != 2 {
		t.Fatalf("components by type %v", types)
	}
	for _, c := range bom.Components {
		if c.BOMRef == "image:"+imageDigest &&
			(len(c.Hashes) != 1 || c.Hashes[0].Alg != "SHA-256" || c.Name != "registry.example/vllm") {
			t.Errorf("pinned image %+v", c)
		}
	}
	for _, d := range bom.Dependencies {
		for _, on := range d.DependsOn {
			if !refs[on] || !refs[d.Ref] {
				t.Errorf("dependency %s -> %s names no component", d.Ref, on)
			}
		}
	}
	model := bom.Components[0]
	got := map[string]string{}
	for _, p := range model.Properties {
		got[p.Name] += p.Value
	}
	if model.Name != invEvicted || got["amphora:region"] != regionEU || got["amphora:live:endedBy"] != "phase Pending" ||
		got["amphora:modelFiles:digest"] != "sha256:files1" {
		t.Errorf("model component %+v", model)
	}
}
