/*
Copyright 2026 The Volcano Authors.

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

// Package drafit keeps, in a task's CycleState, the nodes where the task's
// ResourceClaims cannot be allocated now but can be once devices that are
// being released on that node are free.
package drafit

import (
	"sync"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/dynamic-resource-allocation/structured"
	fwk "k8s.io/kube-scheduler/framework"
)

const stateKey fwk.StateKey = "volcano.sh/dra-fit-after-release"

type state struct {
	mu sync.Mutex
	// nodes maps a node name to the devices picked for the task once the
	// devices being released on that node are free.
	nodes map[string]sets.Set[structured.DeviceID]
	// removed holds pods taken off a cloned node by a preemption dry run.
	removed map[types.UID]*v1.Pod
}

func newState() *state {
	return &state{nodes: map[string]sets.Set[structured.DeviceID]{}, removed: map[types.UID]*v1.Pod{}}
}

// Clone gives every preemption dry run its own copy.
func (s *state) Clone() fwk.StateData {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := newState()
	for k, v := range s.nodes {
		c.nodes[k] = v
	}
	for k, v := range s.removed {
		c.removed[k] = v
	}
	return c
}

// Reset starts a fresh record for the task. Call it before filtering nodes.
func Reset(cs fwk.CycleState) {
	cs.Write(stateKey, newState())
}

func get(cs fwk.CycleState) *state {
	if v, err := cs.Read(stateKey); err == nil {
		if s, ok := v.(*state); ok {
			return s
		}
	}
	s := newState()
	cs.Write(stateKey, s)
	return s
}

// SetWaiting records that the task fits on node only after devices are released.
func SetWaiting(cs fwk.CycleState, node string, devices sets.Set[structured.DeviceID]) {
	s := get(cs)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nodes[node] = devices
}

// Clear drops the record for node.
func Clear(cs fwk.CycleState, node string) {
	s := get(cs)
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.nodes, node)
}

// Waiting returns the devices picked for the task on node, if the task has to
// wait for devices to be released there.
func Waiting(cs fwk.CycleState, node string) (sets.Set[structured.DeviceID], bool) {
	s := get(cs)
	s.mu.Lock()
	defer s.mu.Unlock()
	devices, ok := s.nodes[node]
	return devices, ok
}

// WaitsForRelease reports whether the task must be pipelined, not bound, on node.
func WaitsForRelease(cs fwk.CycleState, node string) bool {
	_, ok := Waiting(cs, node)
	return ok
}

// Remove records a pod that a preemption dry run removed from the node.
func Remove(cs fwk.CycleState, pod *v1.Pod) {
	s := get(cs)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.removed[pod.UID] = pod
}

// Restore undoes Remove.
func Restore(cs fwk.CycleState, pod *v1.Pod) {
	s := get(cs)
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.removed, pod.UID)
}

// Removed lists the pods a preemption dry run removed from the node.
func Removed(cs fwk.CycleState) []*v1.Pod {
	s := get(cs)
	s.mu.Lock()
	defer s.mu.Unlock()
	pods := make([]*v1.Pod, 0, len(s.removed))
	for _, pod := range s.removed {
		pods = append(pods, pod)
	}
	return pods
}
