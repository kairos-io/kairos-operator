package v1alpha1

import (
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// EDIT THIS FILE!  THIS IS SCAFFOLDING FOR YOU TO OWN!
// NOTE: json tags are required.  Any new fields you add must have json tags for the fields to be serialized.

// NodeOpSpec defines the desired state of NodeOp.
type NodeOpSpec struct {
	// NodeSelector specifies a label selector to target specific nodes for the operation.
	// If empty, the operation will run on all nodes.
	// Examples:
	//   nodeSelector:
	//     matchLabels:
	//       disktype: ssd
	//     matchExpressions:
	//     - key: node.kubernetes.io/instance-type
	//       operator: In
	//       values: ["t3.large", "t3.xlarge"]
	// +optional
	NodeSelector *metav1.LabelSelector `json:"nodeSelector,omitempty"`

	// Command is the command to run on the target nodes.
	// This will be executed in a container with the node's root filesystem mounted.
	Command []string `json:"command"`

	// HostMountPath is the path where the node's root filesystem will be mounted.
	// Defaults to "/host"
	// +optional
	// +kubebuilder:default="/host"
	HostMountPath string `json:"hostMountPath,omitempty"`

	// Image is the container image to use for running the command.
	// Defaults to "busybox:latest" if not specified and NODEOP_DEFAULT_IMAGE env var is not set.
	// +optional
	Image string `json:"image,omitempty"`

	// ImagePullSecrets is an optional list of references to secrets in the same namespace
	// to use for pulling any of the images used by this NodeOp.
	// If specified, these secrets will be used to authenticate with the container registry.
	// +optional
	ImagePullSecrets []corev1.LocalObjectReference `json:"imagePullSecrets,omitempty"`

	// Cordon specifies whether to cordon the node before running the operation.
	// When true, the node will be marked as unschedulable before the operation starts
	// and will be uncordoned after the operation completes successfully.
	// +optional
	// +kubebuilder:default=false
	Cordon *bool `json:"cordon,omitempty"`

	// UncordonOnFailure specifies whether to uncordon the node if its operation fails.
	// Only takes effect when Cordon is true, and only uncordons nodes this NodeOp cordoned.
	// When false (the default), a node whose operation failed stays cordoned so it can be
	// inspected. Set this to true to have the operator uncordon failed nodes automatically,
	// which addresses upgrades leaving nodes unschedulable after a failure.
	// +optional
	// +kubebuilder:default=false
	UncordonOnFailure *bool `json:"uncordonOnFailure,omitempty"`

	// DrainOptions specifies the options for draining the node before running the operation.
	// When enabled, pods will be evicted from the node before the operation starts.
	// This requires the Cordon field to be true.
	// +optional
	DrainOptions *DrainOptions `json:"drainOptions,omitempty"`

	// RebootOnSuccess specifies whether to reboot the node after the operation completes successfully.
	// When true, a privileged pod will be created to trigger a reboot using nsenter.
	// +optional
	// +kubebuilder:default=false
	RebootOnSuccess *bool `json:"rebootOnSuccess,omitempty"`

	// BackoffLimit specifies the number of retries before marking this job failed.
	// This directly maps to the Job spec.backoffLimit field.
	// If not specified, defaults to 6 (Kubernetes default).
	// +optional
	// +kubebuilder:validation:Minimum=0
	BackoffLimit *int32 `json:"backoffLimit,omitempty"`

	// JobTTLSecondsAfterFinished is set as ttlSecondsAfterFinished on the
	// Job created for each node, so Kubernetes deletes that Job and its
	// Pods this many seconds after the Job finishes:
	//   - unset (nil): the Jobs are kept until the NodeOp is deleted.
	//   - 0: a Job is deleted as soon as it finishes.
	//   - N: a Job is deleted N seconds after it finishes.
	// The operator reads the finished Job, and with RebootOnSuccess its Pod,
	// to work out the node's outcome. So Jobs are created without a TTL and
	// get it once the node's final outcome is stored in the NodeOp status,
	// after any reboot is completed or cancelled. The TTL still counts from
	// when the Job finished.
	// +optional
	// +kubebuilder:validation:Minimum=0
	JobTTLSecondsAfterFinished *int32 `json:"jobTTLSecondsAfterFinished,omitempty"`

	// Concurrency specifies the maximum number of nodes that can run the operation simultaneously.
	// When set to 0 (default), the operation will run on all target nodes at the same time.
	// When set to a positive number, only that many jobs will run concurrently.
	// As jobs complete, new jobs will be started on remaining nodes until all target nodes are processed.
	// +optional
	// +kubebuilder:default=0
	// +kubebuilder:validation:Minimum=0
	Concurrency int32 `json:"concurrency,omitempty"`

	// StopOnFailure specifies whether to stop creating new jobs when a job fails.
	// When true, if any job fails, no new jobs will be created for remaining nodes.
	// This is useful for canary deployments where you want to stop on the first failure.
	// +optional
	// +kubebuilder:default=false
	StopOnFailure *bool `json:"stopOnFailure,omitempty"`

	// PostRebootSoakSeconds is how long a node is watched after its reboot
	// before it counts as Completed. It only applies with RebootOnSuccess.
	// The soak starts once the node is back up on a new boot, Ready, and
	// uncordoned when Cordon is true. During the soak the node phase is
	// "Soaking", the node keeps its Concurrency slot and runs workloads as
	// usual. If the node becomes NotReady, disappears, or boots again (its
	// boot ID changes), the node is marked Failed and StopOnFailure applies.
	// The NotReady check runs every 30 seconds at most, so a shorter outage
	// can go unseen; a reboot is always seen. Nodes skipped by preflight are
	// not soaked. The start time is kept in the node status, so the soak
	// carries on across operator restarts. 0 (the default) means no soak.
	// +optional
	// +kubebuilder:default=0
	// +kubebuilder:validation:Minimum=0
	PostRebootSoakSeconds int32 `json:"postRebootSoakSeconds,omitempty"`

	// Preflight, when set, runs a non-disruptive Pod on each target node before
	// any cordon/drain/Job creation. If the preflight container writes to
	// /dev/termination-log, the node is recorded as Completed (skipped) with
	// no Job, cordon, or drain. An empty termination message means "proceed",
	// and the normal flow runs. A failed preflight Pod (after retries exhaust
	// or ActiveDeadlineSeconds expires) marks the node Failed.
	// +optional
	Preflight *PreflightSpec `json:"preflight,omitempty"`

	// Resources sets resource requests and limits on the main "nodeop"
	// container (the Job container, or its init container in reboot
	// mode). It does not affect the upgrade Job's boot-id-reporter
	// container, which reports the node's boot ID and uses fixed resources.
	//   - unset (nil): no resource constraints are set.
	//   - set: requests and limits are used.
	// +optional
	Resources *corev1.ResourceRequirements `json:"resources,omitempty"`

	// PreflightResources sets resource requests and limits on the
	// preflight Pod's container:
	//   - unset (nil): the built-in default (200m CPU, 128Mi memory) is
	//     applied to both requests and limits (Guaranteed QoS).
	//   - explicit empty ({}): opt out - no resources are set.
	//   - set: requests and limits are used.
	// +optional
	PreflightResources *corev1.ResourceRequirements `json:"preflightResources,omitempty"`

	// RebootResources sets resource requests and limits on the reboot
	// Pod's container, with the same tri-state semantics as
	// PreflightResources (built-in default 200m CPU, 128Mi memory).
	// +optional
	RebootResources *corev1.ResourceRequirements `json:"rebootResources,omitempty"`

	// Tolerations are added to every Pod this NodeOp creates: the Job Pod,
	// the preflight Pod and the reboot Pod. Use them to run the operation
	// on nodes with custom taints. The reboot Pod also keeps its own
	// NoExecute tolerations for the not-ready and unreachable taints, so a
	// toleration given here with tolerationSeconds that matches one of
	// those taints with the NoExecute effect, including an empty-key
	// wildcard, is not added to the reboot Pod.
	// +optional
	Tolerations []corev1.Toleration `json:"tolerations,omitempty"`
}

// PreflightSpec defines a per-node check that runs before cordon/drain/Job.
// Communication with the controller is via the container's termination
// message (terminationMessagePolicy=File): a non-empty message means
// "skip this node with the given reason", an empty message means "proceed".
type PreflightSpec struct {
	// Command is the command to run inside the preflight container.
	Command []string `json:"command"`

	// Image is the container image to use for the preflight Pod.
	// Defaults to the NodeOp's Spec.Image when empty.
	// +optional
	Image string `json:"image,omitempty"`

	// ActiveDeadlineSeconds bounds the preflight Pod's total lifetime.
	// On expiry the kubelet terminates the Pod and the node is marked Failed.
	// +optional
	// +kubebuilder:default=120
	// +kubebuilder:validation:Minimum=1
	ActiveDeadlineSeconds *int32 `json:"activeDeadlineSeconds,omitempty"`
}

// defaultPodResources is the built-in Guaranteed floor applied to
// the preflight and reboot Pods when the corresponding spec field is
// unset.
var defaultPodResources = corev1.ResourceList{
	corev1.ResourceCPU:    resource.MustParse("200m"),
	corev1.ResourceMemory: resource.MustParse("128Mi"),
}

// ResourcesOrDefault resolves Spec.Resources into the
// ResourceRequirements for the main "nodeop" container:
//   - nil: no resource constraints are set.
//   - non-nil: a deep copy of the given requirements.
func (n *NodeOp) ResourcesOrDefault() corev1.ResourceRequirements {
	if n.Spec.Resources != nil {
		return *n.Spec.Resources.DeepCopy()
	}

	return corev1.ResourceRequirements{}
}

// PreflightResourcesOrDefault resolves Spec.PreflightResources into the
// ResourceRequirements for the preflight Pod container.
func (n *NodeOp) PreflightResourcesOrDefault() corev1.ResourceRequirements {
	return setPodResources(n.Spec.PreflightResources)
}

// RebootResourcesOrDefault resolves Spec.RebootResources into the
// ResourceRequirements for the reboot Pod container.
func (n *NodeOp) RebootResourcesOrDefault() corev1.ResourceRequirements {
	return setPodResources(n.Spec.RebootResources)
}

// setPodResources resolves a *corev1.ResourceRequirements for the
// main, preflight, or reboot Pod:
//   - nil: built-in default (defaultPodResources) in both requests and
//     limits.
//   - non-nil: a deep copy of the given requirements.
func setPodResources(res *corev1.ResourceRequirements) corev1.ResourceRequirements {
	if res == nil {
		return corev1.ResourceRequirements{
			Requests: defaultPodResources.DeepCopy(),
			Limits:   defaultPodResources.DeepCopy(),
		}
	}

	return *res.DeepCopy()
}

// DrainOptions defines the options for draining a node.
type DrainOptions struct {
	// Enabled specifies whether to drain the node.
	// When true, pods will be evicted from the node before the operation starts.
	// +optional
	// +kubebuilder:default=false
	Enabled *bool `json:"enabled,omitempty"`

	// Force specifies whether to force the drain operation.
	// When true, pods that do not have a controller will be evicted.
	// +optional
	// +kubebuilder:default=false
	Force *bool `json:"force,omitempty"`

	// GracePeriodSeconds is the time in seconds given to each pod to terminate gracefully.
	// If negative, the default value specified in the pod will be used.
	// +optional
	GracePeriodSeconds *int32 `json:"gracePeriodSeconds,omitempty"`

	// IgnoreDaemonSets specifies whether to ignore DaemonSet-managed pods.
	// When true, DaemonSet-managed pods will be ignored during the drain operation.
	// +optional
	// +kubebuilder:default=true
	IgnoreDaemonSets *bool `json:"ignoreDaemonSets,omitempty"`

	// DeleteEmptyDirData specifies whether to delete local data in emptyDir volumes.
	// When true, data in emptyDir volumes will be deleted during the drain operation.
	// +optional
	// +kubebuilder:default=false
	DeleteEmptyDirData *bool `json:"deleteEmptyDirData,omitempty"`

	// TimeoutSeconds is how long the drain may take, counted from its first
	// attempt. Until it expires, the operator keeps evicting the Pods on the
	// node, retries the evictions a PodDisruptionBudget refuses, and waits for
	// the evicted Pods to finish terminating. When it expires, the node is
	// marked Failed and uncordoned, and the operation does not run on it.
	// If not specified, zero or negative, a default of 5 minutes is used.
	// +optional
	TimeoutSeconds *int32 `json:"timeoutSeconds,omitempty"`
}

// NodeOpStatus defines the observed state of NodeOp.
type NodeOpStatus struct {
	// Phase represents the current phase of the operation.
	// Can be "Pending", "Running", "Completed", or "Failed"
	// +optional
	Phase string `json:"phase,omitempty"`

	// NodeStatuses contains the status of the operation for each target node.
	// +optional
	NodeStatuses map[string]NodeStatus `json:"nodeStatuses,omitempty"`

	// LastUpdated is the timestamp of the last status update.
	// +optional
	LastUpdated metav1.Time `json:"lastUpdated,omitempty"`
}

// NodeStatus represents the status of the operation on a specific node.
type NodeStatus struct {
	// Phase represents the current phase of the operation on this node.
	// Can be "Preflight", "Draining", "Pending", "Running", "Soaking", "Completed", or "Failed"
	Phase string `json:"phase"`

	// JobName is the name of the Job created for this node.
	// +optional
	JobName string `json:"jobName,omitempty"`

	// Message contains any additional information about the operation status.
	// +optional
	Message string `json:"message,omitempty"`

	// RebootStatus represents the reboot state of this node.
	// Can be "not-requested" (reboot not requested), "cancelled" (reboot was requested but cancelled
	// due to job failure), "pending" (reboot requested but not completed), or "completed" (reboot finished)
	// +optional
	RebootStatus string `json:"rebootStatus,omitempty"`

	// DrainStartedAt is when the operator started draining this node. It is
	// set while the phase is "Draining", and the drain timeout counts from it.
	// +optional
	DrainStartedAt *metav1.Time `json:"drainStartedAt,omitempty"`

	// PreRebootBootID is the node's boot ID as reported by the upgrade Job
	// when the upgrade finished. The reboot is confirmed once the Node
	// reports a different boot ID.
	// +optional
	PreRebootBootID string `json:"preRebootBootID,omitempty"`

	// SoakStartedAt is when the post-reboot soak of this node started. It is
	// set when the phase becomes "Soaking", and the soak counts from it.
	// +optional
	SoakStartedAt *metav1.Time `json:"soakStartedAt,omitempty"`

	// PostRebootBootID is the node's boot ID when its soak started. A
	// different boot ID during the soak means the node rebooted again.
	// +optional
	PostRebootBootID string `json:"postRebootBootID,omitempty"`

	// LastUpdated is the timestamp of the last status update for this node.
	// +optional
	LastUpdated metav1.Time `json:"lastUpdated,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status

// NodeOp is the Schema for the nodeops API.
type NodeOp struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   NodeOpSpec   `json:"spec,omitempty"`
	Status NodeOpStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// NodeOpList contains a list of NodeOp.
type NodeOpList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []NodeOp `json:"items"`
}
