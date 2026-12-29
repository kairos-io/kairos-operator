package controller

import (
	"context"
	"errors"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	kairosiov1alpha1 "github.com/kairos-io/kairos-operator/api/v1alpha1"
)

var _ = Describe("processRebootStatus once the reboot is confirmed", func() {
	const (
		namespace      = "default"
		nodeName       = "rebooted-node"
		otherNodeName  = "other-node"
		preRebootBoot  = "11111111-1111-1111-1111-111111111111"
		postRebootBoot = "22222222-2222-2222-2222-222222222222"
	)

	var (
		ctx         context.Context
		nodeOp      *kairosiov1alpha1.NodeOp
		otherNodeOp *kairosiov1alpha1.NodeOp
		objects     []client.Object
		failDeletes int
		deletes     int
	)

	rebootPod := func(name, owner, node string) *corev1.Pod {
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: namespace,
				Labels: map[string]string{
					labelKeyNodeOp: owner,
					labelKeyReboot: "true",
					labelKeyNode:   node,
				},
			},
			Spec:   corev1.PodSpec{NodeName: node},
			Status: corev1.PodStatus{Phase: corev1.PodSucceeded},
		}
	}

	pendingStatus := func() kairosiov1alpha1.NodeStatus {
		return kairosiov1alpha1.NodeStatus{
			Phase:           phaseCompleted,
			JobName:         "upgrade-job",
			RebootStatus:    rebootStatusPending,
			PreRebootBootID: preRebootBoot,
		}
	}

	newReconciler := func() (*NodeOpReconciler, client.Client) {
		GinkgoHelper()
		c := fake.NewClientBuilder().
			WithScheme(scheme.Scheme).
			WithObjects(objects...).
			WithInterceptorFuncs(interceptor.Funcs{
				Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
					if _, isPod := obj.(*corev1.Pod); isPod {
						deletes++
						if failDeletes > 0 {
							failDeletes--
							return errors.New("injected delete failure")
						}
					}
					return c.Delete(ctx, obj, opts...)
				},
			}).
			Build()
		return &NodeOpReconciler{Client: c, Scheme: scheme.Scheme}, c
	}

	podExists := func(c client.Client, name string) bool {
		GinkgoHelper()
		err := c.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, &corev1.Pod{})
		if apierrors.IsNotFound(err) {
			return false
		}
		Expect(err).NotTo(HaveOccurred())
		return true
	}

	BeforeEach(func() {
		ctx = context.Background()
		failDeletes = 0
		deletes = 0

		nodeOp = &kairosiov1alpha1.NodeOp{
			ObjectMeta: metav1.ObjectMeta{Name: "upgrade", Namespace: namespace},
			Spec: kairosiov1alpha1.NodeOpSpec{
				Command:         []string{"true"},
				RebootOnSuccess: asBool(true),
			},
		}
		otherNodeOp = &kairosiov1alpha1.NodeOp{
			ObjectMeta: metav1.ObjectMeta{Name: "another-upgrade", Namespace: namespace},
			Spec: kairosiov1alpha1.NodeOpSpec{
				Command:         []string{"true"},
				RebootOnSuccess: asBool(true),
			},
		}

		node := &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{Name: nodeName},
			Status: corev1.NodeStatus{
				NodeInfo: corev1.NodeSystemInfo{BootID: postRebootBoot},
				Conditions: []corev1.NodeCondition{
					{Type: corev1.NodeReady, Status: corev1.ConditionTrue},
				},
			},
		}

		objects = []client.Object{
			nodeOp,
			otherNodeOp,
			node,
			rebootPod("reboot-this-node", nodeOp.Name, nodeName),
			rebootPod("reboot-other-node", nodeOp.Name, otherNodeName),
			rebootPod("reboot-other-nodeop", otherNodeOp.Name, nodeName),
		}
	})

	It("deletes the node's reboot Pod and records the reboot as completed", func() {
		reconciler, c := newReconciler()

		status, err := reconciler.processRebootStatus(ctx, nodeOp, nodeName, pendingStatus())
		Expect(err).NotTo(HaveOccurred())

		Expect(status.RebootStatus).To(Equal(rebootStatusCompleted))
		Expect(status.Message).To(Equal(jobAndRebootCompletedMessage))
		Expect(podExists(c, "reboot-this-node")).To(BeFalse())
	})

	It("leaves the reboot pending when the delete fails and finishes on the next pass", func() {
		failDeletes = 1
		reconciler, c := newReconciler()

		status, err := reconciler.processRebootStatus(ctx, nodeOp, nodeName, pendingStatus())
		Expect(err).To(HaveOccurred())
		Expect(status.RebootStatus).To(Equal(rebootStatusPending))
		Expect(isTerminalNodeStatus(status)).To(BeFalse())
		Expect(podExists(c, "reboot-this-node")).To(BeTrue())

		status, err = reconciler.processRebootStatus(ctx, nodeOp, nodeName, status)
		Expect(err).NotTo(HaveOccurred())
		Expect(status.RebootStatus).To(Equal(rebootStatusCompleted))
		Expect(podExists(c, "reboot-this-node")).To(BeFalse())
		Expect(deletes).To(Equal(2))
	})

	It("leaves reboot Pods of other nodes and other NodeOps alone", func() {
		reconciler, c := newReconciler()

		_, err := reconciler.processRebootStatus(ctx, nodeOp, nodeName, pendingStatus())
		Expect(err).NotTo(HaveOccurred())

		Expect(podExists(c, "reboot-other-node")).To(BeTrue())
		Expect(podExists(c, "reboot-other-nodeop")).To(BeTrue())
	})
})
