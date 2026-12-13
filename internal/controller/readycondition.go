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

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	amphorav1alpha1 "github.com/ramin-fazli/amphora/api/v1alpha1"
	"github.com/ramin-fazli/amphora/internal/imageverify"
	"github.com/ramin-fazli/amphora/internal/scheduler"
)

// Reasons of a ModelDeployment's Ready condition (conditionReady). Ready says
// whether the deployment receives traffic and, when it does not, why: the
// reason is a short word for `kubectl get`, the message the full cause.
const (
	reasonServing          = "Serving"
	reasonWarming          = "Warming"
	reasonNoNodeFits       = "NoNodeFits"
	reasonEvicted          = "Evicted"
	reasonPodFailed        = "PodFailed"
	reasonImageNotVerified = "ImageNotVerified"
)

// errEvicted marks a Pending outcome caused by evictAndReplace, so the Ready
// condition can say the deployment was moved off its node rather than that it
// never found one.
var errEvicted = errors.New("evicted from its node")

// setReadyCondition records on md's Ready condition why it is, or is not,
// serving after an outcome of phase caused by err (nil when there is none).
func setReadyCondition(md *amphorav1alpha1.ModelDeployment, phase string, err error) {
	status, reason, message := metav1.ConditionFalse, phase, ""
	if err != nil {
		message = err.Error()
	}
	var backoff *podBackoffError
	switch {
	case phase == PhaseServing:
		status, reason, message = metav1.ConditionTrue, reasonServing, "passed the gate and receives traffic"
	case phase == PhaseWarming && err == nil:
		reason, message = reasonWarming, "the model server is starting; it is tested before it receives traffic"
	case errors.Is(err, errEvicted):
		reason = reasonEvicted
	case errors.Is(err, scheduler.ErrNoCapacity):
		reason = reasonNoNodeFits
	case errors.As(err, &backoff):
		reason = reasonPodFailed
	case errors.Is(err, imageverify.ErrNotPinned), errors.Is(err, imageverify.ErrSignatureInvalid),
		errors.Is(err, imageverify.ErrNoSignature):
		reason = reasonImageNotVerified
	}
	if reason == "" {
		reason = "Unknown"
	}
	if message == "" {
		message = "phase " + phase
	}
	meta.SetStatusCondition(&md.Status.Conditions, metav1.Condition{
		Type:               conditionReady,
		Status:             status,
		Reason:             reason,
		Message:            message,
		ObservedGeneration: md.Generation,
	})
}
