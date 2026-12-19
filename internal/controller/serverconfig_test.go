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
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"

	amphorav1alpha1 "github.com/ramin-fazli/amphora/api/v1alpha1"
)

const (
	cfgClaim   = "weights"
	cfgModelAt = "/models"
	cfgEnv     = "HF_HUB_OFFLINE"
	cfgMount   = "/weights"
	cfgSig     = "m.sig"
	argModel   = "--model"
	streamer   = "runai_streamer"

	remoteCodeFlag = "--trust-remote-code"
)

func TestValidateServerConfig(t *testing.T) {
	ok := func(s *amphorav1alpha1.ModelDeploymentSpec) {}
	for _, tc := range []struct {
		name string
		edit func(*amphorav1alpha1.ModelDeploymentSpec)
		want string // "" means valid
	}{
		{"nothing set", ok, ""},
		{"vllm-style settings", func(s *amphorav1alpha1.ModelDeploymentSpec) {
			s.Args = []string{argModel, cfgMount + "/m"}
			s.Env = []amphorav1alpha1.ModelEnvVar{{Name: cfgEnv, Value: "1"}}
			s.Volumes = []amphorav1alpha1.ModelVolume{{Name: "w", MountPath: cfgMount, PersistentVolumeClaim: cfgClaim}}
		}, ""},
		{"reserved env", func(s *amphorav1alpha1.ModelDeploymentSpec) {
			s.Env = []amphorav1alpha1.ModelEnvVar{{Name: "AMPHORA_MODEL", Value: "x"}}
		}, "reserved"},
		{"bad env name", func(s *amphorav1alpha1.ModelDeploymentSpec) {
			s.Env = []amphorav1alpha1.ModelEnvVar{{Name: "A=B"}}
		}, "name"},
		{"two env sources", func(s *amphorav1alpha1.ModelDeploymentSpec) {
			s.Env = []amphorav1alpha1.ModelEnvVar{{Name: "X", Value: "v", SecretKeyRef: &corev1.SecretKeySelector{
				LocalObjectReference: corev1.LocalObjectReference{Name: "s"}, Key: "k"}}}
		}, "at most one"},
		{"duplicate env", func(s *amphorav1alpha1.ModelDeploymentSpec) {
			s.Env = []amphorav1alpha1.ModelEnvVar{{Name: "X"}, {Name: "X"}}
		}, "duplicate"},
		{"volume without source", func(s *amphorav1alpha1.ModelDeploymentSpec) {
			s.Volumes = []amphorav1alpha1.ModelVolume{{Name: "w", MountPath: "/w"}}
		}, "exactly one"},
		{"volume with two sources", func(s *amphorav1alpha1.ModelDeploymentSpec) {
			s.Volumes = []amphorav1alpha1.ModelVolume{{Name: "w", MountPath: "/w", ConfigMap: "c", Secret: "s"}}
		}, "exactly one"},
		{"reserved volume name", func(s *amphorav1alpha1.ModelDeploymentSpec) {
			s.Volumes = []amphorav1alpha1.ModelVolume{{Name: "amphora-tls", MountPath: "/w", Secret: "s"}}
		}, "reserved"},
		{"relative mount", func(s *amphorav1alpha1.ModelDeploymentSpec) {
			s.Volumes = []amphorav1alpha1.ModelVolume{{Name: "w", MountPath: "w/../x", Secret: "s"}}
		}, "clean absolute"},
		{"root mount", func(s *amphorav1alpha1.ModelDeploymentSpec) {
			s.Volumes = []amphorav1alpha1.ModelVolume{{Name: "w", MountPath: "/", Secret: "s"}}
		}, "clean absolute"},
		{"same mount twice", func(s *amphorav1alpha1.ModelDeploymentSpec) {
			s.Volumes = []amphorav1alpha1.ModelVolume{{Name: "a", MountPath: "/w", Secret: "s"},
				{Name: "b", MountPath: "/w", ConfigMap: "c"}}
		}, "used twice"},
		{"mount inside the model files", func(s *amphorav1alpha1.ModelDeploymentSpec) {
			s.ModelFiles = &amphorav1alpha1.ModelFilesSpec{PersistentVolumeClaim: cfgClaim, Path: "m", SignaturePath: cfgSig}
			s.Volumes = []amphorav1alpha1.ModelVolume{{Name: "w", MountPath: cfgModelAt + "/extra",
				EmptyDir: &amphorav1alpha1.ModelEmptyDir{}}}
		}, "overlaps the model files"},
		{"mount above the model files", func(s *amphorav1alpha1.ModelDeploymentSpec) {
			s.ModelFiles = &amphorav1alpha1.ModelFilesSpec{PersistentVolumeClaim: cfgClaim, Path: "m", SignaturePath: cfgSig,
				MountPath: "/data/models"}
			s.Volumes = []amphorav1alpha1.ModelVolume{{Name: "w", MountPath: "/data",
				EmptyDir: &amphorav1alpha1.ModelEmptyDir{}}}
		}, "overlaps the model files"},
		{"the verified claim mounted again", func(s *amphorav1alpha1.ModelDeploymentSpec) {
			s.ModelFiles = &amphorav1alpha1.ModelFilesSpec{PersistentVolumeClaim: cfgClaim, Path: "m", SignaturePath: cfgSig}
			s.Volumes = []amphorav1alpha1.ModelVolume{{Name: "w", MountPath: "/other", PersistentVolumeClaim: cfgClaim}}
		}, "holds the model files"},
		{"disk-backed scratch", func(s *amphorav1alpha1.ModelDeploymentSpec) {
			s.Volumes = []amphorav1alpha1.ModelVolume{{Name: "w", MountPath: "/tmp/x", EmptyDir: &amphorav1alpha1.ModelEmptyDir{
				Medium: "HugePages"}}}
		}, "medium"},
		{"verified files and a streamer reading object storage", func(s *amphorav1alpha1.ModelDeploymentSpec) {
			s.ModelFiles = &amphorav1alpha1.ModelFilesSpec{PersistentVolumeClaim: cfgClaim, Path: "m", SignaturePath: cfgSig}
			s.Args = []string{"--load-format", streamer, argModel, "s3://bucket/m"}
		}, "spec.args[3] names object storage (s3://)"},
		{"verified files and an object storage address in an option", func(s *amphorav1alpha1.ModelDeploymentSpec) {
			s.ModelFiles = &amphorav1alpha1.ModelFilesSpec{PersistentVolumeClaim: cfgClaim, Path: "m", SignaturePath: cfgSig}
			s.Args = []string{"--model=GS://bucket/m"}
		}, "object storage (gs://)"},
		{"verified files and an object storage address in env", func(s *amphorav1alpha1.ModelDeploymentSpec) {
			s.ModelFiles = &amphorav1alpha1.ModelFilesSpec{PersistentVolumeClaim: cfgClaim, Path: "m", SignaturePath: cfgSig}
			s.Env = []amphorav1alpha1.ModelEnvVar{{Name: "MODEL", Value: "az://container/m"}}
		}, "spec.env[0] (MODEL) names object storage (az://)"},
		{"verified files loaded by the streamer from their mount", func(s *amphorav1alpha1.ModelDeploymentSpec) {
			s.ModelFiles = &amphorav1alpha1.ModelFilesSpec{PersistentVolumeClaim: cfgClaim, Path: "m", SignaturePath: cfgSig}
			s.Args = []string{"--load-format", streamer, argModel, cfgModelAt, "--url", "https://x.example"}
		}, ""},
		{"object storage without verified files is not this check's concern",
			func(s *amphorav1alpha1.ModelDeploymentSpec) { s.Args = []string{argModel, "s3://bucket/m"} }, ""},
		{"verified files and remote code turned on in args", func(s *amphorav1alpha1.ModelDeploymentSpec) {
			s.ModelFiles = &amphorav1alpha1.ModelFilesSpec{PersistentVolumeClaim: cfgClaim, Path: "m", SignaturePath: cfgSig}
			s.Args = []string{argModel, cfgModelAt, remoteCodeFlag}
		}, "spec.args[2] (\"--trust-remote-code\") turns on remote code"},
		{"verified files and remote code turned on in env", func(s *amphorav1alpha1.ModelDeploymentSpec) {
			s.ModelFiles = &amphorav1alpha1.ModelFilesSpec{PersistentVolumeClaim: cfgClaim, Path: "m", SignaturePath: cfgSig}
			s.Env = []amphorav1alpha1.ModelEnvVar{{Name: "TRUST_REMOTE_CODE", Value: "true"}}
		}, "spec.env[0] (TRUST_REMOTE_CODE) turns on remote code"},
		{"verified files and remote code turned off", func(s *amphorav1alpha1.ModelDeploymentSpec) {
			s.ModelFiles = &amphorav1alpha1.ModelFilesSpec{PersistentVolumeClaim: cfgClaim, Path: "m", SignaturePath: cfgSig}
			s.Args = []string{"--no-trust-remote-code"}
			s.Env = []amphorav1alpha1.ModelEnvVar{{Name: "TRUST_REMOTE_CODE", Value: "false"}}
		}, ""},
		{"remote code without verified files is not this check's concern",
			func(s *amphorav1alpha1.ModelDeploymentSpec) { s.Args = []string{remoteCodeFlag} }, ""},
		{"oversized arg", func(s *amphorav1alpha1.ModelDeploymentSpec) {
			s.Args = []string{strings.Repeat("a", maxArgBytes+1)}
		}, "longer than"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec := amphorav1alpha1.ModelDeploymentSpec{Image: testImage}
			tc.edit(&spec)
			err := ValidateServerConfig(&spec, false)
			switch {
			case tc.want == "" && err != nil:
				t.Fatalf("refused: %v", err)
			case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
				t.Fatalf("err = %v, want it to mention %q", err, tc.want)
			}
		})
	}
}

func TestValidateServerConfigRemoteCodeAllowedByOperator(t *testing.T) {
	spec := amphorav1alpha1.ModelDeploymentSpec{Image: testImage, Args: []string{remoteCodeFlag},
		ModelFiles: &amphorav1alpha1.ModelFilesSpec{PersistentVolumeClaim: cfgClaim, Path: "m", SignaturePath: cfgSig}}
	if err := ValidateServerConfig(&spec, false); err == nil {
		t.Fatal("remote code with verified files accepted without the operator allowing it")
	}
	if err := ValidateServerConfig(&spec, true); err != nil {
		t.Fatalf("refused although the operator allows remote code: %v", err)
	}
}

func TestApplyServerConfigMakesConfigMapsAndSecretsReadOnly(t *testing.T) {
	md := &amphorav1alpha1.ModelDeployment{Spec: amphorav1alpha1.ModelDeploymentSpec{Volumes: []amphorav1alpha1.ModelVolume{
		{Name: "c", MountPath: "/c", ConfigMap: "cm"},
		{Name: "s", MountPath: "/s", Secret: "sec"},
		{Name: "p", MountPath: "/p", PersistentVolumeClaim: cfgClaim},
	}}}
	pod := &corev1.Pod{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "model"}}}}
	applyServerConfig(pod, md)
	got := map[string]bool{}
	for _, m := range pod.Spec.Containers[0].VolumeMounts {
		got[m.Name] = m.ReadOnly
	}
	if !got["c"] || !got["s"] || got["p"] {
		t.Errorf("read-only mounts %v: ConfigMaps and Secrets must be read-only, the claim as asked", got)
	}
	if len(pod.Spec.Volumes) != 3 {
		t.Errorf("volumes %v", pod.Spec.Volumes)
	}
}
