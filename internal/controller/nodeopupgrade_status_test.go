package controller

import (
	"context"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	kairosiov1alpha1 "github.com/kairos-io/kairos-operator/api/v1alpha1"
)

var _ = Describe("NodeOpUpgrade status copied from its NodeOp", func() {
	It("does not write the status when the node statuses are equal but hold separate timestamps", func() {
		ctx := context.Background()
		startedAt := metav1.NewTime(time.Now().Truncate(time.Second))
		// Each call returns a status with its own DrainStartedAt pointer, as
		// two objects read from the API server separately have.
		drainingStatus := func() kairosiov1alpha1.NodeStatus {
			t := startedAt
			return kairosiov1alpha1.NodeStatus{
				Phase:          phaseDraining,
				Message:        "Draining: waiting for Pods to leave the node: default/workload",
				RebootStatus:   rebootStatusPending,
				DrainStartedAt: &t,
				LastUpdated:    startedAt,
			}
		}

		nodeOp := &kairosiov1alpha1.NodeOp{
			ObjectMeta: metav1.ObjectMeta{Name: "upgrade", Namespace: "default"},
			Status: kairosiov1alpha1.NodeOpStatus{
				Phase:        phaseRunning,
				NodeStatuses: map[string]kairosiov1alpha1.NodeStatus{"node": drainingStatus()},
			},
		}
		nodeOpUpgrade := &kairosiov1alpha1.NodeOpUpgrade{
			ObjectMeta: metav1.ObjectMeta{Name: "upgrade", Namespace: "default"},
			Status: kairosiov1alpha1.NodeOpUpgradeStatus{
				NodeOpName:   "upgrade",
				Phase:        phaseRunning,
				Message:      "Upgrade operation is running",
				NodeStatuses: map[string]kairosiov1alpha1.NodeStatus{"node": drainingStatus()},
			},
		}

		writes := 0
		c := fake.NewClientBuilder().
			WithScheme(scheme.Scheme).
			WithObjects(nodeOpUpgrade).
			WithStatusSubresource(nodeOpUpgrade).
			WithInterceptorFuncs(interceptor.Funcs{
				SubResourceUpdate: func(ctx context.Context, c client.Client, subResourceName string,
					obj client.Object, opts ...client.SubResourceUpdateOption) error {
					writes++
					return c.SubResource(subResourceName).Update(ctx, obj, opts...)
				},
			}).Build()
		r := &NodeOpUpgradeReconciler{Client: c, Scheme: scheme.Scheme}

		Expect(r.updateStatusFromNodeOp(ctx, nodeOpUpgrade, nodeOp)).To(Succeed())
		Expect(writes).To(BeZero(),
			"each status write triggers another reconcile, so an unchanged status must not be written")
	})
})
