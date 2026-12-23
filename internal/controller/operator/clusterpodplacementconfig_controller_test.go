/*
Copyright 2026 Red Hat, Inc.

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

package operator

import (
	"fmt"
	"strings"
	"time"

	admissionv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	crclient "sigs.k8s.io/controller-runtime/pkg/client"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/openshift/multiarch-tuning-operator/api/common"
	"github.com/openshift/multiarch-tuning-operator/api/v1beta1"
	"github.com/openshift/multiarch-tuning-operator/internal/controller/enoexecevent/handler"
	"github.com/openshift/multiarch-tuning-operator/pkg/testing/builder"
	"github.com/openshift/multiarch-tuning-operator/pkg/testing/framework"
	"github.com/openshift/multiarch-tuning-operator/pkg/utils"
)

var _ = Describe("internal/Controller/ClusterPodPlacementConfig/ClusterPodPlacementConfigReconciler", Serial, Ordered, func() {
	When("The ClusterPodPlacementConfig", func() {
		Context("is handling the lifecycle of the operand", func() {
			BeforeEach(func() {
				By("Creating the ClusterPodPlacementConfig")
				err := k8sClient.Create(ctx, builder.NewClusterPodPlacementConfig().WithName(common.SingletonResourceObjectName).Build())
				Expect(err).NotTo(HaveOccurred(), "failed to create ClusterPodPlacementConfig", err)
				validateReconcile()
			})
			AfterEach(func() {
				By("Deleting the ClusterPodPlacementConfig")
				err := k8sClient.Delete(ctx, builder.NewClusterPodPlacementConfig().WithName(common.SingletonResourceObjectName).Build())
				Expect(err).NotTo(HaveOccurred(), "failed to delete ClusterPodPlacementConfig", err)
				Eventually(framework.ValidateDeletion(k8sClient, ctx)).Should(Succeed(), "the ClusterPodPlacementConfig should be deleted")
			})
			It("should refuse to create a ClusterPodPlacementConfig with an invalid name", func() {
				By("Creating a ClusterPodPlacementConfig with an invalid name")
				ppc := builder.NewClusterPodPlacementConfig().WithName("invalid-name").Build()
				err := k8sClient.Create(ctx, ppc)
				Expect(err).To(HaveOccurred(), "The creation of the ClusterPodPlacementConfig with a wrong name did not fail", err)
			})
			It("should reconcile the deployment pod-placement-controller", func() {
				// get the deployment
				By("getting the deployment " + utils.PodPlacementControllerName)
				d := appsv1.Deployment{}
				err := k8sClient.Get(ctx, crclient.ObjectKeyFromObject(&appsv1.Deployment{
					ObjectMeta: metav1.ObjectMeta{
						Name:      utils.PodPlacementControllerName,
						Namespace: utils.Namespace(),
					},
				}), &d)
				Expect(err).NotTo(HaveOccurred(), "failed to get deployment "+utils.PodPlacementControllerName, err)
				// change the deployment's replicas
				By("changing the deployment's replicas to 3")
				d.Spec.Replicas = utils.NewPtr(int32(3))
				err = k8sClient.Update(ctx, &d)
				Expect(err).NotTo(HaveOccurred(), "failed to update deployment "+utils.PodPlacementControllerName, err)
				By("verifying the conditions are correct")
				Eventually(framework.VerifyConditions(ctx, k8sClient,
					framework.NewConditionTypeStatusTuple(v1beta1.AvailableType, corev1.ConditionTrue),
					framework.NewConditionTypeStatusTuple(v1beta1.ProgressingType, corev1.ConditionTrue),
					framework.NewConditionTypeStatusTuple(v1beta1.DegradedType, corev1.ConditionFalse),
					framework.NewConditionTypeStatusTuple(v1beta1.PodPlacementControllerNotRolledOutType, corev1.ConditionTrue),
					framework.NewConditionTypeStatusTuple(v1beta1.PodPlacementWebhookNotRolledOutType, corev1.ConditionFalse),
					framework.NewConditionTypeStatusTuple(v1beta1.MutatingWebhookConfigurationNotAvailable, corev1.ConditionFalse),
					framework.NewConditionTypeStatusTuple(v1beta1.DeprovisioningType, corev1.ConditionFalse),
				)).Should(Succeed(), "the ClusterPodPlacementConfig should have the correct conditions")
				By("verifying the deployment's replicas are reconciled 2")
				Eventually(func(g Gomega) {
					d := appsv1.Deployment{}
					err = k8sClient.Get(ctx, crclient.ObjectKeyFromObject(&appsv1.Deployment{
						ObjectMeta: metav1.ObjectMeta{
							Name:      utils.PodPlacementControllerName,
							Namespace: utils.Namespace(),
						},
					}), &d)
					g.Expect(err).NotTo(HaveOccurred(), "failed to get deployment "+utils.PodPlacementControllerName, err)
					g.Expect(d.Spec.Replicas).To(Equal(utils.NewPtr(int32(2))), "the deployment's replicas should be 2")
				}).Should(Succeed(), "the deployment's replicas should be 2")
				setDeploymentReady(utils.PodPlacementControllerName, NewGomegaWithT(GinkgoT()))
				By("verifying the conditions are restored to normal")
				Eventually(framework.VerifyConditions(ctx, k8sClient,
					framework.NewConditionTypeStatusTuple(v1beta1.AvailableType, corev1.ConditionTrue),
					framework.NewConditionTypeStatusTuple(v1beta1.ProgressingType, corev1.ConditionFalse),
					framework.NewConditionTypeStatusTuple(v1beta1.DegradedType, corev1.ConditionFalse),
					framework.NewConditionTypeStatusTuple(v1beta1.PodPlacementControllerNotRolledOutType, corev1.ConditionFalse),
					framework.NewConditionTypeStatusTuple(v1beta1.PodPlacementWebhookNotRolledOutType, corev1.ConditionFalse),
					framework.NewConditionTypeStatusTuple(v1beta1.MutatingWebhookConfigurationNotAvailable, corev1.ConditionFalse),
					framework.NewConditionTypeStatusTuple(v1beta1.DeprovisioningType, corev1.ConditionFalse),
				))
			})
			DescribeTable("should reconcile the deployment when deleted", func(deployment string) {
				By("deleting the deployment " + deployment)
				err := k8sClient.Delete(ctx, &appsv1.Deployment{
					ObjectMeta: metav1.ObjectMeta{
						Name:      deployment,
						Namespace: utils.Namespace(),
					},
				})
				Expect(err).NotTo(HaveOccurred(), "failed to delete deployment "+utils.PodPlacementWebhookName, err)
				By("verifying the conditions are correct")
				Eventually(func(g Gomega) {
					err = k8sClient.Get(ctx, crclient.ObjectKey{
						Name: utils.PodMutatingWebhookConfigurationName,
					}, &admissionv1.MutatingWebhookConfiguration{})
					g.Expect(err).To(HaveOccurred(), "the mutating webhook configuration should not be available", err)
					g.Expect(errors.IsNotFound(err)).To(BeTrue(), "the mutating webhook configuration should not be available", err)
					framework.VerifyConditions(ctx, k8sClient,
						framework.NewConditionTypeStatusTuple(v1beta1.AvailableType, corev1.ConditionFalse),
						framework.NewConditionTypeStatusTuple(v1beta1.ProgressingType, corev1.ConditionTrue),
						framework.NewConditionTypeStatusTuple(v1beta1.DegradedType, corev1.ConditionTrue),
						framework.NewConditionTypeStatusTuple(v1beta1.MutatingWebhookConfigurationNotAvailable, corev1.ConditionTrue),
						framework.NewConditionTypeStatusTuple(v1beta1.DeprovisioningType, corev1.ConditionFalse),
					)(g)
				}).Should(Succeed(), "the ClusterPodPlacementConfig should have the correct conditions")

				By("Verify the deployment is recreated")
				validateReconcile()
			},
				Entry(utils.PodPlacementWebhookName, utils.PodPlacementWebhookName), Entry(utils.PodPlacementControllerName, utils.PodPlacementControllerName))
			It("should reconcile a service if deleted", func() {
				err := k8sClient.Delete(ctx, &corev1.Service{
					ObjectMeta: metav1.ObjectMeta{
						Name:      utils.PodPlacementWebhookName,
						Namespace: utils.Namespace(),
					},
				}, crclient.PropagationPolicy(metav1.DeletePropagationBackground))
				Expect(err).NotTo(HaveOccurred(), "failed to delete service "+utils.PodPlacementWebhookName, err)
				Eventually(func(g Gomega) {
					s := &corev1.Service{}
					err = k8sClient.Get(ctx, crclient.ObjectKeyFromObject(&corev1.Service{
						ObjectMeta: metav1.ObjectMeta{
							Name:      utils.PodPlacementWebhookName,
							Namespace: utils.Namespace(),
						},
					}), s)
					g.Expect(err).NotTo(HaveOccurred(), "failed to get service "+utils.PodPlacementWebhookName, err)
				}).Should(Succeed(), "the service "+utils.PodPlacementWebhookName+" should be recreated")
			})
			It("should reconcile the core operand while the monitoring availability cannot be determined", func() {
				By("Simulating a failure of the monitoring availability check")
				simulateMonitoringCheckFailure.Store(true)
				DeferCleanup(func() { simulateMonitoringCheckFailure.Store(false) })

				By("Deleting a core operand object")
				webhookService := &corev1.Service{
					ObjectMeta: metav1.ObjectMeta{
						Name:      utils.PodPlacementWebhookName,
						Namespace: utils.Namespace(),
					},
				}
				Expect(k8sClient.Delete(ctx, webhookService, crclient.PropagationPolicy(metav1.DeletePropagationBackground))).
					To(Succeed(), "failed to delete service "+utils.PodPlacementWebhookName)

				By("Verifying the core operand object is recreated despite the monitoring failure")
				Eventually(func(g Gomega) {
					s := &corev1.Service{}
					g.Expect(k8sClient.Get(ctx, crclient.ObjectKeyFromObject(webhookService), s)).To(Succeed(),
						"the service "+utils.PodPlacementWebhookName+" should be recreated")
					g.Expect(s.DeletionTimestamp.IsZero()).To(BeTrue(), "the service "+utils.PodPlacementWebhookName+" is still pending deletion")
				}).Should(Succeed(), "the core operand should be reconciled even though the monitoring availability cannot be determined")
			})
			DescribeTable("should reconcile if deleted", func(object crclient.Object) {
				name := object.GetName()
				By("Deleting " + name)
				err := k8sClient.Delete(ctx, object)
				Expect(err).NotTo(HaveOccurred(), "failed to delete "+name, err)

				By("Looking for the object to be recreated")
				Eventually(func(g Gomega) {
					err := k8sClient.Get(ctx, crclient.ObjectKeyFromObject(object), object)
					g.Expect(err).NotTo(HaveOccurred(), "failed to get "+name, err)
					g.Expect(object.GetDeletionTimestamp().IsZero()).To(BeTrue(), "the "+name+" is still pending deletion")
				}).Should(Succeed(), "the "+name+" should be recreated")
			},
				Entry("ClusterRole", builder.NewClusterRole().WithName(utils.PodPlacementWebhookName).Build()),
				Entry("ClusterRoleBinding", builder.NewClusterRoleBinding().WithName(utils.PodPlacementWebhookName).Build()),
				Entry("Role", builder.NewRole().WithName(utils.PodPlacementControllerName).WithNamespace(utils.Namespace()).Build()),
				Entry("RoleBinding", builder.NewRoleBinding().WithName(utils.PodPlacementControllerName).WithNamespace(utils.Namespace()).Build()),
				Entry("ServiceAccount", builder.NewServiceAccount().WithName(utils.PodPlacementWebhookName).WithNamespace(utils.Namespace()).Build()),
			)
			It("should reconcile a service if changed", func() {
				s := &corev1.Service{}
				err := k8sClient.Get(ctx, crclient.ObjectKeyFromObject(&corev1.Service{
					ObjectMeta: metav1.ObjectMeta{
						Name:      utils.PodPlacementWebhookName,
						Namespace: utils.Namespace(),
					},
				}), s)
				Expect(err).NotTo(HaveOccurred(), "failed to get service "+utils.PodPlacementWebhookName, err)
				By("changing the service's port")
				// change the service's port
				s.Spec.Ports[0].Port = 8080
				err = k8sClient.Update(ctx, s)
				Expect(err).NotTo(HaveOccurred(), "failed to update service "+utils.PodPlacementWebhookName, err)
				By("waiting for the service's port to be reconciled")
				Eventually(func(g Gomega) {
					s := &corev1.Service{}
					err = k8sClient.Get(ctx, crclient.ObjectKeyFromObject(&corev1.Service{
						ObjectMeta: metav1.ObjectMeta{
							Name:      utils.PodPlacementWebhookName,
							Namespace: utils.Namespace(),
						},
					}), s)
					g.Expect(err).NotTo(HaveOccurred(), "failed to get service "+utils.PodPlacementWebhookName, err)
					g.Expect(s.Spec.Ports[0].Port).To(Equal(int32(443)), "the service's port should be 443")
				}).Should(Succeed(), "the service's port never reconciled to 443")
			})
			It("should reconcile a mutating webhook configuration if changed", func() {
				mwc := &admissionv1.MutatingWebhookConfiguration{}
				err := k8sClient.Get(ctx, crclient.ObjectKeyFromObject(&admissionv1.MutatingWebhookConfiguration{
					ObjectMeta: metav1.ObjectMeta{
						Name: utils.PodMutatingWebhookConfigurationName,
					},
				}), mwc)
				Expect(err).NotTo(HaveOccurred(), "failed to get mutating webhook configuration "+utils.PodMutatingWebhookConfigurationName, err)
				// change the mutating webhook configuration's failure policy
				mwc.Webhooks[0].FailurePolicy = utils.NewPtr(admissionv1.Fail)
				err = k8sClient.Update(ctx, mwc)
				Expect(err).NotTo(HaveOccurred(), "failed to update mutating webhook configuration "+utils.PodMutatingWebhookConfigurationName, err)
				Eventually(func(g Gomega) {
					mwc := &admissionv1.MutatingWebhookConfiguration{}
					err = k8sClient.Get(ctx, crclient.ObjectKeyFromObject(&admissionv1.MutatingWebhookConfiguration{
						ObjectMeta: metav1.ObjectMeta{
							Name: utils.PodMutatingWebhookConfigurationName,
						},
					}), mwc)
					g.Expect(err).NotTo(HaveOccurred(), "failed to get mutating webhook configuration "+utils.PodMutatingWebhookConfigurationName, err)
					g.Expect(mwc.Webhooks[0].FailurePolicy).To(Equal(utils.NewPtr(admissionv1.Ignore)), "the mutating webhook configuration's failure policy should be Ignore")
				}).Should(Succeed(), "the mutating webhook configuration's failure policy never reconciled to Ignore")
			})
			It("should sync the deployments' logLevel arguments", func() {
				By("Changing the logLevel")
				Eventually(func(g Gomega) {
					ppc := &v1beta1.ClusterPodPlacementConfig{}
					err := k8sClient.Get(ctx, crclient.ObjectKeyFromObject(&v1beta1.ClusterPodPlacementConfig{
						ObjectMeta: metav1.ObjectMeta{
							Name:      common.SingletonResourceObjectName,
							Namespace: utils.Namespace(),
						},
					}), ppc)
					g.Expect(err).NotTo(HaveOccurred(), "failed to get ClusterPodPlacementConfig", err)
					// change the clusterpodplacementconfig's logLevel
					ppc.Spec.LogVerbosity = common.LogVerbosityLevelTraceAll
					err = k8sClient.Update(ctx, ppc)
					g.Expect(err).NotTo(HaveOccurred(), "failed to update ClusterPodPlacementConfig", err)
				}).Should(Succeed(), "the ClusterPodPlacementConfig should be updated")
				By("Verifying the conditions are correct: available but not rolled out")
				Eventually(framework.VerifyConditions(ctx, k8sClient,
					framework.NewConditionTypeStatusTuple(v1beta1.AvailableType, corev1.ConditionTrue),
					framework.NewConditionTypeStatusTuple(v1beta1.ProgressingType, corev1.ConditionTrue),
					framework.NewConditionTypeStatusTuple(v1beta1.DegradedType, corev1.ConditionFalse),
					framework.NewConditionTypeStatusTuple(v1beta1.PodPlacementControllerNotRolledOutType, corev1.ConditionTrue),
					framework.NewConditionTypeStatusTuple(v1beta1.PodPlacementWebhookNotRolledOutType, corev1.ConditionTrue),
					framework.NewConditionTypeStatusTuple(v1beta1.MutatingWebhookConfigurationNotAvailable, corev1.ConditionFalse),
					framework.NewConditionTypeStatusTuple(v1beta1.DeprovisioningType, corev1.ConditionFalse),
				)).Should(Succeed(), "the ClusterPodPlacementConfig should have the correct conditions")
				By("Verifying the deployments' logLevel arguments are updated")
				Eventually(func(g Gomega) {
					d := appsv1.Deployment{}
					err := k8sClient.Get(ctx, crclient.ObjectKeyFromObject(&appsv1.Deployment{
						ObjectMeta: metav1.ObjectMeta{
							Name:      utils.PodPlacementControllerName,
							Namespace: utils.Namespace(),
						},
					}), &d)
					g.Expect(err).NotTo(HaveOccurred(), "failed to get deployment "+utils.PodPlacementControllerName, err)
					g.Expect(d.Spec.Template.Spec.Containers[0].Args).To(ContainElement(
						fmt.Sprintf("--initial-log-level=%d", common.LogVerbosityLevelTraceAll.ToZapLevelInt())))
				}).Should(Succeed(), "the deployment "+utils.PodPlacementControllerName+" should be updated")
				Eventually(func(g Gomega) {
					d := appsv1.Deployment{}
					err := k8sClient.Get(ctx, crclient.ObjectKeyFromObject(&appsv1.Deployment{
						ObjectMeta: metav1.ObjectMeta{
							Name:      utils.PodPlacementWebhookName,
							Namespace: utils.Namespace(),
						},
					}), &d)
					g.Expect(err).NotTo(HaveOccurred(), "failed to get deployment "+utils.PodPlacementWebhookName, err)
					g.Expect(d.Spec.Template.Spec.Containers[0].Args).To(ContainElement(
						fmt.Sprintf("--initial-log-level=%d", common.LogVerbosityLevelTraceAll.ToZapLevelInt())))
				}).Should(Succeed(), "the deployment "+utils.PodPlacementWebhookName+" should be updated")
				setDeploymentReady(utils.PodPlacementControllerName, NewGomegaWithT(GinkgoT()))
				setDeploymentReady(utils.PodPlacementWebhookName, NewGomegaWithT(GinkgoT()))
				By("Verifying the conditions are restored to normal")
				Eventually(framework.VerifyConditions(ctx, k8sClient,
					framework.NewConditionTypeStatusTuple(v1beta1.AvailableType, corev1.ConditionTrue),
					framework.NewConditionTypeStatusTuple(v1beta1.ProgressingType, corev1.ConditionFalse),
					framework.NewConditionTypeStatusTuple(v1beta1.DegradedType, corev1.ConditionFalse),
					framework.NewConditionTypeStatusTuple(v1beta1.PodPlacementControllerNotRolledOutType, corev1.ConditionFalse),
					framework.NewConditionTypeStatusTuple(v1beta1.PodPlacementWebhookNotRolledOutType, corev1.ConditionFalse),
				)).Should(Succeed(), "the ClusterPodPlacementConfig should have the correct conditions")
			})
			It("Should sync the namespace selector", func() {
				// get the clusterpodplacementconfig
				ppc := &v1beta1.ClusterPodPlacementConfig{}
				Eventually(func(g Gomega) {
					err := k8sClient.Get(ctx, crclient.ObjectKeyFromObject(&v1beta1.ClusterPodPlacementConfig{
						ObjectMeta: metav1.ObjectMeta{
							Name:      common.SingletonResourceObjectName,
							Namespace: utils.Namespace(),
						},
					}), ppc)
					g.Expect(err).NotTo(HaveOccurred(), "failed to get ClusterPodPlacementConfig", err)
					// change the clusterpodplacementconfig's namespace selector
					ppc.Spec.NamespaceSelector = &metav1.LabelSelector{
						MatchLabels: map[string]string{
							"foo": "bar",
						},
					}
					err = k8sClient.Update(ctx, ppc)
					g.Expect(err).NotTo(HaveOccurred(), "failed to update ClusterPodPlacementConfig", err)
				}).Should(Succeed(), "the ClusterPodPlacementConfig should be updated")
				Eventually(func(g Gomega) {
					mw := &admissionv1.MutatingWebhookConfiguration{}
					err := k8sClient.Get(ctx, crclient.ObjectKeyFromObject(&admissionv1.MutatingWebhookConfiguration{
						ObjectMeta: metav1.ObjectMeta{
							Name: utils.PodMutatingWebhookConfigurationName,
						},
					}), mw)
					g.Expect(err).NotTo(HaveOccurred(), "failed to get mutating webhook configuration "+utils.PodMutatingWebhookConfigurationName, err)
					g.Expect(mw.Webhooks[0].NamespaceSelector).To(Equal(ppc.Spec.NamespaceSelector))
				}).Should(Succeed(), "the deployment "+utils.PodPlacementControllerName+" should be updated")
			})
			It("Should have ClusterPodPlacementConfig finalizers", func() {
				ppc := &v1beta1.ClusterPodPlacementConfig{}
				err := k8sClient.Get(ctx, crclient.ObjectKeyFromObject(&v1beta1.ClusterPodPlacementConfig{
					ObjectMeta: metav1.ObjectMeta{
						Name:      common.SingletonResourceObjectName,
						Namespace: utils.Namespace(),
					},
				}), ppc)
				Expect(err).NotTo(HaveOccurred(), "failed to get ClusterPodPlacementConfig", err)
				Eventually(func(g Gomega) {
					cppc := &v1beta1.ClusterPodPlacementConfig{}
					err := k8sClient.Get(ctx, crclient.ObjectKey{
						Name:      common.SingletonResourceObjectName,
						Namespace: utils.Namespace(),
					}, cppc)
					g.Expect(err).NotTo(HaveOccurred(), "failed to get ClusterPodPlacementConfig", err)
					g.Expect(cppc.Finalizers).To(ContainElement(utils.PodPlacementFinalizerName))
				})
			})
		})
		Context("is handling the cleanup lifecycle of the ClusterPodPlacementConfig", func() {
			BeforeEach(func() {
				err := k8sClient.Create(ctx, builder.NewClusterPodPlacementConfig().WithName(common.SingletonResourceObjectName).Build())
				Expect(err).NotTo(HaveOccurred(), "failed to create ClusterPodPlacementConfig", err)
				validateReconcile()
			})
			It("Should remove finalizers and allow the collection of ClusterPodPlcementConfig and Pod placement controller deployment if no pods with our scheduling gates are present", func() {
				// add a pod with a different scheduling gate
				pod := builder.NewPod().
					WithContainersImages("nginx:latest").
					WithGenerateName("test-pod-").
					WithSchedulingGates("different-scheduling-gate").
					WithNamespace("test-namespace").
					Build()
				err := k8sClient.Create(ctx, pod)
				Expect(err).NotTo(HaveOccurred(), "failed to create pod", err)
				err = k8sClient.Delete(ctx, builder.NewClusterPodPlacementConfig().WithName(common.SingletonResourceObjectName).Build())
				Expect(err).NotTo(HaveOccurred(), "failed to delete ClusterPodPlacementConfig", err)
				Eventually(framework.ValidateDeletion(k8sClient, ctx)).Should(Succeed(), "the ClusterPodPlacementConfig should be deleted")
				err = k8sClient.Delete(ctx, pod)
				Expect(err).NotTo(HaveOccurred(), "failed to delete pod", err)
			})
			It("Should not remove finalizers and not allow the collection of ClusterPodPlcementConfig and Pod placement controller deployment until pods with our scheduling gates are present", func() {
				// add a pod with our scheduling gate
				pod := builder.NewPod().
					WithContainersImages("nginx:latest").
					WithGenerateName("test-pod-").
					WithSchedulingGates(utils.SchedulingGateName).
					WithNamespace("test-namespace").
					Build()
				err := k8sClient.Create(ctx, pod)
				Expect(err).NotTo(HaveOccurred(), "failed to create pod", err)
				By("The pod has been created with our scheduling gate (the pod reconciler is not running in the integration test, therefore the scheduling gate will not be removed)")
				err = k8sClient.Delete(ctx, builder.NewClusterPodPlacementConfig().WithName(common.SingletonResourceObjectName).Build())
				Expect(err).NotTo(HaveOccurred(), "failed to delete ClusterPodPlacementConfig", err)
				Consistently(func(g Gomega) {
					cppc := &v1beta1.ClusterPodPlacementConfig{}
					err := k8sClient.Get(ctx, crclient.ObjectKey{
						Name:      common.SingletonResourceObjectName,
						Namespace: utils.Namespace(),
					}, cppc)
					g.Expect(err).NotTo(HaveOccurred(), "failed to get ClusterPodPlacementConfig", err)
					g.Expect(cppc.DeletionTimestamp.IsZero()).NotTo(BeTrue())
					g.Expect(cppc.Finalizers).To(ContainElement(utils.PodPlacementFinalizerName))
					framework.VerifyConditions(ctx, k8sClient,
						framework.NewConditionTypeStatusTuple(v1beta1.AvailableType, corev1.ConditionFalse),
						framework.NewConditionTypeStatusTuple(v1beta1.ProgressingType, corev1.ConditionFalse),
						framework.NewConditionTypeStatusTuple(v1beta1.DegradedType, corev1.ConditionFalse),
						framework.NewConditionTypeStatusTuple(v1beta1.PodPlacementControllerNotRolledOutType, corev1.ConditionFalse),
						framework.NewConditionTypeStatusTuple(v1beta1.PodPlacementWebhookNotRolledOutType, corev1.ConditionTrue),
						framework.NewConditionTypeStatusTuple(v1beta1.MutatingWebhookConfigurationNotAvailable, corev1.ConditionTrue),
						framework.NewConditionTypeStatusTuple(v1beta1.DeprovisioningType, corev1.ConditionTrue),
					)
				}).Should(Succeed(), "CPPC should remain in deprovisioning state while gated pod exists")
				By("Manually delete the gated pod")
				err = k8sClient.Delete(ctx, pod)
				Expect(err).NotTo(HaveOccurred(), "failed to delete pod", err)
				By("The pod has been deleted and the ClusterPodPlacementConfig should now be collected")
				Eventually(framework.ValidateDeletion(k8sClient, ctx)).Should(Succeed(), "the ClusterPodPlacementConfig should be deleted")
			})
		})
		Context("the ClusterPodPlacementConfig is deleted within 1s after creation", func() {
			It("Should cleanup all finalizers", func() {
				By("Creating the ClusterPodPlacementConfig")
				cppc := builder.NewClusterPodPlacementConfig().WithName(common.SingletonResourceObjectName).Build()
				err := k8sClient.Create(ctx, cppc)
				Expect(err).NotTo(HaveOccurred(), "failed to create ClusterPodPlacementConfig", err)
				Expect(cppc.Finalizers).To(ContainElement(utils.PodPlacementFinalizerName), "CREATE admission must protect cleanup before the object is persisted")
				By("imeditately deleting it after creation")
				err = k8sClient.Delete(ctx, cppc)
				Expect(err).NotTo(HaveOccurred(), "failed to delete ClusterPodPlacementConfig", err)
				By("Verify all corresponding resources are deleted")
				Eventually(framework.ValidateDeletion(k8sClient, ctx)).Should(Succeed(), "the ClusterPodPlacementConfig should be deleted")
			})
		})
	})
	Context("the operand is deployed", func() {
		BeforeAll(func() {
			err := k8sClient.Create(ctx, builder.NewClusterPodPlacementConfig().WithName(common.SingletonResourceObjectName).Build())
			Expect(err).NotTo(HaveOccurred(), "failed to create ClusterPodPlacementConfig", err)
			validateReconcile()
		})
		AfterEach(func() {
			By("Restoring the status of the deployments")
			setDeploymentReady(utils.PodPlacementControllerName, NewGomegaWithT(GinkgoT()))
			setDeploymentReady(utils.PodPlacementWebhookName, NewGomegaWithT(GinkgoT()))
		})
		When("all components are available", func() {
			It("should be available", func() {
				Eventually(
					framework.VerifyConditions(ctx, k8sClient,
						framework.NewConditionTypeStatusTuple(v1beta1.AvailableType, corev1.ConditionTrue),
						framework.NewConditionTypeStatusTuple(v1beta1.ProgressingType, corev1.ConditionFalse),
						framework.NewConditionTypeStatusTuple(v1beta1.DegradedType, corev1.ConditionFalse),
						framework.NewConditionTypeStatusTuple(v1beta1.PodPlacementControllerNotRolledOutType, corev1.ConditionFalse),
						framework.NewConditionTypeStatusTuple(v1beta1.PodPlacementWebhookNotRolledOutType, corev1.ConditionFalse),
						framework.NewConditionTypeStatusTuple(v1beta1.MutatingWebhookConfigurationNotAvailable, corev1.ConditionFalse),
						framework.NewConditionTypeStatusTuple(v1beta1.DeprovisioningType, corev1.ConditionFalse),
					)).Should(Succeed(), "the ClusterPodPlacementConfig should have the correct conditions")
			})
		})
		When("the pod placement controller is not available", func() {
			It("should be degraded, progressing and no mutating webhook should be present", func() {
				patchDeploymentStatus(utils.PodPlacementControllerName, NewGomegaWithT(GinkgoT()), func(d *appsv1.Deployment) {
					d.Status.AvailableReplicas = 0
					d.Status.UpdatedReplicas = 0
					d.Status.ReadyReplicas = 0
					d.Status.Replicas = 0
				})
				Eventually(framework.VerifyConditions(ctx, k8sClient,
					framework.NewConditionTypeStatusTuple(v1beta1.AvailableType, corev1.ConditionFalse),
					framework.NewConditionTypeStatusTuple(v1beta1.ProgressingType, corev1.ConditionTrue),
					framework.NewConditionTypeStatusTuple(v1beta1.DegradedType, corev1.ConditionTrue),
					framework.NewConditionTypeStatusTuple(v1beta1.PodPlacementControllerNotRolledOutType, corev1.ConditionTrue),
					framework.NewConditionTypeStatusTuple(v1beta1.PodPlacementWebhookNotRolledOutType, corev1.ConditionFalse),
					framework.NewConditionTypeStatusTuple(v1beta1.MutatingWebhookConfigurationNotAvailable, corev1.ConditionTrue),
					framework.NewConditionTypeStatusTuple(v1beta1.DeprovisioningType, corev1.ConditionFalse),
				)).Should(Succeed(), "the ClusterPodPlacementConfig should have the correct conditions")
				By("Verify no mutating webhook configuration is not available")
				err := k8sClient.Get(ctx, crclient.ObjectKey{
					Name: utils.PodMutatingWebhookConfigurationName,
				}, &admissionv1.MutatingWebhookConfiguration{})
				Expect(err).To(HaveOccurred(), "the mutating webhook configuration should not be available", err)
				Expect(errors.IsNotFound(err)).To(BeTrue(), "the mutating webhook configuration should not be available", err)
			})
		})
		When("the pod placement webhook is not available", func() {
			It("should be unavailable and degraded", func() {
				By("Setting the deployment's available replicas to 0")
				patchDeploymentStatus(utils.PodPlacementWebhookName, NewGomegaWithT(GinkgoT()), func(d *appsv1.Deployment) {
					d.Status.AvailableReplicas = 0
					d.Status.UpdatedReplicas = 0
					d.Status.ReadyReplicas = 0
					d.Status.Replicas = 0
				})
				By("Verifying the conditions are correct")
				Eventually(framework.VerifyConditions(ctx, k8sClient,
					framework.NewConditionTypeStatusTuple(v1beta1.AvailableType, corev1.ConditionFalse),
					framework.NewConditionTypeStatusTuple(v1beta1.ProgressingType, corev1.ConditionTrue),
					framework.NewConditionTypeStatusTuple(v1beta1.DegradedType, corev1.ConditionTrue),
					framework.NewConditionTypeStatusTuple(v1beta1.PodPlacementControllerNotRolledOutType, corev1.ConditionFalse),
					framework.NewConditionTypeStatusTuple(v1beta1.PodPlacementWebhookNotRolledOutType, corev1.ConditionTrue),
					framework.NewConditionTypeStatusTuple(v1beta1.MutatingWebhookConfigurationNotAvailable, corev1.ConditionTrue),
					framework.NewConditionTypeStatusTuple(v1beta1.DeprovisioningType, corev1.ConditionFalse),
				)).Should(Succeed(), "the ClusterPodPlacementConfig should have the correct conditions")
				By("Verify no mutating webhook configuration is available")
				err := k8sClient.Get(ctx, crclient.ObjectKey{
					Name: utils.PodMutatingWebhookConfigurationName,
				}, &admissionv1.MutatingWebhookConfiguration{})
				Expect(err).To(HaveOccurred(), "the mutating webhook configuration should not be available", err)
				Expect(errors.IsNotFound(err)).To(BeTrue(), "the mutating webhook configuration should not be available", err)
			})
		})
		When("at least one replica is available for all components", func() {
			It("should be available, progressing", func() {
				By("Setting the deployment's available replicas to 1, minimum")
				patchDeploymentStatus(utils.PodPlacementControllerName, NewGomegaWithT(GinkgoT()), func(d *appsv1.Deployment) {
					d.Status.AvailableReplicas = 1
					d.Status.UpdatedReplicas = 1
					d.Status.ReadyReplicas = 1
					d.Status.Replicas = 1
				})
				patchDeploymentStatus(utils.PodPlacementWebhookName, NewGomegaWithT(GinkgoT()), func(d *appsv1.Deployment) {
					d.Status.AvailableReplicas = 1
					d.Status.UpdatedReplicas = 1
					d.Status.ReadyReplicas = 1
					d.Status.Replicas = 1
				})
				Eventually(framework.VerifyConditions(ctx, k8sClient,
					framework.NewConditionTypeStatusTuple(v1beta1.AvailableType, corev1.ConditionTrue),
					framework.NewConditionTypeStatusTuple(v1beta1.ProgressingType, corev1.ConditionTrue),
					framework.NewConditionTypeStatusTuple(v1beta1.DegradedType, corev1.ConditionFalse),
					framework.NewConditionTypeStatusTuple(v1beta1.PodPlacementControllerNotRolledOutType, corev1.ConditionTrue),
					framework.NewConditionTypeStatusTuple(v1beta1.PodPlacementWebhookNotRolledOutType, corev1.ConditionTrue),
					framework.NewConditionTypeStatusTuple(v1beta1.MutatingWebhookConfigurationNotAvailable, corev1.ConditionFalse),
					framework.NewConditionTypeStatusTuple(v1beta1.DeprovisioningType, corev1.ConditionFalse),
				)).Should(Succeed(), "the ClusterPodPlacementConfig should have the correct conditions")
				By("Verify the mutating webhook configuration is available")
				err := k8sClient.Get(ctx, crclient.ObjectKey{
					Name: utils.PodMutatingWebhookConfigurationName,
				}, &admissionv1.MutatingWebhookConfiguration{})
				Expect(err).NotTo(HaveOccurred(), "the mutating webhook configuration should be available", err)
			})
		})
		When("the cluster pod placement config is updated", func() {
			It("roll-out the deployment with changes", func() {
				By("Updating the ClusterPodPlacementConfig")
				ppc := &v1beta1.ClusterPodPlacementConfig{}
				err := k8sClient.Get(ctx, crclient.ObjectKey{
					Name: common.SingletonResourceObjectName,
				}, ppc)
				Expect(err).NotTo(HaveOccurred(), "failed to get ClusterPodPlacementConfig", err)
				ppc.Spec.LogVerbosity = common.LogVerbosityLevelTraceAll
				err = k8sClient.Update(ctx, ppc)
				Expect(err).NotTo(HaveOccurred(), "failed to update ClusterPodPlacementConfig", err)
				By("Verifying the deployments generation is different than the observed generation")
				for _, name := range []string{utils.PodPlacementControllerName, utils.PodPlacementWebhookName} {
					Eventually(func(g Gomega) {
						d := appsv1.Deployment{}
						err := k8sClient.Get(ctx, crclient.ObjectKey{
							Name:      name,
							Namespace: utils.Namespace(),
						}, &d)
						g.Expect(err).NotTo(HaveOccurred(), "failed to get deployment "+name, err)
						g.Expect(d.ObjectMeta.Generation).To(Not(Equal(d.Status.ObservedGeneration)), "the deployment's generation should be updated")
					}).Should(Succeed(), "the deployment "+name+" should be updated")
				}
				Eventually(framework.VerifyConditions(ctx, k8sClient,
					framework.NewConditionTypeStatusTuple(v1beta1.AvailableType, corev1.ConditionTrue),
					framework.NewConditionTypeStatusTuple(v1beta1.ProgressingType, corev1.ConditionTrue),
					framework.NewConditionTypeStatusTuple(v1beta1.DegradedType, corev1.ConditionFalse),
					framework.NewConditionTypeStatusTuple(v1beta1.PodPlacementControllerNotRolledOutType, corev1.ConditionTrue),
					framework.NewConditionTypeStatusTuple(v1beta1.PodPlacementWebhookNotRolledOutType, corev1.ConditionTrue),
					framework.NewConditionTypeStatusTuple(v1beta1.MutatingWebhookConfigurationNotAvailable, corev1.ConditionFalse),
					framework.NewConditionTypeStatusTuple(v1beta1.DeprovisioningType, corev1.ConditionFalse),
				)).Should(Succeed(), "the ClusterPodPlacementConfig should have the correct conditions")
			})
			It("Eventually, the deployments roll-out should complete and the conditions back to normal", func() {
				Eventually(framework.VerifyConditions(ctx, k8sClient,
					framework.NewConditionTypeStatusTuple(v1beta1.AvailableType, corev1.ConditionTrue),
					framework.NewConditionTypeStatusTuple(v1beta1.ProgressingType, corev1.ConditionFalse),
					framework.NewConditionTypeStatusTuple(v1beta1.DegradedType, corev1.ConditionFalse),
					framework.NewConditionTypeStatusTuple(v1beta1.PodPlacementControllerNotRolledOutType, corev1.ConditionFalse),
					framework.NewConditionTypeStatusTuple(v1beta1.PodPlacementWebhookNotRolledOutType, corev1.ConditionFalse),
					framework.NewConditionTypeStatusTuple(v1beta1.MutatingWebhookConfigurationNotAvailable, corev1.ConditionFalse),
					framework.NewConditionTypeStatusTuple(v1beta1.DeprovisioningType, corev1.ConditionFalse),
				)).Should(Succeed(), "the ClusterPodPlacementConfig should converge to normal conditions")
			})
		})
		AfterAll(func() {
			err := k8sClient.Delete(ctx, builder.NewClusterPodPlacementConfig().WithName(common.SingletonResourceObjectName).Build())
			Expect(crclient.IgnoreNotFound(err)).NotTo(HaveOccurred(), "failed to delete ClusterPodPlacementConfig", err)
			Eventually(framework.ValidateDeletion(k8sClient, ctx)).Should(Succeed(), "the ClusterPodPlacementConfig should be deleted")
		})
	})
	When("Creating a cluster pod placement config", func() {
		Context("with invalid values in the plugins.nodeAffinityScoring stanza", func() {
			DescribeTable("The request should fail with", func(object *v1beta1.ClusterPodPlacementConfig) {
				By("Ensure no ClusterPodPlacementConfig exists")
				cppc := &v1beta1.ClusterPodPlacementConfig{}
				err := k8sClient.Get(ctx, crclient.ObjectKey{
					Name: common.SingletonResourceObjectName,
				}, cppc)
				Expect(errors.IsNotFound(err)).To(BeTrue(), "The ClusterPodPlacementConfig should not exist")
				// Expect(errors.IsNotFound(err)).To(BeTrue(), "The ClusterPodPlacementConfig should not exist")
				By("Create the ClusterPodPlacementConfig")
				err = k8sClient.Create(ctx, object)
				By(fmt.Sprintf("The error is: %+v", err))
				By("Verify the ClusterPodPlacementConfig is not created")
				Expect(err).To(HaveOccurred(), "The create ClusterPodPlacementConfig should not be accepted")
				By("Verify the error is 'invalid'")
				Expect(errors.IsInvalid(err)).To(BeTrue(), "The invalid ClusterPodPlacementConfig should not be accepted")
			},
				Entry("Negative weight", builder.NewClusterPodPlacementConfig().
					WithName(common.SingletonResourceObjectName).
					WithPlugins().
					WithNodeAffinityScoring(true).
					WithNodeAffinityScoringTerm(utils.ArchitectureAmd64, -100).
					Build()),
				Entry("Zero weight", builder.NewClusterPodPlacementConfig().
					WithName(common.SingletonResourceObjectName).
					WithPlugins().
					WithNodeAffinityScoring(true).
					WithNodeAffinityScoringTerm(utils.ArchitectureAmd64, 0).
					Build()),
				Entry("Excessive weight", builder.NewClusterPodPlacementConfig().
					WithName(common.SingletonResourceObjectName).
					WithPlugins().
					WithNodeAffinityScoring(true).
					WithNodeAffinityScoringTerm(utils.ArchitectureAmd64, 200).
					Build()),
				Entry("Wrong architecture", builder.NewClusterPodPlacementConfig().
					WithName(common.SingletonResourceObjectName).
					WithPlugins().
					WithNodeAffinityScoring(true).
					WithNodeAffinityScoringTerm("Wrong", 200).
					Build()),
				Entry("No terms", builder.NewClusterPodPlacementConfig().
					WithName(common.SingletonResourceObjectName).
					WithPlugins().
					WithNodeAffinityScoring(true).
					Build()),
				Entry("Missing architecture in a term", builder.NewClusterPodPlacementConfig().
					WithName(common.SingletonResourceObjectName).
					WithPlugins().
					WithNodeAffinityScoring(true).
					WithNodeAffinityScoringTerm("", 5).
					Build()),
			)
			AfterEach(func() {
				By("Ensure the ClusterPodPlacementConfig is deleted")
				err := k8sClient.Delete(ctx, builder.NewClusterPodPlacementConfig().WithName(common.SingletonResourceObjectName).Build())
				Expect(crclient.IgnoreNotFound(err)).NotTo(HaveOccurred(), "failed to delete ClusterPodPlacementConfig", err)
			})
		})
	})
	Context("is handling the cleanup lifecycle of the ClusterPodPlacementConfig with the ExecFormatErrorMonitor enabled", func() {
		BeforeEach(func() {
			By("Creating the ClusterPodPlacementConfig with ExecFormatErrorMonitor enabled")
			err := k8sClient.Create(ctx, builder.NewClusterPodPlacementConfig().WithName(common.SingletonResourceObjectName).
				WithExecFormatErrorMonitor(true).Build())
			Expect(err).NotTo(HaveOccurred(), "failed to create ClusterPodPlacementConfig", err)
			validateReconcile(framework.MainPlugin, framework.ENoExecPlugin)
		})
		AfterEach(func() {
			By("Deleting the ClusterPodPlacementConfig")
			err := k8sClient.Delete(ctx, builder.NewClusterPodPlacementConfig().WithName(common.SingletonResourceObjectName).Build())
			Expect(err).NotTo(HaveOccurred(), "failed to delete ClusterPodPlacementConfig", err)
			Eventually(framework.ValidateDeletion(k8sClient, ctx, framework.MainPlugin, framework.ENoExecPlugin)).Should(Succeed(), "the ClusterPodPlacementConfig should be deleted")
		})
		It("ensure the finalizers exist", func() {
			By("Verifying the cppc has the correct finalizer")
			cppc := &v1beta1.ClusterPodPlacementConfig{}
			err := k8sClient.Get(ctx, crclient.ObjectKey{
				Name: common.SingletonResourceObjectName,
			}, cppc)
			Expect(err).NotTo(HaveOccurred())
			Expect(cppc.Finalizers).To(ContainElement(utils.ExecFormatErrorFinalizerName))
			By("Verifying the enoexec Deployment has the correct finalizer")
			d := appsv1.Deployment{}
			err = k8sClient.Get(ctx, crclient.ObjectKeyFromObject(&appsv1.Deployment{
				ObjectMeta: metav1.ObjectMeta{
					Name:      utils.EnoexecControllerName,
					Namespace: utils.Namespace(),
				},
			}), &d)
			Expect(err).NotTo(HaveOccurred(), "failed to get deployment "+utils.EnoexecControllerName, err)
			Expect(d.Finalizers).To(ContainElement(utils.ExecFormatErrorFinalizerName))
		})
		It("should delete errored ENoExecEvents during cleanup and allow plugin disable", func() {
			By("Creating errored ENoExecEvents")
			erroredENEE1 := builder.NewENoExecEvent().
				WithName(framework.GenerateName()).
				WithNamespace(utils.Namespace()).
				Build()
			erroredENEE1.Labels = map[string]string{
				handler.ENoExecEventErrorLabel: handler.ErrorReasonPodNotFound,
			}
			Expect(enoexecDaemonClient.Create(ctx, erroredENEE1)).To(Succeed(), "failed to create errored ENoExecEvent")

			erroredENEE2 := builder.NewENoExecEvent().
				WithName(framework.GenerateName()).
				WithNamespace(utils.Namespace()).
				Build()
			erroredENEE2.Labels = map[string]string{
				handler.ENoExecEventErrorLabel: handler.ErrorReasonNodeNotFound,
			}
			Expect(enoexecDaemonClient.Create(ctx, erroredENEE2)).To(Succeed(), "failed to create errored ENoExecEvent")

			By("Creating a non-errored ENoExecEvent that should block cleanup")
			nonErroredENEE := builder.NewENoExecEvent().
				WithName(framework.GenerateName()).
				WithNamespace(utils.Namespace()).
				Build()
			Expect(enoexecDaemonClient.Create(ctx, nonErroredENEE)).To(Succeed(), "failed to create non-errored ENoExecEvent")

			By("Disabling the ExecFormatErrorMonitor plugin")
			cppc := &v1beta1.ClusterPodPlacementConfig{}
			err := k8sClient.Get(ctx, crclient.ObjectKey{Name: common.SingletonResourceObjectName}, cppc)
			Expect(err).NotTo(HaveOccurred())
			cppc.Spec.Plugins.ExecFormatErrorMonitor.Enabled = false
			Expect(k8sClient.Update(ctx, cppc)).To(Succeed(), "failed to update ClusterPodPlacementConfig")

			By("Verifying errored ENoExecEvents are deleted but non-errored blocks cleanup")
			Eventually(func(g Gomega) {
				// Errored events should be deleted
				err1 := k8sClient.Get(ctx, crclient.ObjectKey{
					Name:      erroredENEE1.Name,
					Namespace: utils.Namespace(),
				}, &v1beta1.ENoExecEvent{})
				g.Expect(errors.IsNotFound(err1)).To(BeTrue(), "errored ENoExecEvent 1 should be deleted")

				err2 := k8sClient.Get(ctx, crclient.ObjectKey{
					Name:      erroredENEE2.Name,
					Namespace: utils.Namespace(),
				}, &v1beta1.ENoExecEvent{})
				g.Expect(errors.IsNotFound(err2)).To(BeTrue(), "errored ENoExecEvent 2 should be deleted")

				// Non-errored event should still exist (blocking cleanup)
				err3 := k8sClient.Get(ctx, crclient.ObjectKey{
					Name:      nonErroredENEE.Name,
					Namespace: utils.Namespace(),
				}, &v1beta1.ENoExecEvent{})
				g.Expect(err3).NotTo(HaveOccurred(), "non-errored ENoExecEvent should still exist")
			}).Should(Succeed(), "errored events should be deleted while non-errored remains")

			By("Verifying the core operand is still reconciled while the plugin cleanup is blocked")
			webhookService := &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{
					Name:      utils.PodPlacementWebhookName,
					Namespace: utils.Namespace(),
				},
			}
			Expect(k8sClient.Delete(ctx, webhookService, crclient.PropagationPolicy(metav1.DeletePropagationBackground))).
				To(Succeed(), "failed to delete service "+utils.PodPlacementWebhookName)
			Eventually(func(g Gomega) {
				s := &corev1.Service{}
				g.Expect(k8sClient.Get(ctx, crclient.ObjectKeyFromObject(webhookService), s)).To(Succeed(),
					"the service "+utils.PodPlacementWebhookName+" should be recreated")
				g.Expect(s.DeletionTimestamp.IsZero()).To(BeTrue(), "the service "+utils.PodPlacementWebhookName+" is still pending deletion")
			}).Should(Succeed(), "the core operand should be reconciled even though the plugin cleanup is blocked")
			cppc = &v1beta1.ClusterPodPlacementConfig{}
			Expect(k8sClient.Get(ctx, crclient.ObjectKey{Name: common.SingletonResourceObjectName}, cppc)).To(Succeed())
			Expect(cppc.Finalizers).To(ContainElement(utils.ExecFormatErrorFinalizerName),
				"the plugin cleanup should still be blocked by the non-errored ENoExecEvent")

			By("Deleting the non-errored ENoExecEvent to allow cleanup to proceed")
			Expect(k8sClient.Delete(ctx, nonErroredENEE)).To(Succeed(), "failed to delete non-errored ENoExecEvent")

			By("Verifying the ExecFormatErrorMonitor finalizer is removed after all ENoExecEvents are gone")
			// ENoExecEvents are not watched by the reconciler: the cleanup proceeds at the next 5s requeue, after the
			// core operand is applied, so the timeout must cover one requeue interval plus a reconciliation.
			Eventually(func(g Gomega) {
				cppc := &v1beta1.ClusterPodPlacementConfig{}
				err := k8sClient.Get(ctx, crclient.ObjectKey{Name: common.SingletonResourceObjectName}, cppc)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(cppc.Finalizers).NotTo(ContainElement(utils.ExecFormatErrorFinalizerName),
					"ExecFormatErrorMonitor finalizer should be removed")
			}).WithTimeout(15*time.Second).Should(Succeed(), "finalizer should be removed after cleanup")
		})
	})
	Context("is managing the ENoExecEvent ValidatingAdmissionPolicy", func() {
		// The suite wraps vapAvailableFunc once, before the manager starts, so that the specs toggle
		// simulateVAPUnavailable instead of replacing the function while the reconciler is running.
		AfterEach(func() {
			simulateVAPUnavailable.Store(false)
			By("Deleting the ClusterPodPlacementConfig")
			err := k8sClient.Delete(ctx, builder.NewClusterPodPlacementConfig().WithName(common.SingletonResourceObjectName).Build())
			Expect(crclient.IgnoreNotFound(err)).NotTo(HaveOccurred(), "failed to delete ClusterPodPlacementConfig", err)
			Eventually(framework.ValidateDeletion(k8sClient, ctx, framework.MainPlugin, framework.ENoExecPlugin)).Should(Succeed(), "the ClusterPodPlacementConfig should be deleted")
		})
		It("should create the ValidatingAdmissionPolicy and its binding when the API is available", func() {
			By("Creating the ClusterPodPlacementConfig with ExecFormatErrorMonitor enabled")
			Expect(k8sClient.Create(ctx, builder.NewClusterPodPlacementConfig().WithName(common.SingletonResourceObjectName).
				WithExecFormatErrorMonitor(true).Build())).To(Succeed(), "failed to create ClusterPodPlacementConfig")
			validateReconcile(framework.MainPlugin, framework.ENoExecPlugin)

			Eventually(func(g Gomega) {
				vap := &admissionv1.ValidatingAdmissionPolicy{}
				g.Expect(k8sClient.Get(ctx, crclient.ObjectKey{Name: utils.EnoexecVAPName}, vap)).To(Succeed(), "the ValidatingAdmissionPolicy should exist")
				g.Expect(vap.Spec.FailurePolicy).NotTo(BeNil(), "failurePolicy should be set")
				g.Expect(*vap.Spec.FailurePolicy).To(Equal(admissionv1.Fail), "the policy must fail closed")
				binding := &admissionv1.ValidatingAdmissionPolicyBinding{}
				g.Expect(k8sClient.Get(ctx, crclient.ObjectKey{Name: utils.EnoexecVAPName}, binding)).To(Succeed(), "the ValidatingAdmissionPolicyBinding should exist")
				g.Expect(binding.Spec.ValidationActions).To(Equal([]admissionv1.ValidationAction{admissionv1.Deny}), "the binding must deny")
			}).Should(Succeed())

			By("Verifying the API server enforces the policy for other identities")
			// The policy object may exist a moment before the API server enforces it: retry, with a fresh
			// event name per attempt so a create that slips through the race window cannot collide.
			Eventually(func(g Gomega) {
				enee := builder.NewENoExecEvent().
					WithName(framework.GenerateName()).WithNamespace(utils.Namespace()).Build()
				err := k8sClient.Create(ctx, enee)
				if err == nil {
					// Enforcement raced the policy creation: do not leave the event behind for the next specs.
					g.Expect(k8sClient.Delete(ctx, enee)).To(Succeed(),
						"failed to clean up the ENoExecEvent created before the policy was enforced")
				}
				g.Expect(errors.IsForbidden(err)).To(BeTrue(),
					"creating an ENoExecEvent as a non-daemon identity should be forbidden")
			}).Should(Succeed())
		})
		It("should skip the ValidatingAdmissionPolicy when the API is not available", func() {
			simulateVAPUnavailable.Store(true)
			By("Creating the ClusterPodPlacementConfig with ExecFormatErrorMonitor enabled")
			Expect(k8sClient.Create(ctx, builder.NewClusterPodPlacementConfig().WithName(common.SingletonResourceObjectName).
				WithExecFormatErrorMonitor(true).Build())).To(Succeed(), "failed to create ClusterPodPlacementConfig")

			// The operand still reconciles on clusters without the API: only the policy is skipped.
			validateReconcile(framework.MainPlugin, framework.ENoExecPlugin)

			By("Verifying a Warning event reports that the policy is not enforced")
			expectWarningEvent("ValidatingAdmissionPolicyUnavailable")

			Consistently(func(g Gomega) {
				g.Expect(errors.IsNotFound(k8sClient.Get(ctx, crclient.ObjectKey{Name: utils.EnoexecVAPName},
					&admissionv1.ValidatingAdmissionPolicy{}))).To(BeTrue(), "the ValidatingAdmissionPolicy should not exist")
				g.Expect(errors.IsNotFound(k8sClient.Get(ctx, crclient.ObjectKey{Name: utils.EnoexecVAPName},
					&admissionv1.ValidatingAdmissionPolicyBinding{}))).To(BeTrue(), "the ValidatingAdmissionPolicyBinding should not exist")
			}, "1s", "100ms").Should(Succeed())
		})
		It("should keep reconciling and retry when the availability check errors", func() {
			By("Simulating a failure of the ValidatingAdmissionPolicy availability check")
			simulateVAPCheckError.Store(true)
			DeferCleanup(func() { simulateVAPCheckError.Store(false) })

			By("Creating the ClusterPodPlacementConfig with ExecFormatErrorMonitor enabled")
			Expect(k8sClient.Create(ctx, builder.NewClusterPodPlacementConfig().WithName(common.SingletonResourceObjectName).
				WithExecFormatErrorMonitor(true).Build())).To(Succeed(), "failed to create ClusterPodPlacementConfig")

			// The check error is returned to reconcile() so the request is retried; the core operand and the rest
			// of the plugin are still applied, only the policy is skipped.
			validateReconcile(framework.MainPlugin, framework.ENoExecPlugin)

			By("Verifying a Warning event reports that the watch could not be ensured")
			expectWarningEvent("ValidatingAdmissionPolicyWatchFailed")

			Consistently(func(g Gomega) {
				g.Expect(errors.IsNotFound(k8sClient.Get(ctx, crclient.ObjectKey{Name: utils.EnoexecVAPName},
					&admissionv1.ValidatingAdmissionPolicy{}))).To(BeTrue(), "the policy should not exist while the check fails")
				g.Expect(errors.IsNotFound(k8sClient.Get(ctx, crclient.ObjectKey{Name: utils.EnoexecVAPName},
					&admissionv1.ValidatingAdmissionPolicyBinding{}))).To(BeTrue(), "the binding should not exist while the check fails")
			}, "1s", "100ms").Should(Succeed())

			By("Clearing the simulated failure and triggering a reconcile")
			simulateVAPCheckError.Store(false)
			Expect(k8sClient.Delete(ctx, &corev1.Service{ObjectMeta: metav1.ObjectMeta{
				Name:      utils.PodPlacementWebhookName,
				Namespace: utils.Namespace(),
			}})).To(Succeed(), "failed to delete service "+utils.PodPlacementWebhookName)

			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, crclient.ObjectKey{Name: utils.EnoexecVAPName},
					&admissionv1.ValidatingAdmissionPolicy{})).To(Succeed(), "the policy should be created once the check recovers")
			}).Should(Succeed(), "the retried reconcile should create the policy")
		})
		It("should recreate the ValidatingAdmissionPolicy when it is deleted out of band", func() {
			By("Creating the ClusterPodPlacementConfig with ExecFormatErrorMonitor enabled")
			Expect(k8sClient.Create(ctx, builder.NewClusterPodPlacementConfig().WithName(common.SingletonResourceObjectName).
				WithExecFormatErrorMonitor(true).Build())).To(Succeed(), "failed to create ClusterPodPlacementConfig")
			validateReconcile(framework.MainPlugin, framework.ENoExecPlugin)
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, crclient.ObjectKey{Name: utils.EnoexecVAPName},
					&admissionv1.ValidatingAdmissionPolicy{})).To(Succeed(), "the ValidatingAdmissionPolicy should exist")
			}).Should(Succeed())

			By("Deleting the ValidatingAdmissionPolicy out of band")
			Expect(k8sClient.Delete(ctx, &admissionv1.ValidatingAdmissionPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: utils.EnoexecVAPName},
			})).To(Succeed(), "failed to delete the ValidatingAdmissionPolicy")

			// Shorter than the 5s progressing requeue: only the name-based watch can repair this fast.
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, crclient.ObjectKey{Name: utils.EnoexecVAPName},
					&admissionv1.ValidatingAdmissionPolicy{})).To(Succeed(), "the ValidatingAdmissionPolicy should be recreated")
				g.Expect(k8sClient.Get(ctx, crclient.ObjectKey{Name: utils.EnoexecVAPName},
					&admissionv1.ValidatingAdmissionPolicyBinding{})).To(Succeed(), "the ValidatingAdmissionPolicyBinding should exist")
			}).WithTimeout(2 * time.Second).Should(Succeed())
		})
		It("should repair the ValidatingAdmissionPolicy when its ownerReferences are stripped and its failurePolicy is weakened out of band", func() {
			By("Creating the ClusterPodPlacementConfig with ExecFormatErrorMonitor enabled")
			Expect(k8sClient.Create(ctx, builder.NewClusterPodPlacementConfig().WithName(common.SingletonResourceObjectName).
				WithExecFormatErrorMonitor(true).Build())).To(Succeed(), "failed to create ClusterPodPlacementConfig")
			validateReconcile(framework.MainPlugin, framework.ENoExecPlugin)
			Eventually(func(g Gomega) {
				vap := &admissionv1.ValidatingAdmissionPolicy{}
				g.Expect(k8sClient.Get(ctx, crclient.ObjectKey{Name: utils.EnoexecVAPName}, vap)).To(Succeed(), "the ValidatingAdmissionPolicy should exist")
				g.Expect(vap.OwnerReferences).NotTo(BeEmpty(), "the ValidatingAdmissionPolicy should be owned by the ClusterPodPlacementConfig")
			}).Should(Succeed())

			By("Stripping the ownerReferences and weakening the failurePolicy out of band")
			Eventually(func(g Gomega) {
				vap := &admissionv1.ValidatingAdmissionPolicy{}
				g.Expect(k8sClient.Get(ctx, crclient.ObjectKey{Name: utils.EnoexecVAPName}, vap)).To(Succeed(), "failed to get the ValidatingAdmissionPolicy")
				vap.ObjectMeta.OwnerReferences = nil
				vap.Spec.FailurePolicy = utils.NewPtr(admissionv1.Ignore)
				g.Expect(k8sClient.Update(ctx, vap)).To(Succeed(), "failed to weaken the ValidatingAdmissionPolicy")
			}).Should(Succeed())

			// Shorter than the 5s progressing requeue: only the name-based watch can repair this fast.
			Eventually(func(g Gomega) {
				repaired := &admissionv1.ValidatingAdmissionPolicy{}
				g.Expect(k8sClient.Get(ctx, crclient.ObjectKey{Name: utils.EnoexecVAPName}, repaired)).To(Succeed(), "failed to get the ValidatingAdmissionPolicy")
				g.Expect(repaired.Spec.FailurePolicy).NotTo(BeNil(), "failurePolicy should be set")
				g.Expect(*repaired.Spec.FailurePolicy).To(Equal(admissionv1.Fail), "the policy must fail closed")
				g.Expect(repaired.OwnerReferences).NotTo(BeEmpty(), "the ownerReferences should be restored")
				g.Expect(repaired.OwnerReferences).To(ContainElement(SatisfyAll(
					HaveField("Name", common.SingletonResourceObjectName),
					HaveField("Kind", v1beta1.ClusterPodPlacementConfigKind),
				)), "the ownerReferences should point to the ClusterPodPlacementConfig singleton")
			}).WithTimeout(2 * time.Second).Should(Succeed())
		})
		It("should delete the ValidatingAdmissionPolicy and its binding when the plugin is disabled", func() {
			By("Creating the ClusterPodPlacementConfig with ExecFormatErrorMonitor enabled")
			Expect(k8sClient.Create(ctx, builder.NewClusterPodPlacementConfig().WithName(common.SingletonResourceObjectName).
				WithExecFormatErrorMonitor(true).Build())).To(Succeed(), "failed to create ClusterPodPlacementConfig")
			validateReconcile(framework.MainPlugin, framework.ENoExecPlugin)
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, crclient.ObjectKey{Name: utils.EnoexecVAPName},
					&admissionv1.ValidatingAdmissionPolicy{})).To(Succeed(), "the ValidatingAdmissionPolicy should exist")
			}).Should(Succeed())

			By("Disabling the ExecFormatErrorMonitor plugin")
			cppc := &v1beta1.ClusterPodPlacementConfig{}
			Expect(k8sClient.Get(ctx, crclient.ObjectKey{Name: common.SingletonResourceObjectName}, cppc)).To(Succeed())
			cppc.Spec.Plugins.ExecFormatErrorMonitor.Enabled = false
			Expect(k8sClient.Update(ctx, cppc)).To(Succeed(), "failed to update ClusterPodPlacementConfig")

			// The plugin cleanup can wait on the DaemonSet deletion and requeues every 5s.
			Eventually(func(g Gomega) {
				g.Expect(errors.IsNotFound(k8sClient.Get(ctx, crclient.ObjectKey{Name: utils.EnoexecVAPName},
					&admissionv1.ValidatingAdmissionPolicy{}))).To(BeTrue(), "the ValidatingAdmissionPolicy should be deleted")
				g.Expect(errors.IsNotFound(k8sClient.Get(ctx, crclient.ObjectKey{Name: utils.EnoexecVAPName},
					&admissionv1.ValidatingAdmissionPolicyBinding{}))).To(BeTrue(), "the ValidatingAdmissionPolicyBinding should be deleted")
			}).WithTimeout(15 * time.Second).Should(Succeed())
		})
	})
	Context("is handling the DaemonSet creation deferral when the ServiceAccount has no imagePullSecrets", func() {
		BeforeEach(func() {
			By("Creating the ClusterPodPlacementConfig with ExecFormatErrorMonitor enabled")
			err := k8sClient.Create(ctx, builder.NewClusterPodPlacementConfig().WithName(common.SingletonResourceObjectName).
				WithExecFormatErrorMonitor(true).Build())
			Expect(err).NotTo(HaveOccurred(), "failed to create ClusterPodPlacementConfig", err)

			By("Setting the pod placement deployments as ready")
			for _, name := range []string{utils.PodPlacementControllerName, utils.PodPlacementWebhookName} {
				Eventually(func(g Gomega) {
					setDeploymentReady(name, g)
				}).Should(Succeed(), "the deployment "+name+" should be ready")
			}
		})
		AfterEach(func() {
			By("Deleting the ClusterPodPlacementConfig")
			err := k8sClient.Delete(ctx, builder.NewClusterPodPlacementConfig().WithName(common.SingletonResourceObjectName).Build())
			Expect(crclient.IgnoreNotFound(err)).NotTo(HaveOccurred(), "failed to delete ClusterPodPlacementConfig", err)
			Eventually(framework.ValidateDeletion(k8sClient, ctx, framework.MainPlugin, framework.ENoExecPlugin)).Should(Succeed(), "the ClusterPodPlacementConfig should be deleted")
		})
		It("should defer DaemonSet creation until the ServiceAccount has imagePullSecrets", func() {
			By("Verifying the enoexec objects WITHOUT the DaemonSet are created (SA, RBAC, Deployment)")
			Eventually(framework.ValidateCreation(k8sClient, ctx, framework.MainPlugin,
				framework.EnoExecPluginDeployment, framework.EnoExecPluginDeploymentObjects)).
				Should(Succeed(), "the enoexec deployment objects should be created")

			By("Verifying the enoexec-event-daemon ServiceAccount exists but has no imagePullSecrets")
			Eventually(func(g Gomega) {
				sa := &corev1.ServiceAccount{}
				err := k8sClient.Get(ctx, crclient.ObjectKey{
					Name:      utils.EnoexecDaemonSet,
					Namespace: utils.Namespace(),
				}, sa)
				g.Expect(err).NotTo(HaveOccurred(), "the enoexec-event-daemon SA should be created")
				g.Expect(sa.ImagePullSecrets).To(BeEmpty(), "the SA should have no imagePullSecrets in envtest")
			}).Should(Succeed(), "the SA should exist without imagePullSecrets")

			By("Verifying the DaemonSet is NOT created yet (SA has no imagePullSecrets in envtest)")
			Consistently(func(g Gomega) {
				ds := &appsv1.DaemonSet{}
				err := k8sClient.Get(ctx, crclient.ObjectKey{
					Name:      utils.EnoexecDaemonSet,
					Namespace: utils.Namespace(),
				}, ds)
				g.Expect(errors.IsNotFound(err)).To(BeTrue(), "the DaemonSet should not exist yet because the SA has no imagePullSecrets")
			}, "1s", "100ms").Should(Succeed(), "the DaemonSet should remain absent while SA has no imagePullSecrets")

			By("Simulating the OpenShift SA controller provisioning imagePullSecrets")
			simulateSAImagePullSecretProvisioning(utils.EnoexecDaemonSet)

			By("Verifying the DaemonSet is created after the SA has imagePullSecrets")
			Eventually(func(g Gomega) {
				ds := &appsv1.DaemonSet{}
				err := k8sClient.Get(ctx, crclient.ObjectKey{
					Name:      utils.EnoexecDaemonSet,
					Namespace: utils.Namespace(),
				}, ds)
				g.Expect(err).NotTo(HaveOccurred(), "the DaemonSet should be created after SA has imagePullSecrets")
			}).Should(Succeed(), "the DaemonSet should be created")
		})
		It("should include an existing DaemonSet without checking SA imagePullSecrets", func() {
			By("Simulating the SA controller provisioning imagePullSecrets so the DaemonSet is created initially")
			simulateSAImagePullSecretProvisioning(utils.EnoexecDaemonSet)

			By("Waiting for the DaemonSet to be created")
			Eventually(func(g Gomega) {
				ds := &appsv1.DaemonSet{}
				err := k8sClient.Get(ctx, crclient.ObjectKey{
					Name:      utils.EnoexecDaemonSet,
					Namespace: utils.Namespace(),
				}, ds)
				g.Expect(err).NotTo(HaveOccurred(), "the DaemonSet should be created")
			}).Should(Succeed(), "the DaemonSet should be created after SA has imagePullSecrets")

			By("Removing imagePullSecrets from the SA to verify the DaemonSet is not removed")
			Eventually(func(g Gomega) {
				sa := &corev1.ServiceAccount{}
				err := k8sClient.Get(ctx, crclient.ObjectKey{
					Name:      utils.EnoexecDaemonSet,
					Namespace: utils.Namespace(),
				}, sa)
				g.Expect(err).NotTo(HaveOccurred())
				sa.ImagePullSecrets = nil
				err = k8sClient.Update(ctx, sa)
				g.Expect(err).NotTo(HaveOccurred(), "failed to remove imagePullSecrets from SA")
			}).Should(Succeed(), "imagePullSecrets should be removed from SA")

			By("Verifying the DaemonSet still exists (skip path: SA check not needed for existing DaemonSet)")
			Consistently(func(g Gomega) {
				ds := &appsv1.DaemonSet{}
				err := k8sClient.Get(ctx, crclient.ObjectKey{
					Name:      utils.EnoexecDaemonSet,
					Namespace: utils.Namespace(),
				}, ds)
				g.Expect(err).NotTo(HaveOccurred(), "the DaemonSet should continue to exist even without SA imagePullSecrets")
			}, "1s", "100ms").Should(Succeed(), "the DaemonSet should remain when it already exists, regardless of SA imagePullSecrets")
		})
	})
	Context("the webhook shoud deny PodPlacementConfig creation", func() {
		It("when the ClusterPodPlacementConfig doesn't exist", func() {
			By("Ensure the ClusterPodPlacementConfig doesn't exist")
			cppc := &v1beta1.ClusterPodPlacementConfig{}
			err := k8sClient.Get(ctx, crclient.ObjectKey{Name: common.SingletonResourceObjectName}, cppc)
			Expect(errors.IsNotFound(err)).To(BeTrue(), "the ClusterPodPlacementConfig should not exist", err)
			By("Create an ephemeral namespace")
			ns := framework.NewEphemeralNamespace()
			err = k8sClient.Create(ctx, ns)
			Expect(err).NotTo(HaveOccurred())
			//nolint:errcheck
			defer k8sClient.Delete(ctx, ns)
			By("Creating a local PodPlacementConfig")
			err = k8sClient.Create(ctx,
				builder.NewPodPlacementConfig().
					WithName("test-ppc").
					WithNamespace(ns.Name).
					WithPriority(50).
					WithPlugins().
					WithNodeAffinityScoring(true).
					WithNodeAffinityScoringTerm(utils.ArchitectureAmd64, 50).
					Build(),
			)
			//nolint:errcheck
			defer k8sClient.Delete(ctx, builder.NewPodPlacementConfig().WithName("test-ppc").WithNamespace(ns.Name).Build())
			Expect(err).To(HaveOccurred(), "the PodPlacementConfig should not be accepted", err)
		})
	})
	Context("when local PodPlacementConfigs exist", func() {
		AfterEach(func() {
			By("Ensure the ClusterPodPlacementConfig is deleted")
			err := k8sClient.Delete(ctx, builder.NewClusterPodPlacementConfig().WithName(common.SingletonResourceObjectName).Build())
			Expect(crclient.IgnoreNotFound(err)).NotTo(HaveOccurred(), "failed to delete ClusterPodPlacementConfig", err)
			Eventually(framework.ValidateDeletion(k8sClient, ctx)).Should(Succeed(), "the ClusterPodPlacementConfig should be deleted")
		})
		It("should deny deletion of ClusterPodPlacementConfig", func() {
			By("Creating ClusterPodPlacementConfig")
			err := k8sClient.Create(ctx, builder.NewClusterPodPlacementConfig().WithName(common.SingletonResourceObjectName).Build())
			Expect(err).NotTo(HaveOccurred(), "failed to create ClusterPodPlacementConfig", err)
			validateReconcile()
			By("Create an ephemeral namespace")
			ns := framework.NewEphemeralNamespace()
			err = k8sClient.Create(ctx, ns)
			Expect(err).NotTo(HaveOccurred())
			//nolint:errcheck
			defer k8sClient.Delete(ctx, ns)
			By("Creating a local PodPlacementConfig")
			err = k8sClient.Create(ctx,
				builder.NewPodPlacementConfig().
					WithName("test-ppc").
					WithNamespace(ns.Name).
					WithPriority(50).
					WithPlugins().
					WithNodeAffinityScoring(true).
					WithNodeAffinityScoringTerm(utils.ArchitectureAmd64, 50).
					Build(),
			)
			Expect(err).NotTo(HaveOccurred(), "failed to create local PodPlacementConfig", err)
			//nolint:errcheck
			defer k8sClient.Delete(ctx, builder.NewPodPlacementConfig().WithName("test-ppc").WithNamespace(ns.Name).Build())
			By("Attempting to delete ClusterPodPlacementConfig")
			err = k8sClient.Delete(ctx, builder.NewClusterPodPlacementConfig().WithName(common.SingletonResourceObjectName).Build())
			Expect(err).To(HaveOccurred(), "the ClusterPodPlacementConfig should not be able to deleted when local PodPlacementConfigs exist", err)
			By("Verifying webhook resources still exist after blocked deletion")
			Eventually(func(g Gomega) {
				mwc := &admissionv1.MutatingWebhookConfiguration{}
				err = k8sClient.Get(ctx, crclient.ObjectKey{Name: utils.PodMutatingWebhookConfigurationName}, mwc)
				g.Expect(err).NotTo(HaveOccurred(), "webhook configuration should still exist")

				svc := &corev1.Service{}
				err = k8sClient.Get(ctx, crclient.ObjectKey{Name: utils.PodPlacementWebhookName, Namespace: utils.Namespace()}, svc)
				g.Expect(err).NotTo(HaveOccurred(), "webhook service should still exist")

				deployment := &appsv1.Deployment{}
				err = k8sClient.Get(ctx, crclient.ObjectKey{Name: utils.PodPlacementWebhookName, Namespace: utils.Namespace()}, deployment)
				g.Expect(err).NotTo(HaveOccurred(), "webhook deployment should still exist")
			}).Should(Succeed(), "webhook resources should remain intact when deletion is blocked")
			By("Deleting the local PodPlacementConfig")
			err = k8sClient.Delete(ctx, builder.NewPodPlacementConfig().
				WithName("test-ppc").
				WithNamespace(ns.Name).Build())
			Expect(err).NotTo(HaveOccurred(), "failed to delete PodPlacementConfig")
			By("Verifying the cppc removing the no-pod-placement-config finalizer")
			Eventually(func(g Gomega) {
				cppc := &v1beta1.ClusterPodPlacementConfig{}
				err = k8sClient.Get(ctx, crclient.ObjectKey{
					Name: common.SingletonResourceObjectName,
				}, cppc)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(cppc.Finalizers).NotTo(ContainElement(utils.CPPCNoPPCObjectFinalizer))
			}).Should(Succeed(), "the ClusterPodPlacementConfig should remove the no-pod-placement-config finalizer")
			By("Verifying webhook resources still exist after finalizer removal (two-pass boundary)")
			Eventually(func(g Gomega) {
				mwc := &admissionv1.MutatingWebhookConfiguration{}
				err = k8sClient.Get(ctx, crclient.ObjectKey{Name: utils.PodMutatingWebhookConfigurationName}, mwc)
				g.Expect(err).NotTo(HaveOccurred(), "webhook configuration should still exist after finalizer removal")

				svc := &corev1.Service{}
				err = k8sClient.Get(ctx, crclient.ObjectKey{Name: utils.PodPlacementWebhookName, Namespace: utils.Namespace()}, svc)
				g.Expect(err).NotTo(HaveOccurred(), "webhook service should still exist after finalizer removal")

				deployment := &appsv1.Deployment{}
				err = k8sClient.Get(ctx, crclient.ObjectKey{Name: utils.PodPlacementWebhookName, Namespace: utils.Namespace()}, deployment)
				g.Expect(err).NotTo(HaveOccurred(), "webhook deployment should still exist after finalizer removal")
			}).Should(Succeed(), "operand resources should remain intact between reconciliation passes")
			By("Deleting ClusterPodPlacementConfig after local configs are removed")
			err = k8sClient.Delete(ctx, builder.NewClusterPodPlacementConfig().WithName(common.SingletonResourceObjectName).Build())
			Expect(err).NotTo(HaveOccurred(), "failed to delete ClusterPodPlacementConfig", err)
			Eventually(framework.ValidateDeletion(k8sClient, ctx)).Should(Succeed(), "the ClusterPodPlacementConfig should be deleted")
		})
	})
	Context("when managing the no-pod-placement-config finalizer", func() {
		BeforeEach(func() {
			By("Creating the ClusterPodPlacementConfig")
			err := k8sClient.Create(ctx, builder.NewClusterPodPlacementConfig().
				WithName(common.SingletonResourceObjectName).
				Build())
			Expect(err).NotTo(HaveOccurred(), "failed to create ClusterPodPlacementConfig", err)
			validateReconcile()
		})
		AfterEach(func() {
			By("Deleting the ClusterPodPlacementConfig")
			err := k8sClient.Delete(ctx, builder.NewClusterPodPlacementConfig().WithName(common.SingletonResourceObjectName).Build())
			Expect(crclient.IgnoreNotFound(err)).NotTo(HaveOccurred(), "failed to delete ClusterPodPlacementConfig", err)
			Eventually(framework.ValidateDeletion(k8sClient, ctx)).Should(Succeed(), "the ClusterPodPlacementConfig should be deleted")
		})
		It("should add the finalizer when a namespaced PodPlacementConfig exists and remove it when none exist", func() {
			By("Create an ephemeral namespace")
			ns := framework.NewEphemeralNamespace()
			err := k8sClient.Create(ctx, ns)
			Expect(err).NotTo(HaveOccurred())
			//nolint:errcheck
			defer k8sClient.Delete(ctx, ns)
			By("Creating a local PodPlacementConfig with a Priority setting")
			err = k8sClient.Create(ctx,
				builder.NewPodPlacementConfig().
					WithName("test-ppc").
					WithNamespace(ns.Name).
					WithPriority(50).
					WithPlugins().
					WithNodeAffinityScoring(true).
					WithNodeAffinityScoringTerm(utils.ArchitectureAmd64, 50).
					Build(),
			)
			Expect(err).NotTo(HaveOccurred(), "the PodPlacementConfig should be accepted", err)
			//nolint:errcheck
			defer k8sClient.Delete(ctx, builder.NewPodPlacementConfig().WithName("test-ppc").WithNamespace(ns.Name).Build())
			By("Verifying the cppc adding the no-pod-placement-config finalizer")
			Eventually(func(g Gomega) {
				cppc := &v1beta1.ClusterPodPlacementConfig{}
				err = k8sClient.Get(ctx, crclient.ObjectKey{
					Name: common.SingletonResourceObjectName,
				}, cppc)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(cppc.Finalizers).To(ContainElement(utils.CPPCNoPPCObjectFinalizer))
			}).Should(Succeed(), "the ClusterPodPlacementConfig should have the correct finalizer")
			By("Deleting above created PodPlacementConfig")
			err = k8sClient.Delete(ctx, builder.NewPodPlacementConfig().
				WithName("test-ppc").
				WithNamespace(ns.Name).Build())
			Expect(err).NotTo(HaveOccurred())
			By("Check the PodPlacementConfig is deleted")
			Eventually(func(g Gomega) {
				ppc := &v1beta1.PodPlacementConfig{}
				err := k8sClient.Get(ctx, crclient.ObjectKey{
					Name:      "test-ppc",
					Namespace: ns.Name,
				}, ppc)
				Expect(errors.IsNotFound(err)).To(BeTrue(), "failed to delete podplacementconfig", err)
			}).Should(Succeed(), "the PodPlacementConfig should be deleted")
			By("Verifying the cppc removing the no-pod-placement-config finalizer")
			Eventually(func(g Gomega) {
				cppc := &v1beta1.ClusterPodPlacementConfig{}
				err = k8sClient.Get(ctx, crclient.ObjectKey{
					Name: common.SingletonResourceObjectName,
				}, cppc)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(cppc.Finalizers).NotTo(ContainElement(utils.CPPCNoPPCObjectFinalizer))
			}).Should(Succeed(), "the ClusterPodPlacementConfig should remove the no-pod-placement-config finalizer")
		})
	})
	Context("Validating FallbackArchitecture field", func() {
		DescribeTable("should validate ClusterPodPlacementConfig correctly",
			func(arch string, expectValid bool) {
				By("Ensure no ClusterPodPlacementConfig exists")
				cppc := &v1beta1.ClusterPodPlacementConfig{}
				err := k8sClient.Get(ctx, crclient.ObjectKey{
					Name: common.SingletonResourceObjectName,
				}, cppc)
				Expect(errors.IsNotFound(err)).To(BeTrue(), "ClusterPodPlacementConfig should not exist")

				By("Create the ClusterPodPlacementConfig")
				object := builder.NewClusterPodPlacementConfig().
					WithName(common.SingletonResourceObjectName).
					WithFallbackArchitecture(arch).
					Build()
				err = k8sClient.Create(ctx, object)
				if expectValid {
					By("Verify it is created successfully")
					Expect(err).NotTo(HaveOccurred(), "Failed to create ClusterPodPlacementConfig with valid FallbackArchitecture")
				} else {
					By("Verify the creation fails")
					Expect(err).To(HaveOccurred(), "ClusterPodPlacementConfig creation should fail for invalid FallbackArchitecture")
					Expect(errors.IsInvalid(err)).To(BeTrue(), "Error should indicate invalid object")
				}
			},
			// Valid architectures
			Entry("amd64", "amd64", true),
			Entry("arm64", "arm64", true),
			Entry("ppc64le", "ppc64le", true),
			Entry("s390x", "s390x", true),
			Entry("empty string", "", true),
			// Invalid architectures
			Entry("wrong string", "wrong", false),
			Entry("space string", " ", false),
			Entry("uppercase architecture", "AMD64", false),
			Entry("unsupported architecture", "arm32", false),
			Entry("special characters", "@!$", false),
			Entry("too long string", strings.Repeat("a", 100), false),
		)
		AfterEach(func() {
			By("Clean up ClusterPodPlacementConfig")
			err := k8sClient.Delete(ctx, builder.NewClusterPodPlacementConfig().
				WithName(common.SingletonResourceObjectName).Build())
			Expect(crclient.IgnoreNotFound(err)).NotTo(HaveOccurred(), "failed to delete ClusterPodPlacementConfig")
			Eventually(framework.ValidateDeletion(k8sClient, ctx, framework.MainPlugin, framework.ENoExecPlugin)).Should(Succeed(), "the ClusterPodPlacementConfig should be deleted")
		})
	})
	Context("deleteErroredENoExecEvents helper function", func() {
		var reconciler *ClusterPodPlacementConfigReconciler

		BeforeEach(func() {
			reconciler = &ClusterPodPlacementConfigReconciler{
				Client: k8sClient,
			}
		})

		It("should delete only errored ENoExecEvents and return correct counts", func() {
			By("Creating errored ENoExecEvents")
			erroredENEE1 := builder.NewENoExecEvent().
				WithName(framework.GenerateName()).
				WithNamespace(utils.Namespace()).
				Build()
			erroredENEE1.Labels = map[string]string{
				handler.ENoExecEventErrorLabel: handler.ErrorReasonPodNotFound,
			}
			Expect(enoexecDaemonClient.Create(ctx, erroredENEE1)).To(Succeed())

			erroredENEE2 := builder.NewENoExecEvent().
				WithName(framework.GenerateName()).
				WithNamespace(utils.Namespace()).
				Build()
			erroredENEE2.Labels = map[string]string{
				handler.ENoExecEventErrorLabel: handler.ErrorReasonNodeNotFound,
			}
			Expect(enoexecDaemonClient.Create(ctx, erroredENEE2)).To(Succeed())

			By("Creating non-errored ENoExecEvents")
			nonErroredENEE1 := builder.NewENoExecEvent().
				WithName(framework.GenerateName()).
				WithNamespace(utils.Namespace()).
				Build()
			Expect(enoexecDaemonClient.Create(ctx, nonErroredENEE1)).To(Succeed())

			nonErroredENEE2 := builder.NewENoExecEvent().
				WithName(framework.GenerateName()).
				WithNamespace(utils.Namespace()).
				Build()
			Expect(enoexecDaemonClient.Create(ctx, nonErroredENEE2)).To(Succeed())

			By("Listing all ENoExecEvents")
			enoexecEventList := &v1beta1.ENoExecEventList{}
			Expect(k8sClient.List(ctx, enoexecEventList, crclient.InNamespace(utils.Namespace()))).To(Succeed())

			By("Calling deleteErroredENoExecEvents")
			nonErroredCount, erroredCount, err := reconciler.deleteErroredENoExecEvents(ctx, enoexecEventList)
			Expect(err).NotTo(HaveOccurred())

			By("Verifying the counts")
			Expect(nonErroredCount).To(Equal(2), "should have 2 non-errored events")
			Expect(erroredCount).To(Equal(2), "should have 2 errored events")

			By("Verifying errored events are deleted")
			Eventually(func(g Gomega) {
				err1 := k8sClient.Get(ctx, crclient.ObjectKey{
					Name:      erroredENEE1.Name,
					Namespace: utils.Namespace(),
				}, &v1beta1.ENoExecEvent{})
				g.Expect(errors.IsNotFound(err1)).To(BeTrue(), "errored event 1 should be deleted")

				err2 := k8sClient.Get(ctx, crclient.ObjectKey{
					Name:      erroredENEE2.Name,
					Namespace: utils.Namespace(),
				}, &v1beta1.ENoExecEvent{})
				g.Expect(errors.IsNotFound(err2)).To(BeTrue(), "errored event 2 should be deleted")
			}).Should(Succeed())

			By("Verifying non-errored events still exist")
			err = k8sClient.Get(ctx, crclient.ObjectKey{
				Name:      nonErroredENEE1.Name,
				Namespace: utils.Namespace(),
			}, &v1beta1.ENoExecEvent{})
			Expect(err).NotTo(HaveOccurred(), "non-errored event 1 should still exist")

			err = k8sClient.Get(ctx, crclient.ObjectKey{
				Name:      nonErroredENEE2.Name,
				Namespace: utils.Namespace(),
			}, &v1beta1.ENoExecEvent{})
			Expect(err).NotTo(HaveOccurred(), "non-errored event 2 should still exist")

			By("Cleaning up non-errored events")
			Expect(k8sClient.Delete(ctx, nonErroredENEE1)).To(Succeed())
			Expect(k8sClient.Delete(ctx, nonErroredENEE2)).To(Succeed())
		})

		It("should handle empty list gracefully", func() {
			emptyList := &v1beta1.ENoExecEventList{}
			nonErroredCount, erroredCount, err := reconciler.deleteErroredENoExecEvents(ctx, emptyList)
			Expect(err).NotTo(HaveOccurred())
			Expect(nonErroredCount).To(Equal(0))
			Expect(erroredCount).To(Equal(0))
		})

		It("should handle ENoExecEvents with no labels", func() {
			By("Creating ENoExecEvent with no labels")
			enee := builder.NewENoExecEvent().
				WithName(framework.GenerateName()).
				WithNamespace(utils.Namespace()).
				Build()
			Expect(enoexecDaemonClient.Create(ctx, enee)).To(Succeed())

			enoexecEventList := &v1beta1.ENoExecEventList{}
			Expect(k8sClient.List(ctx, enoexecEventList, crclient.InNamespace(utils.Namespace()))).To(Succeed())

			nonErroredCount, erroredCount, err := reconciler.deleteErroredENoExecEvents(ctx, enoexecEventList)
			Expect(err).NotTo(HaveOccurred())
			Expect(nonErroredCount).To(BeNumerically(">", 0), "should count events with no labels as non-errored")
			Expect(erroredCount).To(Equal(0))

			By("Cleaning up")
			Expect(k8sClient.Delete(ctx, enee)).To(Succeed())
		})
	})
})

func patchDeploymentStatus(name string, g Gomega, patch func(*appsv1.Deployment)) {
	d := appsv1.Deployment{}
	err := k8sClient.Get(ctx, crclient.ObjectKey{
		Name:      name,
		Namespace: utils.Namespace(),
	}, &d)
	g.Expect(err).NotTo(HaveOccurred(), "failed to get deployment "+name, err)
	patch(&d)
	err = k8sClient.Status().Update(ctx, &d)
	g.Expect(err).NotTo(HaveOccurred(), "failed to update deployment "+name, err)
}

func setDeploymentReady(name string, g Gomega) {
	patchDeploymentStatus(name, g, func(deployment *appsv1.Deployment) {
		// This will simulate the deployment being available for the integration tests, letting the
		// deployment controller to reconcile the deployment
		deployment.Status.AvailableReplicas = *deployment.Spec.Replicas
		deployment.Status.UpdatedReplicas = *deployment.Spec.Replicas
		deployment.Status.ReadyReplicas = *deployment.Spec.Replicas
		deployment.Status.Replicas = *deployment.Spec.Replicas
		deployment.Status.ObservedGeneration = deployment.Generation
	})
}

// simulateSAImagePullSecretProvisioning simulates the OpenShift SA controller behavior
// by adding a fake imagePullSecret to the specified ServiceAccount.
// In real OpenShift clusters, the SA controller auto-generates a dockercfg secret
// and populates the SA's ImagePullSecrets field. In envtest, this doesn't happen,
// so we need to simulate it for the DaemonSet creation to proceed.
func simulateSAImagePullSecretProvisioning(saName string) {
	Eventually(func(g Gomega) {
		sa := &corev1.ServiceAccount{}
		err := k8sClient.Get(ctx, crclient.ObjectKey{
			Name:      saName,
			Namespace: utils.Namespace(),
		}, sa)
		g.Expect(err).NotTo(HaveOccurred(), "failed to get ServiceAccount "+saName)
		if len(sa.ImagePullSecrets) == 0 {
			sa.ImagePullSecrets = []corev1.LocalObjectReference{
				{Name: saName + "-dockercfg-fake"},
			}
			err = k8sClient.Update(ctx, sa)
			g.Expect(err).NotTo(HaveOccurred(), "failed to update ServiceAccount "+saName+" with imagePullSecrets")
		}
	}).Should(Succeed(), "the ServiceAccount "+saName+" should have imagePullSecrets")
}

// validateReconcile
// NOTE: this can be used only in integratoin tests as it changes the status of deployments
func validateReconcile(pluginObjectsSet ...framework.PluginObjectsSet) {
	for _, name := range []string{utils.PodPlacementControllerName, utils.PodPlacementWebhookName} {
		Eventually(func(g Gomega) {
			setDeploymentReady(name, g)
		}).Should(Succeed(), "the deployment "+name+" should be ready")
	}
	// Simulate OpenShift SA controller by adding imagePullSecrets to the enoexec-event-daemon SA.
	// Without this, the DaemonSet creation is deferred because envtest has no SA controller.
	for _, pluginSet := range pluginObjectsSet {
		if pluginSet == framework.ENoExecPlugin || pluginSet == framework.EnoExecPluginDaemonSet {
			simulateSAImagePullSecretProvisioning(utils.EnoexecDaemonSet)
			break
		}
	}
	Eventually(framework.ValidateCreation(k8sClient, ctx, pluginObjectsSet...)).Should(Succeed(), "the ClusterPodPlacementConfig should be created")
	By("The ClusterPodPlacementConfig is ready")
}

// expectWarningEvent waits for the operator's KubeRecorder to record a Warning event with the given reason.
// The suite's recorder targets the operator namespace, so its events are listed there.
func expectWarningEvent(reason string) {
	Eventually(func(g Gomega) {
		eventList := &corev1.EventList{}
		g.Expect(k8sClient.List(ctx, eventList, crclient.InNamespace(utils.Namespace()))).To(Succeed(),
			"failed to list the events in namespace "+utils.Namespace())
		g.Expect(eventList.Items).To(ContainElement(SatisfyAll(
			HaveField("Type", corev1.EventTypeWarning),
			HaveField("Reason", reason),
		)), "a Warning event with reason %q should be recorded", reason)
	}).Should(Succeed())
}
