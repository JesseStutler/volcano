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

package preempt

import (
	"testing"

	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	schedulingv1 "k8s.io/api/scheduling/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"

	schedulingv1beta1 "volcano.sh/apis/pkg/apis/scheduling/v1beta1"
	"volcano.sh/volcano/pkg/scheduler/actions/allocate"
	"volcano.sh/volcano/pkg/scheduler/api"
	"volcano.sh/volcano/pkg/scheduler/conf"
	"volcano.sh/volcano/pkg/scheduler/framework"
	"volcano.sh/volcano/pkg/scheduler/plugins/gang"
	"volcano.sh/volcano/pkg/scheduler/plugins/predicates"
	"volcano.sh/volcano/pkg/scheduler/plugins/priority"
	"volcano.sh/volcano/pkg/scheduler/uthelper"
	"volcano.sh/volcano/pkg/scheduler/util"
)

const claimDriver = "gpu.example.com"

// podWithClaim builds a pod in namespace c1 which uses one ResourceClaim.
// A pod with a node name is running there.
func podWithClaim(name, node, group, claim string, priority int32) *v1.Pod {
	phase := v1.PodPending
	if node != "" {
		phase = v1.PodRunning
	}
	pod := util.BuildPodWithResourceClaim("c1", name, node, phase, api.BuildResourceList("1", "1G"), group, nil, nil,
		[]v1.ResourceClaim{{Name: "gpu", Request: "gpu"}},
		[]v1.PodResourceClaim{{Name: "gpu", ResourceClaimName: ptr.To(claim)}})
	pod.Spec.Priority = ptr.To(priority)
	return pod
}

// unallocatedClaim builds a ResourceClaim which still needs one device.
func unallocatedClaim(name string) *resourcev1.ResourceClaim {
	claim := util.BuildResourceClaim("c1", name,
		[]resourcev1.DeviceRequest{util.BuildDeviceRequest("gpu", claimDriver, nil, nil, nil)}, nil, nil)
	claim.UID = types.UID(name)
	return claim
}

// claimOnDevice builds a ResourceClaim which got device on node and is
// reserved for the named pods of namespace c1.
func claimOnDevice(name, node, device string, pods ...string) *resourcev1.ResourceClaim {
	claim := unallocatedClaim(name)
	claim.Status.Allocation = &resourcev1.AllocationResult{
		Devices: resourcev1.DeviceAllocationResult{Results: []resourcev1.DeviceRequestAllocationResult{
			{Request: "gpu", Driver: claimDriver, Pool: node, Device: device},
		}},
		NodeSelector: &v1.NodeSelector{NodeSelectorTerms: []v1.NodeSelectorTerm{{MatchFields: []v1.NodeSelectorRequirement{
			{Key: "metadata.name", Operator: v1.NodeSelectorOpIn, Values: []string{node}},
		}}}},
	}
	for _, pod := range pods {
		// util.BuildPod derives the pod UID from namespace and name.
		claim.Status.ReservedFor = append(claim.Status.ReservedFor,
			resourcev1.ResourceClaimConsumerReference{Resource: "pods", Name: pod, UID: types.UID("c1-" + pod)})
	}
	return claim
}

// nodeDevices publishes the devices of a node in a pool named after the node.
func nodeDevices(node string, names ...string) *resourcev1.ResourceSlice {
	devices := make([]resourcev1.Device, 0, len(names))
	for _, name := range names {
		devices = append(devices, util.BuildDevice(name, nil, nil))
	}
	return util.BuildResourceSlice("slice-"+node, claimDriver, node,
		resourcev1.ResourcePool{Name: node, Generation: 1, ResourceSliceCount: 1}, devices)
}

// TestPreemptDRADevices runs allocate and preempt in one session, the way a
// scheduling cycle does, for pods which need a DRA device.
func TestPreemptDRADevices(t *testing.T) {
	highPrio := util.BuildPriorityClass("high-priority", 100000)
	lowPrio := util.BuildPriorityClass("low-priority", 10)
	lowestPrio := util.BuildPriorityClass("lowest-priority", 1)
	node := func() []*v1.Node {
		return []*v1.Node{util.BuildNode("n1", api.BuildResourceList("8", "8G", api.ScalarResource{Name: "pods", Value: "10"}), nil)}
	}

	type testCase struct {
		uthelper.TestCommonStruct
		// topologyAwareOnly marks a case which only holds with the preemption
		// dry run. Without it preempt evicts victims in priority order until
		// the preemptor fits and cannot spare a victim it did not need.
		topologyAwareOnly bool
	}
	// Every run needs its own objects, the scheduler cache keeps them.
	buildCases := func() []testCase {
		return []testCase{
			{
				TestCommonStruct: uthelper.TestCommonStruct{
					Name:           "evict the pod which holds the only device",
					Nodes:          node(),
					ResourceSlices: []*resourcev1.ResourceSlice{nodeDevices("n1", "gpu-1")},
					PodGroups: []*schedulingv1beta1.PodGroup{
						util.BuildPodGroupWithPrio("pg-victim", "c1", "q1", 1, nil, schedulingv1beta1.PodGroupRunning, lowPrio.Name),
						util.BuildPodGroupWithPrio("pg-preemptor", "c1", "q1", 1, nil, schedulingv1beta1.PodGroupInqueue, highPrio.Name),
					},
					Pods: []*v1.Pod{
						podWithClaim("victim", "n1", "pg-victim", "claim-victim", lowPrio.Value),
						podWithClaim("preemptor", "", "pg-preemptor", "claim-preemptor", highPrio.Value),
					},
					ResourceClaims: []*resourcev1.ResourceClaim{
						claimOnDevice("claim-victim", "n1", "gpu-1", "victim"),
						unallocatedClaim("claim-preemptor"),
					},
					ExpectEvictNum:  1,
					ExpectEvicted:   []string{"c1/victim"},
					ExpectPipeLined: map[string][]string{"c1/pg-preemptor": {"n1"}},
				},
			},
			{
				// The first preemptor is promised the device of its victim, so
				// the second one has to evict the other device holder.
				TestCommonStruct: uthelper.TestCommonStruct{
					Name:           "two preemptors evict one device holder each",
					Nodes:          node(),
					ResourceSlices: []*resourcev1.ResourceSlice{nodeDevices("n1", "gpu-1", "gpu-2")},
					PodGroups: []*schedulingv1beta1.PodGroup{
						util.BuildPodGroupWithPrio("pg-victim", "c1", "q1", 1, nil, schedulingv1beta1.PodGroupRunning, lowPrio.Name),
						util.BuildPodGroupWithPrio("pg-preemptor1", "c1", "q1", 1, nil, schedulingv1beta1.PodGroupInqueue, highPrio.Name),
						util.BuildPodGroupWithPrio("pg-preemptor2", "c1", "q1", 1, nil, schedulingv1beta1.PodGroupInqueue, highPrio.Name),
					},
					Pods: []*v1.Pod{
						podWithClaim("victim1", "n1", "pg-victim", "claim-victim1", lowPrio.Value),
						podWithClaim("victim2", "n1", "pg-victim", "claim-victim2", lowPrio.Value),
						podWithClaim("preemptor1", "", "pg-preemptor1", "claim-preemptor1", highPrio.Value),
						podWithClaim("preemptor2", "", "pg-preemptor2", "claim-preemptor2", highPrio.Value),
					},
					ResourceClaims: []*resourcev1.ResourceClaim{
						claimOnDevice("claim-victim1", "n1", "gpu-1", "victim1"),
						claimOnDevice("claim-victim2", "n1", "gpu-2", "victim2"),
						unallocatedClaim("claim-preemptor1"),
						unallocatedClaim("claim-preemptor2"),
					},
					ExpectEvictNum:  2,
					ExpectEvicted:   []string{"c1/victim1", "c1/victim2"},
					ExpectPipeLined: map[string][]string{"c1/pg-preemptor1": {"n1"}, "c1/pg-preemptor2": {"n1"}},
				},
			},
			{
				// Evicting one user of a shared claim frees nothing while the
				// other user, which cannot be preempted, stays.
				TestCommonStruct: uthelper.TestCommonStruct{
					Name:           "do not evict a pod whose claim is shared with a pod that stays",
					Nodes:          node(),
					ResourceSlices: []*resourcev1.ResourceSlice{nodeDevices("n1", "gpu-1")},
					PodGroups: []*schedulingv1beta1.PodGroup{
						util.BuildPodGroupWithPrio("pg-low", "c1", "q1", 1, nil, schedulingv1beta1.PodGroupRunning, lowPrio.Name),
						util.BuildPodGroupWithPrio("pg-high", "c1", "q1", 1, nil, schedulingv1beta1.PodGroupRunning, highPrio.Name),
						util.BuildPodGroupWithPrio("pg-preemptor", "c1", "q1", 1, nil, schedulingv1beta1.PodGroupInqueue, highPrio.Name),
					},
					Pods: []*v1.Pod{
						podWithClaim("low-user", "n1", "pg-low", "claim-shared", lowPrio.Value),
						podWithClaim("high-user", "n1", "pg-high", "claim-shared", highPrio.Value),
						podWithClaim("preemptor", "", "pg-preemptor", "claim-preemptor", highPrio.Value),
					},
					ResourceClaims: []*resourcev1.ResourceClaim{
						claimOnDevice("claim-shared", "n1", "gpu-1", "low-user", "high-user"),
						unallocatedClaim("claim-preemptor"),
					},
					ExpectEvictNum:       0,
					ExpectTaskStatusNums: map[api.JobID]map[api.TaskStatus]int{"c1/pg-preemptor": {api.Pending: 1}},
				},
			},
			{
				TestCommonStruct: uthelper.TestCommonStruct{
					Name:           "do not evict a device holder of the same priority",
					Nodes:          node(),
					ResourceSlices: []*resourcev1.ResourceSlice{nodeDevices("n1", "gpu-1")},
					PodGroups: []*schedulingv1beta1.PodGroup{
						util.BuildPodGroupWithPrio("pg-holder", "c1", "q1", 1, nil, schedulingv1beta1.PodGroupRunning, highPrio.Name),
						util.BuildPodGroupWithPrio("pg-preemptor", "c1", "q1", 1, nil, schedulingv1beta1.PodGroupInqueue, highPrio.Name),
					},
					Pods: []*v1.Pod{
						podWithClaim("holder", "n1", "pg-holder", "claim-holder", highPrio.Value),
						podWithClaim("preemptor", "", "pg-preemptor", "claim-preemptor", highPrio.Value),
					},
					ResourceClaims: []*resourcev1.ResourceClaim{
						claimOnDevice("claim-holder", "n1", "gpu-1", "holder"),
						unallocatedClaim("claim-preemptor"),
					},
					ExpectEvictNum:       0,
					ExpectTaskStatusNums: map[api.JobID]map[api.TaskStatus]int{"c1/pg-preemptor": {api.Pending: 1}},
				},
			},
			{
				// The gang job is tried first, takes the free device for its
				// first pod and is rolled back because it needs two. The free
				// device must then go to the next job without any eviction.
				TestCommonStruct: uthelper.TestCommonStruct{
					Name:           "bind to the free device after another job was rolled back",
					Nodes:          node(),
					ResourceSlices: []*resourcev1.ResourceSlice{nodeDevices("n1", "gpu-1", "gpu-2")},
					PodGroups: []*schedulingv1beta1.PodGroup{
						util.BuildPodGroupWithPrio("pg-a-gang", "c1", "q1", 2, nil, schedulingv1beta1.PodGroupInqueue, lowPrio.Name),
						util.BuildPodGroupWithPrio("pg-b-single", "c1", "q1", 1, nil, schedulingv1beta1.PodGroupInqueue, highPrio.Name),
						util.BuildPodGroupWithPrio("pg-running", "c1", "q1", 1, nil, schedulingv1beta1.PodGroupRunning, lowPrio.Name),
					},
					Pods: []*v1.Pod{
						podWithClaim("running", "n1", "pg-running", "claim-running", lowPrio.Value),
						podWithClaim("gang1", "", "pg-a-gang", "claim-gang1", lowPrio.Value),
						podWithClaim("gang2", "", "pg-a-gang", "claim-gang2", lowPrio.Value),
						podWithClaim("single", "", "pg-b-single", "claim-single", highPrio.Value),
					},
					ResourceClaims: []*resourcev1.ResourceClaim{
						claimOnDevice("claim-running", "n1", "gpu-2", "running"),
						unallocatedClaim("claim-gang1"),
						unallocatedClaim("claim-gang2"),
						unallocatedClaim("claim-single"),
					},
					ExpectBindsNum:       1,
					ExpectBindMap:        map[string]string{"c1/single": "n1"},
					ExpectEvictNum:       0,
					ExpectTaskStatusNums: map[api.JobID]map[api.TaskStatus]int{"c1/pg-a-gang": {api.Pending: 2}},
				},
			},
			{
				TestCommonStruct: uthelper.TestCommonStruct{
					Name:           "spare a lower-priority pod which holds no device",
					Nodes:          node(),
					ResourceSlices: []*resourcev1.ResourceSlice{nodeDevices("n1", "gpu-1")},
					PodGroups: []*schedulingv1beta1.PodGroup{
						util.BuildPodGroupWithPrio("pg-bystander", "c1", "q1", 1, nil, schedulingv1beta1.PodGroupRunning, lowestPrio.Name),
						util.BuildPodGroupWithPrio("pg-holder", "c1", "q1", 1, nil, schedulingv1beta1.PodGroupRunning, lowPrio.Name),
						util.BuildPodGroupWithPrio("pg-preemptor", "c1", "q1", 1, nil, schedulingv1beta1.PodGroupInqueue, highPrio.Name),
					},
					Pods: []*v1.Pod{
						util.BuildPodWithPriority("c1", "bystander", "n1", v1.PodRunning, api.BuildResourceList("1", "1G"), "pg-bystander", nil, nil, ptr.To(lowestPrio.Value)),
						podWithClaim("holder", "n1", "pg-holder", "claim-holder", lowPrio.Value),
						podWithClaim("preemptor", "", "pg-preemptor", "claim-preemptor", highPrio.Value),
					},
					ResourceClaims: []*resourcev1.ResourceClaim{
						claimOnDevice("claim-holder", "n1", "gpu-1", "holder"),
						unallocatedClaim("claim-preemptor"),
					},
					ExpectEvictNum:  1,
					ExpectEvicted:   []string{"c1/holder"},
					ExpectPipeLined: map[string][]string{"c1/pg-preemptor": {"n1"}},
				},
				topologyAwareOnly: true,
			},
		}
	}

	trueValue := true
	// Without a job order plugin jobs are tried by name, which the rolled-back
	// gang case relies on.
	tiers := []conf.Tier{{Plugins: []conf.PluginOption{
		{Name: gang.PluginName, EnabledJobReady: &trueValue, EnabledJobPipelined: &trueValue, EnabledJobStarving: &trueValue},
		{Name: priority.PluginName, EnabledPreemptable: &trueValue, EnabledTaskOrder: &trueValue},
		{Name: predicates.PluginName, EnabledPredicate: &trueValue, EnabledPreemptable: &trueValue,
			Arguments: framework.Arguments{predicates.DynamicResourceAllocationEnable: true}},
	}}}

	for _, topologyAware := range []bool{false, true} {
		mode := "normal preemption"
		if topologyAware {
			mode = "topology-aware preemption"
		}
		for i, test := range buildCases() {
			if test.topologyAwareOnly && !topologyAware {
				continue
			}
			t.Run(mode+"/"+test.Name, func(t *testing.T) {
				test.Plugins = map[string]framework.PluginBuilder{
					gang.PluginName: gang.New, priority.PluginName: priority.New, predicates.PluginName: predicates.New,
				}
				test.PriClass = []*schedulingv1.PriorityClass{highPrio, lowPrio, lowestPrio}
				test.Queues = []*schedulingv1beta1.Queue{util.BuildQueue("q1", 1, nil)}
				test.DeviceClasses = []*resourcev1.DeviceClass{util.BuildDeviceClass(claimDriver,
					[]resourcev1.DeviceSelector{{CEL: &resourcev1.CELDeviceSelector{Expression: `device.driver == 'gpu.example.com'`}}}, nil)}

				test.RegisterSession(tiers, []conf.Configuration{{Name: New().Name(),
					Arguments: map[string]interface{}{EnableTopologyAwarePreemptionKey: topologyAware}}})
				defer test.Close()
				test.Run([]framework.Action{allocate.New(), New()})
				require.NoError(t, test.CheckAll(i))
			})
		}
	}
}
