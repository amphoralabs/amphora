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

package webhook

import (
	"errors"
	"fmt"
	"path"
	"strings"

	corev1 "k8s.io/api/core/v1"

	"github.com/ramin-fazli/amphora/internal/controller"
)

// Model files of pods in enforced namespaces. A pod declares the files its
// model server loads with three annotations; the gate then adds the
// verification step (the same init container Amphora's own deployments
// get) after every init container that may populate them, and refuses the
// pod unless nothing that runs after the check can change them.
const (
	// ModelVolumeAnnotation names the pod volume holding the model files.
	ModelVolumeAnnotation = controller.ModelVolumeAnnotation
	// ModelPathAnnotation is the model directory, relative to the volume root.
	ModelPathAnnotation = controller.ModelPathAnnotation
	// ModelSignatureAnnotation is the OpenSSF Model Signing signature of the
	// model directory, relative to the volume root and outside the directory.
	ModelSignatureAnnotation = controller.ModelSignatureAnnotation
	// RequireModelFilesAnnotation on an enforced namespace, set to "true",
	// refuses pods that do not declare their model files.
	RequireModelFilesAnnotation = "amphora.amphora.sh/require-model-files"

	reasonModelFilesNotDeclared = "ModelFilesNotDeclared"
	reasonModelFilesInvalid     = "InvalidModelFiles"
	reasonModelVerifyOff        = "ModelVerificationNotConfigured"
	reasonModelFilesUnprotected = "ModelFilesUnprotected"
)

var modelFileAnnotations = []string{ModelVolumeAnnotation, ModelPathAnnotation, ModelSignatureAnnotation}

// modelFiles is a pod's declaration of its model files.
type modelFiles struct {
	volume, path, signature string
}

// declaredModelFiles returns the pod's declaration; declared reports whether
// any of the annotations is present.
func declaredModelFiles(pod *corev1.Pod) (mf modelFiles, declared bool) {
	for _, a := range modelFileAnnotations {
		if _, ok := pod.Annotations[a]; ok {
			declared = true
		}
	}
	return modelFiles{
		volume:    pod.Annotations[ModelVolumeAnnotation],
		path:      pod.Annotations[ModelPathAnnotation],
		signature: pod.Annotations[ModelSignatureAnnotation],
	}, declared
}

func (mf modelFiles) valid(pod *corev1.Pod) error {
	var errs []error
	for _, a := range modelFileAnnotations {
		if pod.Annotations[a] == "" {
			errs = append(errs, fmt.Errorf("annotation %s is required with the other model file annotations", a))
		}
	}
	if len(errs) > 0 {
		return errors.Join(errs...)
	}
	if err := controller.CheckModelPaths(mf.path, mf.signature); err != nil {
		return err
	}
	if podVolume(pod, mf.volume) == nil {
		return fmt.Errorf("the pod has no volume %q", mf.volume)
	}
	return nil
}

func podVolume(pod *corev1.Pod, name string) *corev1.Volume {
	for i := range pod.Spec.Volumes {
		if pod.Spec.Volumes[i].Name == name {
			return &pod.Spec.Volumes[i]
		}
	}
	return nil
}

// addModelVerification puts the verification step last among the pod's
// init containers, replacing any container of the same name. Run again
// after another webhook appended init containers, it moves the step back to
// the end.
func (g *PodGate) addModelVerification(pod *corev1.Pod) {
	mf, declared := declaredModelFiles(pod)
	if !declared || g.ModelVerify == nil || mf.valid(pod) != nil {
		return // the validating webhook refuses the pod
	}
	inits := make([]corev1.Container, 0, len(pod.Spec.InitContainers)+1)
	for _, c := range pod.Spec.InitContainers {
		if c.Name != controller.ModelVerifyContainer {
			inits = append(inits, c)
		}
	}
	pod.Spec.InitContainers = append(inits, g.ModelVerify.InitContainer(mf.volume, mf.path, mf.signature))
}

// checkModelFiles refuses a pod whose declared model files are not verified
// before its model server starts, or that something could change after.
func (g *PodGate) checkModelFiles(ns *corev1.Namespace, pod *corev1.Pod) []denial {
	mf, declared := declaredModelFiles(pod)
	if !declared {
		if ns.Annotations[RequireModelFilesAnnotation] == "true" {
			return []denial{{reasonModelFilesNotDeclared, fmt.Errorf(
				"namespace %s requires every pod to declare its model files (annotations %s)",
				ns.Name, strings.Join(modelFileAnnotations, ", "))}}
		}
		return nil
	}
	if g.ModelVerify == nil {
		return []denial{{reasonModelVerifyOff, errors.New(
			"the pod declares model files but the manager trusts no model signer, so they cannot be verified")}}
	}
	if err := mf.valid(pod); err != nil {
		return []denial{{reasonModelFilesInvalid, fmt.Errorf("model files: %w", err)}}
	}
	var errs []error
	errs = append(errs, g.checkVerificationStep(pod, mf)...)
	errs = append(errs, checkVolumeAliases(pod, mf)...)
	for _, c := range runsAfterVerification(pod) {
		errs = append(errs, checkReadsOnly(c, mf)...)
		// A streaming loader given an object storage address would load
		// weights from there, past the verified files. Init containers
		// before the step may fetch from one: the step checks what they wrote.
		if s := controller.RemoteModelSource(c.settings...); s != "" {
			errs = append(errs, fmt.Errorf("%s %s names object storage (%s); it must load the verified files instead",
				c.kind, c.name, s))
		}
		// Remote code would run Python from the model folder.
		if s := controller.RemoteCodeSetting(c.settings...); s != "" && !g.ModelVerify.AllowRemoteCode {
			errs = append(errs, fmt.Errorf("%s %s turns on remote code (%q); with verified model files it may not run "+
				"code from the model folder unless the operator allows it", c.kind, c.name, truncate(s, 80)))
		}
	}
	if len(errs) == 0 {
		return nil
	}
	return []denial{{reasonModelFilesUnprotected, fmt.Errorf("model files: %w", errors.Join(errs...))}}
}

// checkVerificationStep requires the step exactly as the gate adds it: only
// the image pull policy and resources may differ (both set by the cluster's
// own defaulting). No ordinary init container may follow it.
func (g *PodGate) checkVerificationStep(pod *corev1.Pod, mf modelFiles) []error {
	idx := -1
	for i, c := range pod.Spec.InitContainers {
		if c.Name == controller.ModelVerifyContainer {
			idx = i
		}
	}
	if idx < 0 {
		return []error{errors.New("the verification step is missing")}
	}
	var errs []error
	if !g.ModelVerify.MatchesInitContainer(pod.Spec.InitContainers[idx], mf.volume, mf.path, mf.signature) {
		errs = append(errs, errors.New("the verification step was changed"))
	}
	for _, c := range pod.Spec.InitContainers[idx+1:] {
		if !isSidecar(c) {
			errs = append(errs, fmt.Errorf("init container %s runs after the verification step", c.Name))
		}
	}
	return errs
}

// checkVolumeAliases refuses a second volume of the pod backed by the same
// claim: mounted writable, it would reach the verified files.
func checkVolumeAliases(pod *corev1.Pod, mf modelFiles) []error {
	v := podVolume(pod, mf.volume)
	if v.PersistentVolumeClaim == nil {
		return nil
	}
	var errs []error
	for _, o := range pod.Spec.Volumes {
		if o.Name != v.Name && o.PersistentVolumeClaim != nil && o.PersistentVolumeClaim.ClaimName == v.PersistentVolumeClaim.ClaimName {
			errs = append(errs, fmt.Errorf("volume %s uses the same claim %s as the model volume",
				o.Name, v.PersistentVolumeClaim.ClaimName))
		}
	}
	return errs
}

func isSidecar(c corev1.Container) bool {
	return c.RestartPolicy != nil && *c.RestartPolicy == corev1.ContainerRestartPolicyAlways
}

// mountsOf is a container's volume use, of any container kind.
type mountsOf struct {
	kind, name string
	mounts     []corev1.VolumeMount
	devices    []corev1.VolumeDevice
	// settings are the container's command, args and literal env settings
	// (NAME=value).
	settings []string
}

func settingsOf(command, args []string, env []corev1.EnvVar) []string {
	out := append(append([]string(nil), command...), args...)
	for _, e := range env {
		out = append(out, e.Name+"="+e.Value)
	}
	return out
}

// runsAfterVerification lists the containers that run during or after the
// verification step: every container, ephemeral container and sidecar init
// container (a sidecar keeps running whatever its position), and any
// ordinary init container placed after the step. Ordinary init containers
// before it may write the files: they are what the step checks.
func runsAfterVerification(pod *corev1.Pod) []mountsOf {
	var out []mountsOf
	afterStep := false
	for _, c := range pod.Spec.InitContainers {
		if c.Name == controller.ModelVerifyContainer {
			afterStep = true
			continue
		}
		if afterStep || isSidecar(c) {
			out = append(out, mountsOf{"init container", c.Name, c.VolumeMounts, c.VolumeDevices,
				settingsOf(c.Command, c.Args, c.Env)})
		}
	}
	for _, c := range pod.Spec.Containers {
		out = append(out, mountsOf{"container", c.Name, c.VolumeMounts, c.VolumeDevices,
			settingsOf(c.Command, c.Args, c.Env)})
	}
	for _, c := range pod.Spec.EphemeralContainers {
		out = append(out, mountsOf{"ephemeral container", c.Name, c.VolumeMounts, c.VolumeDevices,
			settingsOf(c.Command, c.Args, c.Env)})
	}
	return out
}

// checkReadsOnly requires c to mount the model volume read-only and only at
// the model directory or below: the rest of the volume is not verified.
func checkReadsOnly(c mountsOf, mf modelFiles) []error {
	var errs []error
	for _, m := range c.mounts {
		if m.Name != mf.volume {
			continue
		}
		switch {
		case !m.ReadOnly:
			errs = append(errs, fmt.Errorf("%s %s mounts the model volume writable", c.kind, c.name))
		case m.SubPathExpr != "":
			errs = append(errs, fmt.Errorf("%s %s mounts the model volume with subPathExpr", c.kind, c.name))
		case m.SubPath != mf.path && !strings.HasPrefix(path.Clean(m.SubPath), mf.path+"/"):
			errs = append(errs, fmt.Errorf("%s %s mounts the model volume at %q, outside the verified directory %s",
				c.kind, c.name, m.SubPath, mf.path))
		}
	}
	for _, d := range c.devices {
		if d.Name == mf.volume {
			errs = append(errs, fmt.Errorf("%s %s uses the model volume as a block device", c.kind, c.name))
		}
	}
	return errs
}

// modelFilesChanged reports whether an update changes the pod's model file
// declaration, which is fixed once the pod exists.
func modelFilesChanged(oldPod, pod *corev1.Pod) bool {
	for _, a := range modelFileAnnotations {
		ov, oldOK := oldPod.Annotations[a]
		nv, newOK := pod.Annotations[a]
		if ov != nv || oldOK != newOK {
			return true
		}
	}
	return false
}
