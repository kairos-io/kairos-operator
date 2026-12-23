package controller

import (
	"context"
	"fmt"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	kairosiov1alpha1 "github.com/kairos-io/kairos-operator/api/v1alpha1"
)

var _ = Describe("NodeOp jobTTLSecondsAfterFinished", func() {
	var reconciler *NodeOpReconciler

	BeforeEach(func() {
		reconciler = &NodeOpReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}
	})

	// newTTLNodeOp creates a node of its own and a NodeOp that targets only
	// that node, with the given TTL and RebootOnSuccess.
	newTTLNodeOp := func(ttl *int32, reboot bool) *kairosiov1alpha1.NodeOp {
		GinkgoHelper()
		suffix := randStringRunes(6)
		nodeName := "ttl-node-" + suffix
		node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{
			Name:   nodeName,
			Labels: map[string]string{"kubernetes.io/hostname": nodeName},
		}}
		Expect(k8sClient.Create(ctx, node)).To(Succeed())
		DeferCleanup(func() {
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, node))).To(Succeed())
		})

		nodeOp := &kairosiov1alpha1.NodeOp{
			ObjectMeta: metav1.ObjectMeta{Name: "ttl-" + suffix, Namespace: "default"},
			Spec: kairosiov1alpha1.NodeOpSpec{
				Command:                    []string{"true"},
				RebootOnSuccess:            asBool(reboot),
				JobTTLSecondsAfterFinished: ttl,
				NodeSelector: &metav1.LabelSelector{
					MatchLabels: map[string]string{"kubernetes.io/hostname": nodeName},
				},
			},
		}
		Expect(k8sClient.Create(ctx, nodeOp)).To(Succeed())
		DeferCleanup(func() {
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, nodeOp))).To(Succeed())
		})
		return nodeOp
	}

	reconcileNodeOp := func(nodeOp *kairosiov1alpha1.NodeOp) {
		GinkgoHelper()
		_, err := reconciler.Reconcile(ctx, reconcile.Request{
			NamespacedName: types.NamespacedName{Name: nodeOp.Name, Namespace: nodeOp.Namespace},
		})
		Expect(err).NotTo(HaveOccurred())
	}

	nodeOpJob := func(nodeOp *kairosiov1alpha1.NodeOp) *batchv1.Job {
		GinkgoHelper()
		jobs := &batchv1.JobList{}
		Expect(k8sClient.List(ctx, jobs,
			client.InNamespace(nodeOp.Namespace),
			client.MatchingLabels{labelKeyNodeOp: nodeOp.Name},
		)).To(Succeed())
		Expect(jobs.Items).To(HaveLen(1))
		return &jobs.Items[0]
	}

	Context("without a reboot", func() {
		It("sets the TTL on the Job only once the node's outcome is stored", func() {
			nodeOp := newTTLNodeOp(ptr(int32(86400)), false)
			reconcileNodeOp(nodeOp)

			job := nodeOpJob(nodeOp)
			Expect(job.Spec.TTLSecondsAfterFinished).To(BeNil(),
				"the operator reads the finished Job to record the node's outcome")

			Expect(markJobAsCompleted(ctx, k8sClient, job)).To(Succeed())
			reconcileNodeOp(nodeOp)

			updated := &kairosiov1alpha1.NodeOp{}
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(nodeOp), updated)).To(Succeed())
			Expect(updated.Status.NodeStatuses).To(HaveEach(HaveField("Phase", phaseCompleted)))
			Expect(nodeOpJob(nodeOp).Spec.TTLSecondsAfterFinished).To(HaveValue(Equal(int32(86400))))
		})

		It("passes a TTL of 0 through unchanged once a failed Job is recorded", func() {
			nodeOp := newTTLNodeOp(ptr(int32(0)), false)
			reconcileNodeOp(nodeOp)

			job := nodeOpJob(nodeOp)
			Expect(job.Spec.TTLSecondsAfterFinished).To(BeNil())

			Expect(markJobAsFailed(ctx, k8sClient, job)).To(Succeed())
			reconcileNodeOp(nodeOp)

			updated := &kairosiov1alpha1.NodeOp{}
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(nodeOp), updated)).To(Succeed())
			Expect(updated.Status.NodeStatuses).To(HaveEach(HaveField("Phase", phaseFailed)))
			Expect(nodeOpJob(nodeOp).Spec.TTLSecondsAfterFinished).To(HaveValue(Equal(int32(0))))
		})

		It("does not set the TTL when the node's outcome could not be stored", func() {
			nodeOp := newTTLNodeOp(ptr(int32(0)), false)
			reconcileNodeOp(nodeOp)

			job := nodeOpJob(nodeOp)
			Expect(markJobAsCompleted(ctx, k8sClient, job)).To(Succeed())

			watching, err := client.NewWithWatch(cfg, client.Options{Scheme: k8sClient.Scheme()})
			Expect(err).NotTo(HaveOccurred())
			conflicting := interceptor.NewClient(watching, interceptor.Funcs{
				SubResourceUpdate: func(ctx context.Context, c client.Client, subResourceName string,
					obj client.Object, opts ...client.SubResourceUpdateOption) error {
					return apierrors.NewConflict(
						kairosiov1alpha1.GroupVersion.WithResource("nodeops").GroupResource(),
						obj.GetName(), fmt.Errorf("the object has been modified"))
				},
			})
			failing := &NodeOpReconciler{Client: conflicting, Scheme: k8sClient.Scheme()}
			_, err = failing.Reconcile(ctx, reconcile.Request{
				NamespacedName: types.NamespacedName{Name: nodeOp.Name, Namespace: nodeOp.Namespace},
			})
			Expect(apierrors.IsConflict(err)).To(BeTrue(), "expected a conflict error, got %v", err)
			Expect(nodeOpJob(nodeOp).Spec.TTLSecondsAfterFinished).To(BeNil(),
				"a Job with TTL 0 would be deleted before its outcome is stored")

			reconcileNodeOp(nodeOp)
			Expect(nodeOpJob(nodeOp).Spec.TTLSecondsAfterFinished).To(HaveValue(Equal(int32(0))))
		})

		It("leaves the Job without a TTL when the field is unset", func() {
			nodeOp := newTTLNodeOp(nil, false)
			reconcileNodeOp(nodeOp)

			job := nodeOpJob(nodeOp)
			Expect(job.Spec.TTLSecondsAfterFinished).To(BeNil())

			Expect(markJobAsCompleted(ctx, k8sClient, job)).To(Succeed())
			reconcileNodeOp(nodeOp)
			Expect(nodeOpJob(nodeOp).Spec.TTLSecondsAfterFinished).To(BeNil())
		})
	})

	Context("with RebootOnSuccess", func() {
		It("sets the TTL on the Job only once the node has rebooted", func() {
			nodeOp := newTTLNodeOp(ptr(int32(0)), true)
			reconcileNodeOp(nodeOp)
			runRebootPodsAndReconcile(ctx, reconciler, nodeOp)

			job := nodeOpJob(nodeOp)
			Expect(job.Spec.TTLSecondsAfterFinished).To(BeNil(),
				"the reboot check reads the boot ID from the finished Job's Pod, so the Job must outlive the reboot")

			Expect(markJobAsCompleted(ctx, k8sClient, job)).To(Succeed())
			reconcileNodeOp(nodeOp)
			Expect(nodeOpJob(nodeOp).Spec.TTLSecondsAfterFinished).To(BeNil(),
				"the reboot is still pending")

			jobRebootsItsNode(ctx, job)
			reconcileNodeOp(nodeOp)

			updated := &kairosiov1alpha1.NodeOp{}
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(nodeOp), updated)).To(Succeed())
			Expect(updated.Status.NodeStatuses).To(HaveEach(HaveField("RebootStatus", rebootStatusCompleted)))
			Expect(nodeOpJob(nodeOp).Spec.TTLSecondsAfterFinished).To(HaveValue(Equal(int32(0))))
		})

		It("sets the TTL on a failed Job once its reboot is cancelled", func() {
			nodeOp := newTTLNodeOp(ptr(int32(600)), true)
			reconcileNodeOp(nodeOp)
			runRebootPodsAndReconcile(ctx, reconciler, nodeOp)

			job := nodeOpJob(nodeOp)
			Expect(job.Spec.TTLSecondsAfterFinished).To(BeNil())

			Expect(markJobAsFailed(ctx, k8sClient, job)).To(Succeed())
			reconcileNodeOp(nodeOp)

			updated := &kairosiov1alpha1.NodeOp{}
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(nodeOp), updated)).To(Succeed())
			Expect(updated.Status.NodeStatuses).To(HaveEach(HaveField("RebootStatus", rebootStatusCancelled)))
			Expect(nodeOpJob(nodeOp).Spec.TTLSecondsAfterFinished).To(HaveValue(Equal(int32(600))))
		})

		It("never sets a TTL on the Job when the field is unset", func() {
			nodeOp := newTTLNodeOp(nil, true)
			reconcileNodeOp(nodeOp)
			runRebootPodsAndReconcile(ctx, reconciler, nodeOp)

			job := nodeOpJob(nodeOp)
			Expect(markJobAsCompleted(ctx, k8sClient, job)).To(Succeed())
			reconcileNodeOp(nodeOp)
			jobRebootsItsNode(ctx, job)
			reconcileNodeOp(nodeOp)

			Expect(nodeOpJob(nodeOp).Spec.TTLSecondsAfterFinished).To(BeNil())
		})
	})
})
