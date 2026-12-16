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

package util

import (
	"maps"
	"sync"

	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/dynamic-resource-allocation/structured"
	fwk "k8s.io/kube-scheduler/framework"
)

// The DRAFutureIdle mark.
//
// For CPU and memory an action compares the request of a task with node.Idle
// and node.FutureIdle(): a task which fits into Idle is bound, a task which
// only fits into FutureIdle is pipelined.
//
// A node has no such numbers for DRA devices. Only the predicates plugin,
// which runs the DynamicResources filter, knows whether the ResourceClaims of
// a task can be allocated on a node. When they cannot be allocated now, but
// can be once the pods being released on the node are gone, the plugin lets
// the node pass and marks it DRAFutureIdle in the CycleState of the task. The
// allocate action then pipelines the task to the node instead of binding it.
//
// Unlike node.FutureIdle(), which includes the resources which are idle now,
// a node is only marked when the devices are not idle now.

const draFutureIdleKey fwk.StateKey = "volcano.sh/dra-future-idle"

// DRAFutureIdleDevices are the devices which a task gets on a node which is
// marked DRAFutureIdle for it.
type DRAFutureIdleDevices struct {
	// Devices were picked by the DRA allocator when the node was filtered.
	Devices sets.Set[structured.DeviceID]
	// Version is the state version of the predicates plugin at that time. The
	// plugin reuses Devices when it pipelines the task only if its version is
	// still the same: no task was allocated, pipelined or evicted in between.
	Version int64
}

// draFutureIdle is the CycleState entry of a task: the nodes which are marked
// DRAFutureIdle for it. Nodes are filtered in parallel.
type draFutureIdle struct {
	mu    sync.Mutex
	nodes map[string]DRAFutureIdleDevices
}

// Clone gives a preemption dry run its own copy.
func (f *draFutureIdle) Clone() fwk.StateData {
	f.mu.Lock()
	defer f.mu.Unlock()
	return &draFutureIdle{nodes: maps.Clone(f.nodes)}
}

func draFutureIdleOf(cs fwk.CycleState) *draFutureIdle {
	if v, err := cs.Read(draFutureIdleKey); err == nil {
		if f, ok := v.(*draFutureIdle); ok {
			return f
		}
	}
	return nil
}

// ResetDRAFutureIdle removes the marks of the task. The predicates plugin
// calls it before the nodes are filtered for the task again.
func ResetDRAFutureIdle(cs fwk.CycleState) {
	cs.Write(draFutureIdleKey, &draFutureIdle{nodes: map[string]DRAFutureIdleDevices{}})
}

// MarkDRAFutureIdle marks the node for the task: its claims can be allocated
// there once the pods being released are gone, and it gets devices then. It
// has no effect before ResetDRAFutureIdle was called for the task.
func MarkDRAFutureIdle(cs fwk.CycleState, nodeName string, devices DRAFutureIdleDevices) {
	if f := draFutureIdleOf(cs); f != nil {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.nodes[nodeName] = devices
	}
}

// UnmarkDRAFutureIdle removes the mark of the node for the task.
func UnmarkDRAFutureIdle(cs fwk.CycleState, nodeName string) {
	if f := draFutureIdleOf(cs); f != nil {
		f.mu.Lock()
		defer f.mu.Unlock()
		delete(f.nodes, nodeName)
	}
}

// IsDRAFutureIdle reports whether the node is marked for the task: the DRA
// devices of the task are not idle there now, but will be once the pods being
// released are gone. The task must be pipelined to such a node, not bound.
func IsDRAFutureIdle(cs fwk.CycleState, nodeName string) bool {
	_, marked := GetDRAFutureIdleDevices(cs, nodeName)
	return marked
}

// GetDRAFutureIdleDevices returns the devices which the task gets on the
// node, and false if the node is not marked for it.
func GetDRAFutureIdleDevices(cs fwk.CycleState, nodeName string) (DRAFutureIdleDevices, bool) {
	f := draFutureIdleOf(cs)
	if f == nil {
		return DRAFutureIdleDevices{}, false
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	devices, marked := f.nodes[nodeName]
	return devices, marked
}
