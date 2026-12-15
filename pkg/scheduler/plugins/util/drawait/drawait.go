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

// Package drawait carries one fact from the predicates plugin to the allocate
// action: the nodes where a task gets its DRA devices only after other pods
// released them. The task must be pipelined to such a node, not bound.
//
// The fact is kept in the task's CycleState, next to the result of the
// upstream DynamicResources filter which it complements.
package drawait

import (
	"sync"

	"k8s.io/apimachinery/pkg/util/sets"
	fwk "k8s.io/kube-scheduler/framework"
)

const stateKey fwk.StateKey = "volcano.sh/dra-wait"

// nodes is the CycleState entry of a task. Nodes are filtered in parallel.
type nodes struct {
	mu    sync.Mutex
	names sets.Set[string]
}

// Clone gives a preemption dry run its own copy.
func (n *nodes) Clone() fwk.StateData {
	n.mu.Lock()
	defer n.mu.Unlock()
	return &nodes{names: n.names.Clone()}
}

func entry(cs fwk.CycleState) *nodes {
	if v, err := cs.Read(stateKey); err == nil {
		if n, ok := v.(*nodes); ok {
			return n
		}
	}
	return nil
}

// Reset forgets the nodes recorded for the task. The predicates plugin calls
// it before the nodes are filtered for the task again.
func Reset(cs fwk.CycleState) {
	cs.Write(stateKey, &nodes{names: sets.New[string]()})
}

// Set records whether the task has to wait for devices on node. It has no
// effect before Reset was called for the task.
func Set(cs fwk.CycleState, node string, wait bool) {
	n := entry(cs)
	if n == nil {
		return
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if wait {
		n.names.Insert(node)
	} else {
		n.names.Delete(node)
	}
}

// MustWait reports whether the task has to wait for devices on node.
func MustWait(cs fwk.CycleState, node string) bool {
	n := entry(cs)
	if n == nil {
		return false
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.names.Has(node)
}
