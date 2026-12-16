package controller

import (
	"context"
	"errors"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	kairosiov1alpha1 "github.com/kairos-io/kairos-operator/api/v1alpha1"
)

// failingEvictions is a client whose Pod evictions fail with err. Every other
// call goes to the embedded client.
type failingEvictions struct {
	client.Client
	err error
}

func (c failingEvictions) SubResource(subResource string) client.SubResourceClient {
	if subResource == subResourceEviction {
		return failingSubResource{SubResourceClient: c.Client.SubResource(subResource), err: c.err}
	}
	return c.Client.SubResource(subResource)
}

type failingSubResource struct {
	client.SubResourceClient
	err error
}

func (c failingSubResource) Create(context.Context, client.Object, client.Object, ...client.SubResourceCreateOption) error {
	return c.err
}

// prunedDrainStart is a client for a cluster whose NodeOp CRD predates
// status.nodeStatuses.drainStartedAt: the API server drops the field from
// every status write, as Helm leaves the CRDs of an upgraded chart alone.
type prunedDrainStart struct {
	client.Client
}

func (c prunedDrainStart) Status() client.SubResourceWriter {
	return prunedDrainStartWriter{SubResourceWriter: c.Client.Status()}
}

type prunedDrainStartWriter struct {
	client.SubResourceWriter
}

func (w prunedDrainStartWriter) Update(ctx context.Context, obj client.Object, opts ...client.SubResourceUpdateOption) error {
	if nodeOp, ok := obj.(*kairosiov1alpha1.NodeOp); ok {
		for name, status := range nodeOp.Status.NodeStatuses {
			status.DrainStartedAt = nil
			nodeOp.Status.NodeStatuses[name] = status
		}
	}
	return w.SubResourceWriter.Update(ctx, obj, opts...)
}

// podsAheadOfTheOperator is a client for a cluster whose API server clock runs
// ahead of the operator's: every Pod it lists was created after the operator's
// current time.
type podsAheadOfTheOperator struct {
	client.Client
}

func (c podsAheadOfTheOperator) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if err := c.Client.List(ctx, list, opts...); err != nil {
		return err
	}
	if pods, ok := list.(*corev1.PodList); ok {
		for i := range pods.Items {
			pods.Items[i].CreationTimestamp = metav1.NewTime(time.Now().Add(time.Hour))
		}
	}
	return nil
}

// laggingNodes is a client whose cache has not yet seen the latest write to
// one Node: while getLags or listLags is set, it gives back that Node as it
// was when the client was made.
type laggingNodes struct {
	client.Client
	before   *corev1.Node
	getLags  bool
	listLags bool
}

func (c *laggingNodes) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if node, ok := obj.(*corev1.Node); ok && c.getLags && key.Name == c.before.Name {
		c.before.DeepCopyInto(node)
		return nil
	}
	return c.Client.Get(ctx, key, obj, opts...)
}

func (c *laggingNodes) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if err := c.Client.List(ctx, list, opts...); err != nil {
		return err
	}
	if nodes, ok := list.(*corev1.NodeList); ok && c.listLags {
		for i := range nodes.Items {
			if nodes.Items[i].Name == c.before.Name {
				c.before.DeepCopyInto(&nodes.Items[i])
			}
		}
	}
	return nil
}

// These specs drive a NodeOp that cordons and drains a node through
// Reconcile, the way the controller runs it. envtest runs no kubelet, no
// scheduler and no kube-controller-manager, so each spec plays their part by
// hand: it force-deletes an evicted Pod to finish its termination, and it
// writes a PodDisruptionBudget's status to open or close the budget.
var _ = Describe("NodeOp drain across reconciles", func() {
	var (
		suffix     string
		node       *corev1.Node
		reconciler *NodeOpReconciler
		nodeOp     *kairosiov1alpha1.NodeOp
	)

	BeforeEach(func() {
		suffix = randStringRunes(5)
		node = &corev1.Node{ObjectMeta: metav1.ObjectMeta{
			Name:   "drain-reconcile-" + suffix,
			Labels: map[string]string{"drain-reconcile": suffix},
		}}
		Expect(k8sClient.Create(ctx, node)).To(Succeed())
		DeferCleanup(func() {
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, node))).To(Succeed())
		})
		reconciler = &NodeOpReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}
	})

	// workloadPodOn creates a Pod on nodeName that a controller owns, so the
	// default DrainOptions.Force lets the drain evict it. When running is true
	// the Pod is reported Running and Ready: the eviction admission check only
	// weighs a PodDisruptionBudget for such a Pod.
	workloadPodOn := func(nodeName, name string, podLabels map[string]string, running bool) *corev1.Pod {
		GinkgoHelper()
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name + "-" + suffix,
				Namespace: "default",
				Labels:    podLabels,
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: "apps/v1",
					Kind:       "ReplicaSet",
					Name:       name + "-" + suffix,
					UID:        types.UID("44444444-4444-4444-4444-" + suffix + "4444444"),
					Controller: asBool(true),
				}},
			},
			Spec: corev1.PodSpec{
				NodeName:   nodeName,
				Containers: []corev1.Container{{Name: name, Image: name + ":latest"}},
			},
		}
		Expect(k8sClient.Create(ctx, pod)).To(Succeed())
		DeferCleanup(func() {
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, pod, client.GracePeriodSeconds(0)))).To(Succeed())
		})
		if running {
			pod.Status = corev1.PodStatus{
				Phase:      corev1.PodRunning,
				Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
			}
			Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
		}
		return pod
	}

	workloadPod := func(name string, podLabels map[string]string, running bool) *corev1.Pod {
		GinkgoHelper()
		return workloadPodOn(node.Name, name, podLabels, running)
	}

	// budget creates a PodDisruptionBudget over the Pods labelled podLabels
	// and returns a function that sets how many disruptions it allows.
	// envtest runs no disruption controller, so the spec writes the status the
	// eviction admission check reads.
	budget := func(podLabels map[string]string) func(allowed int32) {
		GinkgoHelper()
		pdb := &policyv1.PodDisruptionBudget{
			ObjectMeta: metav1.ObjectMeta{Name: "budget-" + suffix, Namespace: "default"},
			Spec: policyv1.PodDisruptionBudgetSpec{
				MinAvailable: &intstr.IntOrString{Type: intstr.Int, IntVal: 1},
				Selector:     &metav1.LabelSelector{MatchLabels: podLabels},
			},
		}
		Expect(k8sClient.Create(ctx, pdb)).To(Succeed())
		DeferCleanup(func() {
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, pdb))).To(Succeed())
		})
		return func(allowed int32) {
			GinkgoHelper()
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pdb), pdb)).To(Succeed())
			pdb.Status = policyv1.PodDisruptionBudgetStatus{
				ObservedGeneration: pdb.Generation,
				DisruptionsAllowed: allowed,
				CurrentHealthy:     1,
				DesiredHealthy:     1,
				ExpectedPods:       1,
			}
			Expect(k8sClient.Status().Update(ctx, pdb)).To(Succeed())
		}
	}

	// finishTermination does what the kubelet does once a Pod's containers
	// have stopped: it removes the Pod for good.
	finishTermination := func(pod *corev1.Pod) {
		GinkgoHelper()
		Expect(k8sClient.Delete(ctx, pod, client.GracePeriodSeconds(0))).To(Succeed())
	}

	terminating := func(pod *corev1.Pod) bool {
		GinkgoHelper()
		current := &corev1.Pod{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), current)).To(Succeed())
		return current.DeletionTimestamp != nil
	}

	nodeCordoned := func() bool {
		GinkgoHelper()
		current := &corev1.Node{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(node), current)).To(Succeed())
		return current.Spec.Unschedulable
	}

	reconcileNodeOp := func() (ctrl.Result, error) {
		return reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(nodeOp)})
	}

	upgradeJobs := func() []batchv1.Job {
		GinkgoHelper()
		jobs := &batchv1.JobList{}
		Expect(k8sClient.List(ctx, jobs, client.InNamespace("default"),
			client.MatchingLabels{labelKeyNodeOp: nodeOp.Name})).To(Succeed())
		return jobs.Items
	}

	// createNodeOp creates a NodeOp that cordons and drains the node and
	// reboots it after the upgrade, as a NodeOpUpgrade does. tweak, when
	// given, adjusts the spec before the NodeOp is created.
	createNodeOp := func(timeoutSeconds int32, tweak ...func(*kairosiov1alpha1.NodeOpSpec)) {
		GinkgoHelper()
		nodeOp = &kairosiov1alpha1.NodeOp{
			ObjectMeta: metav1.ObjectMeta{Name: "drain-reconcile-" + suffix, Namespace: "default"},
			Spec: kairosiov1alpha1.NodeOpSpec{
				Command:         []string{"echo", "test"},
				NodeSelector:    &metav1.LabelSelector{MatchLabels: map[string]string{"drain-reconcile": suffix}},
				RebootOnSuccess: asBool(true),
				Cordon:          asBool(true),
				DrainOptions: &kairosiov1alpha1.DrainOptions{
					Enabled:        asBool(true),
					TimeoutSeconds: ptr(timeoutSeconds),
				},
			},
		}
		for _, t := range tweak {
			t(&nodeOp.Spec)
		}
		Expect(k8sClient.Create(ctx, nodeOp)).To(Succeed())
		DeferCleanup(func() {
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, nodeOp))).To(Succeed())
		})
	}

	// startUpgrade creates the NodeOp and gets its reboot Pods ready, so the
	// next reconcile cordons and drains the node.
	startUpgrade := func(timeoutSeconds int32, tweak ...func(*kairosiov1alpha1.NodeOpSpec)) {
		GinkgoHelper()
		createNodeOp(timeoutSeconds, tweak...)
		_, err := reconcileNodeOp()
		Expect(err).NotTo(HaveOccurred())
		markRebootPodsRunning(ctx, nodeOp)
	}

	// This is the upgrade that never finished in
	// https://github.com/kairos-io/kairos-operator/pull/330. The node runs a
	// storage engine whose PodDisruptionBudget allows no disruption while
	// database volumes are attached on the node, and the database Pods that
	// hold those volumes run on the same node. The budget only opens once the
	// database Pods have left. The storage Pod sorts first, so the drain
	// reaches it before the database Pod.
	It("finishes a drain whose budget only opens after other Pods leave the node", func() {
		storageLabels := map[string]string{"drain-reconcile-storage": suffix}
		storage := workloadPod("a-instance-manager", storageLabels, true)
		database := workloadPod("b-database", nil, true)
		allowStorageDisruptions := budget(storageLabels)
		allowStorageDisruptions(0)

		startUpgrade(300)

		By("running a drain pass while the storage budget allows no disruption")
		_, err := reconcileNodeOp()
		Expect(nodeCordoned()).To(BeTrue(),
			"an uncordoned node takes back the Pods the drain evicted, so the drain never finishes")
		Expect(terminating(database)).To(BeTrue(),
			"the budget refusing the storage Pod must not stop the eviction of the database Pod it waits for")
		Expect(terminating(storage)).To(BeFalse())
		Expect(err).NotTo(HaveOccurred(), "a budget refusal with time left is a drain in progress, not a failure")
		Expect(upgradeJobs()).To(BeEmpty())

		By("finishing the database Pod's termination, which opens the storage budget")
		finishTermination(database)
		allowStorageDisruptions(1)

		_, err = reconcileNodeOp()
		Expect(err).NotTo(HaveOccurred())
		Expect(terminating(storage)).To(BeTrue(), "the drain must retry the eviction the budget refused")
		Expect(upgradeJobs()).To(BeEmpty(), "the storage Pod is still terminating")

		By("finishing the storage Pod's termination")
		finishTermination(storage)

		_, err = reconcileNodeOp()
		Expect(err).NotTo(HaveOccurred())
		Expect(upgradeJobs()).To(HaveLen(1), "the upgrade Job starts once the node is drained")
		Expect(nodeCordoned()).To(BeTrue())
	})

	nodeStatus := func(nodeName string) (kairosiov1alpha1.NodeStatus, bool) {
		GinkgoHelper()
		current := &kairosiov1alpha1.NodeOp{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(nodeOp), current)).To(Succeed())
		status, ok := current.Status.NodeStatuses[nodeName]
		return status, ok
	}

	It("retries an eviction that fails with a server error after the drain interval, not with backoff", func() {
		workloadPod("unlucky", nil, true)
		reconciler.Client = failingEvictions{Client: k8sClient, err: apierrors.NewInternalError(errors.New("etcd is unavailable"))}
		startUpgrade(300)

		result, err := reconcileNodeOp()
		Expect(err).NotTo(HaveOccurred(),
			"an error makes the workqueue back off for longer and longer, which can carry the next pass past the drain timeout")
		Expect(result.RequeueAfter).To(BeNumerically(">", 0))
		Expect(result.RequeueAfter).To(BeNumerically("<=", drainRequeueInterval))

		Expect(nodeCordoned()).To(BeTrue())
		Expect(upgradeJobs()).To(BeEmpty())
		status, ok := nodeStatus(node.Name)
		Expect(ok).To(BeTrue())
		Expect(status.Phase).To(Equal(phaseDraining))
		Expect(status.Message).To(ContainSubstring("etcd is unavailable"))
	})

	It("fails a drain that cannot store its start time, instead of restarting the timeout on every pass", func() {
		workloadPod("slow-to-stop", nil, false)
		reconciler.Client = prunedDrainStart{Client: k8sClient}
		startUpgrade(300)

		_, err := reconcileNodeOp()
		Expect(err).NotTo(HaveOccurred())

		status, ok := nodeStatus(node.Name)
		Expect(ok).To(BeTrue())
		Expect(status.Phase).To(Equal(phaseFailed),
			"with no start time the timeout would count from the latest pass, so the drain could never time out")
		Expect(status.Message).To(ContainSubstring("CRD"))
		Expect(nodeCordoned()).To(BeFalse())
		Expect(upgradeJobs()).To(BeEmpty())
	})

	It("uncordons the node when its NodeOp is deleted during the drain", func() {
		workloadPod("slow-to-stop", nil, false)
		startUpgrade(300)

		_, err := reconcileNodeOp()
		Expect(err).NotTo(HaveOccurred())
		Expect(nodeCordoned()).To(BeTrue())

		Expect(k8sClient.Delete(ctx, nodeOp)).To(Succeed())
		_, err = reconcileNodeOp()
		Expect(err).NotTo(HaveOccurred())
		Expect(nodeCordoned()).To(BeFalse(),
			"deleting a NodeOp is how a drain that runs for minutes gets cancelled, and no other NodeOp would claim its cordon")
		current := &corev1.Node{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(node), current)).To(Succeed())
		Expect(current.Annotations).NotTo(HaveKey(cordonedByAnnotation))
	})

	It("leaves a node cordoned by someone else when a NodeOp is deleted", func() {
		current := &corev1.Node{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(node), current)).To(Succeed())
		current.Spec.Unschedulable = true
		Expect(k8sClient.Update(ctx, current)).To(Succeed())

		startUpgrade(300)
		_, err := reconcileNodeOp()
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Delete(ctx, nodeOp)).To(Succeed())
		_, err = reconcileNodeOp()
		Expect(err).NotTo(HaveOccurred())
		Expect(nodeCordoned()).To(BeTrue(), "the cordon is not the NodeOp's to remove")
	})

	It("leaves a node cordoned when its NodeOp is deleted after the drain, as a failed upgrade does", func() {
		startUpgrade(300)

		_, err := reconcileNodeOp()
		Expect(err).NotTo(HaveOccurred())
		Expect(upgradeJobs()).To(HaveLen(1), "the node had nothing to drain, so its upgrade Job started")
		Expect(nodeCordoned()).To(BeTrue())

		Expect(k8sClient.Delete(ctx, nodeOp)).To(Succeed())
		_, err = reconcileNodeOp()
		Expect(err).NotTo(HaveOccurred())
		Expect(nodeCordoned()).To(BeTrue(),
			"a node whose upgrade failed stays cordoned for inspection, and deleting the NodeOp to retry must not hand it workloads")
	})

	Context("when the cache lags behind the writes of the operator", func() {
		var lagging *laggingNodes

		BeforeEach(func() {
			before := &corev1.Node{}
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(node), before)).To(Succeed())
			lagging = &laggingNodes{Client: k8sClient, before: before}
			reconciler.Client = lagging
			reconciler.APIReader = k8sClient
			workloadPod("slow-to-stop", nil, false)
			startUpgrade(300)
		})

		It("records the drain on the node it has just cordoned", func() {
			lagging.getLags = true
			_, err := reconcileNodeOp()
			Expect(err).NotTo(HaveOccurred())

			lagging.getLags = false
			Expect(k8sClient.Delete(ctx, nodeOp)).To(Succeed())
			_, err = reconcileNodeOp()
			Expect(err).NotTo(HaveOccurred())
			Expect(nodeCordoned()).To(BeFalse(),
				"a cache that has not seen the cordon yet must not make the operator skip recording the drain")
		})

		It("finds a node that the NodeOp started to drain a moment before it was deleted", func() {
			_, err := reconcileNodeOp()
			Expect(err).NotTo(HaveOccurred())

			Expect(k8sClient.Delete(ctx, nodeOp)).To(Succeed())
			lagging.getLags, lagging.listLags = true, true
			_, err = reconcileNodeOp()
			Expect(err).NotTo(HaveOccurred())
			Expect(nodeCordoned()).To(BeFalse(),
				"a cache that has not seen the drain record yet must not hide the node from the deletion")
		})

		It("uncordons the node of a drain that fails in the pass that cordoned it", func() {
			lagging.getLags = true
			reconciler.Client = prunedDrainStart{Client: lagging}
			_, err := reconcileNodeOp()
			Expect(err).NotTo(HaveOccurred())

			status, ok := nodeStatus(node.Name)
			Expect(ok).To(BeTrue())
			Expect(status.Phase).To(Equal(phaseFailed))
			Expect(nodeCordoned()).To(BeFalse(),
				"a cache that has not seen the cordon yet shows a schedulable node, and the uncordon must not take that for done")
		})
	})

	It("evicts a Pod that the operator's clock puts after the first pass", func() {
		pod := workloadPod("slow-to-stop", nil, false)
		reconciler.Client = podsAheadOfTheOperator{Client: k8sClient}
		startUpgrade(300)

		_, err := reconcileNodeOp()
		Expect(err).NotTo(HaveOccurred())
		Expect(terminating(pod)).To(BeTrue(),
			"the first pass covers every Pod on the node, whatever the clocks say")
	})

	It("returns while an evicted Pod is still terminating, and starts the upgrade once it is gone", func() {
		pod := workloadPod("slow-to-stop", nil, false)
		startUpgrade(300)

		start := time.Now()
		result, err := reconcileNodeOp()
		Expect(err).NotTo(HaveOccurred())
		Expect(time.Since(start)).To(BeNumerically("<", 2*time.Second),
			"the reconcile must not wait for the Pod: the controller handles one NodeOp at a time")
		Expect(result.RequeueAfter).To(BeNumerically(">", 0))
		Expect(result.RequeueAfter).To(BeNumerically("<=", drainRequeueInterval),
			"a draining node is looked at again soon, without waiting for the periodic resync")

		Expect(terminating(pod)).To(BeTrue())
		Expect(nodeCordoned()).To(BeTrue())
		Expect(upgradeJobs()).To(BeEmpty(), "the upgrade must not start while the Pod still runs on the node")
		status, ok := nodeStatus(node.Name)
		Expect(ok).To(BeTrue())
		Expect(status.Phase).To(Equal(phaseDraining))
		Expect(status.Message).To(ContainSubstring(client.ObjectKeyFromObject(pod).String()))
		Expect(status.DrainStartedAt).NotTo(BeNil())
		drainStartedAt := *status.DrainStartedAt

		By("keeping the drain start time on the next pass")
		_, err = reconcileNodeOp()
		Expect(err).NotTo(HaveOccurred())
		status, _ = nodeStatus(node.Name)
		Expect(status.Phase).To(Equal(phaseDraining))
		Expect(status.DrainStartedAt).NotTo(BeNil())
		Expect(status.DrainStartedAt.Equal(&drainStartedAt)).To(BeTrue(),
			"the timeout counts from the first pass, not from the latest one")

		By("finishing the Pod's termination")
		finishTermination(pod)
		_, err = reconcileNodeOp()
		Expect(err).NotTo(HaveOccurred())
		Expect(upgradeJobs()).To(HaveLen(1))
		status, _ = nodeStatus(node.Name)
		Expect(status.Phase).To(Equal(phasePending))
		Expect(status.JobName).NotTo(BeEmpty())
		Expect(status.DrainStartedAt).To(BeNil())
	})

	It("gives up when timeoutSeconds passes, uncordons the node and names the Pods still on it", func() {
		guardedLabels := map[string]string{"drain-reconcile-guarded": suffix}
		guarded := workloadPod("guarded", guardedLabels, true)
		budget(guardedLabels)(0)
		startUpgrade(1)

		_, err := reconcileNodeOp()
		Expect(err).NotTo(HaveOccurred())
		status, _ := nodeStatus(node.Name)
		Expect(status.Phase).To(Equal(phaseDraining))

		Eventually(func(g Gomega) {
			_, err := reconcileNodeOp()
			g.Expect(err).NotTo(HaveOccurred())
			status, _ := nodeStatus(node.Name)
			g.Expect(status.Phase).To(Equal(phaseFailed))
		}, "5s", "250ms").Should(Succeed())

		status, _ = nodeStatus(node.Name)
		Expect(status.Message).To(ContainSubstring(client.ObjectKeyFromObject(guarded).String() + " (eviction denied)"))
		Expect(status.RebootStatus).To(Equal(rebootStatusCancelled))
		Expect(nodeCordoned()).To(BeFalse(), "a drain that gives up leaves the node schedulable")
		Expect(upgradeJobs()).To(BeEmpty())
		Expect(terminating(guarded)).To(BeFalse())

		rebootPods := &corev1.PodList{}
		Expect(k8sClient.List(ctx, rebootPods, client.InNamespace("default"),
			client.MatchingLabels{labelKeyNodeOp: nodeOp.Name, labelKeyReboot: "true"})).To(Succeed())
		for _, pod := range rebootPods.Items {
			Expect(pod.DeletionTimestamp).NotTo(BeNil(), "no upgrade will run, so nothing is left to reboot for")
		}

		By("rolling the node's failure up into the NodeOp phase on the next reconcile")
		_, err = reconcileNodeOp()
		Expect(err).NotTo(HaveOccurred())
		current := &kairosiov1alpha1.NodeOp{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(nodeOp), current)).To(Succeed())
		Expect(current.Status.Phase).To(Equal(phaseFailed))
	})

	// expireDrain lets the drain of nodeName run out of time without moving
	// its recorded start time, which would make every Pod look newer than the
	// drain: it shortens the timeout to one second and waits until that much
	// time has passed since the recorded start.
	expireDrain := func(nodeName string) {
		GinkgoHelper()
		current := &kairosiov1alpha1.NodeOp{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(nodeOp), current)).To(Succeed())
		status := current.Status.NodeStatuses[nodeName]
		Expect(status.Phase).To(Equal(phaseDraining))
		Expect(status.DrainStartedAt).NotTo(BeNil())
		current.Spec.DrainOptions.TimeoutSeconds = ptr(int32(1))
		Expect(k8sClient.Update(ctx, current)).To(Succeed())
		time.Sleep(time.Until(status.DrainStartedAt.Add(1100 * time.Millisecond)))
	}

	It("counts the timeout from the start time in the status, so a restarted operator does not reset it", func() {
		workloadPod("slow-to-stop", nil, false)
		startUpgrade(300)
		_, err := reconcileNodeOp()
		Expect(err).NotTo(HaveOccurred())

		By("letting the recorded start time run past the timeout")
		expireDrain(node.Name)

		_, err = reconcileNodeOp()
		Expect(err).NotTo(HaveOccurred())
		status, _ := nodeStatus(node.Name)
		Expect(status.Phase).To(Equal(phaseFailed))
		Expect(nodeCordoned()).To(BeFalse())
	})

	It("keeps the drain and its timeout while the reboot Pod is not ready", func() {
		pod := workloadPod("slow-to-stop", nil, false)
		startUpgrade(300)
		_, err := reconcileNodeOp()
		Expect(err).NotTo(HaveOccurred())
		status, _ := nodeStatus(node.Name)
		Expect(status.Phase).To(Equal(phaseDraining))
		drainStartedAt := *status.DrainStartedAt

		By("losing the reboot Pod's readiness and finishing the drain")
		rebootPods := &corev1.PodList{}
		Expect(k8sClient.List(ctx, rebootPods, client.InNamespace("default"),
			client.MatchingLabels{labelKeyNodeOp: nodeOp.Name, labelKeyReboot: "true"})).To(Succeed())
		Expect(rebootPods.Items).To(HaveLen(1))
		rebootPod := &rebootPods.Items[0]
		rebootPod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionFalse}}
		Expect(k8sClient.Status().Update(ctx, rebootPod)).To(Succeed())
		finishTermination(pod)

		_, err = reconcileNodeOp()
		Expect(err).NotTo(HaveOccurred())
		Expect(upgradeJobs()).To(BeEmpty(), "the upgrade needs a working reboot Pod")
		status, _ = nodeStatus(node.Name)
		Expect(status.Phase).To(Equal(phaseDraining),
			"the node is cordoned, so it must stay under the drain timeout")
		Expect(status.DrainStartedAt).NotTo(BeNil())
		Expect(status.DrainStartedAt.Equal(&drainStartedAt)).To(BeTrue())
		Expect(status.Message).To(ContainSubstring("reboot Pod"))

		By("running out of time")
		expireDrain(node.Name)
		_, err = reconcileNodeOp()
		Expect(err).NotTo(HaveOccurred())
		status, _ = nodeStatus(node.Name)
		Expect(status.Phase).To(Equal(phaseFailed))
		Expect(status.Message).To(ContainSubstring("reboot Pod"))
		Expect(nodeCordoned()).To(BeFalse())
	})

	It("keeps advancing a drain after the node stops matching the selector", func() {
		workloadPod("slow-to-stop", nil, false)
		startUpgrade(300)
		_, err := reconcileNodeOp()
		Expect(err).NotTo(HaveOccurred())

		By("removing the label the NodeOp selects on")
		current := &corev1.Node{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(node), current)).To(Succeed())
		delete(current.Labels, "drain-reconcile")
		Expect(k8sClient.Update(ctx, current)).To(Succeed())

		expireDrain(node.Name)
		_, err = reconcileNodeOp()
		Expect(err).NotTo(HaveOccurred())
		status, _ := nodeStatus(node.Name)
		Expect(status.Phase).To(Equal(phaseFailed), "a started drain still has to end")
		Expect(nodeCordoned()).To(BeFalse())
	})

	It("drops a draining node that was deleted", func() {
		workloadPod("slow-to-stop", nil, false)
		startUpgrade(300)
		_, err := reconcileNodeOp()
		Expect(err).NotTo(HaveOccurred())

		Expect(k8sClient.Delete(ctx, node)).To(Succeed())
		_, err = reconcileNodeOp()
		Expect(err).NotTo(HaveOccurred())
		_, tracked := nodeStatus(node.Name)
		Expect(tracked).To(BeFalse())
	})

	Context("with a second node", func() {
		var second *corev1.Node

		BeforeEach(func() {
			second = &corev1.Node{ObjectMeta: metav1.ObjectMeta{
				Name:   "drain-reconcile-" + suffix + "-second",
				Labels: map[string]string{"drain-reconcile": suffix},
			}}
			Expect(k8sClient.Create(ctx, second)).To(Succeed())
			DeferCleanup(func() {
				Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, second))).To(Succeed())
			})
		})

		It("counts a draining node against the concurrency limit", func() {
			workloadPod("slow-to-stop", nil, false)
			workloadPodOn(second.Name, "slow-to-stop-second", nil, false)

			startUpgrade(300, func(spec *kairosiov1alpha1.NodeOpSpec) { spec.Concurrency = 1 })
			for range 3 {
				_, err := reconcileNodeOp()
				Expect(err).NotTo(HaveOccurred())
			}

			current := &kairosiov1alpha1.NodeOp{}
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(nodeOp), current)).To(Succeed())
			Expect(current.Status.NodeStatuses).To(HaveLen(1), "the second node must wait for the first one's drain")
			for _, status := range current.Status.NodeStatuses {
				Expect(status.Phase).To(Equal(phaseDraining))
			}
		})

		It("releases a draining node when another node fails and StopOnFailure is set", func() {
			workloadPodOn(second.Name, "slow-to-stop", nil, false)

			startUpgrade(300, func(spec *kairosiov1alpha1.NodeOpSpec) {
				spec.Concurrency = 2
				spec.StopOnFailure = asBool(true)
			})
			_, err := reconcileNodeOp()
			Expect(err).NotTo(HaveOccurred())

			status, _ := nodeStatus(second.Name)
			Expect(status.Phase).To(Equal(phaseDraining))
			jobs := upgradeJobs()
			Expect(jobs).To(HaveLen(1), "the first node has nothing to drain, so its upgrade starts")
			Expect(markJobAsFailed(ctx, k8sClient, &jobs[0])).To(Succeed())

			_, err = reconcileNodeOp()
			Expect(err).NotTo(HaveOccurred())

			_, tracked := nodeStatus(second.Name)
			Expect(tracked).To(BeFalse(), "a halted operation will never finish this drain, so the node is dropped")
			current := &corev1.Node{}
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(second), current)).To(Succeed())
			Expect(current.Spec.Unschedulable).To(BeFalse(), "a dropped node must not stay cordoned")
			Expect(upgradeJobs()).To(HaveLen(1))
		})
		It("starts no other upgrade in the reconcile where a drain times out with StopOnFailure set", func() {
			workloadPod("slow-to-stop", nil, false)
			onSecond := workloadPodOn(second.Name, "slow-to-stop-second", nil, false)

			startUpgrade(300, func(spec *kairosiov1alpha1.NodeOpSpec) {
				spec.Concurrency = 2
				spec.StopOnFailure = asBool(true)
			})
			_, err := reconcileNodeOp()
			Expect(err).NotTo(HaveOccurred())
			status, _ := nodeStatus(second.Name)
			Expect(status.Phase).To(Equal(phaseDraining))

			By("letting the second node finish while the first one runs out of time")
			finishTermination(onSecond)
			expireDrain(node.Name)

			_, err = reconcileNodeOp()
			Expect(err).NotTo(HaveOccurred())
			status, _ = nodeStatus(node.Name)
			Expect(status.Phase).To(Equal(phaseFailed))
			Expect(upgradeJobs()).To(BeEmpty(), "StopOnFailure must hold from the failure on, within the same reconcile")
			_, tracked := nodeStatus(second.Name)
			Expect(tracked).To(BeFalse())
		})
	})

	It("maps a deleted Pod to the NodeOps draining its node", func() {
		createNodeOp(300)
		current := &kairosiov1alpha1.NodeOp{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(nodeOp), current)).To(Succeed())
		current.Status.NodeStatuses = map[string]kairosiov1alpha1.NodeStatus{
			node.Name: {Phase: phaseDraining, DrainStartedAt: &metav1.Time{Time: time.Now()}},
		}
		Expect(k8sClient.Status().Update(ctx, current)).To(Succeed())

		onNode := &corev1.Pod{Spec: corev1.PodSpec{NodeName: node.Name}}
		Expect(reconciler.findNodeOpsDrainingPodNode(ctx, onNode)).To(ConsistOf(
			reconcile.Request{NamespacedName: client.ObjectKeyFromObject(nodeOp)}))

		elsewhere := &corev1.Pod{Spec: corev1.PodSpec{NodeName: "some-other-node"}}
		Expect(reconciler.findNodeOpsDrainingPodNode(ctx, elsewhere)).To(BeEmpty())
	})
})
