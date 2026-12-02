package controllers_test

import (
	"context"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	capa "sigs.k8s.io/cluster-api-provider-aws/v2/api/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/giantswarm/capa-iam-operator/v3/controllers"
)

var _ = Describe("FinalizerRemover", func() {
	const (
		controlPlaneFinalizer = controllers.FinalizerPrefix + "control-plane"
		nodesFinalizer        = controllers.FinalizerPrefix + "nodes"
		otherFinalizer        = "other-operator.finalizers.giantswarm.io/test"
	)

	var (
		ctx       context.Context
		namespace string
		remover   *controllers.FinalizerRemover
	)

	SetupNamespaceBeforeAfterEach(&namespace)

	BeforeEach(func() {
		ctx = context.Background()
		remover = &controllers.FinalizerRemover{
			Client:   k8sClient,
			Reader:   k8sClient,
			Interval: time.Minute,
			Kinds:    controllers.FinalizedKinds,
		}
	})

	newAWSCluster := func(name string, finalizers ...string) *capa.AWSCluster {
		obj := &capa.AWSCluster{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, Finalizers: finalizers}}
		Expect(k8sClient.Create(ctx, obj)).To(Succeed())
		return obj
	}

	get := func(obj client.Object) error {
		return k8sClient.Get(ctx, client.ObjectKeyFromObject(obj), obj)
	}

	It("removes its finalizers from objects that are not being deleted and keeps other finalizers", func() {
		awsCluster := newAWSCluster("not-deleted", controlPlaneFinalizer, otherFinalizer)

		_, remaining, err := remover.Sweep(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(remaining).To(BeZero())

		Expect(get(awsCluster)).To(Succeed())
		Expect(awsCluster.Finalizers).To(ConsistOf(otherFinalizer))
		Expect(awsCluster.DeletionTimestamp).To(BeNil())
	})

	It("removes its finalizers from objects that are being deleted, so they go away", func() {
		template := &capa.AWSMachineTemplate{
			ObjectMeta: metav1.ObjectMeta{Name: "being-deleted", Namespace: namespace, Finalizers: []string{controlPlaneFinalizer}},
			Spec: capa.AWSMachineTemplateSpec{
				Template: capa.AWSMachineTemplateResource{Spec: capa.AWSMachineSpec{InstanceType: "m5.large"}},
			},
		}
		Expect(k8sClient.Create(ctx, template)).To(Succeed())
		Expect(k8sClient.Delete(ctx, template)).To(Succeed())
		Expect(get(template)).To(Succeed())
		Expect(template.DeletionTimestamp).NotTo(BeNil())

		_, _, err := remover.Sweep(ctx)
		Expect(err).NotTo(HaveOccurred())

		Expect(k8serrors.IsNotFound(get(template))).To(BeTrue())
	})

	It("removes all of its finalizers from ConfigMaps", func() {
		cm := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Name:       "cluster-values",
				Namespace:  namespace,
				Finalizers: []string{controlPlaneFinalizer, nodesFinalizer, otherFinalizer},
			},
		}
		Expect(k8sClient.Create(ctx, cm)).To(Succeed())

		_, _, err := remover.Sweep(ctx)
		Expect(err).NotTo(HaveOccurred())

		Expect(get(cm)).To(Succeed())
		Expect(cm.Finalizers).To(ConsistOf(otherFinalizer))
	})

	It("leaves objects without its finalizers untouched", func() {
		awsCluster := newAWSCluster("untouched", otherFinalizer)
		Expect(get(awsCluster)).To(Succeed())
		resourceVersion := awsCluster.ResourceVersion

		_, _, err := remover.Sweep(ctx)
		Expect(err).NotTo(HaveOccurred())

		Expect(get(awsCluster)).To(Succeed())
		Expect(awsCluster.ResourceVersion).To(Equal(resourceVersion))
	})

	It("skips kinds the API server does not serve", func() {
		// The test environment has no KarpenterMachinePool CRD.
		Expect(remover.Kinds).To(ContainElement(HaveField("Kind", "KarpenterMachinePool")))
		awsCluster := newAWSCluster("with-unserved-kind", controlPlaneFinalizer)

		_, _, err := remover.Sweep(ctx)
		Expect(err).NotTo(HaveOccurred())

		Expect(get(awsCluster)).To(Succeed())
		Expect(awsCluster.Finalizers).To(BeEmpty())
	})

	It("retries with the current object when another controller changed it, without adding back finalizers", func() {
		awsCluster := newAWSCluster("conflict", controlPlaneFinalizer, otherFinalizer)

		// Before the first patch, another controller removes its own
		// finalizer, so the sweep's copy is outdated.
		patches := 0
		remover.Client = interceptor.NewClient(k8sClient, interceptor.Funcs{
			Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				patches++
				if patches == 1 && obj.GetName() == awsCluster.Name {
					latest := &capa.AWSCluster{}
					Expect(c.Get(ctx, client.ObjectKeyFromObject(obj), latest)).To(Succeed())
					latest.Finalizers = []string{controlPlaneFinalizer}
					Expect(c.Update(ctx, latest)).To(Succeed())
				}
				return c.Patch(ctx, obj, patch, opts...)
			},
		})

		_, remaining, err := remover.Sweep(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(remaining).To(BeZero())
		Expect(patches).To(BeNumerically(">=", 2))

		Expect(get(awsCluster)).To(Succeed())
		Expect(awsCluster.Finalizers).To(BeEmpty())
	})
})
