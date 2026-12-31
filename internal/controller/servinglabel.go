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
	"context"
	"errors"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	amphorav1beta1 "github.com/amphoralabs/amphora/api/v1beta1"
)

// ServingLabel marks the one pod of a ModelDeployment that passed every check
// and is published as status.endpoint. Anything that routes by pod label,
// such as an inference gateway's pool selector, can select on it to reach
// only tested versions: a pod that is starting, being checked, a release
// candidate or rolled back never carries it. While a release switches, the
// version that served until now keeps it until the new one has it. During a gradual rollout the new
// version, which passed the checks too, carries ServingLabelNext instead, so
// a second pool can select it for its share of traffic.
const (
	ServingLabel      = "amphora.amphora.sh/serving"
	servingLabelValue = labelValueTrue
	// ServingLabelNext is ServingLabel's value on the version being rolled out.
	ServingLabelNext = "next"
)

// servingPodName is the pod of md that should carry ServingLabel, or "".
func servingPodName(md *amphorav1beta1.ModelDeployment) string {
	if md.Status.Phase != PhaseServing || md.Status.Endpoint == "" {
		return ""
	}
	return md.Status.ActivePod
}

// servingLabels is the ServingLabel value each of md's pods should carry;
// pods not listed carry none.
func servingLabels(md *amphorav1beta1.ModelDeployment) map[string]string {
	want := map[string]string{}
	serving := servingPodName(md)
	if serving == "" {
		return want
	}
	want[serving] = servingLabelValue
	if ro := md.Status.Rollout; ro != nil && ro.Pod != "" && ro.Pod != serving {
		want[ro.Pod] = ServingLabelNext
	}
	return want
}

// syncServingLabel sets ServingLabel on md's pods as servingLabels says.
// Removals come first, so an error never leaves an unchecked pod labelled.
// The one exception is a release: the version that served until now, which
// passed the checks too, keeps the label until the new one has it. A gateway's
// pool would otherwise be empty for a moment and refuse requests.
func (r *ModelDeploymentReconciler) syncServingLabel(ctx context.Context, md *amphorav1beta1.ModelDeployment) error {
	var pods corev1.PodList
	if err := r.List(ctx, &pods, client.InNamespace(md.Namespace),
		client.MatchingLabels{hijackedByLabel: md.Name}); err != nil {
		return fmt.Errorf("listing pods for the serving label: %w", err)
	}
	want := servingLabels(md)
	var replaced []*corev1.Pod
	for i := range pods.Items {
		p := &pods.Items[i]
		if _, has := p.Labels[ServingLabel]; !has || want[p.Name] != "" {
			continue
		}
		if len(want) > 0 && servedUntilNow(p) {
			replaced = append(replaced, p)
			continue
		}
		if err := r.patchServingLabel(ctx, p, ""); err != nil {
			return err
		}
	}
	var errs []error
	for i := range pods.Items {
		p := &pods.Items[i]
		if v := want[p.Name]; v != "" && p.Labels[ServingLabel] != v && p.DeletionTimestamp.IsZero() {
			errs = append(errs, r.patchServingLabel(ctx, p, v))
		}
	}
	// Also when the new version could not be labelled: the old one does not stay.
	for _, p := range replaced {
		errs = append(errs, r.patchServingLabel(ctx, p, ""))
	}
	return errors.Join(errs...)
}

// servedUntilNow reports whether pod is a healthy version that carries the
// serving label because it served. A release candidate never does, whoever
// labelled it.
func servedUntilNow(pod *corev1.Pod) bool {
	return pod.Labels[ServingLabel] == servingLabelValue && pod.Labels[roleLabel] != roleCandidate &&
		pod.DeletionTimestamp.IsZero() && podReady(pod)
}

// patchServingLabel sets ServingLabel on pod to value; "" removes it.
func (r *ModelDeploymentReconciler) patchServingLabel(ctx context.Context, pod *corev1.Pod, value string) error {
	patch := client.MergeFrom(pod.DeepCopy())
	if value != "" {
		if pod.Labels == nil {
			pod.Labels = map[string]string{}
		}
		pod.Labels[ServingLabel] = value
	} else {
		delete(pod.Labels, ServingLabel)
	}
	if err := r.Patch(ctx, pod, patch); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("setting the serving label on pod %s to %q: %w", pod.Name, value, err)
	}
	return nil
}
