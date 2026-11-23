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

package api

import (
	"errors"
	"fmt"
	"sort"
	"strings"

	v1 "k8s.io/api/core/v1"

	"volcano.sh/apis/pkg/apis/scheduling"
)

// PendingTaskDiagnosticKind distinguishes an individual rejection from gang waiting.
type PendingTaskDiagnosticKind uint8

const (
	PendingTaskFailure PendingTaskDiagnosticKind = iota + 1
	PendingGangWaiting
)

// PendingTaskDiagnostic retains a final Pending result until session-close publication.
type PendingTaskDiagnostic struct {
	Kind   PendingTaskDiagnosticKind
	Reason string
	// A partial fit error supplies Event details only while waiting for the gang.
	Failure error
}

// SchedulingBlocker records a whole HyperNode rejected during screening.
type SchedulingBlocker struct {
	Reason        string
	ResourceName  v1.ResourceName
	HyperNodeName string
	// PlacementDomain is the enclosing constraint from an established placement.
	PlacementDomain string
}

// Blocker reasons classify a rejection without naming a trial Node. The three
// constraint reasons reuse the names of the predicate plugins that report them.
const (
	BlockerNodeAffinity          = "NodeAffinity"
	BlockerTaintToleration       = "TaintToleration"
	BlockerPodAffinity           = "InterPodAffinity"
	BlockerInsufficientResources = "InsufficientResources"
	BlockerPlacementRejected     = "PlacementRejected"
	BlockerPredicateRejected     = "PredicateRejected"
)

// GroupSchedulingDiagnostic holds a completed Job attempt. An empty result clears blockers.
type GroupSchedulingDiagnostic struct {
	Blockers []SchedulingBlocker
}

const (
	// GroupReadyMessage is shared by the ready PodGroup condition and Event.
	GroupReadyMessage = "PodGroup satisfies its gang requirements."
	// gangUnschedulableSummary follows the Pending and total member counts in
	// every unschedulable PodGroup explanation.
	gangUnschedulableSummary = "tasks in gang unschedulable"
	// pipelinedTaskMessage explains a member that keeps its Pipeline.
	pipelinedTaskMessage = "Waiting for resources to be released for this Pod."
	// gangWaitingFormat takes the PodGroup namespace and name.
	gangWaitingFormat = "Waiting for PodGroup %s/%s to satisfy gang requirements."
)

// RecordPendingTaskFailure retains a result independently of the working fit errors.
func (ji *JobInfo) RecordPendingTaskFailure(id TaskID, reason string, failure error) {
	if failure == nil {
		return
	}
	if fit, ok := failure.(*FitErrors); ok {
		failure = fit.Clone()
	} else {
		failure = errors.New(failure.Error())
	}
	ji.SetPendingTaskDiagnostic(id, PendingTaskDiagnostic{Kind: PendingTaskFailure, Reason: reason, Failure: failure})
}

// SetPendingTaskDiagnostic allocates session-local storage on the first result.
func (ji *JobInfo) SetPendingTaskDiagnostic(id TaskID, diagnostic PendingTaskDiagnostic) {
	if ji.PendingTaskDiagnostics == nil {
		ji.PendingTaskDiagnostics = make(map[TaskID]PendingTaskDiagnostic)
	}
	ji.PendingTaskDiagnostics[id] = diagnostic
}

// PrePredicateFailureReason tells a plugin rejection from a scheduler error.
func PrePredicateFailureReason(err error) string {
	if _, rejected := err.(*PrePredicateError); rejected {
		return PodReasonUnschedulable
	}
	return PodReasonSchedulerError
}

// NominatedNodeName returns the node to publish as the Pod's nomination. Only a
// live Pipeline that evicted victims nominates a node. A rolled-back trial does not.
func (ti *TaskInfo) NominatedNodeName() string {
	if ti.Status == Pipelined && ti.EvictionOccurred {
		return ti.NodeName
	}
	return ""
}

// TaskSchedulingCondition selects the final explanation, after actions have finished.
// An absent Pending result leaves the condition observed through the informer intact.
func (ji *JobInfo) TaskSchedulingCondition(task *TaskInfo) *v1.PodCondition {
	if task.SchGated {
		return nil
	}
	diagnostic, recorded := ji.PendingTaskDiagnostics[task.UID]
	// A scheduler error belongs to the member that failed, whether it is still
	// Pending or holds an allocation.
	if recorded && diagnostic.Reason == PodReasonSchedulerError && diagnostic.Failure != nil && (task.Status == Pending || task.Status == Allocated) {
		return unscheduledCondition(diagnostic.Reason, diagnostic.Failure.Error())
	}
	switch task.Status {
	case Pipelined:
		return unscheduledCondition(PodReasonUnschedulable, pipelinedTaskMessage)
	case Allocated:
		return unscheduledCondition(PodReasonSchedulable, ji.gangWaitingMessage())
	case Pending:
		if !recorded {
			return nil
		}
		switch diagnostic.Kind {
		case PendingTaskFailure:
			if diagnostic.Failure == nil {
				return nil
			}
			return unscheduledCondition(diagnostic.Reason, taskFailureMessage(diagnostic.Failure))
		case PendingGangWaiting:
			return unscheduledCondition(PodReasonUnschedulable, ji.gangWaitingMessage())
		}
	}
	return nil
}

// unscheduledCondition builds the PodScheduled condition of a task that is not bound.
func unscheduledCondition(reason, message string) *v1.PodCondition {
	return &v1.PodCondition{Type: v1.PodScheduled, Status: v1.ConditionFalse, Reason: reason, Message: message}
}

// gangWaitingMessage is the stable explanation for a member that waits for its PodGroup.
func (ji *JobInfo) gangWaitingMessage() string {
	return fmt.Sprintf(gangWaitingFormat, ji.Namespace, ji.Name)
}

// EventDetails formats the node histogram only when a Pod Event is due.
func (d PendingTaskDiagnostic) EventDetails() string {
	fit, ok := d.Failure.(*FitErrors)
	if !ok || fit == nil || d.Reason == PodReasonSchedulerError {
		return ""
	}
	if d.Kind == PendingGangWaiting {
		return "Partial node check. " + fit.Error()
	}
	return fit.Error()
}

// GroupSchedulingMessage explains an unready PodGroup: how many of its members
// are Pending, and the blockers that reject a HyperNode as a whole. The failure
// of a member stays on its Pod, so the message does not grow with the gang.
func (ji *JobInfo) GroupSchedulingMessage() string {
	summary := fmt.Sprintf("%d/%d %s", len(ji.TaskStatusIndex[Pending]), len(ji.Tasks), gangUnschedulableSummary)
	var blockers string
	if ji.GroupDiagnostic == nil {
		blockers = ji.publishedGroupBlockers()
	} else {
		blockers = strings.Join(ji.hyperNodeBlockers(), "; ")
	}
	if blockers == "" {
		return fmt.Sprintf("%s.", summary)
	}
	return fmt.Sprintf("%s: %s.", summary, blockers)
}

// publishedGroupBlockers returns the blockers in the message that an earlier
// session published. A session that reaches no new group conclusion keeps them.
func (ji *JobInfo) publishedGroupBlockers() string {
	if ji.PodGroup == nil {
		return ""
	}
	for i := len(ji.PodGroup.Status.Conditions) - 1; i >= 0; i-- {
		c := ji.PodGroup.Status.Conditions[i]
		if c.Type == scheduling.PodGroupUnschedulableType && c.Status == v1.ConditionTrue {
			_, blockers, _ := strings.Cut(c.Message, gangUnschedulableSummary+": ")
			// Older schedulers appended the whole Job histogram, including one
			// member's fit error. A skipped attempt cannot reuse that as a domain rejection.
			if strings.HasPrefix(blockers, string(scheduling.PodGroupNotReady)) {
				return ""
			}
			return strings.TrimSuffix(blockers, ".")
		}
	}
	return ""
}

// hyperNodeBlockers describes the blockers that reject a HyperNode as a whole.
// Candidate names are left out, so another HyperNode that fails for a reason
// already listed keeps the message. Only an established placement shared by
// all the HyperNodes behind a reason is named.
func (ji *JobInfo) hyperNodeBlockers() []string {
	established := make(map[SchedulingBlocker]string)
	for _, blocker := range ji.GroupDiagnostic.Blockers {
		cause := SchedulingBlocker{Reason: blocker.Reason, ResourceName: blocker.ResourceName}
		if placement, seen := established[cause]; !seen {
			established[cause] = blocker.PlacementDomain
		} else if placement != blocker.PlacementDomain {
			established[cause] = ""
		}
	}
	blockers := make([]string, 0, len(established))
	for cause, placement := range established {
		blocker := hyperNodeBlockerText(cause)
		if placement != "" {
			blocker = fmt.Sprintf("%s within HyperNode %s", blocker, placement)
		}
		blockers = append(blockers, blocker)
	}
	sort.Strings(blockers)
	return blockers
}

// hyperNodeBlockerText describes why a HyperNode was rejected as a whole.
func hyperNodeBlockerText(blocker SchedulingBlocker) string {
	if blocker.Reason != BlockerInsufficientResources {
		return "HyperNode placement requirements are not satisfied"
	}
	if blocker.ResourceName == "" {
		return "insufficient HyperNode resource capacity"
	}
	return fmt.Sprintf("insufficient HyperNode %s capacity", blocker.ResourceName)
}

// taskFailureMessage explains why no node fits the Pod. Node totals, per-reason
// counts are formatted separately for the Event. Another node that fails for
// the same reason leaves the Pod condition unchanged.
func taskFailureMessage(failure error) string {
	fit, ok := failure.(*FitErrors)
	if !ok {
		return failure.Error()
	}
	constraints := fit.failureCategories()
	last := len(constraints) - 1
	if last == 0 {
		return fmt.Sprintf("No eligible node satisfies this Pod's %s.", constraints[0])
	}
	return fmt.Sprintf("No eligible node satisfies this Pod's %s and %s.", strings.Join(constraints[:last], ", "), constraints[last])
}

// taskConstraint names the Pod constraint that a failure category violates.
func taskConstraint(reason, resource string) string {
	switch reason {
	case BlockerInsufficientResources:
		if resource == "" {
			return "resource requests"
		}
		return fmt.Sprintf("%s request", resource)
	case BlockerNodeAffinity:
		return "node affinity"
	case BlockerTaintToleration:
		return "taint tolerations"
	case BlockerPodAffinity:
		return "Pod affinity constraints"
	default:
		return "scheduling predicates"
	}
}

// Clone snapshots mutable node errors before another candidate reuses them.
func (f *FitErrors) Clone() *FitErrors {
	if f == nil {
		return nil
	}
	result := NewFitErrors()
	result.err, result.hyperNode = f.err, f.hyperNode
	for name, node := range f.nodes {
		copyNode := *node
		copyNode.Status = make(StatusSets, len(node.Status))
		for i, status := range node.Status {
			if status == nil {
				continue
			}
			copyStatus := *status
			copyStatus.InsufficientResources = append([]string(nil), status.InsufficientResources...)
			copyNode.Status[i] = &copyStatus
		}
		result.nodes[name] = &copyNode
	}
	return result
}

// Merge combines retained node failures without carrying a candidate-specific prefix.
func (f *FitErrors) Merge(other *FitErrors) {
	if other == nil {
		return
	}
	snapshot := other.Clone()
	for name, node := range snapshot.nodes {
		f.nodes[name] = node
	}
	if len(f.nodes) == 0 && f.err == "" {
		f.err = other.err
	}
	f.hyperNode = ""
}

// CoversNodes verifies that every node in the permitted scope was checked.
func (f *FitErrors) CoversNodes(nodes []*NodeInfo) bool {
	if f == nil || len(nodes) == 0 {
		return false
	}
	for _, node := range nodes {
		if _, ok := f.nodes[node.Name]; !ok {
			return false
		}
	}
	return true
}

// failureCategories classifies node rejections by predicate identity and
// resource dimension, never by trial node name.
func (f *FitErrors) failureCategories() []string {
	type category struct {
		reason, resource string
	}
	categories := make(map[category]struct{})
	if f != nil {
		for _, node := range f.nodes {
			for _, status := range node.Status {
				if status == nil {
					continue
				}
				reason := blockerReason(status)
				if len(status.InsufficientResources) == 0 {
					categories[category{reason: reason}] = struct{}{}
				}
				for _, resource := range status.InsufficientResources {
					categories[category{reason: reason, resource: resource}] = struct{}{}
				}
			}
		}
	}
	if len(categories) == 0 {
		return []string{taskConstraint(BlockerPredicateRejected, "")}
	}
	constraints := make([]string, 0, len(categories))
	for key := range categories {
		constraints = append(constraints, taskConstraint(key.reason, key.resource))
	}
	sort.Strings(constraints)
	return constraints
}

// blockerReason maps a predicate status to the reason published for it.
func blockerReason(status *Status) string {
	if len(status.InsufficientResources) > 0 {
		return BlockerInsufficientResources
	}
	switch status.Plugin {
	// The resource-fit predicates may report a shortage without naming the resource.
	case "predicates-resource-fit", "NodeResourcesFit":
		return BlockerInsufficientResources
	case BlockerNodeAffinity, BlockerTaintToleration, BlockerPodAffinity:
		return status.Plugin
	default:
		return BlockerPredicateRejected
	}
}

// RecordGangWaiting replaces failures for members whose placements were tried
// successfully but are discarded by the outer gang decision.
func (ji *JobInfo) RecordGangWaiting(tasks []*TaskInfo) {
	for _, task := range tasks {
		if !task.SchGated {
			ji.SetPendingTaskDiagnostic(task.UID, PendingTaskDiagnostic{Kind: PendingGangWaiting})
		}
	}
}
