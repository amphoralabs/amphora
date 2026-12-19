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
	"errors"
	"fmt"
	"path"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/validation"

	amphorav1alpha1 "github.com/amphoralabs/amphora/api/v1alpha1"
	"github.com/amphoralabs/amphora/internal/scheduler"
)

// The model server's own settings: spec.args, spec.env and spec.volumes.
// They are applied to pods the controller creates. A running PausePool pod
// cannot gain them (only a container's image can change), so a deployment
// that sets any of them always gets a newly created pod.
const (
	reservedEnvPrefix    = "AMPHORA_"
	reservedVolumePrefix = "amphora-"
	maxArgBytes          = 4096
)

// hasServerConfig reports whether md sets any of the model server's own
// settings.
func hasServerConfig(md *amphorav1alpha1.ModelDeployment) bool {
	return len(md.Spec.Args) > 0 || len(md.Spec.Env) > 0 || len(md.Spec.Volumes) > 0
}

// ValidateServerConfig checks spec.args, spec.env and spec.volumes. The
// admission webhook and the controller both apply it. allowRemoteCode is the
// operator's choice to let model servers with verified files run the code
// shipped with them (ModelVerifyConfig.AllowRemoteCode).
func ValidateServerConfig(spec *amphorav1alpha1.ModelDeploymentSpec, allowRemoteCode bool) error {
	var errs []error
	for i, a := range spec.Args {
		if len(a) > maxArgBytes {
			errs = append(errs, fmt.Errorf("spec.args[%d] is longer than %d bytes", i, maxArgBytes))
		}
	}
	errs = append(errs, validateEnv(spec.Env)...)
	errs = append(errs, validateVolumes(spec)...)
	if spec.ModelFiles != nil {
		errs = append(errs, refuseRemoteWeights(spec)...)
		if !allowRemoteCode {
			errs = append(errs, refuseRemoteCode(spec)...)
		}
	}
	return errors.Join(errs...)
}

// refuseRemoteWeights refuses object storage addresses in the settings of
// a deployment whose model files are verified: the server would load
// unverified weights from there. Values read from a ConfigMap or Secret are
// not visible here; the egress lock covers those.
func refuseRemoteWeights(spec *amphorav1alpha1.ModelDeploymentSpec) []error {
	var errs []error
	for i, a := range spec.Args {
		if s := RemoteModelSource(a); s != "" {
			errs = append(errs, fmt.Errorf("spec.args[%d] names object storage (%s); with spec.modelFiles the server must "+
				"load the verified files at %s", i, s, modelMountPath(spec.ModelFiles)))
		}
	}
	for i, e := range spec.Env {
		if s := RemoteModelSource(e.Value); s != "" {
			errs = append(errs, fmt.Errorf("spec.env[%d] (%s) names object storage (%s); with spec.modelFiles the server "+
				"must load the verified files at %s", i, e.Name, s, modelMountPath(spec.ModelFiles)))
		}
	}
	return errs
}

// refuseRemoteCode refuses settings that turn on remote-code loading in a
// deployment whose model files are verified: the server would run Python code
// from the model folder. Values read from a ConfigMap or Secret are not
// visible here; the verification step refuses code files in the folder.
func refuseRemoteCode(spec *amphorav1alpha1.ModelDeploymentSpec) []error {
	var errs []error
	for i, a := range spec.Args {
		if RemoteCodeSetting(a) != "" {
			errs = append(errs, fmt.Errorf("spec.args[%d] (%q) turns on remote code; with spec.modelFiles the server "+
				"may not run code from the model folder unless the operator allows it (--allow-model-remote-code)",
				i, truncate(a, 80)))
		}
	}
	for i, e := range spec.Env {
		if RemoteCodeSetting(e.Name+"="+e.Value) != "" {
			errs = append(errs, fmt.Errorf("spec.env[%d] (%s) turns on remote code; with spec.modelFiles the server "+
				"may not run code from the model folder unless the operator allows it (--allow-model-remote-code)",
				i, e.Name))
		}
	}
	return errs
}

func validateEnv(env []amphorav1alpha1.ModelEnvVar) []error {
	var errs []error
	seen := map[string]bool{}
	for i, e := range env {
		field := fmt.Sprintf("spec.env[%d]", i)
		if problems := validation.IsEnvVarName(e.Name); len(problems) > 0 {
			errs = append(errs, fmt.Errorf("%s: name %q: %s", field, e.Name, strings.Join(problems, "; ")))
		}
		if strings.HasPrefix(e.Name, reservedEnvPrefix) {
			errs = append(errs, fmt.Errorf("%s: names starting with %s are reserved", field, reservedEnvPrefix))
		}
		if seen[e.Name] {
			errs = append(errs, fmt.Errorf("%s: duplicate name %q", field, e.Name))
		}
		seen[e.Name] = true
		sources := 0
		if e.Value != "" {
			sources++
		}
		if r := e.ConfigMapKeyRef; r != nil {
			sources++
			errs = append(errs, validateKeyRef(field+".configMapKeyRef", r.Name, r.Key)...)
		}
		if r := e.SecretKeyRef; r != nil {
			sources++
			errs = append(errs, validateKeyRef(field+".secretKeyRef", r.Name, r.Key)...)
		}
		if sources > 1 {
			errs = append(errs, fmt.Errorf("%s: set at most one of value, configMapKeyRef and secretKeyRef", field))
		}
	}
	return errs
}

func validateKeyRef(field, name, key string) []error {
	var errs []error
	if problems := validation.IsDNS1123Subdomain(name); len(problems) > 0 {
		errs = append(errs, fmt.Errorf("%s.name %q: %s", field, name, strings.Join(problems, "; ")))
	}
	if problems := validation.IsConfigMapKey(key); len(problems) > 0 {
		errs = append(errs, fmt.Errorf("%s.key %q: %s", field, key, strings.Join(problems, "; ")))
	}
	return errs
}

func validateVolumes(spec *amphorav1alpha1.ModelDeploymentSpec) []error {
	var errs []error
	names, mounts := map[string]bool{}, map[string]bool{}
	modelMount := ""
	if spec.ModelFiles != nil {
		modelMount = modelMountPath(spec.ModelFiles)
	}
	for i, v := range spec.Volumes {
		field := fmt.Sprintf("spec.volumes[%d]", i)
		if problems := validation.IsDNS1123Label(v.Name); len(problems) > 0 {
			errs = append(errs, fmt.Errorf("%s: name %q: %s", field, v.Name, strings.Join(problems, "; ")))
		}
		if strings.HasPrefix(v.Name, reservedVolumePrefix) {
			errs = append(errs, fmt.Errorf("%s: names starting with %s are reserved", field, reservedVolumePrefix))
		}
		if names[v.Name] {
			errs = append(errs, fmt.Errorf("%s: duplicate name %q", field, v.Name))
		}
		names[v.Name] = true

		mp := v.MountPath
		switch {
		case !path.IsAbs(mp) || path.Clean(mp) != mp || mp == "/" || strings.Contains(mp, ":"):
			errs = append(errs, fmt.Errorf("%s: mountPath %q must be a clean absolute path other than /", field, mp))
		case mounts[mp]:
			errs = append(errs, fmt.Errorf("%s: mountPath %q is used twice", field, mp))
		case modelMount != "" && pathsOverlap(mp, modelMount):
			// The model files are verified and mounted read-only there;
			// nothing may cover or sit inside them.
			errs = append(errs, fmt.Errorf("%s: mountPath %q overlaps the model files at %s", field, mp, modelMount))
		}
		mounts[mp] = true

		errs = append(errs, validateVolumeSource(field, v, spec.ModelFiles)...)
	}
	return errs
}

func validateVolumeSource(field string, v amphorav1alpha1.ModelVolume, mf *amphorav1alpha1.ModelFilesSpec) []error {
	var errs []error
	sources := 0
	for _, ref := range []struct{ kind, name string }{
		{"persistentVolumeClaim", v.PersistentVolumeClaim}, {"configMap", v.ConfigMap}, {"secret", v.Secret},
	} {
		if ref.name == "" {
			continue
		}
		sources++
		if problems := validation.IsDNS1123Subdomain(ref.name); len(problems) > 0 {
			errs = append(errs, fmt.Errorf("%s.%s %q: %s", field, ref.kind, ref.name, strings.Join(problems, "; ")))
		}
	}
	if v.EmptyDir != nil {
		sources++
		if m := v.EmptyDir.Medium; m != corev1.StorageMediumDefault && m != corev1.StorageMediumMemory {
			errs = append(errs, fmt.Errorf("%s.emptyDir.medium %q must be empty or Memory", field, m))
		}
	}
	if sources != 1 {
		errs = append(errs, fmt.Errorf("%s: set exactly one of persistentVolumeClaim, configMap, secret and emptyDir",
			field))
	}
	if mf != nil && v.PersistentVolumeClaim != "" && v.PersistentVolumeClaim == mf.PersistentVolumeClaim {
		// A second mount of the verified claim could reach or change the
		// files outside the read-only model directory.
		errs = append(errs, fmt.Errorf("%s: claim %q holds the model files; mount them through spec.modelFiles only",
			field, v.PersistentVolumeClaim))
	}
	return errs
}

// pathsOverlap reports whether a and b are the same directory or one is
// inside the other.
func pathsOverlap(a, b string) bool {
	return a == b || strings.HasPrefix(a, b+"/") || strings.HasPrefix(b, a+"/")
}

// applyServerConfig gives the model container of pod md's args, env and
// volumes.
func applyServerConfig(pod *corev1.Pod, md *amphorav1alpha1.ModelDeployment) {
	model := &pod.Spec.Containers[0]
	if len(md.Spec.Args) > 0 {
		model.Args = append([]string(nil), md.Spec.Args...)
	}
	for _, e := range md.Spec.Env {
		env := corev1.EnvVar{Name: e.Name, Value: e.Value}
		switch {
		case e.ConfigMapKeyRef != nil:
			env.Value, env.ValueFrom = "", &corev1.EnvVarSource{ConfigMapKeyRef: e.ConfigMapKeyRef.DeepCopy()}
		case e.SecretKeyRef != nil:
			env.Value, env.ValueFrom = "", &corev1.EnvVarSource{SecretKeyRef: e.SecretKeyRef.DeepCopy()}
		}
		model.Env = append(model.Env, env)
	}
	for _, v := range md.Spec.Volumes {
		vol := corev1.Volume{Name: v.Name}
		readOnly := v.ReadOnly
		switch {
		case v.PersistentVolumeClaim != "":
			vol.PersistentVolumeClaim = &corev1.PersistentVolumeClaimVolumeSource{
				ClaimName: v.PersistentVolumeClaim, ReadOnly: v.ReadOnly,
			}
		case v.ConfigMap != "":
			vol.ConfigMap = &corev1.ConfigMapVolumeSource{
				LocalObjectReference: corev1.LocalObjectReference{Name: v.ConfigMap},
			}
			readOnly = true
		case v.Secret != "":
			vol.Secret = &corev1.SecretVolumeSource{SecretName: v.Secret}
			readOnly = true
		case v.EmptyDir != nil:
			vol.EmptyDir = &corev1.EmptyDirVolumeSource{Medium: v.EmptyDir.Medium, SizeLimit: v.EmptyDir.SizeLimit}
		}
		pod.Spec.Volumes = append(pod.Spec.Volumes, vol)
		model.VolumeMounts = append(model.VolumeMounts, corev1.VolumeMount{
			Name: v.Name, MountPath: v.MountPath, ReadOnly: readOnly,
		})
	}
}

// validDeployment is md's placement request, or why md cannot run: the
// controller's own check of what admission also refuses.
func validDeployment(md *amphorav1alpha1.ModelDeployment, allowRemoteCode bool) (scheduler.PlacementRequest, error) {
	req, err := placementRequestFor(md)
	if err != nil {
		return req, err
	}
	return req, ValidateServerConfig(&md.Spec, allowRemoteCode)
}
