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

package predicates

import (
	"context"
	"sync"

	v1 "k8s.io/api/core/v1"
	resourceapi "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	corev1nodeaffinity "k8s.io/component-helpers/scheduling/corev1/nodeaffinity"
	"k8s.io/dynamic-resource-allocation/cel"
	"k8s.io/dynamic-resource-allocation/resourceclaim"
	"k8s.io/dynamic-resource-allocation/structured"
	"k8s.io/klog/v2"
	fwk "k8s.io/kube-scheduler/framework"
	"k8s.io/kubernetes/pkg/scheduler/framework/plugins/dynamicresources"
	"k8s.io/utils/ptr"

	"volcano.sh/volcano/pkg/scheduler/api"
	"volcano.sh/volcano/pkg/scheduler/framework"
	"volcano.sh/volcano/pkg/scheduler/plugins/util/drafit"
)

// This file lets a task wait for DRA devices that are being released.
//
// Kubernetes 1.37's DynamicResources.Filter only answers "can the claims be
// allocated now". Volcano also needs "can they be allocated once the pods being
// evicted on this node are gone", so that preempt/reclaim can pick victims and
// the task can be pipelined while they terminate. The upstream allocator
// answers that when it is given the allocated devices minus the ones being
// released, plus the ones already promised to other pipelined tasks.
//
// Nothing here is cached on NodeInfo: allocated devices are read from the
// shared DRA manager, devices being released are derived from the tasks in
// Releasing status on the node, and only the promises ("holds") are new state.
// From Kubernetes 1.38 on this is replaced by the upstream DRAPreemption
// support (PreFilterExtensions, NominationExtensions).
//
// Not covered:
//   - devices which are not local to the node (allNodes or a node selector):
//     the claim is treated as released on this node without checking that;
//   - shared devices and consumable capacity: only exclusively allocated
//     devices are freed and held;
//   - a victim pod which is already gone while its claim is not deallocated
//     yet: nothing on the node is in Releasing status any more;
//   - holds do not outlive the session, and devices which are free now are
//     not protected from other tasks by a hold;
//   - extended resources backed by DRA.

// draHold is the set of devices promised to a pipelined task on a node.
type draHold struct {
	node    string
	devices sets.Set[structured.DeviceID]
}

// draHolds lives as long as the plugin instance, which is one session.
type draHolds struct {
	mu    sync.RWMutex
	holds map[api.TaskID]draHold
}

func (h *draHolds) set(task api.TaskID, node string, devices sets.Set[structured.DeviceID]) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.holds == nil {
		h.holds = map[api.TaskID]draHold{}
	}
	h.holds[task] = draHold{node: node, devices: devices}
}

func (h *draHolds) drop(task api.TaskID) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.holds, task)
}

// onNode returns the devices held on node for tasks other than except.
func (h *draHolds) onNode(node string, except api.TaskID) sets.Set[structured.DeviceID] {
	h.mu.RLock()
	defer h.mu.RUnlock()
	devices := sets.New[structured.DeviceID]()
	for task, hold := range h.holds {
		if hold.node == node && task != except {
			devices = devices.Union(hold.devices)
		}
	}
	return devices
}

var (
	draCELCacheOnce sync.Once
	draCELCache     *cel.Cache
)

func (pp *PredicatesPlugin) draCELCache() *cel.Cache {
	draCELCacheOnce.Do(func() {
		draCELCache = cel.NewCache(10, cel.Features{
			EnableConsumableCapacity: pp.features.EnableDRAConsumableCapacity,
			EnableListTypeAttributes: pp.features.EnableDRAListTypeAttributes,
		})
	})
	return draCELCache
}

// draClaimNames returns "namespace/name" of the ResourceClaims the pod uses.
func draClaimNames(pod *v1.Pod) []types.NamespacedName {
	var names []types.NamespacedName
	for i := range pod.Spec.ResourceClaims {
		name, _, err := resourceclaim.Name(pod, &pod.Spec.ResourceClaims[i])
		if err != nil || name == nil {
			continue
		}
		names = append(names, types.NamespacedName{Namespace: pod.Namespace, Name: *name})
	}
	return names
}

func draExclusiveDevices(allocation *resourceapi.AllocationResult, into sets.Set[structured.DeviceID]) {
	for _, result := range allocation.Devices.Results {
		// Admin access does not block other allocations. Shares stay counted,
		// like in the upstream alpha implementation.
		if ptr.Deref(result.AdminAccess, false) || result.ShareID != nil {
			continue
		}
		into.Insert(structured.MakeDeviceID(result.Driver, result.Pool, result.Device))
	}
}

// draClaimsToAllocate returns the pod's claims which still need devices. It
// returns false if one of the pod's claims cannot be used on the node at all.
func (pp *PredicatesPlugin) draClaimsToAllocate(mgr fwk.SharedDRAManager, pod *v1.Pod, node *v1.Node) ([]*resourceapi.ResourceClaim, bool) {
	var claims []*resourceapi.ResourceClaim
	for i := range pod.Spec.ResourceClaims {
		name, _, err := resourceclaim.Name(pod, &pod.Spec.ResourceClaims[i])
		if err != nil {
			return nil, false
		}
		if name == nil {
			continue
		}
		claim, err := mgr.ResourceClaims().Get(pod.Namespace, *name)
		if err != nil {
			return nil, false
		}
		allocation := claim.Status.Allocation
		if allocation == nil {
			allocation = mgr.ResourceClaims().GetPendingAllocation(claim.UID)
		}
		if allocation == nil {
			claims = append(claims, claim)
			continue
		}
		if allocation.NodeSelector != nil {
			selector, err := corev1nodeaffinity.NewNodeSelector(allocation.NodeSelector)
			if err != nil || !selector.Match(node) {
				return nil, false
			}
		}
	}
	return claims, true
}

// draReleasedDevices returns the devices on node which become free once the
// pods that are leaving it are gone: the tasks in Releasing status, plus the
// pods a preemption dry run removed from a cloned node. A claim only counts
// when no pod that stays on the node uses it and nobody else reserved it.
func (pp *PredicatesPlugin) draReleasedDevices(mgr fwk.SharedDRAManager, node *api.NodeInfo, removed []*v1.Pod) sets.Set[structured.DeviceID] {
	leaving := map[types.UID]*v1.Pod{}
	for _, pod := range removed {
		leaving[pod.UID] = pod
	}
	for _, task := range node.Tasks {
		if task.Status == api.Releasing && task.Pod != nil && len(task.Pod.Spec.ResourceClaims) > 0 {
			leaving[task.Pod.UID] = task.Pod
		}
	}
	released := sets.New[structured.DeviceID]()
	if len(leaving) == 0 {
		return released
	}

	staying := sets.New[types.NamespacedName]()
	for _, task := range node.Tasks {
		if task.Pod == nil {
			continue
		}
		if _, ok := leaving[task.Pod.UID]; ok {
			continue
		}
		staying.Insert(draClaimNames(task.Pod)...)
	}

	seen := sets.New[types.NamespacedName]()
	for _, pod := range leaving {
		for _, name := range draClaimNames(pod) {
			if seen.Has(name) || staying.Has(name) {
				continue
			}
			seen.Insert(name)
			claim, err := mgr.ResourceClaims().Get(name.Namespace, name.Name)
			if err != nil {
				continue
			}
			allocation := claim.Status.Allocation
			if allocation == nil {
				allocation = mgr.ResourceClaims().GetPendingAllocation(claim.UID)
			}
			if allocation == nil {
				continue
			}
			reservedForOthers := false
			for _, consumer := range claim.Status.ReservedFor {
				if _, ok := leaving[consumer.UID]; !ok {
					reservedForOthers = true
					break
				}
			}
			if reservedForOthers {
				continue
			}
			draExclusiveDevices(allocation, released)
		}
	}
	return released
}

// draFitsAfterRelease reports whether the task's claims can be allocated on
// node once the devices being released there are free, and which devices the
// allocator picked.
func (pp *PredicatesPlugin) draFitsAfterRelease(ctx context.Context, task *api.TaskInfo, node *api.NodeInfo, cs fwk.CycleState) (sets.Set[structured.DeviceID], bool) {
	mgr := pp.Handle.SharedDRAManager()
	if mgr == nil || task.Pod == nil || node.Node == nil {
		return nil, false
	}
	released := pp.draReleasedDevices(mgr, node, drafit.Removed(cs))
	if released.Len() == 0 {
		// Nothing is being released, so waiting cannot change the upstream answer.
		return nil, false
	}
	claims, ok := pp.draClaimsToAllocate(mgr, task.Pod, node.Node)
	if !ok || len(claims) == 0 {
		return nil, false
	}

	var allocated *structured.AllocatedState
	var err error
	for attempt := 0; attempt < 5; attempt++ {
		// Fails while the claim tracker is being updated concurrently.
		if allocated, err = mgr.ResourceClaims().GatherAllocatedState(); err == nil {
			break
		}
	}
	if err != nil || allocated == nil {
		klog.V(4).InfoS("Failed to gather allocated DRA devices", "err", err)
		return nil, false
	}
	// TODO: index the slices by node once per session instead of handing all
	// of them to the allocator, like the upstream preemption code does.
	slices, err := mgr.ResourceSlices().ListWithDeviceTaintRules()
	if err != nil {
		return nil, false
	}

	devices := allocated.AllocatedDevices.Difference(released).Union(pp.draHolds.onNode(node.Name, task.UID))
	allocator, err := structured.NewAllocator(ctx, dynamicresources.AllocatorFeatures(pp.features), structured.AllocatedState{
		AllocatedDevices:         devices,
		AllocatedSharedDeviceIDs: allocated.AllocatedSharedDeviceIDs,
		AggregatedCapacity:       allocated.AggregatedCapacity,
	}, mgr.DeviceClasses(), slices, pp.draCELCache())
	if err != nil {
		return nil, false
	}
	results, err := allocator.Allocate(ctx, node.Node, claims)
	if err != nil || len(results) != len(claims) {
		return nil, false
	}

	picked := sets.New[structured.DeviceID]()
	for i := range results {
		draExclusiveDevices(&results[i], picked)
	}
	return picked, true
}

// draPreemptionMightHelp reports whether evicting pods from node could free
// devices: some other pod on the node uses ResourceClaims.
func draPreemptionMightHelp(task *api.TaskInfo, node *api.NodeInfo) bool {
	for uid, other := range node.Tasks {
		if uid != task.UID && other.Pod != nil && len(other.Pod.Spec.ResourceClaims) > 0 {
			return true
		}
	}
	return false
}

// draFilterFailed is called when DynamicResources.Filter rejected node with
// UnschedulableAndUnresolvable. It returns true if the task can wait for
// devices on the node, so the node passes. Otherwise it downgrades the status
// to Unschedulable when evicting pods could help, which is what the upstream
// plugin returns itself from Kubernetes 1.38 on.
func (pp *PredicatesPlugin) draFilterFailed(ctx context.Context, task *api.TaskInfo, node *api.NodeInfo, cs fwk.CycleState, status *api.Status) bool {
	if devices, ok := pp.draFitsAfterRelease(ctx, task, node, cs); ok {
		drafit.SetWaiting(cs, node.Name, devices)
		return true
	}
	drafit.Clear(cs, node.Name)
	if status != nil && draPreemptionMightHelp(task, node) {
		status.Code = api.Unschedulable
	}
	return false
}

// draHoldForPipelined records the devices promised to a pipelined task. It
// returns false if the task does not wait for devices on its node, in which
// case the upstream Reserve runs as usual.
func (pp *PredicatesPlugin) draHoldForPipelined(task *api.TaskInfo, cs fwk.CycleState) bool {
	devices, ok := drafit.Waiting(cs, task.NodeName)
	if !ok {
		return false
	}
	pp.draHolds.set(task.UID, task.NodeName, devices)
	return true
}

// draHoldOnDemand covers a task pipelined without a recorded result on the
// session's CycleState, for example after a preemption dry run on clones.
func (pp *PredicatesPlugin) draHoldOnDemand(ssn *framework.Session, task *api.TaskInfo, cs fwk.CycleState) bool {
	node, ok := ssn.Nodes[task.NodeName]
	if !ok {
		return false
	}
	devices, ok := pp.draFitsAfterRelease(context.TODO(), task, node, cs)
	if !ok {
		return false
	}
	drafit.SetWaiting(cs, node.Name, devices)
	pp.draHolds.set(task.UID, node.Name, devices)
	return true
}
