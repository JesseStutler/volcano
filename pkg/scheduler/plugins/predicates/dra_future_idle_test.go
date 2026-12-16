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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	resourcev1 "k8s.io/api/resource/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"

	schedulingv1beta1 "volcano.sh/apis/pkg/apis/scheduling/v1beta1"
	"volcano.sh/volcano/pkg/scheduler/api"
	"volcano.sh/volcano/pkg/scheduler/conf"
	"volcano.sh/volcano/pkg/scheduler/framework"
	"volcano.sh/volcano/pkg/scheduler/uthelper"
	"volcano.sh/volcano/pkg/scheduler/util"
)

// TestDRAReservePipelined pipelines two tasks to a node whose two devices are
// being released. Each device must be promised to one of them, so a third
// task must not fit on the node.
func TestDRAReservePipelined(t *testing.T) {
	const driver = "gpu.example.com"
	// podWithClaim builds a pod in namespace c1 which uses one ResourceClaim.
	// A pod with a node name is terminating there.
	podWithClaim := func(name, node, group, claim string) *v1.Pod {
		phase := v1.PodPending
		if node != "" {
			phase = v1.PodRunning
		}
		pod := util.BuildPodWithResourceClaim("c1", name, node, phase, api.BuildResourceList("1", "1G"), group, nil, nil,
			[]v1.ResourceClaim{{Name: "gpu", Request: "gpu"}},
			[]v1.PodResourceClaim{{Name: "gpu", ResourceClaimName: ptr.To(claim)}})
		if node != "" {
			pod.DeletionTimestamp = ptr.To(metav1.Now())
		}
		return pod
	}
	// claim builds a ResourceClaim for one device. With a device, the claim
	// got it and is reserved for the pod.
	claim := func(name, device, pod string) *resourcev1.ResourceClaim {
		c := util.BuildResourceClaim("c1", name,
			[]resourcev1.DeviceRequest{util.BuildDeviceRequest("gpu", driver, nil, nil, nil)}, nil, nil)
		c.UID = types.UID(name)
		if device != "" {
			c.Status.Allocation = &resourcev1.AllocationResult{
				Devices: resourcev1.DeviceAllocationResult{Results: []resourcev1.DeviceRequestAllocationResult{
					{Request: "gpu", Driver: driver, Pool: "n1", Device: device},
				}},
			}
			// util.BuildPod derives the pod UID from namespace and name.
			c.Status.ReservedFor = []resourcev1.ResourceClaimConsumerReference{
				{Resource: "pods", Name: pod, UID: types.UID("c1-" + pod)},
			}
		}
		return c
	}
	trueValue := true
	tiers := []conf.Tier{{Plugins: []conf.PluginOption{{
		Name:             PluginName,
		EnabledPredicate: &trueValue,
		Arguments:        framework.Arguments{DynamicResourceAllocationEnable: true},
	}}}}

	tests := []struct {
		name string
		// filterBothFirst filters both tasks before the first one is
		// pipelined, like the allocate action does for a job with nominated
		// nodes. The allocator picked the devices for the second task before
		// the first one got its devices then.
		filterBothFirst bool
	}{
		{
			name: "filter and pipeline one task after the other",
		},
		{
			name:            "filter both tasks before pipelining them",
			filterBothFirst: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			test := uthelper.TestCommonStruct{
				Name:    tt.name,
				Plugins: map[string]framework.PluginBuilder{PluginName: New},
				Nodes: []*v1.Node{
					util.BuildNode("n1", api.BuildResourceList("8", "8G", api.ScalarResource{Name: "pods", Value: "10"}), nil),
				},
				ResourceSlices: []*resourcev1.ResourceSlice{
					util.BuildResourceSlice("slice-n1", driver, "n1", resourcev1.ResourcePool{Name: "n1", Generation: 1, ResourceSliceCount: 1},
						[]resourcev1.Device{util.BuildDevice("gpu-1", nil, nil), util.BuildDevice("gpu-2", nil, nil)}),
				},
				DeviceClasses: []*resourcev1.DeviceClass{
					util.BuildDeviceClass(driver, []resourcev1.DeviceSelector{{CEL: &resourcev1.CELDeviceSelector{Expression: `device.driver == 'gpu.example.com'`}}}, nil),
				},
				ResourceClaims: []*resourcev1.ResourceClaim{
					claim("claim-leaving1", "gpu-1", "leaving1"),
					claim("claim-leaving2", "gpu-2", "leaving2"),
					claim("claim-p1", "", ""),
					claim("claim-p2", "", ""),
					claim("claim-p3", "", ""),
				},
				PodGroups: []*schedulingv1beta1.PodGroup{
					util.BuildPodGroup("pg-leaving", "c1", "q1", 1, nil, schedulingv1beta1.PodGroupRunning),
					util.BuildPodGroup("pg-pending", "c1", "q1", 1, nil, schedulingv1beta1.PodGroupInqueue),
				},
				Pods: []*v1.Pod{
					podWithClaim("leaving1", "n1", "pg-leaving", "claim-leaving1"),
					podWithClaim("leaving2", "n1", "pg-leaving", "claim-leaving2"),
					podWithClaim("p1", "", "pg-pending", "claim-p1"),
					podWithClaim("p2", "", "pg-pending", "claim-p2"),
					podWithClaim("p3", "", "pg-pending", "claim-p3"),
				},
				Queues: []*schedulingv1beta1.Queue{util.BuildQueue("q1", 1, nil)},
			}
			ssn := test.RegisterSession(tiers, nil)
			defer test.Close()

			node := ssn.Nodes["n1"]
			require.NotNil(t, node)
			tasks := map[string]*api.TaskInfo{}
			for _, task := range ssn.Jobs["c1/pg-pending"].Tasks {
				tasks[task.Name] = task
			}
			require.Len(t, tasks, 3)
			filter := func(name string) error {
				require.NoError(t, ssn.PrePredicateFn(tasks[name]))
				return ssn.PredicateFn(tasks[name], node)
			}
			stmt := framework.NewStatement(ssn)
			defer stmt.Discard()

			require.NoError(t, filter("p1"))
			if tt.filterBothFirst {
				require.NoError(t, filter("p2"))
				require.NoError(t, stmt.Pipeline(tasks["p1"], "n1", false))
			} else {
				require.NoError(t, stmt.Pipeline(tasks["p1"], "n1", false))
				require.NoError(t, filter("p2"))
			}
			require.NoError(t, stmt.Pipeline(tasks["p2"], "n1", false))

			assert.Error(t, filter("p3"), "both devices are promised to pipelined tasks")
		})
	}
}
