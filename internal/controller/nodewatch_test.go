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
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/event"
)

func TestNodeCapacityChangedPredicate(t *testing.T) {
	node := func(region string) *corev1.Node {
		return &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "n", Labels: map[string]string{RegionLabel: region}}}
	}
	if !nodeCapacityChanged.Create(event.CreateEvent{Object: node("a")}) {
		t.Error("a new node must trigger")
	}
	if !nodeCapacityChanged.Delete(event.DeleteEvent{Object: node("a")}) {
		t.Error("a deleted node must trigger")
	}
	if !nodeCapacityChanged.Update(event.UpdateEvent{ObjectOld: node("a"), ObjectNew: node("b")}) {
		t.Error("a label change must trigger")
	}
	heartbeat := node("a")
	heartbeat.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}
	if nodeCapacityChanged.Update(event.UpdateEvent{ObjectOld: node("a"), ObjectNew: heartbeat}) {
		t.Error("a status-only update (kubelet heartbeat) must not trigger")
	}
	sliced := node("a")
	sliced.Status.Allocatable = corev1.ResourceList{testMIGResource: resource.MustParse("7")}
	if !nodeCapacityChanged.Update(event.UpdateEvent{ObjectOld: node("a"), ObjectNew: sliced}) {
		t.Error("a change in the MIG slices the node offers must trigger")
	}
	withGPUs := node("a")
	withGPUs.Status.Allocatable = corev1.ResourceList{nvidiaGPU: resource.MustParse("2")}
	if !nodeCapacityChanged.Update(event.UpdateEvent{ObjectOld: node("a"), ObjectNew: withGPUs}) {
		t.Error("a change in the GPUs the node offers must trigger")
	}
	lost := node("a")
	lost.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionUnknown}}
	if !nodeCapacityChanged.Update(event.UpdateEvent{ObjectOld: heartbeat, ObjectNew: lost}) {
		t.Error("a node that stops answering must trigger")
	}
	if !nodeCapacityChanged.Update(event.UpdateEvent{ObjectOld: lost, ObjectNew: heartbeat}) {
		t.Error("a node that is back must trigger")
	}
	cordoned := node("a")
	cordoned.Spec.Unschedulable = true
	if !nodeCapacityChanged.Update(event.UpdateEvent{ObjectOld: node("a"), ObjectNew: cordoned}) {
		t.Error("cordoning a node must trigger")
	}
}

func TestModelPodGonePredicate(t *testing.T) {
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p", Labels: map[string]string{hijackedByLabel: "md"}}}
	if !modelPodGone.Delete(event.DeleteEvent{Object: pod}) {
		t.Error("the removal of a deployment's pod frees its place on the node and must trigger")
	}
	if modelPodGone.Update(event.UpdateEvent{ObjectOld: pod, ObjectNew: pod}) {
		t.Error("a pod that is still stopping holds its place and must not trigger")
	}
	if modelPodGone.Delete(event.DeleteEvent{Object: &corev1.Pod{}}) {
		t.Error("a pod that is no deployment's must not trigger")
	}
}
