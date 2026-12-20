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

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/amphoralabs/amphora/internal/audit"
)

const (
	flagDir       = "-dir"
	flagOut       = "-out"
	flagPublicKey = "-public-key"
	testChain     = "proxy.p1.1"
	recordsDir    = "records"
	testKeyFile   = "k.pub"
	testModel     = "team-a/llm"
)

func TestKeygenAndVerify(t *testing.T) {
	dir := t.TempDir()
	prefix := filepath.Join(dir, "audit")
	var out, errOut bytes.Buffer
	if code := run([]string{cmdKeygen, flagOut, prefix}, &out, &errOut); code != 0 {
		t.Fatalf("keygen exit %d: %s", code, errOut.String())
	}
	if code := run([]string{cmdKeygen, flagOut, prefix}, &out, &errOut); code == 0 {
		t.Fatal("keygen overwrote an existing key")
	}

	privPEM, err := os.ReadFile(prefix + keyExt)
	if err != nil {
		t.Fatal(err)
	}
	priv, err := audit.ParsePrivateKey(privPEM)
	if err != nil {
		t.Fatal(err)
	}
	records := filepath.Join(dir, recordsDir)
	r, err := audit.NewRecorder(audit.Config{Chain: testChain, Key: priv, Store: audit.DirStore{Root: records}})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Record(audit.Event{Kind: "access", Decision: "deny"}); err != nil {
		t.Fatal(err)
	}
	if err := r.Close(context.Background()); err != nil {
		t.Fatal(err)
	}

	out.Reset()
	if code := run([]string{cmdVerify, flagDir, records, flagPublicKey, prefix + pubExt}, &out, &errOut); code != 0 {
		t.Fatalf("verify exit %d: %s%s", code, out.String(), errOut.String())
	}
	if !strings.Contains(out.String(), "OK "+testChain+": 3 entries") {
		t.Fatalf("verify output = %q", out.String())
	}

	other := filepath.Join(dir, "other")
	if code := run([]string{cmdKeygen, flagOut, other}, &out, &errOut); code != 0 {
		t.Fatal("keygen failed")
	}
	out.Reset()
	if code := run([]string{cmdVerify, flagDir, records, flagPublicKey, other + pubExt}, &out, &errOut); code != 1 {
		t.Fatalf("verify with the wrong key exit %d, want 1: %s", code, out.String())
	}
	if !strings.Contains(out.String(), "FAILED") {
		t.Fatalf("verify output = %q, want FAILED", out.String())
	}
}

func TestUsageErrors(t *testing.T) {
	var out, errOut bytes.Buffer
	for _, args := range [][]string{
		nil, {"nope"}, {cmdVerify}, {cmdVerify, flagDir, "x"},
		{cmdVerify, flagDir, "x", "-s3-bucket", "b", flagPublicKey, testKeyFile},
		{cmdReport}, {cmdReport, flagDir, "x", flagPublicKey, testKeyFile, "-since", "yesterday"},
		{cmdReport, flagDir, "x", flagPublicKey, testKeyFile, "-deployment", "no-namespace"},
		{cmdReport, flagDir, "x", flagPublicKey, testKeyFile, "-format", "pdf"},
		{cmdInventory}, {cmdInventory, flagDir, "x", flagPublicKey, testKeyFile, "-until", "soon"},
		{cmdInventory, flagDir, "x", flagPublicKey, testKeyFile, "-deployment", "no-namespace"},
	} {
		if code := run(args, &out, &errOut); code != 2 {
			t.Errorf("run(%v) exit %d, want 2", args, code)
		}
	}
}

func TestReport(t *testing.T) {
	dir := t.TempDir()
	prefix := filepath.Join(dir, "audit")
	other := filepath.Join(dir, "other")
	var out, errOut bytes.Buffer
	for _, p := range []string{prefix, other} {
		if code := run([]string{cmdKeygen, flagOut, p}, &out, &errOut); code != 0 {
			t.Fatalf("keygen exit %d: %s", code, errOut.String())
		}
	}
	privPEM, err := os.ReadFile(prefix + keyExt)
	if err != nil {
		t.Fatal(err)
	}
	priv, err := audit.ParsePrivateKey(privPEM)
	if err != nil {
		t.Fatal(err)
	}
	records := filepath.Join(dir, recordsDir)
	r, err := audit.NewRecorder(audit.Config{Chain: testChain, Key: priv, Store: audit.DirStore{Root: records}})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Record(audit.Event{Kind: audit.KindDeploymentPhase, Subject: testModel, Decision: "Serving",
		Reason: audit.ReasonEvalGatePassed, Details: map[string]string{audit.DetailPod: "llm-serve"}}); err != nil {
		t.Fatal(err)
	}
	if err := r.Close(context.Background()); err != nil {
		t.Fatal(err)
	}

	out.Reset()
	if code := run([]string{cmdReport, flagDir, records, flagPublicKey, prefix + pubExt, "-since", "2020-01-01"},
		&out, &errOut); code != 0 {
		t.Fatalf("report exit %d: %s", code, errOut.String())
	}
	if !strings.Contains(out.String(), "**Verified.**") || !strings.Contains(out.String(), "### team-a/llm") {
		t.Fatalf("report = %s", out.String())
	}

	jsonFile := filepath.Join(dir, "report.json")
	if code := run([]string{cmdReport, flagDir, records, flagPublicKey, prefix + pubExt, "-format", formatJSON,
		"-o", jsonFile}, &out, &errOut); code != 0 {
		t.Fatalf("json report exit %d: %s", code, errOut.String())
	}
	data, err := os.ReadFile(jsonFile)
	if err != nil {
		t.Fatal(err)
	}
	var rep audit.ActivityReport
	if err := json.Unmarshal(data, &rep); err != nil || !rep.Verified || rep.Deployments[0].Promotions != 1 {
		t.Fatalf("json report %+v (%v)", rep, err)
	}

	// Fail closed: a record that does not verify still gets a report, which
	// says so, and the command fails.
	out.Reset()
	if code := run([]string{cmdReport, flagDir, records, flagPublicKey, other + pubExt}, &out, &errOut); code != 1 {
		t.Fatalf("report with the wrong key exit %d, want 1", code)
	}
	if !strings.Contains(out.String(), "**FAILED.**") {
		t.Fatalf("report = %s", out.String())
	}
}

func TestInventory(t *testing.T) {
	dir := t.TempDir()
	prefix := filepath.Join(dir, "audit")
	other := filepath.Join(dir, "other")
	var out, errOut bytes.Buffer
	for _, p := range []string{prefix, other} {
		if code := run([]string{cmdKeygen, flagOut, p}, &out, &errOut); code != 0 {
			t.Fatalf("keygen exit %d: %s", code, errOut.String())
		}
	}
	privPEM, err := os.ReadFile(prefix + keyExt)
	if err != nil {
		t.Fatal(err)
	}
	priv, err := audit.ParsePrivateKey(privPEM)
	if err != nil {
		t.Fatal(err)
	}
	records := filepath.Join(dir, recordsDir)
	r, err := audit.NewRecorder(audit.Config{Chain: testChain, Key: priv, Store: audit.DirStore{Root: records}})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Record(audit.Event{Kind: audit.KindDeploymentPhase, Subject: testModel, Decision: "Serving",
		Reason: audit.ReasonEvalGatePassed, Details: map[string]string{audit.DetailPod: "llm-serve",
			audit.DetailImage: "registry.example/llm:v1", audit.DetailRegion: "eu-west"}}); err != nil {
		t.Fatal(err)
	}
	if err := r.Close(context.Background()); err != nil {
		t.Fatal(err)
	}

	bomFile := filepath.Join(dir, "bom.json")
	if code := run([]string{cmdInventory, flagDir, records, flagPublicKey, prefix + pubExt, "-namespace", "team-a",
		"-o", bomFile}, &out, &errOut); code != 0 {
		t.Fatalf("inventory exit %d: %s", code, errOut.String())
	}
	data, err := os.ReadFile(bomFile)
	if err != nil {
		t.Fatal(err)
	}
	var bom struct {
		BOMFormat    string `json:"bomFormat"`
		SerialNumber string `json:"serialNumber"`
		Components   []struct {
			Type string `json:"type"`
			Name string `json:"name"`
		} `json:"components"`
	}
	if err := json.Unmarshal(data, &bom); err != nil {
		t.Fatal(err)
	}
	if bom.BOMFormat != "CycloneDX" || !strings.HasPrefix(bom.SerialNumber, "urn:uuid:") || len(bom.Components) != 2 ||
		bom.Components[0].Type != "machine-learning-model" || bom.Components[0].Name != testModel {
		t.Fatalf("inventory %s", data)
	}

	// Fail closed: a record that does not verify still gets an inventory,
	// which says so, and the command fails.
	out.Reset()
	if code := run([]string{cmdInventory, flagDir, records, flagPublicKey, other + pubExt}, &out, &errOut); code != 1 {
		t.Fatalf("inventory with the wrong key exit %d, want 1", code)
	}
	if !strings.Contains(out.String(), `"value": "false"`) {
		t.Fatalf("inventory = %s", out.String())
	}
}
