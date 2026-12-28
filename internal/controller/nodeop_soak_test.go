package controller

import (
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	kairosiov1alpha1 "github.com/kairos-io/kairos-operator/api/v1alpha1"
)

var _ = Describe("NodeOp postRebootSoakSeconds", func() {
	const bootAgain = "33333333-3333-4333-8333-333333333333"

	var reconciler *NodeOpReconciler

	BeforeEach(func() {
		reconciler = &NodeOpReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}
	})

	// newSoakNodeOp creates nodeCount nodes of their own, Ready on bootBefore,
	// and a NodeOp that targets only them with Concurrency 1. mutate, when
	// not nil, adjusts the NodeOp before it is created.
	newSoakNodeOp := func(soak int32, reboot bool, nodeCount int, mutate func(*kairosiov1alpha1.NodeOp)) (*kairosiov1alpha1.NodeOp, []string) {
		GinkgoHelper()
		suffix := randStringRunes(6)
		group := "soak-" + suffix
		nodeNames := make([]string, 0, nodeCount)
		for i := range nodeCount {
			nodeName := group + "-" + string(rune('a'+i))
			node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{
				Name:   nodeName,
				Labels: map[string]string{"kairos.io/soak-group": group},
			}}
			Expect(k8sClient.Create(ctx, node)).To(Succeed())
			DeferCleanup(func() {
				Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, node))).To(Succeed())
			})
			nodeBootsInto(ctx, nodeName, bootBefore, corev1.ConditionTrue)
			nodeNames = append(nodeNames, nodeName)
		}

		nodeOp := &kairosiov1alpha1.NodeOp{
			ObjectMeta: metav1.ObjectMeta{Name: group, Namespace: "default"},
			Spec: kairosiov1alpha1.NodeOpSpec{
				Command:               []string{"true"},
				Cordon:                asBool(true),
				RebootOnSuccess:       asBool(reboot),
				Concurrency:           1,
				StopOnFailure:         asBool(true),
				PostRebootSoakSeconds: soak,
				NodeSelector: &metav1.LabelSelector{
					MatchLabels: map[string]string{"kairos.io/soak-group": group},
				},
			},
		}
		if mutate != nil {
			mutate(nodeOp)
		}
		Expect(k8sClient.Create(ctx, nodeOp)).To(Succeed())
		DeferCleanup(func() {
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, nodeOp))).To(Succeed())
		})
		return nodeOp, nodeNames
	}

	reconcileWith := func(r *NodeOpReconciler, nodeOp *kairosiov1alpha1.NodeOp) reconcile.Result {
		GinkgoHelper()
		res, err := r.Reconcile(ctx, reconcile.Request{
			NamespacedName: types.NamespacedName{Name: nodeOp.Name, Namespace: nodeOp.Namespace},
		})
		Expect(err).NotTo(HaveOccurred())
		return res
	}

	reconcileNodeOp := func(nodeOp *kairosiov1alpha1.NodeOp) reconcile.Result {
		GinkgoHelper()
		return reconcileWith(reconciler, nodeOp)
	}

	current := func(nodeOp *kairosiov1alpha1.NodeOp) *kairosiov1alpha1.NodeOp {
		GinkgoHelper()
		out := &kairosiov1alpha1.NodeOp{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(nodeOp), out)).To(Succeed())
		return out
	}

	nodeJob := func(nodeOp *kairosiov1alpha1.NodeOp, nodeName string) *batchv1.Job {
		GinkgoHelper()
		jobs := &batchv1.JobList{}
		Expect(k8sClient.List(ctx, jobs,
			client.InNamespace(nodeOp.Namespace),
			client.MatchingLabels{labelKeyNodeOp: nodeOp.Name, labelKeyNode: nodeName},
		)).To(Succeed())
		Expect(jobs.Items).To(HaveLen(1))
		return &jobs.Items[0]
	}

	// upgradeAndReboot runs the first node's upgrade Job to completion and
	// reboots its node into bootAfter, Ready.
	upgradeAndReboot := func(nodeOp *kairosiov1alpha1.NodeOp, nodeName string) {
		GinkgoHelper()
		reconcileNodeOp(nodeOp)
		runRebootPodsAndReconcile(ctx, reconciler, nodeOp)
		job := nodeJob(nodeOp, nodeName)
		Expect(markJobAsCompleted(ctx, k8sClient, job)).To(Succeed())
		reconcileNodeOp(nodeOp)
		jobRebootsItsNode(ctx, job)
		reconcileNodeOp(nodeOp)
	}

	// rewindSoak moves the recorded soak start of nodeName back by d.
	rewindSoak := func(nodeOp *kairosiov1alpha1.NodeOp, nodeName string, d time.Duration) {
		GinkgoHelper()
		latest := current(nodeOp)
		status := latest.Status.NodeStatuses[nodeName]
		Expect(status.SoakStartedAt).NotTo(BeNil())
		status.SoakStartedAt = &metav1.Time{Time: status.SoakStartedAt.Add(-d)}
		latest.Status.NodeStatuses[nodeName] = status
		Expect(k8sClient.Status().Update(ctx, latest)).To(Succeed())
	}

	It("keeps a rebooted node in its slot while it soaks", func() {
		nodeOp, nodes := newSoakNodeOp(600, true, 2, nil)
		upgradeAndReboot(nodeOp, nodes[0])

		got := current(nodeOp)
		status := got.Status.NodeStatuses[nodes[0]]
		Expect(status.Phase).To(Equal(phaseSoaking))
		Expect(status.RebootStatus).To(Equal(rebootStatusCompleted))
		Expect(status.SoakStartedAt).NotTo(BeNil())
		Expect(status.PostRebootBootID).To(Equal(bootAfter))
		Expect(got.Status.Phase).To(Equal(phaseRunning))

		node := &corev1.Node{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: nodes[0]}, node)).To(Succeed())
		Expect(node.Spec.Unschedulable).To(BeFalse(), "the node is uncordoned before its soak starts")

		res := reconcileNodeOp(nodeOp)
		Expect(res.RequeueAfter).To(BeNumerically("<=", soakCheckInterval))
		got = current(nodeOp)
		Expect(got.Status.NodeStatuses[nodes[0]].Phase).To(Equal(phaseSoaking))
		Expect(got.Status.NodeStatuses).NotTo(HaveKey(nodes[1]),
			"the soaking node holds the only concurrency slot")
	})

	It("completes the node once the soak has passed and starts the next one", func() {
		nodeOp, nodes := newSoakNodeOp(600, true, 2, nil)
		upgradeAndReboot(nodeOp, nodes[0])

		rewindSoak(nodeOp, nodes[0], 601*time.Second)
		reconcileNodeOp(nodeOp)

		got := current(nodeOp)
		status := got.Status.NodeStatuses[nodes[0]]
		Expect(status.Phase).To(Equal(phaseCompleted))
		Expect(status.RebootStatus).To(Equal(rebootStatusCompleted))
		Expect(status.Message).To(Equal(jobRebootAndSoakCompletedMessage))
		Expect(got.Status.NodeStatuses).To(HaveKey(nodes[1]))

		reconcileNodeOp(nodeOp)
		Expect(current(nodeOp).Status.NodeStatuses[nodes[0]].Phase).To(Equal(phaseCompleted),
			"a node past its soak is not soaked again")
	})

	It("fails the node and stops when it becomes NotReady during the soak", func() {
		nodeOp, nodes := newSoakNodeOp(600, true, 2, nil)
		upgradeAndReboot(nodeOp, nodes[0])
		Expect(current(nodeOp).Status.NodeStatuses[nodes[0]].Phase).To(Equal(phaseSoaking))

		nodeBootsInto(ctx, nodes[0], bootAfter, corev1.ConditionFalse)
		reconcileNodeOp(nodeOp)

		got := current(nodeOp)
		status := got.Status.NodeStatuses[nodes[0]]
		Expect(status.Phase).To(Equal(phaseFailed))
		Expect(status.Message).To(ContainSubstring("NotReady"))
		Expect(got.Status.Phase).To(Equal(phaseFailed))

		reconcileNodeOp(nodeOp)
		Expect(current(nodeOp).Status.NodeStatuses).NotTo(HaveKey(nodes[1]),
			"StopOnFailure keeps the next node from starting")
	})

	It("fails the node when it boots again during the soak", func() {
		nodeOp, nodes := newSoakNodeOp(600, true, 2, nil)
		upgradeAndReboot(nodeOp, nodes[0])
		Expect(current(nodeOp).Status.NodeStatuses[nodes[0]].Phase).To(Equal(phaseSoaking))

		nodeBootsInto(ctx, nodes[0], bootAgain, corev1.ConditionTrue)
		reconcileNodeOp(nodeOp)

		got := current(nodeOp)
		status := got.Status.NodeStatuses[nodes[0]]
		Expect(status.Phase).To(Equal(phaseFailed))
		Expect(status.Message).To(ContainSubstring("rebooted during soak"))
		Expect(got.Status.Phase).To(Equal(phaseFailed))

		reconcileNodeOp(nodeOp)
		Expect(current(nodeOp).Status.NodeStatuses).NotTo(HaveKey(nodes[1]))
	})

	It("carries the soak on from the recorded start after an operator restart", func() {
		nodeOp, nodes := newSoakNodeOp(600, true, 1, nil)
		upgradeAndReboot(nodeOp, nodes[0])

		rewindSoak(nodeOp, nodes[0], 595*time.Second)
		started := current(nodeOp).Status.NodeStatuses[nodes[0]].SoakStartedAt

		restarted := &NodeOpReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}
		res := reconcileWith(restarted, nodeOp)
		status := current(nodeOp).Status.NodeStatuses[nodes[0]]
		Expect(status.Phase).To(Equal(phaseSoaking))
		Expect(status.SoakStartedAt.Unix()).To(Equal(started.Unix()), "the soak does not start over")
		Expect(res.RequeueAfter).To(BeNumerically("<=", 5*time.Second))

		rewindSoak(nodeOp, nodes[0], 10*time.Second)
		reconcileWith(restarted, nodeOp)
		got := current(nodeOp)
		Expect(got.Status.NodeStatuses[nodes[0]].Phase).To(Equal(phaseCompleted))
		Expect(got.Status.Phase).To(Equal(phaseCompleted))
	})

	It("adds no delay when the soak is 0", func() {
		nodeOp, nodes := newSoakNodeOp(0, true, 1, nil)
		upgradeAndReboot(nodeOp, nodes[0])

		got := current(nodeOp)
		status := got.Status.NodeStatuses[nodes[0]]
		Expect(status.Phase).To(Equal(phaseCompleted))
		Expect(status.Message).To(Equal(jobAndRebootCompletedMessage))
		Expect(status.SoakStartedAt).To(BeNil())
		Expect(got.Status.Phase).To(Equal(phaseCompleted))
	})

	It("adds no delay when the node is not rebooted", func() {
		nodeOp, nodes := newSoakNodeOp(600, false, 1, nil)
		reconcileNodeOp(nodeOp)
		Expect(markJobAsCompleted(ctx, k8sClient, nodeJob(nodeOp, nodes[0]))).To(Succeed())
		reconcileNodeOp(nodeOp)

		got := current(nodeOp)
		Expect(got.Status.NodeStatuses[nodes[0]].Phase).To(Equal(phaseCompleted))
		Expect(got.Status.NodeStatuses[nodes[0]].SoakStartedAt).To(BeNil())
		Expect(got.Status.Phase).To(Equal(phaseCompleted))
	})

	It("adds no delay for a node skipped by preflight", func() {
		nodeOp, nodes := newSoakNodeOp(600, true, 1, func(n *kairosiov1alpha1.NodeOp) {
			n.Spec.Preflight = &kairosiov1alpha1.PreflightSpec{Command: []string{"true"}}
		})
		reconcileNodeOp(nodeOp)

		pods := &corev1.PodList{}
		Expect(k8sClient.List(ctx, pods,
			client.InNamespace(nodeOp.Namespace),
			client.MatchingLabels{labelKeyNodeOp: nodeOp.Name, labelKeyPreflight: "true"},
		)).To(Succeed())
		Expect(pods.Items).To(HaveLen(1))
		pod := &pods.Items[0]
		pod.Status.Phase = corev1.PodSucceeded
		pod.Status.ContainerStatuses = []corev1.ContainerStatus{{
			Name: preflightContainerName,
			State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
				Reason:  "Completed",
				Message: "already on the requested version",
			}},
		}}
		Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
		reconcileNodeOp(nodeOp)
		reconcileNodeOp(nodeOp)

		got := current(nodeOp)
		status := got.Status.NodeStatuses[nodes[0]]
		Expect(status.Phase).To(Equal(phaseCompleted))
		Expect(status.JobName).To(BeEmpty())
		Expect(status.SoakStartedAt).To(BeNil())
		Expect(got.Status.Phase).To(Equal(phaseCompleted))
	})
})
