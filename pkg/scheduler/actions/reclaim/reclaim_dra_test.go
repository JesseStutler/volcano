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

package reclaim

import (
	"testing"

	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"

	schedulingv1beta1 "volcano.sh/apis/pkg/apis/scheduling/v1beta1"
	"volcano.sh/volcano/pkg/scheduler/api"
	"volcano.sh/volcano/pkg/scheduler/conf"
	"volcano.sh/volcano/pkg/scheduler/framework"
	"volcano.sh/volcano/pkg/scheduler/plugins/conformance"
	"volcano.sh/volcano/pkg/scheduler/plugins/gang"
	"volcano.sh/volcano/pkg/scheduler/plugins/predicates"
	"volcano.sh/volcano/pkg/scheduler/plugins/proportion"
	"volcano.sh/volcano/pkg/scheduler/uthelper"
	"volcano.sh/volcano/pkg/scheduler/util"
)

// TestReclaimDRADevice lets a pod of queue q2 reclaim the only device from
// queue q1, which uses the whole node. Only the device holder may be evicted.
func TestReclaimDRADevice(t *testing.T) {
	const driver = "gpu.example.com"
	deviceRequest := []resourcev1.DeviceRequest{util.BuildDeviceRequest("gpu", driver, nil, nil, nil)}
	withClaim := func(pod *v1.Pod, claim string) *v1.Pod {
		pod.Spec.ResourceClaims = []v1.PodResourceClaim{{Name: "gpu", ResourceClaimName: ptr.To(claim)}}
		pod.Spec.Containers[0].Resources.Claims = []v1.ResourceClaim{{Name: "gpu", Request: "gpu"}}
		return pod
	}
	notPreemptable := map[string]string{schedulingv1beta1.PodPreemptable: "false"}

	holder := withClaim(util.BuildPod("c1", "holder", "n1", v1.PodRunning, api.BuildResourceList("1", "1G"), "pg1",
		map[string]string{schedulingv1beta1.PodPreemptable: "true"}, nil), "claim-holder")
	holderClaim := util.BuildResourceClaim("c1", "claim-holder", deviceRequest, nil, nil)
	holderClaim.UID = types.UID("claim-holder")
	holderClaim.Status.Allocation = &resourcev1.AllocationResult{
		Devices: resourcev1.DeviceAllocationResult{Results: []resourcev1.DeviceRequestAllocationResult{
			{Request: "gpu", Driver: driver, Pool: "n1", Device: "gpu-1"},
		}},
		NodeSelector: &v1.NodeSelector{NodeSelectorTerms: []v1.NodeSelectorTerm{{MatchFields: []v1.NodeSelectorRequirement{
			{Key: "metadata.name", Operator: v1.NodeSelectorOpIn, Values: []string{"n1"}},
		}}}},
	}
	holderClaim.Status.ReservedFor = []resourcev1.ResourceClaimConsumerReference{{Resource: "pods", Name: holder.Name, UID: holder.UID}}
	reclaimerClaim := util.BuildResourceClaim("c1", "claim-reclaimer", deviceRequest, nil, nil)
	reclaimerClaim.UID = types.UID("claim-reclaimer")

	test := uthelper.TestCommonStruct{
		Name: "reclaim the device of an overusing queue",
		Plugins: map[string]framework.PluginBuilder{
			conformance.PluginName: conformance.New,
			gang.PluginName:        gang.New,
			proportion.PluginName:  proportion.New,
			predicates.PluginName:  predicates.New,
		},
		PodGroups: []*schedulingv1beta1.PodGroup{
			util.BuildPodGroup("pg1", "c1", "q1", 1, nil, schedulingv1beta1.PodGroupInqueue),
			util.BuildPodGroup("pg2", "c1", "q2", 1, nil, schedulingv1beta1.PodGroupInqueue),
		},
		Pods: []*v1.Pod{
			util.BuildPod("c1", "other1", "n1", v1.PodRunning, api.BuildResourceList("1", "1G"), "pg1", notPreemptable, nil),
			holder,
			util.BuildPod("c1", "other2", "n1", v1.PodRunning, api.BuildResourceList("1", "1G"), "pg1", notPreemptable, nil),
			withClaim(util.BuildPod("c1", "reclaimer", "", v1.PodPending, api.BuildResourceList("1", "1G"), "pg2", nil, nil), "claim-reclaimer"),
		},
		Nodes: []*v1.Node{
			util.BuildNode("n1", api.BuildResourceList("3", "3Gi", api.ScalarResource{Name: "pods", Value: "10"}), nil),
		},
		ResourceSlices: []*resourcev1.ResourceSlice{
			util.BuildResourceSlice("slice-n1", driver, "n1", resourcev1.ResourcePool{Name: "n1", Generation: 1, ResourceSliceCount: 1},
				[]resourcev1.Device{util.BuildDevice("gpu-1", nil, nil)}),
		},
		DeviceClasses: []*resourcev1.DeviceClass{
			util.BuildDeviceClass(driver, []resourcev1.DeviceSelector{{CEL: &resourcev1.CELDeviceSelector{Expression: `device.driver == 'gpu.example.com'`}}}, nil),
		},
		ResourceClaims: []*resourcev1.ResourceClaim{holderClaim, reclaimerClaim},
		Queues: []*schedulingv1beta1.Queue{
			util.BuildQueue("q1", 1, nil),
			util.BuildQueue("q2", 1, nil),
		},
		ExpectEvictNum:  1,
		ExpectEvicted:   []string{"c1/holder"},
		ExpectPipeLined: map[string][]string{"c1/pg2": {"n1"}},
	}

	trueValue := true
	tiers := []conf.Tier{{Plugins: []conf.PluginOption{
		{Name: conformance.PluginName, EnabledReclaimable: &trueValue},
		{Name: gang.PluginName, EnabledReclaimable: &trueValue, EnabledJobStarving: &trueValue, EnabledJobPipelined: &trueValue},
		{Name: proportion.PluginName, EnabledReclaimable: &trueValue, EnabledQueueOrder: &trueValue},
		{Name: predicates.PluginName, EnabledPredicate: &trueValue,
			Arguments: framework.Arguments{predicates.DynamicResourceAllocationEnable: true}},
	}}}
	test.RegisterSession(tiers, nil)
	defer test.Close()
	test.Run([]framework.Action{New()})
	require.NoError(t, test.CheckAll(0))
}
