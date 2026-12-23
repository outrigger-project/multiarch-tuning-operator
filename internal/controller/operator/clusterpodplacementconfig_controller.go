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
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"sync"
	"time"

	admissionv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	errorutils "k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	"github.com/openshift/library-go/pkg/operator/events"

	monitoringv1 "github.com/prometheus-operator/prometheus-operator/pkg/apis/monitoring/v1"
	"go.uber.org/zap/zapcore"

	"github.com/openshift/multiarch-tuning-operator/api/common"
	"github.com/openshift/multiarch-tuning-operator/api/common/plugins"
	multiarchv1beta1 "github.com/openshift/multiarch-tuning-operator/api/v1beta1"
	enoexechandler "github.com/openshift/multiarch-tuning-operator/internal/controller/enoexecevent/handler"
	"github.com/openshift/multiarch-tuning-operator/pkg/testing/framework"
	"github.com/openshift/multiarch-tuning-operator/pkg/utils"
)

// ClusterPodPlacementConfigReconciler reconciles a ClusterPodPlacementConfig object
type ClusterPodPlacementConfigReconciler struct {
	client.Client
	APIReader     client.Reader
	DynamicClient *dynamic.DynamicClient
	Scheme        *runtime.Scheme
	ClientSet     *kubernetes.Clientset
	Recorder      events.Recorder

	// controller and cache are set by SetupWithManager.
	// They are used by the monitoring reconcile loop logic.
	controller controller.Controller
	cache      cache.Cache

	// watchesMu serializes the registration of the optional ownership watches (ServiceMonitor,
	// PrometheusRule, ValidatingAdmissionPolicy and its binding).
	watchesMu              sync.Mutex
	serviceMonitorsWatched bool
	prometheusRulesWatched bool
	vapWatched             bool
	vapBindingWatched      bool
}

const (
	operandName       = "pod-placement-controller"
	priorityClassName = "system-cluster-critical"
)

type requeueAfterError struct {
	duration time.Duration
	msg      string
}

func (e *requeueAfterError) Error() string { return e.msg }

func newRequeueAfterError(d time.Duration, msg string) error {
	return &requeueAfterError{duration: d, msg: msg}
}

// mergeWithStatusErr combines primary reconcile errors with the result of
// updateStatus. If statusErr is a *requeueAfterError it takes priority so that
// errors.As in Reconcile() can unwrap it for a clean requeue instead of falling
// through to exponential backoff. Otherwise, the first *requeueAfterError among
// the primary errors, if any, takes priority for the same reason: the aggregate
// returned below does not support errors.As. Primary errors are already logged
// at their call sites.
func mergeWithStatusErr(statusErr error, primaryErrs ...error) error {
	var requeueErr *requeueAfterError
	if errors.As(statusErr, &requeueErr) {
		return statusErr
	}
	for _, err := range primaryErrs {
		if errors.As(err, &requeueErr) {
			return err
		}
	}
	return errorutils.NewAggregate(append(primaryErrs, statusErr))
}

const (
	waitingForUngatingPodsError         = "waiting for pods with the scheduling gate to be ungated"
	waitingForWebhookSInterruptionError = "re-queueing to ensure the webhook objects deletion interrupt pods gating before checking the pods gating status"
	clusterPodPlacementConfigNotReady   = "cluster pod placement config is not ready yet. re-queueing"
	RemainingPodPlacementConfig         = "cannot delete: namespaced PodPlacementConfig resources still exist"
)

//+kubebuilder:rbac:groups=multiarch.openshift.io,resources=clusterpodplacementconfigs,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=multiarch.openshift.io,resources=clusterpodplacementconfigs/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=multiarch.openshift.io,resources=clusterpodplacementconfigs/finalizers,verbs=update

// The operator creates ClusterRoles for operand components (buildClusterRoleController, etc.)
// that grant these permissions. Kubernetes RBAC escalation prevention requires the creating
// SA to hold every permission it grants, so these must also appear in the manager-role.
//+kubebuilder:rbac:groups=core,resources=configmaps,verbs=get;list;watch
//+kubebuilder:rbac:groups=core,resources=secrets,verbs=get;list;watch
//+kubebuilder:rbac:groups=security.openshift.io,resources=securitycontextconstraints,verbs=use

// FIND-002: Scope MWC write to the single webhook the operator manages.
// create cannot be name-scoped in K8s, so it stays in the unscoped rule.
//+kubebuilder:rbac:groups=admissionregistration.k8s.io,resources=mutatingwebhookconfigurations,verbs=create;list;watch
//+kubebuilder:rbac:groups=admissionregistration.k8s.io,resources=mutatingwebhookconfigurations,resourceNames=pod-placement-mutating-webhook-configuration,verbs=get;update;patch;delete
//+kubebuilder:rbac:groups=admissionregistration.k8s.io,resources=mutatingwebhookconfigurations/status,verbs=get

// Same scoping for the ENoExecEvent ValidatingAdmissionPolicy and its binding.
//+kubebuilder:rbac:groups=admissionregistration.k8s.io,resources=validatingadmissionpolicies;validatingadmissionpolicybindings,verbs=create;list;watch
//+kubebuilder:rbac:groups=admissionregistration.k8s.io,resources=validatingadmissionpolicies;validatingadmissionpolicybindings,resourceNames=multiarch-enoexecevent-restricted,verbs=get;update;patch;delete

//+kubebuilder:rbac:groups=core,resources=namespaces,verbs=get;update
//+kubebuilder:rbac:groups=core,resources=pods,verbs=get;list;watch;update;patch
//+kubebuilder:rbac:groups=core,resources=pods/status,verbs=get;update
//+kubebuilder:rbac:groups=apps,resources=deployments,verbs=get;list;watch;update;patch;create;delete
//+kubebuilder:rbac:groups=apps,resources=deployments/status,verbs=get
//+kubebuilder:rbac:groups=apps,resources=deployments/finalizers,verbs=update
//+kubebuilder:rbac:groups=core,resources=services,verbs=get;list;watch;update;patch;create;delete
//+kubebuilder:rbac:groups=core,resources=services/status,verbs=get
//+kubebuilder:rbac:groups=core,resources=events,verbs=create;patch
//+kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch;update
//+kubebuilder:rbac:groups=apps,resources=daemonsets,verbs=get;list;watch;create;update;patch;delete

//+kubebuilder:rbac:groups=core,resources=serviceaccounts,verbs=get;list;watch;update;patch;create;delete
//+kubebuilder:rbac:groups=core,resources=serviceaccounts/status,verbs=get
//+kubebuilder:rbac:groups=core,resources=serviceaccounts/finalizers,verbs=update

// FIND-003: Scope RBAC write to the named operand resources.
//+kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=clusterroles,verbs=create;list;watch
//+kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=clusterroles,resourceNames=pod-placement-controller;pod-placement-web-hook;enoexec-event-handler-controller;enoexec-event-daemon,verbs=get;update;patch;delete
//+kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=clusterroles/status,verbs=get
//+kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=clusterroles/finalizers,verbs=update
//+kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=clusterrolebindings,verbs=create;list;watch
//+kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=clusterrolebindings,resourceNames=pod-placement-controller;pod-placement-web-hook;enoexec-event-handler-controller;enoexec-event-daemon,verbs=get;update;patch;delete
//+kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=clusterrolebindings/status,verbs=get
//+kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=clusterrolebindings/finalizers,verbs=update
//+kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=roles,verbs=create;list;watch
//+kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=roles,resourceNames=pod-placement-controller;enoexec-event-handler-controller;enoexec-event-daemon,verbs=get;update;patch;delete
//+kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=roles/status,verbs=get
//+kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=roles/finalizers,verbs=update
//+kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=rolebindings,verbs=create;list;watch
//+kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=rolebindings,resourceNames=pod-placement-controller;enoexec-event-handler-controller;enoexec-event-daemon,verbs=get;update;patch;delete
//+kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=rolebindings/status,verbs=get
//+kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=rolebindings/finalizers,verbs=update

//+kubebuilder:rbac:groups=monitoring.coreos.com,resources=servicemonitors,verbs=get;list;watch;update;patch;create;delete
//+kubebuilder:rbac:groups=monitoring.coreos.com,resources=prometheusrules,verbs=get;list;watch;update;patch;create;delete

// Reconcile reconciles the ClusterPodPlacementConfig object against the actual cluster state, and then
// perform operations to make the cluster state reflect the state specified by
// the user.
func (r *ClusterPodPlacementConfigReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := ctrllog.FromContext(ctx)
	log.V(1).Info("+++++++++++++++++++ Reconciling ClusterPodPlacementConfig +++++++++++++++++++")
	// Lookup the ClusterPodPlacementConfig instance for this reconcile request
	clusterPodPlacementConfig := &multiarchv1beta1.ClusterPodPlacementConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name: common.SingletonResourceObjectName,
		},
	}
	var err error

	if err = r.getCacheWithAPIFallback(ctx, clusterPodPlacementConfig); err != nil {
		log.Error(err, "Unable to fetch ClusterPodPlacementConfig")
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	log.V(1).Info("ClusterPodPlacementConfig fetched...", "name", clusterPodPlacementConfig.Name)
	switch {
	case !clusterPodPlacementConfig.DeletionTimestamp.IsZero() && !controllerutil.ContainsFinalizer(clusterPodPlacementConfig, utils.PodPlacementFinalizerName):
		log.V(2).Info("the ClusterPodPlacementConfig object is being deleted, and the finalizer has already been removed successfully.")
		return ctrl.Result{}, nil
	case !clusterPodPlacementConfig.DeletionTimestamp.IsZero():
		// Only execute deletion if the object is being deleted and the finalizer is present
		if err := r.handleDelete(ctx, clusterPodPlacementConfig); err != nil {
			if requeueErr, ok := errors.AsType[*requeueAfterError](err); ok {
				log.V(1).Info("Requeuing after delay", "reason", requeueErr.msg, "after", requeueErr.duration)
				return ctrl.Result{RequeueAfter: requeueErr.duration}, nil
			}
			return ctrl.Result{}, err
		}
		return ctrl.Result{}, nil
	}
	// Move the finalizer block before applying the corresponding resources
	// to ensure that finalizers are properly added and can be cleaned up
	// even if the clusterPodPlacementConfig CR is deleted shortly after creation.
	if !controllerutil.ContainsFinalizer(clusterPodPlacementConfig, utils.PodPlacementFinalizerName) {
		// Add the finalizer to the object
		log.V(1).Info("Adding finalizer to the ClusterPodPlacementConfig")
		controllerutil.AddFinalizer(clusterPodPlacementConfig, utils.PodPlacementFinalizerName)
		if err := r.Update(ctx, clusterPodPlacementConfig); err != nil {
			log.Error(err, "Unable to update finalizers in the ClusterPodPlacementConfig")
			return ctrl.Result{}, err
		}
		return ctrl.Result{RequeueAfter: 0}, nil
	}

	// Handle the no-pod-placement-config finalizer
	ppcList := &multiarchv1beta1.PodPlacementConfigList{}
	if err := r.List(ctx, ppcList); err != nil {
		log.Error(err, "Unable to list PodPlacementConfigs")
		return ctrl.Result{}, err
	}
	shouldHavePPCFinalizer := len(ppcList.Items) > 0
	hasPPCFinalizer := controllerutil.ContainsFinalizer(clusterPodPlacementConfig, utils.CPPCNoPPCObjectFinalizer)
	if shouldHavePPCFinalizer != hasPPCFinalizer {
		if shouldHavePPCFinalizer {
			log.V(1).Info("Adding no-pod-placement-config finalizer to the ClusterPodPlacementConfig")
			controllerutil.AddFinalizer(clusterPodPlacementConfig, utils.CPPCNoPPCObjectFinalizer)
		} else {
			log.V(1).Info("Removing no-pod-placement-config finalizer from the ClusterPodPlacementConfig")
			controllerutil.RemoveFinalizer(clusterPodPlacementConfig, utils.CPPCNoPPCObjectFinalizer)
		}
		if err := r.Update(ctx, clusterPodPlacementConfig); err != nil {
			log.Error(err, "Unable to update finalizers on the ClusterPodPlacementConfig")
			return ctrl.Result{}, err
		}
		return ctrl.Result{RequeueAfter: 0}, nil
	}

	if clusterPodPlacementConfig.PluginsEnabled(common.ExecFormatErrorMonitorPluginName) {
		if !controllerutil.ContainsFinalizer(clusterPodPlacementConfig, utils.ExecFormatErrorFinalizerName) {
			// Add the finalizer to the object
			log.V(1).Info("Adding ENoExecEvent finalizer to the ClusterPodPlacementConfig")
			controllerutil.AddFinalizer(clusterPodPlacementConfig, utils.ExecFormatErrorFinalizerName)
			if err := r.Update(ctx, clusterPodPlacementConfig); err != nil {
				log.Error(err, "Unable to update finalizers in the ClusterPodPlacementConfig")
				return ctrl.Result{}, err
			}
			return ctrl.Result{RequeueAfter: 0}, nil
		}

		// Attempt to fetch the ENoExecEvent Deployment.
		eNoExecEventDeployment := &appsv1.Deployment{}
		err := r.Get(ctx, client.ObjectKey{
			Name:      utils.EnoexecControllerName,
			Namespace: utils.Namespace(),
		}, eNoExecEventDeployment)
		if err != nil {
			// If the deployment is not found, it may be created later.
			// If any other error occurs, log it and requeue.
			log.Error(err, "Unable to fetch EnoexecController Deployment")
			if client.IgnoreNotFound(err) != nil {
				return ctrl.Result{}, err
			}
		} else {
			if !controllerutil.ContainsFinalizer(eNoExecEventDeployment, utils.ExecFormatErrorFinalizerName) {
				log.V(1).Info("Adding finalizers to the ENoExecEvent Deployment for the ENoExecEvents")
				controllerutil.AddFinalizer(eNoExecEventDeployment, utils.ExecFormatErrorFinalizerName)
				if err := r.Update(ctx, eNoExecEventDeployment); err != nil {
					log.Error(err, "Unable to update finalizers on the EnoexecController Deployment")
					// Requeue on conflict, as another process might have updated the object.
					return ctrl.Result{}, err
				}
				// After a successful update, requeue to ensure the next state is processed.
				return ctrl.Result{RequeueAfter: 0}, nil
			}
		}
	}

	err = r.dependentsStatusToClusterPodPlacementConfig(ctx, clusterPodPlacementConfig)
	if err != nil {
		log.Error(err, "Unable to retrieve the status of the PodPlacementConfig dependencies")
		return ctrl.Result{}, err
	}

	if err := r.reconcile(ctx, clusterPodPlacementConfig); err != nil {
		if requeueErr, ok := errors.AsType[*requeueAfterError](err); ok {
			log.V(1).Info("Requeuing after delay", "reason", requeueErr.msg, "after", requeueErr.duration)
			return ctrl.Result{RequeueAfter: requeueErr.duration}, nil
		}
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, nil
}

func (r *ClusterPodPlacementConfigReconciler) ensureNamespaceLabels(ctx context.Context) error {
	// https://kubernetes.io/docs/concepts/security/pod-security-standards/
	// https://kubernetes.io/docs/concepts/security/pod-security-admission/
	// https://kubernetes.io/docs/tasks/configure-pod-container/enforce-standards-namespace-labels/
	log := ctrllog.FromContext(ctx)
	log.V(1).Info("Ensuring namespace labels", "namespace", utils.Namespace())

	ns, err := r.ClientSet.CoreV1().Namespaces().Get(ctx, utils.Namespace(), metav1.GetOptions{})
	if err != nil {
		log.Error(err, "Unable to get the namespace")
		return err
	}
	if ns.Labels == nil {
		ns.Labels = make(map[string]string)
	}
	ns.Labels["pod-security.kubernetes.io/audit"] = "privileged"
	ns.Labels["pod-security.kubernetes.io/audit-version"] = "v1.29"
	ns.Labels["pod-security.kubernetes.io/enforce"] = "privileged"
	ns.Labels["pod-security.kubernetes.io/enforce-version"] = "v1.29"
	ns.Labels["pod-security.kubernetes.io/warn"] = "privileged"
	ns.Labels["pod-security.kubernetes.io/warn-version"] = "v1.29"
	// See https://github.com/openshift/enhancements/blob/c5b9aea25e/enhancements/workload-partitioning/management-workload-partitioning.md
	ns.Labels["workload.openshift.io/allowed"] = "management"
	log.V(2).Info("Updating the namespace labels", "labels", ns.Labels)
	_, err = r.ClientSet.CoreV1().Namespaces().Update(ctx, ns, metav1.UpdateOptions{})
	return err
}

// getCorrectHostmountAnyUIDSCC computes the SCC to use for the operator's wokrloads requiring hostPath mounts.
// OpenShift 4.19 introduced a new SCC `hostmount-anyuid-v2` with elevated privileges
// compared to `hostmount-anyuid`, allowing pods to mount specific hostPath volumes
// that may otherwise be restricted. For more details, see following bugs:
// https://issues.redhat.com/browse/OCPBUGS-55013
// https://issues.redhat.com/browse/MULTIARCH-5405
func (r *ClusterPodPlacementConfigReconciler) getCorrectHostmountAnyUIDSCC(ctx context.Context) (string, *corev1.SELinuxOptions, error) {
	log := ctrllog.FromContext(ctx)
	log.V(1).Info("Ensuring using the correct hostmount scc for podplacementconfig")

	minor, err := framework.GetClusterMinorVersion(r.ClientSet)
	if err != nil {
		return "", nil, err
	}
	// OpenShift version to Kubernetes version mapping assumption:
	// - OpenShift 4.18 maps to Kubernetes 1.31.x
	// - OpenShift 4.19 maps to Kubernetes 1.32.x and so on
	// - Assume this mapping will remain stable after GA (Generally Available) release
	// We use this check to decide which SCC (SecurityContextConstraint) to use
	if minor < 30 {
		// logic for Kubernetes < 1.30 (OpenShift < 4.17)
		return "hostmount-anyuid", nil, nil
	}

	// Because this MCO PR https://github.com/openshift/machine-config-operator/pull/4933
	// was backported to OCP 4.17 and 4.18, it is causing a regression for MTO in those versions.
	// Adding a temporary workaround here to give the pod temporary privileged SCC access.
	if minor == 30 || minor == 31 {
		return "privileged", &corev1.SELinuxOptions{
			Type: "spc_t",
		}, nil
	}

	// logic for default set for Kubernetes >= 1.32 (OpenShift >= 4.19)
	return "hostmount-anyuid-v2", &corev1.SELinuxOptions{
		Type: "spc_t",
	}, nil
}

// dependentsStatusToClusterPodPlacementConfig gathers the status of the dependents of the ClusterPodPlacementConfig object.
// The status is propagated to the ClusterPodPlacementConfig object.
func (r *ClusterPodPlacementConfigReconciler) dependentsStatusToClusterPodPlacementConfig(ctx context.Context, config *multiarchv1beta1.ClusterPodPlacementConfig) error {
	log := ctrllog.FromContext(ctx).WithValues("ClusterPodPlacementConfig", config.Name,
		"function", "updateStatus")
	podPlacementController, err := r.ClientSet.AppsV1().Deployments(utils.Namespace()).Get(ctx, utils.PodPlacementControllerName, metav1.GetOptions{})
	if client.IgnoreNotFound(err) != nil {
		log.Error(err, "Unable to get the PodPlacement controller deployment")
		return err
	}

	if config.DeletionTimestamp.IsZero() && !podPlacementController.DeletionTimestamp.IsZero() {
		// remove the finalizer in case the pod placement controller is deleted and we should reconcile it
		log.Info("Removing the finalizer from the pod-placement-controller to allow reconciliation")
		if controllerutil.RemoveFinalizer(podPlacementController, utils.PodPlacementFinalizerName) {
			if err = r.Update(ctx, podPlacementController); err != nil {
				log.Error(err, "Unable to remove the finalizer from the pod-placement-controller")
				return err
			}
		}
	}

	podPlacementWebhook, err := r.ClientSet.AppsV1().Deployments(utils.Namespace()).Get(ctx, utils.PodPlacementWebhookName, metav1.GetOptions{})
	if client.IgnoreNotFound(err) != nil {
		log.Error(err, "Unable to get the PodPlacement webhook deployment")
		return err
	}
	_, err = r.ClientSet.AdmissionregistrationV1().MutatingWebhookConfigurations().Get(ctx, utils.PodMutatingWebhookConfigurationName, metav1.GetOptions{})
	if client.IgnoreNotFound(err) != nil {
		log.Error(err, "Unable to get the mutating webhook configuration")
		return err
	}
	config.Status.Build(
		isDeploymentAvailable(podPlacementController), isDeploymentAvailable(podPlacementWebhook),
		isDeploymentUpToDate(podPlacementController), isDeploymentUpToDate(podPlacementWebhook),
		// err == nil means the MutatingWebhookConfiguration is available
		err == nil, !config.DeletionTimestamp.IsZero())
	return nil
}

// handleDelete handles the deletion of the PodPlacement operand's resources.
func (r *ClusterPodPlacementConfigReconciler) handleDelete(ctx context.Context,
	clusterPodPlacementConfig *multiarchv1beta1.ClusterPodPlacementConfig) error {
	// The ClusterPodPlacementConfig is being deleted, cleanup the resources
	log := ctrllog.FromContext(ctx).WithValues("operation", "handleDelete")

	err := r.handleEnoexecDelete(ctx, clusterPodPlacementConfig)
	if err != nil {
		return err
	}

	// The error by the updateStatus function, if any, is ignored, as the deletion should always proceed.
	// We execute the update here because this function returns multiple times before the whole deletion process is completed.
	// Executing it here ensures that the conditions are updated throughout the deletion process.
	_ = r.updateStatus(ctx, clusterPodPlacementConfig)

	// Prevent deletion while PodPlacementConfig resources still exist
	// Check this BEFORE tearing down webhook/operand resources to prevent orphaning PPCs
	if controllerutil.ContainsFinalizer(clusterPodPlacementConfig, utils.CPPCNoPPCObjectFinalizer) {
		log.V(1).Info("Checking for existing PodPlacementConfig resources before deletion")
		ppcList := &multiarchv1beta1.PodPlacementConfigList{}
		if err := r.List(ctx, ppcList); err != nil {
			log.Error(err, "Unable to list PodPlacementConfigs during deletion")
			return err
		}
		if len(ppcList.Items) > 0 {
			// Block deletion - PPCs still exist
			err := errors.New(RemainingPodPlacementConfig)
			log.Error(err, "Deletion blocked due to existing PodPlacementConfig resources")
			return err
		}
		// All PPCs are gone, remove the finalizer
		log.V(1).Info("No PodPlacementConfig resources found, removing no-pod-placement-config finalizer")
		controllerutil.RemoveFinalizer(clusterPodPlacementConfig, utils.CPPCNoPPCObjectFinalizer)
		if err := r.Update(ctx, clusterPodPlacementConfig); err != nil {
			log.Error(err, "Unable to remove no-pod-placement-config finalizer from ClusterPodPlacementConfig")
			return err
		}
		return nil
	}

	objsToDelete := []utils.ToDeleteRef{
		{
			NamespacedTypedClient: r.ClientSet.AdmissionregistrationV1().MutatingWebhookConfigurations(),
			ObjName:               utils.PodMutatingWebhookConfigurationName,
		},
		{
			NamespacedTypedClient: r.ClientSet.CoreV1().Services(utils.Namespace()),
			ObjName:               utils.PodPlacementWebhookName,
		},
		{
			NamespacedTypedClient: r.ClientSet.AppsV1().Deployments(utils.Namespace()),
			ObjName:               utils.PodPlacementWebhookName,
		},
		{
			NamespacedTypedClient: r.ClientSet.RbacV1().ClusterRoles(),
			ObjName:               utils.PodPlacementWebhookName,
		},
		{
			NamespacedTypedClient: r.ClientSet.RbacV1().ClusterRoleBindings(),
			ObjName:               utils.PodPlacementWebhookName,
		},
		{
			NamespacedTypedClient: r.ClientSet.CoreV1().ServiceAccounts(utils.Namespace()),
			ObjName:               utils.PodPlacementWebhookName,
		},
	}
	log.Info("Deleting the pod placement operand's resources")
	// NOTE: err aggregates non-nil errors, excluding NotFound errors
	if err := utils.DeleteResources(ctx, objsToDelete); err != nil {
		log.Error(err, "Unable to delete resources")
		return err
	}
	_, err = r.ClientSet.CoreV1().Services(utils.Namespace()).Get(ctx, utils.PodPlacementWebhookName, metav1.GetOptions{})
	// We look for the webhook service to ensure that the webhook has stopped communicating with the API server.
	// If the error is nil, the service was found. If the error is not nil and the error is not NotFound, some other error occurred.
	// In both the cases we return an error, to requeue the request and ensure no race conditions between the verification of the
	// pods gating status and the webhook stopping to communicate with the API server.
	if err == nil || client.IgnoreNotFound(err) != nil {
		return errors.New(waitingForWebhookSInterruptionError)
	}

	log.Info("Looking for pods with the scheduling gate")
	// get pending pods as we cannot query for the scheduling gate
	pods, err := r.ClientSet.CoreV1().Pods("").List(ctx, metav1.ListOptions{
		FieldSelector: "status.phase=Pending",
	})
	if err != nil {
		log.Error(err, "Unable to list pods")
		return err
	}
	if len(pods.Items) != 0 {
		// Check if any pods really have our scheduling gate
		found := false
		for _, pod := range pods.Items {
			for _, sg := range pod.Spec.SchedulingGates {
				log.V(2).Info("Pod has scheduling gate", "pod", pod.Name, "gate", sg.Name)
				if sg.Name == utils.SchedulingGateName {
					log.Info("Found pod with the pod placement scheduling gate", "pod", pod.Name)
					found = true
				}
			}
		}
		if found {
			return errors.New(waitingForUngatingPodsError)
		}
	}

	// The pods have been ungated and no other errors occurred, so we can remove the finalizer
	log.Info("Pods have been ungated")
	log = log.WithValues("finalizer", utils.PodPlacementFinalizerName)
	ppcDeployment := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      utils.PodPlacementControllerName,
			Namespace: utils.Namespace(),
		},
	}
	err = r.getCacheWithAPIFallback(ctx, ppcDeployment)
	if client.IgnoreNotFound(err) != nil {
		log.Error(err, "Unable to fetch the deployment")
		return err
	}
	if err == nil && controllerutil.RemoveFinalizer(ppcDeployment, utils.PodPlacementFinalizerName) {
		log.V(2).Info("Updating the deployment")
		if err = r.Update(ctx, ppcDeployment); err != nil {
			log.Error(err, "Unable to remove the finalizer")
			return err
		}
	}
	// we can remove the finalizer in the ClusterPodPlacementConfig object now
	log.Info("Removing the finalizer from the ClusterPodPlacementConfig")
	if controllerutil.RemoveFinalizer(clusterPodPlacementConfig, utils.PodPlacementFinalizerName) {
		if err = r.Update(ctx, clusterPodPlacementConfig); err != nil {
			log.Error(err, "Unable to remove finalizers.",
				clusterPodPlacementConfig.Kind, clusterPodPlacementConfig.Name)
			return err
		}
	}
	objsToDelete = []utils.ToDeleteRef{
		{
			NamespacedTypedClient: r.ClientSet.CoreV1().Services(utils.Namespace()),
			ObjName:               utils.PodPlacementControllerName,
		},
		{
			NamespacedTypedClient: r.ClientSet.AppsV1().Deployments(utils.Namespace()),
			ObjName:               utils.PodPlacementControllerName,
		},
		{
			NamespacedTypedClient: r.ClientSet.RbacV1().ClusterRoles(),
			ObjName:               utils.PodPlacementControllerName,
		},
		{
			NamespacedTypedClient: r.ClientSet.RbacV1().ClusterRoleBindings(),
			ObjName:               utils.PodPlacementControllerName,
		},
		{
			NamespacedTypedClient: r.ClientSet.RbacV1().Roles(utils.Namespace()),
			ObjName:               utils.PodPlacementControllerName,
		},
		{
			NamespacedTypedClient: r.ClientSet.RbacV1().RoleBindings(utils.Namespace()),
			ObjName:               utils.PodPlacementControllerName,
		},
		{
			NamespacedTypedClient: r.ClientSet.CoreV1().ServiceAccounts(utils.Namespace()),
			ObjName:               utils.PodPlacementControllerName,
		},
	}

	// The monitoring objects are always deleted as DeleteResources ignores NotFound errors.
	objsToDelete = append(objsToDelete, utils.ToDeleteRef{
		NamespacedTypedClient: utils.NewDynamicDeleter(r.DynamicClient.Resource(schema.GroupVersionResource{Group: "monitoring.coreos.com", Version: "v1", Resource: "servicemonitors"}).Namespace(utils.Namespace())),
		ObjName:               utils.PodPlacementWebhookName,
	}, utils.ToDeleteRef{
		NamespacedTypedClient: utils.NewDynamicDeleter(r.DynamicClient.Resource(schema.GroupVersionResource{Group: "monitoring.coreos.com", Version: "v1", Resource: "servicemonitors"}).Namespace(utils.Namespace())),
		ObjName:               utils.PodPlacementControllerName,
	}, utils.ToDeleteRef{
		NamespacedTypedClient: utils.NewDynamicDeleter(r.DynamicClient.Resource(schema.GroupVersionResource{Group: "monitoring.coreos.com", Version: "v1", Resource: "prometheusrules"}).Namespace(utils.Namespace())),
		ObjName:               utils.OperatorName,
	})

	log.Info("Deleting the remaining resources after cleanup")
	// NOTE: err aggregates non-nil errors, excluding NotFound errors
	if err := utils.DeleteResources(ctx, objsToDelete); err != nil {
		log.Error(err, "Unable to delete resources")
		return err
	}
	return err
}

func (r *ClusterPodPlacementConfigReconciler) handleEnoexecDelete(ctx context.Context, clusterPodPlacementConfig *multiarchv1beta1.ClusterPodPlacementConfig) error {
	var err error
	log := ctrllog.FromContext(ctx, "operation", "handleEnoexecDelete")
	// If the ENoExecEvent finalizer was never added, skip the entire cleanup process.
	// This prevents attempting to list ENoExecEvent resources when the plugin was never enabled,
	// which would cause the informer to be created and fail to sync in time.
	if !controllerutil.ContainsFinalizer(clusterPodPlacementConfig, utils.ExecFormatErrorFinalizerName) {
		log.V(1).Info("ENoExecEvent finalizer not present, skipping ENoExecEvent cleanup")
		return nil
	}
	daemonSetRelatedObjsToDelete := []utils.ToDeleteRef{
		{
			NamespacedTypedClient: r.ClientSet.RbacV1().ClusterRoles(),
			ObjName:               utils.EnoexecDaemonSet,
		},
		{
			NamespacedTypedClient: r.ClientSet.RbacV1().ClusterRoleBindings(),
			ObjName:               utils.EnoexecDaemonSet,
		},
		{
			NamespacedTypedClient: r.ClientSet.RbacV1().Roles(utils.Namespace()),
			ObjName:               utils.EnoexecDaemonSet,
		},
		{
			NamespacedTypedClient: r.ClientSet.RbacV1().RoleBindings(utils.Namespace()),
			ObjName:               utils.EnoexecDaemonSet,
		},
		{
			NamespacedTypedClient: r.ClientSet.CoreV1().ServiceAccounts(utils.Namespace()),
			ObjName:               utils.EnoexecDaemonSet,
		},
		{
			NamespacedTypedClient: r.ClientSet.AppsV1().DaemonSets(utils.Namespace()),
			ObjName:               utils.EnoexecDaemonSet,
		},
		// Cluster-scoped: the owner reference GC does not fire when the plugin is disabled.
		// The binding is deleted before the policy it references.
		{
			NamespacedTypedClient: r.ClientSet.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings(),
			ObjName:               utils.EnoexecVAPName,
		},
		{
			NamespacedTypedClient: r.ClientSet.AdmissionregistrationV1().ValidatingAdmissionPolicies(),
			ObjName:               utils.EnoexecVAPName,
		},
	}
	log.Info("Deleting the DaemonSet ENoExecEvent resources")
	if err := utils.DeleteResources(ctx, daemonSetRelatedObjsToDelete); err != nil {
		log.Error(err, "Unable to delete DaemonSet resources")
		return err
	}
	ds := &appsv1.DaemonSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      utils.EnoexecDaemonSet,
			Namespace: utils.Namespace(),
		},
	}
	err = r.getCacheWithAPIFallback(ctx, ds)
	if err == nil {
		log.Info("Waiting for the eNoExecEvent DaemonSet to be fully deleted...")
		// Return an error to force requeue. This is a common pattern for waiting.
		return newRequeueAfterError(5*time.Second, "enoexec DaemonSet is still terminating")
	}
	if client.IgnoreNotFound(err) != nil {
		log.Error(err, "Failed to check for the eNoExecEvent DaemonSet status")
		return err
	}
	log.Info("eNoExecEvent DaemonSet has been deleted. Proceeding with eNoExecEvent controller cleanup.")
	enoexecEventList := &multiarchv1beta1.ENoExecEventList{}
	err = r.List(ctx, enoexecEventList, client.InNamespace(utils.Namespace()))
	if err != nil {
		log.Error(err, "Failed to list ENoExecEvent resources")
		return err
	}

	// Delete errored ENoExecEvent resources and count remaining non-errored ones
	nonErroredCount, _, err := r.deleteErroredENoExecEvents(ctx, enoexecEventList)
	if err != nil {
		log.Error(err, "Failed to delete errored ENoExecEvent resources")
		return err
	}

	// Only block cleanup if there are non-errored ENoExecEvent resources.
	// The enoexec-controller deployment is still running at this point so it can
	// process the remaining events before we proceed.
	if nonErroredCount > 0 {
		log.Info("Found existing non-errored ENoExecEvent resources, waiting for reconciliation", "nonErroredCount", nonErroredCount)
		return newRequeueAfterError(5*time.Second, "found existing ENoExecEvent resources that need reconciliation")
	}

	log.Info("No non-errored ENoExecEvent resources found in the cluster. Removing the ExecEvent finalizer from the ENoExec Deployment")
	deployment := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      utils.EnoexecControllerName,
			Namespace: utils.Namespace(),
		},
	}
	err = r.getCacheWithAPIFallback(ctx, deployment)
	if client.IgnoreNotFound(err) != nil {
		log.Error(err, "Could not fetch ENoExecEvent Deployment")
		return err
	}
	if err == nil && controllerutil.RemoveFinalizer(deployment, utils.ExecFormatErrorFinalizerName) {
		if err = r.Update(ctx, deployment); err != nil {
			log.Error(err, "Unable to remove finalizers.",
				deployment.Kind, deployment.Name)
			return err
		}
	}

	deploymentRelatedObjsToDelete := []utils.ToDeleteRef{
		{
			NamespacedTypedClient: r.ClientSet.AppsV1().Deployments(utils.Namespace()),
			ObjName:               utils.EnoexecControllerName,
		},
		{
			NamespacedTypedClient: r.ClientSet.RbacV1().Roles(utils.Namespace()),
			ObjName:               utils.EnoexecControllerName,
		},
		{
			NamespacedTypedClient: r.ClientSet.RbacV1().RoleBindings(utils.Namespace()),
			ObjName:               utils.EnoexecControllerName,
		},
		{
			NamespacedTypedClient: r.ClientSet.RbacV1().ClusterRoles(),
			ObjName:               utils.EnoexecControllerName,
		},
		{
			NamespacedTypedClient: r.ClientSet.RbacV1().ClusterRoleBindings(),
			ObjName:               utils.EnoexecControllerName,
		},
		{
			NamespacedTypedClient: r.ClientSet.CoreV1().ServiceAccounts(utils.Namespace()),
			ObjName:               utils.EnoexecControllerName,
		},
		{
			NamespacedTypedClient: r.ClientSet.CoreV1().ServiceAccounts(utils.Namespace()),
			ObjName:               utils.EnoexecDaemonSet,
		},
		{
			NamespacedTypedClient: r.ClientSet.CoreV1().Services(utils.Namespace()),
			ObjName:               utils.EnoexecControllerName,
		},
	}

	// The monitoring objects are always deleted as DeleteResources ignores NotFound errors.
	deploymentRelatedObjsToDelete = append(deploymentRelatedObjsToDelete, utils.ToDeleteRef{
		NamespacedTypedClient: utils.NewDynamicDeleter(r.DynamicClient.Resource(schema.GroupVersionResource{Group: "monitoring.coreos.com", Version: "v1", Resource: "servicemonitors"}).Namespace(utils.Namespace())),
		ObjName:               utils.EnoexecControllerName,
	}, utils.ToDeleteRef{
		NamespacedTypedClient: utils.NewDynamicDeleter(r.DynamicClient.Resource(schema.GroupVersionResource{Group: "monitoring.coreos.com", Version: "v1", Resource: "prometheusrules"}).Namespace(utils.Namespace())),
		ObjName:               plugins.ExecFormatErrorMonitorPluginName,
	}, utils.ToDeleteRef{
		NamespacedTypedClient: utils.NewDynamicDeleter(r.DynamicClient.Resource(schema.GroupVersionResource{Group: "monitoring.coreos.com", Version: "v1", Resource: "prometheusrules"}).Namespace(utils.Namespace())),
		ObjName:               utils.ExecFormatErrorsDetected,
	})

	log.Info("Deleting the ENoExecEvent Deployment resources")
	if err = utils.DeleteResources(ctx, deploymentRelatedObjsToDelete); err != nil {
		log.Error(err, "Unable to delete deployment resources")
		return err
	}
	log.Info("Removing the ENoExecEvent finalizer from the ClusterPodPlacementConfig")
	if controllerutil.RemoveFinalizer(clusterPodPlacementConfig, utils.ExecFormatErrorFinalizerName) {
		if err = r.Update(ctx, clusterPodPlacementConfig); err != nil {
			log.Error(err, "Unable to remove finalizers.",
				clusterPodPlacementConfig.Kind, clusterPodPlacementConfig.Name)
			return err
		}
	}
	return nil
}

// reconcile reconciles the ClusterPodPlacementConfig operand's resources.
func (r *ClusterPodPlacementConfigReconciler) reconcile(ctx context.Context, clusterPodPlacementConfig *multiarchv1beta1.ClusterPodPlacementConfig) error {
	log := ctrllog.FromContext(ctx)
	desiredLogLevel := int8(-clusterPodPlacementConfig.Spec.LogVerbosity.ToZapLevelInt()) // #nosec G115 -- LogVerbosity values are constrained to 0-3 by enum
	if int8(utils.AtomicLevel.Level()) != desiredLogLevel {
		log.Info("Setting log level", "level", desiredLogLevel)
		utils.AtomicLevel.SetLevel(zapcore.Level(desiredLogLevel))
	}
	if err := r.ensureNamespaceLabels(ctx); err != nil {
		log.Error(err, "Unable to ensure namespace labels")
		return mergeWithStatusErr(r.updateStatus(ctx, clusterPodPlacementConfig), err)
	}
	clusterPodPlacementConfigObjects, err := r.buildPodPlacementConfigObjects(clusterPodPlacementConfig, ctx)
	if err != nil {
		return err
	}

	// Monitoring is optional: if its availability cannot be determined, the core operand is still reconciled and
	// only the monitoring objects are skipped.
	monitoringAvailable, monitoringErr := r.ensureMonitoring(ctx)
	if monitoringErr != nil {
		log.Error(monitoringErr, "Unable to ensure monitoring. The monitoring resources will not be reconciled until it succeeds")
	}

	execFormatErrorObjects := []client.Object{}
	var vapErr error
	if clusterPodPlacementConfig.PluginsEnabled(common.ExecFormatErrorMonitorPluginName) {
		// The ValidatingAdmissionPolicy API is not served before Kubernetes 1.30: skip the policy there rather
		// than failing the reconcile. The policy is optional, like the monitoring resources.
		var vapAvailable bool
		vapAvailable, vapErr = r.ensureVAPWatch(ctx)
		if vapErr != nil {
			log.Error(vapErr, "Unable to ensure the ValidatingAdmissionPolicy watch. The ENoExecEvent policy will not be reconciled until it succeeds")
			if r.Recorder != nil {
				r.Recorder.Warningf("ValidatingAdmissionPolicyWatchFailed",
					"Unable to ensure ValidatingAdmissionPolicy watch; ENoExecEvent creation restriction is not reconciled: %v", vapErr)
			}
		}
		if vapErr == nil && !vapAvailable {
			if r.Recorder != nil {
				r.Recorder.Warningf("ValidatingAdmissionPolicyUnavailable",
					"ValidatingAdmissionPolicy API is not served; skipping ENoExecEvent creation restriction")
			}
		}
		execFormatErrorObjects, err = r.buildENoExecEventObjects(ctx, clusterPodPlacementConfig, monitoringAvailable, vapAvailable)
		if err != nil {
			return err
		}
	}

	objects := append(clusterPodPlacementConfigObjects, execFormatErrorObjects...)

	// We ensure the MutatingWebHookConfiguration is created and present only if the operand is ready to serve the admission request and add/remove the scheduling gate.
	shouldEnsureMWC := clusterPodPlacementConfig.Status.CanDeployMutatingWebhook()
	shouldDeleteMWC := !shouldEnsureMWC && !clusterPodPlacementConfig.Status.IsMutatingWebhookConfigurationNotAvailable()
	if shouldEnsureMWC {
		objects = append(objects, buildMutatingWebhookConfiguration(clusterPodPlacementConfig))
	}
	if shouldDeleteMWC {
		log.Info("Deleting the mutating webhook configuration as the operand is not ready to serve the admission request or remove the scheduling gate")
		_ = r.ClientSet.AdmissionregistrationV1().MutatingWebhookConfigurations().Delete(ctx, utils.PodMutatingWebhookConfigurationName, metav1.DeleteOptions{})
	}

	// Defer enoexec DaemonSet until SA imagePullSecrets are provisioned by the OpenShift SA controller.
	// This avoids a race condition where DaemonSet pods start immediately on all nodes before the SA's
	// dockercfg secret exists, causing FailedToRetrieveImagePullSecret errors.
	// Once the DaemonSet already exists, the SA check is skipped because the readiness gate only
	// matters for initial creation.
	// NOTE: The enoexec handler Deployment has a similar (but less severe) race — it is still applied
	// in the same batch as its ServiceAccount without waiting for imagePullSecrets. This is acceptable
	// because Deployments retry pod creation, whereas DaemonSet pods start on every node immediately.
	// A follow-up could gate the Deployment the same way using the shared isEnoexecDaemonSetSAReady helper.
	daemonSetDeferred := false
	if clusterPodPlacementConfig.PluginsEnabled(common.ExecFormatErrorMonitorPluginName) {
		logVerbosityLevel := clusterPodPlacementConfig.Spec.LogVerbosity.ToZapLevelInt()
		includeDaemonSet := false
		ds := &appsv1.DaemonSet{}
		if err := r.Get(ctx, client.ObjectKey{Name: utils.EnoexecDaemonSet, Namespace: utils.Namespace()}, ds); err == nil {
			// DaemonSet already exists; always include it so ApplyResources keeps it in sync.
			includeDaemonSet = true
		} else if !apierrors.IsNotFound(err) {
			return errorutils.NewAggregate([]error{err, r.updateStatus(ctx, clusterPodPlacementConfig)})
		} else {
			// DaemonSet does not exist yet; only create it once SA imagePullSecrets are provisioned.
			saReady, err := r.isEnoexecDaemonSetSAReady(ctx)
			if err != nil {
				return errorutils.NewAggregate([]error{err, r.updateStatus(ctx, clusterPodPlacementConfig)})
			}
			includeDaemonSet = saReady
			if !saReady {
				daemonSetDeferred = true
				log.V(1).Info("Deferring enoexec DaemonSet creation: SA imagePullSecrets not yet provisioned")
			}
		}
		if includeDaemonSet {
			objects = append(objects, buildDaemonSetENoExecEvent(utils.EnoexecDaemonSet, utils.EnoexecDaemonSet, logVerbosityLevel))
		}
	}

	if monitoringAvailable {
		log.V(1).Info("Creating ServiceMonitors")
		objects = append(objects,
			buildServiceMonitor(utils.PodPlacementControllerName),
			buildServiceMonitor(utils.PodPlacementWebhookName),
			buildCPPCAvailabilityAlertRule(),
		)
	} else {
		log.V(1).Info("servicemonitors.monitoring.coreos.com or prometheusrules.monitoring.coreos.com is not available or availability could not be determined. Skipping the creation of the monitoring resources")
	}
	errs := make([]error, 0)
	for _, o := range objects {
		if err := ctrl.SetControllerReference(clusterPodPlacementConfig, o, r.Scheme); err != nil {
			log.Error(err, "Unable to set controller reference", "name", o.GetName())
			errs = append(errs, err)
		}
	}

	if len(errs) > 0 {
		return mergeWithStatusErr(r.updateStatus(ctx, clusterPodPlacementConfig), errs...)
	}

	if err := utils.ApplyResources(ctx, r.ClientSet, r.DynamicClient, r.Recorder, objects); err != nil {
		log.Error(err, "Unable to apply resources")
		return mergeWithStatusErr(r.updateStatus(ctx, clusterPodPlacementConfig), err, monitoringErr, vapErr)
	}

	// When the ENoExecEvent plugin is disabled, its resources are cleaned up only after the core operand is applied,
	// so that an error or a wait in the cleanup of the optional plugin does not prevent the core operand from being
	// reconciled.
	var enoexecCleanupErr error
	if !clusterPodPlacementConfig.PluginsEnabled(common.ExecFormatErrorMonitorPluginName) {
		enoexecCleanupErr = r.handleEnoexecDelete(ctx, clusterPodPlacementConfig)
	}

	if daemonSetDeferred {
		// Status does not track enoexec DaemonSet readiness, so updateStatus alone
		// will not requeue once pod-placement deps are Ready. Keep retrying until
		// SA imagePullSecrets are provisioned (Owns(SA) may also wake us sooner).
		if err := r.updateStatus(ctx, clusterPodPlacementConfig); err != nil {
			return err
		}
		return newRequeueAfterError(5*time.Second, "waiting for enoexec SA imagePullSecrets before creating DaemonSet")
	}

	if monitoringErr != nil || vapErr != nil || enoexecCleanupErr != nil {
		return mergeWithStatusErr(r.updateStatus(ctx, clusterPodPlacementConfig), monitoringErr, vapErr, enoexecCleanupErr)
	}
	return r.updateStatus(ctx, clusterPodPlacementConfig)
}

// updateStatus updates the status of the ClusterPodPlacementConfig object.
// It returns an error if the object is progressing or the status update fails. Otherwise, it returns nil.
// When it returns an error, the caller should requeue the request, unless the Reconciler is handling the deletion of the object.
func (r *ClusterPodPlacementConfigReconciler) updateStatus(ctx context.Context, config *multiarchv1beta1.ClusterPodPlacementConfig) error {
	log := ctrllog.FromContext(ctx).WithValues("ClusterPodPlacementConfig", config.Name,
		"function", "updateStatus")
	log.V(2).Info("----------------- ClusterPodPlacementConfig status report ------------------",
		"ready", config.Status.IsReady(),
		"progressing", config.Status.IsProgressing(),
		"degraded", config.Status.IsDegraded(),
		"deprovisioning", config.Status.IsDeprovisioning(),
		"podPlacementControllerNotReady", config.Status.IsPodPlacementControllerNotReady(),
		"podPlacementWebhookNotReady", config.Status.IsPodPlacementWebhookNotReady(),
		"mutatingWebhookConfigurationNotAvailable", config.Status.IsMutatingWebhookConfigurationNotAvailable())

	progressing := config.Status.IsProgressing()
	if err := r.Status().Update(ctx, config); err != nil {
		log.Error(err, "Unable to update conditions in the ClusterPodPlacementConfig")
		return err
	}
	if progressing {
		return newRequeueAfterError(5*time.Second, clusterPodPlacementConfigNotReady)
	}
	return nil
}

func (r *ClusterPodPlacementConfigReconciler) buildPodPlacementConfigObjects(clusterPodPlacementConfig *multiarchv1beta1.ClusterPodPlacementConfig, ctx context.Context) ([]client.Object, error) {
	log := ctrllog.FromContext(ctx)

	requiredSCCHostmountAnyUID, seLinuxOptionsType, err := r.getCorrectHostmountAnyUIDSCC(ctx)
	if err != nil {
		log.Error(err, "Unable to set correct hostmount SCC", "requiredSCCHostmoundAnyUID", requiredSCCHostmountAnyUID)
		return []client.Object{}, errorutils.NewAggregate([]error{err, r.updateStatus(ctx, clusterPodPlacementConfig)})
	}
	objects := []client.Object{
		// The finalizer will not affect the reconciliation of ReplicaSets and Pods
		// when updates to the ClusterPodPlacementConfig are made.
		buildService(utils.PodPlacementControllerName),
		buildService(utils.PodPlacementWebhookName),
		buildClusterRoleController(), buildClusterRoleWebhook(), buildRoleController(),
		buildServiceAccount(utils.PodPlacementWebhookName), buildServiceAccount(utils.PodPlacementControllerName),
		buildClusterRoleBinding(utils.PodPlacementControllerName, rbacv1.RoleRef{
			APIGroup: rbacv1.GroupName,
			Kind:     clusterRoleKind,
			Name:     utils.PodPlacementControllerName,
		}, []rbacv1.Subject{
			{
				Kind:      serviceAccountKind,
				Name:      utils.PodPlacementControllerName,
				Namespace: utils.Namespace(),
			},
		}),
		buildRoleBinding(utils.PodPlacementControllerName, rbacv1.RoleRef{
			APIGroup: rbacv1.GroupName,
			Kind:     roleKind,
			Name:     utils.PodPlacementControllerName,
		}, []rbacv1.Subject{
			{
				Kind: serviceAccountKind,
				Name: utils.PodPlacementControllerName,
			},
		}),
		buildClusterRoleBinding(utils.PodPlacementWebhookName, rbacv1.RoleRef{
			APIGroup: rbacv1.GroupName,
			Kind:     clusterRoleKind,
			Name:     utils.PodPlacementWebhookName,
		}, []rbacv1.Subject{
			{
				Kind:      serviceAccountKind,
				Name:      utils.PodPlacementWebhookName,
				Namespace: utils.Namespace(),
			},
		}),
		buildControllerDeployment(clusterPodPlacementConfig, requiredSCCHostmountAnyUID, seLinuxOptionsType),
		buildWebhookDeployment(clusterPodPlacementConfig),
	}
	return objects, nil
}

// buildENoExecEventObjects builds the ENoExecEvent plugin resources (ServiceAccounts, RBAC, Deployment, ServiceMonitors)
// excluding the DaemonSet, which is conditionally appended in reconcile() based on SA readiness.
// The ValidatingAdmissionPolicy and its binding are included only when the API is available.
func (r *ClusterPodPlacementConfigReconciler) buildENoExecEventObjects(ctx context.Context, clusterPodPlacementConfig *multiarchv1beta1.ClusterPodPlacementConfig,
	monitoringAvailable bool, vapAvailable bool) ([]client.Object, error) {
	log := ctrllog.FromContext(ctx)
	logVerbosityLevel := clusterPodPlacementConfig.Spec.LogVerbosity.ToZapLevelInt()

	log.Info("Starting ENoExecEvent Controller")
	objects := []client.Object{
		buildService(utils.EnoexecControllerName),
		buildServiceAccount(utils.EnoexecControllerName),
		buildServiceAccount(utils.EnoexecDaemonSet),

		// Then Roles and ClusterRoles
		buildClusterRoleENoExecEventsController(),
		buildRoleENoExecEventController(),
		buildClusterRoleENoExecEventsDaemonSet(),
		buildRoleENoExecEventDaemonSet(),

		buildClusterRoleBinding(
			utils.EnoexecControllerName,
			rbacv1.RoleRef{
				APIGroup: rbacv1.GroupName,
				Kind:     clusterRoleKind,
				Name:     utils.EnoexecControllerName,
			},
			[]rbacv1.Subject{
				{
					Kind:      serviceAccountKind,
					Name:      utils.EnoexecControllerName,
					Namespace: utils.Namespace(),
				},
			},
		),
		buildRoleBinding(
			utils.EnoexecControllerName,
			rbacv1.RoleRef{
				APIGroup: rbacv1.GroupName,
				Kind:     roleKind,
				Name:     utils.EnoexecControllerName,
			},
			[]rbacv1.Subject{
				{
					Kind:      serviceAccountKind,
					Name:      utils.EnoexecControllerName,
					Namespace: utils.Namespace(),
				},
			},
		),
		buildClusterRoleBinding(
			utils.EnoexecDaemonSet,
			rbacv1.RoleRef{
				APIGroup: rbacv1.GroupName,
				Kind:     clusterRoleKind,
				Name:     utils.EnoexecDaemonSet,
			},
			[]rbacv1.Subject{
				{
					Kind:      serviceAccountKind,
					Name:      utils.EnoexecDaemonSet,
					Namespace: utils.Namespace(),
				},
			},
		),
		buildRoleBinding(
			utils.EnoexecDaemonSet,
			rbacv1.RoleRef{
				APIGroup: rbacv1.GroupName,
				Kind:     roleKind,
				Name:     utils.EnoexecDaemonSet,
			},
			[]rbacv1.Subject{
				{
					Kind:      serviceAccountKind,
					Name:      utils.EnoexecDaemonSet,
					Namespace: utils.Namespace(),
				},
			},
		),
		buildDeploymentENoExecEventHandler(logVerbosityLevel),
	}

	if monitoringAvailable {
		log.V(1).Info("Creating ServiceMonitors")
		objects = append(objects,
			buildServiceMonitor(utils.EnoexecControllerName),
			buildExecFormatErrorAvailabilityAlertRule(),
			buildExecFormatErrorsDetectedAlertRule(),
		)
	} else {
		log.V(1).Info("servicemonitors.monitoring.coreos.com or prometheusrules.monitoring.coreos.com is not available or availability could not be determined. Skipping the creation of the monitoring resources")
	}
	if vapAvailable {
		objects = append(objects, buildValidatingAdmissionPolicy(), buildValidatingAdmissionPolicyBinding())
	} else {
		log.V(1).Info("validatingadmissionpolicies.admissionregistration.k8s.io is not available or availability could not be determined. Skipping the creation of the ENoExecEvent ValidatingAdmissionPolicy")
	}
	return objects, nil
}

// isEnoexecDaemonSetSAReady checks whether the enoexec-event-daemon ServiceAccount exists and
// has imagePullSecrets provisioned by the OpenShift SA controller. Returns false if the SA does
// not exist yet or has no imagePullSecrets.
// Uses the cached client (r.Get) instead of a live API call because the controller already
// Owns(&corev1.ServiceAccount{}), so the SA is in the informer cache.
//
// NOTE: This readiness gate assumes the OpenShift SA controller will eventually populate
// imagePullSecrets on the ServiceAccount. On plain Kubernetes or in envtest (without the
// OpenShift SA controller), imagePullSecrets are never auto-provisioned, so the DaemonSet
// will not be created unless the SA is manually updated — which is why the integration test
// simulates this via simulateSAImagePullSecretProvisioning.
func (r *ClusterPodPlacementConfigReconciler) isEnoexecDaemonSetSAReady(ctx context.Context) (bool, error) {
	sa := &corev1.ServiceAccount{}
	err := r.Get(ctx, client.ObjectKey{
		Name:      utils.EnoexecDaemonSet,
		Namespace: utils.Namespace(),
	}, sa)
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return len(sa.ImagePullSecrets) > 0, nil
}

func isDeploymentAvailable(deployment *appsv1.Deployment) bool {
	if deployment == nil {
		return false
	}
	return deployment.Status.AvailableReplicas > 0
}

func isDeploymentUpToDate(deployment *appsv1.Deployment) bool {
	if deployment == nil {
		return false
	}
	expectedReplicas := int32(-1)
	if deployment.Spec.Replicas != nil {
		expectedReplicas = *deployment.Spec.Replicas
	}
	return deployment.Status.UpdatedReplicas == expectedReplicas &&
		deployment.Status.Replicas == expectedReplicas &&
		deployment.Status.AvailableReplicas == expectedReplicas &&
		deployment.Status.ReadyReplicas == expectedReplicas &&
		deployment.Status.UnavailableReplicas == 0 &&
		deployment.Status.ObservedGeneration == deployment.Generation
}

// deleteErroredENoExecEvents deletes ENoExecEvent resources that are marked with an error label.
// Returns the count of non-errored and errored events found, and any delete errors encountered.
func (r *ClusterPodPlacementConfigReconciler) deleteErroredENoExecEvents(ctx context.Context, enoexecEventList *multiarchv1beta1.ENoExecEventList) (nonErroredCount, erroredCount int, err error) {
	log := ctrllog.FromContext(ctx)
	var errs []error
	for i := range enoexecEventList.Items {
		enoexecEvent := &enoexecEventList.Items[i]
		// Check if this ENoExecEvent is marked as errored
		if enoexecEvent.Labels == nil {
			nonErroredCount++
			continue
		}
		if _, hasError := enoexecEvent.Labels[enoexechandler.ENoExecEventErrorLabel]; !hasError {
			nonErroredCount++
			continue
		}
		// Delete errored ENoExecEvents to prevent accumulation of stale resources
		erroredCount++
		deleteErr := r.Delete(ctx, enoexecEvent)
		if deleteErr == nil {
			log.V(1).Info("Deleted errored ENoExecEvent", "name", enoexecEvent.Name)
		} else if client.IgnoreNotFound(deleteErr) == nil {
			log.V(1).Info("Errored ENoExecEvent already deleted", "name", enoexecEvent.Name)
		} else {
			log.Error(deleteErr, "Failed to delete errored ENoExecEvent", "name", enoexecEvent.Name)
		}
	}

	if erroredCount > 0 {
		log.Info("Deleted errored ENoExecEvent resources during cleanup", "erroredCount", erroredCount)
	}
	return nonErroredCount, erroredCount, errorutils.NewAggregate(errs)
}

// getCacheWithAPIFallback fetches obj from the informer cache first. If Get returns
// NotFound or the object is empty (no UID), it falls back to APIReader. ApplyResources
// can create dependents before the informer observes them; a cache-only Get would skip
// finalizer removal and leave the object stuck Terminating after CPPC is gone.
func (r *ClusterPodPlacementConfigReconciler) getCacheWithAPIFallback(ctx context.Context, obj client.Object) error {
	return getCacheWithAPIFallback(ctx, r.Client, r.APIReader, obj)
}

func getCacheWithAPIFallback(ctx context.Context, cache, api client.Reader, obj client.Object) error {
	key := client.ObjectKeyFromObject(obj)
	err := cache.Get(ctx, key, obj)
	if err == nil && obj.GetUID() != "" {
		return nil
	}
	if err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	if api == nil {
		if err != nil {
			return err
		}
		return apierrors.NewNotFound(schema.GroupResource{Resource: "objects"}, key.Name)
	}
	ctrllog.FromContext(ctx).V(1).Info("cache Get empty, falling back to APIReader",
		"name", key.Name, "namespace", key.Namespace)
	return api.Get(ctx, key, obj)
}

// cppcUpdatePredicate filters CPPC watch events to only reconcile on meaningful changes:
// spec changes (generation bump), deletion (deletionTimestamp), and finalizer updates.
// Status-only and label/annotation-only updates are intentionally filtered because
// this controller is spec-driven, and status updates from r.Status().Update() would
// otherwise re-trigger reconciliation, nullifying the 5s requeueAfter.
func cppcUpdatePredicate() predicate.Funcs {
	return predicate.Funcs{
		CreateFunc:  func(e event.CreateEvent) bool { return true },
		DeleteFunc:  func(e event.DeleteEvent) bool { return true },
		GenericFunc: func(e event.GenericEvent) bool { return true },
		UpdateFunc: func(e event.UpdateEvent) bool {
			if e.ObjectOld.GetGeneration() != e.ObjectNew.GetGeneration() {
				return true
			}
			if !e.ObjectOld.GetDeletionTimestamp().Equal(e.ObjectNew.GetDeletionTimestamp()) {
				return true
			}
			if !slices.Equal(e.ObjectOld.GetFinalizers(), e.ObjectNew.GetFinalizers()) {
				return true
			}
			return false
		},
	}
}

// SetupWithManager sets up the controller with the Manager.
func (r *ClusterPodPlacementConfigReconciler) SetupWithManager(mgr ctrl.Manager) error {
	c := ctrl.NewControllerManagedBy(mgr).
		Named(multiarchv1beta1.ClusterPodPlacementConfigResource).
		For(&multiarchv1beta1.ClusterPodPlacementConfig{},
			builder.WithPredicates(cppcUpdatePredicate()),
		).
		// Watch PodPlacementConfig to reconcile ClusterPodPlacementConfig only on create/delete events.
		// Updates to PodPlacementConfig are intentionally ignored.
		Watches(
			&multiarchv1beta1.PodPlacementConfig{},
			handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, obj client.Object) []reconcile.Request {
				return []reconcile.Request{
					{
						NamespacedName: types.NamespacedName{
							Name: common.SingletonResourceObjectName,
						},
					},
				}
			}),
			builder.WithPredicates(predicate.Funcs{
				CreateFunc: func(e event.CreateEvent) bool {
					return true
				},
				DeleteFunc: func(e event.DeleteEvent) bool {
					return true
				},
				UpdateFunc: func(e event.UpdateEvent) bool {
					return false
				},
			}),
		).
		Owns(&appsv1.Deployment{}).
		Owns(&appsv1.DaemonSet{}).
		Owns(&corev1.Service{}).
		Owns(&rbacv1.ClusterRole{}).
		Owns(&rbacv1.ClusterRoleBinding{}).
		Owns(&rbacv1.Role{}).
		Owns(&rbacv1.RoleBinding{}).
		Owns(&corev1.ServiceAccount{}).
		Owns(&admissionv1.MutatingWebhookConfiguration{}, builder.WithPredicates(predicate.GenerationChangedPredicate{}))

	// build and store the cache object to be eventually used to reconcile the monitoring
	var err error
	if r.controller, err = c.Build(r); err != nil {
		return err
	}
	r.cache = mgr.GetCache()
	return nil
}

// monitoringAvailableFunc wraps the logic to check monitoring APIs availability.
// Both the servicemonitors and the prometheusrules APIs are required, as the reconciler watches and creates both:
// a missing prometheusrules API would otherwise make the PrometheusRule watch never sync.
// It is a variable so that tests can replace it.
var monitoringAvailableFunc = func(ctx context.Context, r *ClusterPodPlacementConfigReconciler) (bool, error) {
	available, err := utils.IsResourceAvailable(ctx, r.DynamicClient, monitoringv1.SchemeGroupVersion.WithResource("servicemonitors"))
	if err != nil || !available {
		return false, err
	}
	return utils.IsResourceAvailable(ctx, r.DynamicClient, monitoringv1.SchemeGroupVersion.WithResource("prometheusrules"))
}

// isMonitoringAvailable reports whether the monitoring APIs (servicemonitors.monitoring.coreos.com and
// prometheusrules.monitoring.coreos.com) are served.
func (r *ClusterPodPlacementConfigReconciler) isMonitoringAvailable(ctx context.Context) (bool, error) {
	return monitoringAvailableFunc(ctx, r)
}

// vapAvailableFunc wraps the logic to check the ValidatingAdmissionPolicy API availability.
// Both validatingadmissionpolicies and validatingadmissionpolicybindings are required, as the reconciler creates
// and watches both: a policy without its binding enforces nothing.
// The API is only served by clusters running Kubernetes 1.30 or later: on older clusters the
// ENoExecEvent policy is skipped and the operand keeps working. It is a variable so that tests can replace it.
// It queries discovery rather than utils.IsResourceAvailable because that helper always lists in a
// namespace, and an empty list on a cluster-scoped resource reads as "not served".
var vapAvailableFunc = func(ctx context.Context, r *ClusterPodPlacementConfigReconciler) (bool, error) {
	return vapResourcesAvailable(r.ClientSet.Discovery())
}

// vapResourcesAvailable reports whether the discovery client serves both ValidatingAdmissionPolicy resources.
func vapResourcesAvailable(discoveryClient discovery.DiscoveryInterface) (bool, error) {
	resources, err := discoveryClient.ServerResourcesForGroupVersion(admissionv1.SchemeGroupVersion.String())
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	for _, required := range []string{"validatingadmissionpolicies", "validatingadmissionpolicybindings"} {
		served := slices.ContainsFunc(resources.APIResources, func(resource metav1.APIResource) bool {
			return resource.Name == required
		})
		if !served {
			return false, nil
		}
	}
	return true, nil
}

// isVAPAvailable reports whether both validatingadmissionpolicies and validatingadmissionpolicybindings are served.
func (r *ClusterPodPlacementConfigReconciler) isVAPAvailable(ctx context.Context) (bool, error) {
	return vapAvailableFunc(ctx, r)
}

// ensureVAPWatch reports whether the ValidatingAdmissionPolicy API is available and, when it is, ensures that
// name-based watches on the policy and its binding are registered, so that an out-of-band deletion or an
// ownerReferences tampering is repaired. It returns true only when both are true, so that callers create the
// policy only when it is watched.
func (r *ClusterPodPlacementConfigReconciler) ensureVAPWatch(ctx context.Context) (bool, error) {
	available, err := r.isVAPAvailable(ctx)
	if err != nil || !available {
		return false, err
	}

	log := ctrllog.FromContext(ctx)
	r.watchesMu.Lock()
	defer r.watchesMu.Unlock()
	if !r.vapWatched {
		// Registered lazily, like the monitoring watches: on clusters that do not serve the API, a watch
		// registered at startup would never sync.
		if err := r.watchSingletonByName(ctx, &admissionv1.ValidatingAdmissionPolicy{}, utils.EnoexecVAPName); err != nil {
			return false, fmt.Errorf("unable to watch ValidatingAdmissionPolicy objects: %w", err)
		}
		r.vapWatched = true
		log.Info("Started watching the ValidatingAdmissionPolicy objects")
	}
	if !r.vapBindingWatched {
		if err := r.watchSingletonByName(ctx, &admissionv1.ValidatingAdmissionPolicyBinding{}, utils.EnoexecVAPName); err != nil {
			return false, fmt.Errorf("unable to watch ValidatingAdmissionPolicyBinding objects: %w", err)
		}
		r.vapBindingWatched = true
		log.Info("Started watching the ValidatingAdmissionPolicyBinding objects")
	}
	return true, nil
}

// monitoringWatchSyncTimeout bounds the time watchSource waits for a newly registered watch to sync.
// It is a variable so that tests can shorten it.
var monitoringWatchSyncTimeout = 10 * time.Second

// watchSource registers src on the running controller and waits for its sync (bounded by
// monitoringWatchSyncTimeout), so that a watch that cannot start is reported as an error and retried by the
// caller, instead of being considered registered. On timeout, the watch is stopped.
func (r *ClusterPodPlacementConfigReconciler) watchSource(ctx context.Context, src source.SyncingSource) error {
	if r.controller == nil {
		return errors.New("the controller is not set up: SetupWithManager must be called first")
	}
	if err := r.controller.Watch(src); err != nil {
		return err
	}
	syncCtx, cancel := context.WithTimeout(ctx, monitoringWatchSyncTimeout)
	defer cancel()
	if err := src.WaitForSync(syncCtx); err != nil {
		return err
	}
	// WaitForSync returns nil, without the watch having synced
	// when ctx is cancelled (e.g., on shutdown).
	return ctx.Err()
}

// watchOwned registers, on the running controller, an ownership watch on the given object type.
func (r *ClusterPodPlacementConfigReconciler) watchOwned(ctx context.Context, obj client.Object) error {
	src := source.Kind(r.cache, obj,
		handler.EnqueueRequestForOwner(r.Scheme, r.RESTMapper(), &multiarchv1beta1.ClusterPodPlacementConfig{},
			handler.OnlyControllerOwner()),
		predicate.GenerationChangedPredicate{})
	return r.watchSource(ctx, src)
}

// watchSingletonByName registers, on the running controller, a watch on the given object type that enqueues the
// ClusterPodPlacementConfig singleton whenever the object with the given name changes. Unlike watchOwned, the
// mapping does not depend on ownerReferences, so stripping them cannot detach the watch. Updates are delivered
// when the generation changes (spec tampering) or the ownerReferences change (metadata-only tampering), so that
// status/resourceVersion-only churn does not trigger a reconcile.
func (r *ClusterPodPlacementConfigReconciler) watchSingletonByName(ctx context.Context, obj client.Object, name string) error {
	singletonRequest := []reconcile.Request{{
		NamespacedName: types.NamespacedName{Name: common.SingletonResourceObjectName},
	}}
	src := source.Kind(r.cache, obj,
		handler.EnqueueRequestsFromMapFunc(func(_ context.Context, o client.Object) []reconcile.Request {
			if o.GetName() != name {
				return nil
			}
			return singletonRequest
		}),
		predicate.Funcs{
			CreateFunc:  func(e event.CreateEvent) bool { return e.Object.GetName() == name },
			DeleteFunc:  func(e event.DeleteEvent) bool { return e.Object.GetName() == name },
			GenericFunc: func(e event.GenericEvent) bool { return e.Object.GetName() == name },
			UpdateFunc: func(e event.UpdateEvent) bool {
				return e.ObjectNew.GetName() == name &&
					(e.ObjectNew.GetGeneration() != e.ObjectOld.GetGeneration() ||
						!reflect.DeepEqual(e.ObjectOld.GetOwnerReferences(), e.ObjectNew.GetOwnerReferences()))
			},
		})
	return r.watchSource(ctx, src)
}

// ensureMonitoring reports whether the monitoring APIs are available and, when they are, ensures that the ownership
// watches on the monitoring resources are registered. It returns true only when both are true, so that callers create the monitoring objects only when
// they are watched.
func (r *ClusterPodPlacementConfigReconciler) ensureMonitoring(ctx context.Context) (bool, error) {
	available, err := r.isMonitoringAvailable(ctx)
	if err != nil || !available {
		return false, err
	}

	log := ctrllog.FromContext(ctx)
	r.watchesMu.Lock()
	defer r.watchesMu.Unlock()
	if !r.serviceMonitorsWatched {
		if err := r.watchOwned(ctx, &monitoringv1.ServiceMonitor{}); err != nil {
			return false, fmt.Errorf("unable to watch ServiceMonitor objects: %w", err)
		}
		r.serviceMonitorsWatched = true
		log.Info("Started watching the ServiceMonitor objects")
	}
	if !r.prometheusRulesWatched {
		if err := r.watchOwned(ctx, &monitoringv1.PrometheusRule{}); err != nil {
			return false, fmt.Errorf("unable to watch PrometheusRule objects: %w", err)
		}
		r.prometheusRulesWatched = true
		log.Info("Started watching the PrometheusRule objects")
	}
	return true, nil
}
