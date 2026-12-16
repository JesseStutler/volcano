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
	"errors"
	"maps"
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
	"volcano.sh/volcano/pkg/scheduler/plugins/util"
)

// FutureIdle for DRA devices.
//
// For CPU and memory every node has Idle, Releasing and Pipelined, and
//
//	FutureIdle = Idle + Releasing - Pipelined
//
// A task which fits into Idle is bound. A task which only fits into
// FutureIdle is pipelined: it waits on the node for the pods which are being
// released. Preempt and reclaim evict pods until the task fits into
// FutureIdle.
//
// A node has no such numbers for DRA devices, and in Kubernetes 1.37
// DynamicResources.Filter only answers the Idle question: can the claims of
// the pod be allocated on the node now? This file answers the FutureIdle
// question. It asks the upstream allocator again, with a different set of
// taken devices (draFitsAfterRelease):
//
//	  devices allocated now        read from the shared DRA manager
//	- devices being released       like Releasing: of the pods in Releasing
//	                               status on the node, and of the pods which
//	                               a preemption dry run removed from it
//	+ devices of pipelined tasks   like Pipelined: promised to the other
//	                               tasks pipelined in this session
//
// The answer refines the result of the upstream filter
// (draRecheckFilterResult):
//
//	upstream filter   asked again                 the node
//	---------------   -------------------------   ----------------------------
//	passes            (not asked)                 passes, the task is bound
//	no devices now    the claims fit              passes and is marked
//	                                              DRAFutureIdle, the task is
//	                                              pipelined
//	no devices now    the claims do not fit,      is Unschedulable: preempt and
//	                  other pods use claims       reclaim may evict pods there
//	no devices now    the claims do not fit       stays unresolvable
//
// Nothing is cached on NodeInfo. The state is:
//
//   - the DRAFutureIdle mark (package plugins/util), in the task's
//     CycleState: the nodes which draRecheckFilterResult marked, each with
//     the devices which the allocator picked for the task. The allocate
//     action reads it to pipeline the task instead of binding it, and
//     draReservePipelined to reuse the devices.
//   - the pipelined devices (draPipelinedDevices), in the plugin and
//     therefore for one session: the devices promised to a pipelined task.
//     Added when the task is pipelined (runReservePlugins, from the allocate
//     event handler) and dropped when that is undone (runUnReservePlugins,
//     from the deallocate event handler). Statement calls the two handlers in
//     pairs, so a rollback needs no code.
//   - the simulation (draSimulation), in the cloned CycleState of a
//     preemption dry run: the pods which the dry run removed from its copy of
//     the node.
//   - the state version (draVersion), in the plugin: a counter of the
//     allocate and deallocate events, which tells whether the devices in a
//     mark are still right when the task is pipelined (draStateChanged).
//
// Kubernetes 1.38 implements this in DynamicResources itself (KEP-5690,
// feature gate DRAPreemption), and this file can go away:
//
//	draRecheckFilterResult, draFitsAfterRelease   Filter, PreFilterExtensions
//	draSimulation                                 preemptionSimulationState
//	draPipelinedDevices, draReservePipelined      preemptionTracker,
//	                                              NominationExtensions
//
// Not covered:
//   - devices which are not local to the node (allNodes or a node selector):
//     their claim is treated as released on this node without checking that;
//   - a claim shared by several pods when only some of them leave, see
//     draDevicesBeingReleased;
//   - shared devices and consumable capacity, see draExclusiveDevices;
//   - a victim pod which is gone while its claim is not deallocated yet:
//     nothing on the node is in Releasing status any more;
//   - the pipelined devices do not outlive the session, and do not protect a
//     device which is free now from other tasks;
//   - extended resources backed by DRA.

// draRecheckFilterResult refines the status which DynamicResources.Filter
// returned for node, as the table above shows.
func (pp *PredicatesPlugin) draRecheckFilterResult(ctx context.Context, task *api.TaskInfo, node *api.NodeInfo, cs fwk.CycleState, status *api.Status) *api.Status {
	// The node may be marked from an earlier run of the filter for the task.
	util.UnmarkDRAFutureIdle(cs, node.Name)
	if status.Code != api.UnschedulableAndUnresolvable {
		return status
	}
	if devices, fits := pp.draFitsAfterRelease(ctx, task, node, cs); fits {
		util.MarkDRAFutureIdle(cs, node.Name, util.DRAFutureIdleDevices{Devices: devices, Version: pp.draVersion.Load()})
		return &api.Status{Code: api.Success}
	}
	if pp.draPreemptionMightHelp(task, node) {
		status.Code = api.Unschedulable
	}
	return status
}

// draReservePipelined is Reserve of the DynamicResources plugin for a
// pipelined task.
//
// The devices of a pipelined task are either free now, and it waits for
// something else, for example CPU: the upstream plugin keeps them in flight,
// as before. Or the task waits for the devices themselves: upstream Reserve
// has nothing to reserve yet and fails, so the devices are recorded as
// pipelined instead.
func (pp *PredicatesPlugin) draReservePipelined(ssn *framework.Session, task *api.TaskInfo, cs fwk.CycleState, upstream fwk.ReservePlugin) *fwk.Status {
	// The filter marked the node DRAFutureIdle and nothing has changed since:
	// the task gets the devices which the allocator picked then.
	if picked, marked := util.GetDRAFutureIdleDevices(cs, task.NodeName); marked && picked.Version == pp.draVersion.Load() {
		pp.draPipelined.set(task.UID, task.NodeName, picked.Devices)
		return nil
	}

	status := upstream.Reserve(context.TODO(), cs, task.Pod, task.Pod.Spec.NodeName)
	if status.IsSuccess() {
		return status
	}

	// The task waits for devices, but those which the filter picked cannot be
	// reused, so the allocator has to pick again:
	//   - the state has changed since the node was filtered. The allocate
	//     action filters all tasks of a job with nominated nodes before it
	//     pipelines them, so two of them may have got the same devices;
	//   - or there is no mark: a preemption dry run filters with a clone of
	//     the CycleState, and removes pods which were not evicted yet then.
	node, found := ssn.Nodes[task.NodeName]
	if !found {
		return status
	}
	devices, fits := pp.draFitsAfterRelease(context.TODO(), task, node, cs)
	if !fits {
		return status
	}
	pp.draPipelined.set(task.UID, node.Name, devices)
	return nil
}

// draStateChanged is called for every allocate and deallocate event: a task
// was allocated, pipelined or evicted, or that was undone. The devices which
// the allocator picked for a task before the event may be taken now, or may
// no longer be released, so draReservePipelined does not reuse them.
func (pp *PredicatesPlugin) draStateChanged() {
	pp.draVersion.Add(1)
}

// draFitsAfterRelease reports whether the task's claims can be allocated on
// node once the pods leaving it are gone, and which devices the allocator
// picked for them. It is to DRA devices what
// task.InitResreq.LessEqual(node.FutureIdle()) is to CPU and memory.
func (pp *PredicatesPlugin) draFitsAfterRelease(ctx context.Context, task *api.TaskInfo, node *api.NodeInfo, cs fwk.CycleState) (sets.Set[structured.DeviceID], bool) {
	mgr := pp.Handle.SharedDRAManager()
	if mgr == nil {
		return nil, false
	}
	beingReleased := draDevicesBeingReleased(mgr, node, cs)
	if beingReleased.Len() == 0 {
		// Nobody leaves the node with devices, so waiting changes nothing.
		return nil, false
	}
	claims, usable := draClaimsWithoutDevices(mgr, task.Pod, node.Node)
	if !usable || len(claims) == 0 {
		return nil, false
	}

	taken, err := draAllocatedNow(mgr)
	if err != nil {
		klog.V(4).InfoS("Failed to list the allocated DRA devices", "err", err)
		return nil, false
	}
	// Free the devices being released before adding the pipelined ones: a
	// device promised to a pipelined task is usually one which a leaving pod
	// still has.
	taken.AllocatedDevices = taken.AllocatedDevices.Difference(beingReleased).Union(pp.draPipelined.onNode(node.Name, task.UID))

	// TODO: index the slices by node once per session instead of handing all
	// of them to the allocator, like the upstream preemption code does.
	slices, err := mgr.ResourceSlices().ListWithDeviceTaintRules()
	if err != nil {
		return nil, false
	}
	allocator, err := structured.NewAllocator(ctx, dynamicresources.AllocatorFeatures(pp.features), *taken, mgr.DeviceClasses(), slices, pp.draCELCache())
	if err != nil {
		return nil, false
	}
	results, err := allocator.Allocate(ctx, node.Node, claims)
	if err != nil || len(results) != len(claims) {
		return nil, false
	}

	picked := sets.New[structured.DeviceID]()
	for i := range results {
		picked.Insert(draExclusiveDevices(&results[i])...)
	}
	klog.V(4).InfoS("ResourceClaims fit once devices are released", "task", klog.KObj(task.Pod), "node", node.Name, "devices", picked.Len())
	return picked, true
}

// draPreemptionMightHelp reports whether evicting pods from node could give
// the task its devices: nothing but devices is missing for its claims, and
// another pod on the node uses claims.
func (pp *PredicatesPlugin) draPreemptionMightHelp(task *api.TaskInfo, node *api.NodeInfo) bool {
	mgr := pp.Handle.SharedDRAManager()
	if mgr == nil {
		return false
	}
	if claims, usable := draClaimsWithoutDevices(mgr, task.Pod, node.Node); !usable || len(claims) == 0 {
		return false
	}
	for _, other := range node.Tasks {
		if other.UID != task.UID && other.Pod != nil && len(other.Pod.Spec.ResourceClaims) > 0 {
			return true
		}
	}
	return false
}

// draDevicesBeingReleased returns the devices on node which are free once
// the pods leaving it are gone. It is to DRA devices what node.Releasing is
// to CPU and memory, but it is computed from the ResourceClaims of the
// leaving pods when it is needed instead of being kept on NodeInfo.
//
// Only devices which are certainly freed count:
//
//   - Their claim must be used by leaving pods only. Preempting a claim which
//     several pods share is not handled for now: the claim keeps its devices
//     as long as one of its pods stays, so evicting some of them frees
//     nothing. The devices only count when every pod using the claim leaves,
//     that is, no pod staying on the node uses it and it is reserved for
//     nobody else.
//   - They must be allocated exclusively, see draExclusiveDevices.
func draDevicesBeingReleased(mgr fwk.SharedDRAManager, node *api.NodeInfo, cs fwk.CycleState) sets.Set[structured.DeviceID] {
	beingReleased := sets.New[structured.DeviceID]()
	leaving := draLeavingPods(node, cs)
	if len(leaving) == 0 {
		return beingReleased
	}

	usedByStayingPods := sets.New[types.NamespacedName]()
	for _, task := range node.Tasks {
		if task.Pod != nil && leaving[task.Pod.UID] == nil {
			usedByStayingPods.Insert(draClaimNames(task.Pod)...)
		}
	}
	for _, pod := range leaving {
		for _, name := range draClaimNames(pod) {
			if usedByStayingPods.Has(name) {
				continue
			}
			claim, err := mgr.ResourceClaims().Get(name.Namespace, name.Name)
			if err != nil {
				continue
			}
			allocation := draAllocation(mgr, claim)
			if allocation == nil || draReservedForOthers(claim, leaving) {
				continue
			}
			beingReleased.Insert(draExclusiveDevices(allocation)...)
		}
	}
	return beingReleased
}

// draLeavingPods returns the pods with ResourceClaims which are leaving node:
// its tasks in Releasing status, and the pods which a preemption dry run
// removed from its copy of the node.
func draLeavingPods(node *api.NodeInfo, cs fwk.CycleState) map[types.UID]*v1.Pod {
	leaving := map[types.UID]*v1.Pod{}
	for _, task := range node.Tasks {
		if task.Status == api.Releasing && task.Pod != nil && len(task.Pod.Spec.ResourceClaims) > 0 {
			leaving[task.Pod.UID] = task.Pod
		}
	}
	if sim := draSimulationOf(cs); sim != nil {
		maps.Copy(leaving, sim.removed)
	}
	return leaving
}

// draClaimsWithoutDevices returns the pod's claims which still need devices.
// It returns false if a claim is missing, or has devices which cannot be used
// on node.
func draClaimsWithoutDevices(mgr fwk.SharedDRAManager, pod *v1.Pod, node *v1.Node) ([]*resourceapi.ResourceClaim, bool) {
	if pod == nil || node == nil {
		return nil, false
	}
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
		allocation := draAllocation(mgr, claim)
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

// draAllocatedNow returns the devices which are allocated or in flight now.
func draAllocatedNow(mgr fwk.SharedDRAManager) (*structured.AllocatedState, error) {
	var state *structured.AllocatedState
	var err error
	// The claim tracker fails while it is modified concurrently. The upstream
	// plugin retries then, too.
	for attempt := 0; attempt < 5; attempt++ {
		if state, err = mgr.ResourceClaims().GatherAllocatedState(); err == nil && state != nil {
			return state, nil
		}
	}
	if err == nil {
		err = errors.New("no allocated state")
	}
	return nil, err
}

// draAllocation returns the committed allocation of claim, or the one which
// is in flight for a pod between Reserve and PreBind.
func draAllocation(mgr fwk.SharedDRAManager, claim *resourceapi.ResourceClaim) *resourceapi.AllocationResult {
	if claim.Status.Allocation != nil {
		return claim.Status.Allocation
	}
	return mgr.ResourceClaims().GetPendingAllocation(claim.UID)
}

// draReservedForOthers reports whether claim is reserved for a consumer which
// is not one of the leaving pods.
func draReservedForOthers(claim *resourceapi.ResourceClaim, leaving map[types.UID]*v1.Pod) bool {
	for _, consumer := range claim.Status.ReservedFor {
		if leaving[consumer.UID] == nil {
			return true
		}
	}
	return false
}

// draExclusiveDevices returns the devices of allocation which are allocated
// exclusively.
//
// A device with admin access does not block other allocations. Shared devices
// (consumable capacity) are not handled for now: they are neither counted as
// being released nor promised to pipelined tasks, like in the upstream alpha
// implementation.
func draExclusiveDevices(allocation *resourceapi.AllocationResult) []structured.DeviceID {
	var devices []structured.DeviceID
	for _, result := range allocation.Devices.Results {
		if ptr.Deref(result.AdminAccess, false) || result.ShareID != nil {
			continue
		}
		devices = append(devices, structured.MakeDeviceID(result.Driver, result.Pool, result.Device))
	}
	return devices
}

// draClaimNames returns the names of the ResourceClaims which the pod uses.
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

// draPipelinedDevices are the devices promised to the tasks pipelined in this
// session. They are to DRA devices what node.Pipelined is to CPU and memory:
// taken for every task which is filtered after them.
type draPipelinedDevices struct {
	mu     sync.RWMutex
	byTask map[api.TaskID]draTaskDevices
}

// draTaskDevices are the devices promised to one pipelined task on its node.
type draTaskDevices struct {
	node    string
	devices sets.Set[structured.DeviceID]
}

func (p *draPipelinedDevices) set(task api.TaskID, node string, devices sets.Set[structured.DeviceID]) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.byTask == nil {
		p.byTask = map[api.TaskID]draTaskDevices{}
	}
	p.byTask[task] = draTaskDevices{node: node, devices: devices}
}

func (p *draPipelinedDevices) drop(task api.TaskID) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.byTask, task)
}

// onNode returns the devices promised on node to tasks other than except.
func (p *draPipelinedDevices) onNode(node string, except api.TaskID) sets.Set[structured.DeviceID] {
	p.mu.RLock()
	defer p.mu.RUnlock()
	devices := sets.New[structured.DeviceID]()
	for task, promised := range p.byTask {
		if promised.node == node && task != except {
			devices = devices.Union(promised.devices)
		}
	}
	return devices
}

const draSimulationKey fwk.StateKey = "volcano.sh/dra-simulation"

// draSimulation is the CycleState entry of a preemption dry run: the pods
// with ResourceClaims which the dry run removed from its copy of the node.
// Every dry run has its own clone of the CycleState and uses it from one
// goroutine.
type draSimulation struct {
	removed map[types.UID]*v1.Pod
}

func (s *draSimulation) Clone() fwk.StateData {
	return &draSimulation{removed: maps.Clone(s.removed)}
}

func draSimulationOf(cs fwk.CycleState) *draSimulation {
	if v, err := cs.Read(draSimulationKey); err == nil {
		if s, ok := v.(*draSimulation); ok {
			return s
		}
	}
	return nil
}

// draSimulateRemove records that a preemption dry run removed pod from the node.
func draSimulateRemove(cs fwk.CycleState, pod *v1.Pod) {
	if len(pod.Spec.ResourceClaims) == 0 {
		return
	}
	sim := draSimulationOf(cs)
	if sim == nil {
		sim = &draSimulation{removed: map[types.UID]*v1.Pod{}}
		cs.Write(draSimulationKey, sim)
	}
	sim.removed[pod.UID] = pod
}

// draSimulateAdd undoes draSimulateRemove when the dry run puts pod back.
func draSimulateAdd(cs fwk.CycleState, pod *v1.Pod) {
	if sim := draSimulationOf(cs); sim != nil {
		delete(sim.removed, pod.UID)
	}
}

var (
	draCELCacheOnce sync.Once
	draCELCache     *cel.Cache
)

// draCELCache returns the cache of compiled CEL selectors for the allocator.
func (pp *PredicatesPlugin) draCELCache() *cel.Cache {
	draCELCacheOnce.Do(func() {
		draCELCache = cel.NewCache(10, cel.Features{
			EnableConsumableCapacity: pp.features.EnableDRAConsumableCapacity,
			EnableListTypeAttributes: pp.features.EnableDRAListTypeAttributes,
		})
	})
	return draCELCache
}
