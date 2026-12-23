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

package main

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"os"
	"sync"
	"time"

	// Import all Kubernetes client auth plugins (e.g. Azure, GCP, OIDC, etc.)
	// to ensure that exec-entrypoint and run can make use of them.
	_ "k8s.io/client-go/plugin/pkg/client/auth"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/klog/v2"
	"k8s.io/utils/clock"
	ctrl "sigs.k8s.io/controller-runtime"

	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/metrics/filters"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"

	//+kubebuilder:scaffold:imports

	"github.com/openshift/library-go/pkg/operator/events"

	"github.com/panjf2000/ants/v2"
	zapuber "go.uber.org/zap"
	"go.uber.org/zap/zapcore"

	monitoringv1 "github.com/prometheus-operator/prometheus-operator/pkg/apis/monitoring/v1"

	multiarchv1alpha1 "github.com/openshift/multiarch-tuning-operator/api/v1alpha1"
	multiarchv1beta1 "github.com/openshift/multiarch-tuning-operator/api/v1beta1"

	"github.com/openshift/multiarch-tuning-operator/api/common"
	enoexeceventhandler "github.com/openshift/multiarch-tuning-operator/internal/controller/enoexecevent/handler"
	"github.com/openshift/multiarch-tuning-operator/internal/controller/operator"
	"github.com/openshift/multiarch-tuning-operator/internal/controller/podplacement"
	"github.com/openshift/multiarch-tuning-operator/internal/controller/podplacementconfig"
	operandevents "github.com/openshift/multiarch-tuning-operator/pkg/events"
	"github.com/openshift/multiarch-tuning-operator/pkg/informers/clusterpodplacementconfig"
	"github.com/openshift/multiarch-tuning-operator/pkg/utils"
	"github.com/openshift/multiarch-tuning-operator/pkg/webhookserver"
)

const (
	unableToCreateController = "unable to create controller"
	unableToAddRunnable      = "unable to add runnable"
	controllerKey            = "controller"
	runnableKey              = "runnable"
)

var (
	scheme   = runtime.NewScheme()
	setupLog = ctrl.Log.WithName("setup")
	metricsAddr,
	probeAddr,
	certDir,
	globalPullSecretNamespace,
	globalPullSecretName,
	registryCertificatesConfigMapName string
	enableLeaderElection,
	enableClusterPodPlacementConfigOperandWebHook,
	enableClusterPodPlacementConfigOperandControllers,
	enableENoExecEventControllers bool
	enableCPPCInformer bool
	enableOperator     bool
	initialLogLevel    int
)

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(multiarchv1alpha1.AddToScheme(scheme))
	utilruntime.Must(multiarchv1beta1.AddToScheme(scheme))
	utilruntime.Must(monitoringv1.AddToScheme(scheme))
}

func main() {
	bindFlags()
	must(validateFlags(), "invalid flags")
	cacheOpts := cache.Options{
		DefaultTransform: cache.TransformStripManagedFields(),
	}

	// Build the leader election ID deterministically and based on the flags
	leaderID := "208d7abd.multiarch.openshift.io"
	if enableOperator {
		leaderID = fmt.Sprintf("operator-%s", leaderID)
	}
	if enableClusterPodPlacementConfigOperandControllers {
		leaderID = fmt.Sprintf("ppc-controllers-%s", leaderID)
		// We need to watch the pods with the status.phase equal to Pending to be able to update the nodeAffinity.
		// We can discard the other pods because they are already scheduled.
		cacheOpts.ByObject = map[client.Object]cache.ByObject{
			&corev1.Pod{}: {
				Field: fields.OneTermEqualSelector("status.phase", "Pending"),
			},
		}
	}
	if enableENoExecEventControllers {
		leaderID = fmt.Sprintf("enoexecevent-controllers-%s", leaderID)
		cacheOpts.DefaultNamespaces = map[string]cache.Config{
			utils.Namespace(): {},
		}
	}

	// Rapid Reset CVEs. For more information see:
	// - https://github.com/advisories/GHSA-qppj-fm5r-hxr3
	// - https://github.com/advisories/GHSA-4374-p667-p6c8
	// - https://github.com/kubernetes-sigs/kubebuilder/blob/33a2f3dc556a9e49e06e6f19e0ae737d82d402db/testdata/project-v4/cmd/main.go#L78-L89
	var tlsOpts []func(*tls.Config)
	disableHTTP2 := func(c *tls.Config) {
		setupLog.Info("disabling http/2")
		c.NextProtos = []string{"http/1.1"}
	}
	tlsOpts = append(tlsOpts, disableHTTP2)

	webhookServer := webhookserver.WithSecurityHeaders(webhook.NewServer(webhook.Options{
		Port:    9443,
		CertDir: certDir,
		TLSOpts: tlsOpts,
	}))
	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
		Scheme: scheme,
		Metrics: metricsserver.Options{
			BindAddress:    metricsAddr,
			CertDir:        certDir,
			FilterProvider: filters.WithAuthenticationAndAuthorization,
			SecureServing:  true,
		},
		WebhookServer:          webhookServer,
		HealthProbeBindAddress: probeAddr,
		LeaderElection:         enableLeaderElection,
		LeaderElectionID:       leaderID,
		Cache:                  cacheOpts,
		Logger:                 ctrllog.FromContext(context.Background()).WithName("manager"),
		// LeaderElectionReleaseOnCancel defines if the leader should step down voluntarily
		// when the Manager ends. This requires the binary to immediately end when the
		// Manager is stopped, otherwise, this setting is unsafe. Setting this significantly
		// speeds up voluntary leader transitions as the new leader don't have to wait
		// LeaseDuration time first.
		//
		// In the default scaffold provided, the program ends immediately after
		// the manager stops, so would be fine to enable this option. However,
		// if you are doing or is intended to do any operation such as perform cleanups
		// after the manager stops then its usage might be unsafe.
		// LeaderElectionReleaseOnCancel: true,
	})
	must(err, "unable to create manager")

	//+kubebuilder:scaffold:builder
	must(mgr.AddHealthzCheck("healthz", healthz.Ping), "unable to set up health check")
	must(mgr.AddReadyzCheck("readyz", healthz.Ping), "unable to set up ready check")

	if enableCPPCInformer {
		must(mgr.Add(clusterpodplacementconfig.NewCPPCSyncer(mgr)), "unable to instantiate CPPCSyncer")
	}

	if enableOperator {
		RunOperator(mgr)
		RunPodPlacementConfigWebHook(mgr)
	}
	var operandSetup func(context.Context, ctrl.Manager) ([]func(), error)
	if enableClusterPodPlacementConfigOperandControllers {
		operandSetup = RunClusterPodPlacementConfigOperandControllers
	}
	if enableClusterPodPlacementConfigOperandWebHook {
		operandSetup = RunClusterPodPlacementConfigOperandWebHook
	}
	if enableENoExecEventControllers {
		operandSetup = RunENoExecEventControllers
	}

	setupLog.Info("starting manager")
	ctx := ctrl.SetupSignalHandler()
	if operandSetup != nil {
		must(runOperand(ctx, mgr, operandSetup), "unable to run the operand")
	} else {
		must(mgr.Start(ctx), "unable to start the manager")
	}
	setupLog.Info("exiting")
}

func runOperand(ctx context.Context, mgr ctrl.Manager, setup func(context.Context, ctrl.Manager) ([]func(), error)) error {
	// Recording outlives manager cancellation so delayed producers can drain.
	recordingCtx, cancel := context.WithCancel(ctrllog.IntoContext(context.Background(), mgr.GetLogger()))
	defer cancel()
	postFuncs, err := setup(recordingCtx, mgr)
	defer func() {
		for _, cleanup := range postFuncs {
			cleanup()
		}
	}()
	if err != nil {
		return err
	}
	return mgr.Start(ctx)
}

func RunOperator(mgr ctrl.Manager) {
	config := ctrl.GetConfigOrDie()
	clientset := kubernetes.NewForConfigOrDie(config)

	// Get GVK for ClusterPodPlacementConfig
	gvk, _ := apiutil.GVKForObject(&multiarchv1beta1.ClusterPodPlacementConfig{}, mgr.GetScheme())

	// Set up the reconciler
	must((&operator.ClusterPodPlacementConfigReconciler{
		Client:        mgr.GetClient(),
		APIReader:     mgr.GetAPIReader(),
		Scheme:        mgr.GetScheme(),
		ClientSet:     clientset,
		DynamicClient: dynamic.NewForConfigOrDie(config),
		Recorder: events.NewKubeRecorder(
			clientset.CoreV1().Events(utils.Namespace()),
			utils.OperatorName,
			&corev1.ObjectReference{
				Kind:       gvk.Kind,
				Name:       common.SingletonResourceObjectName,
				Namespace:  utils.Namespace(),
				APIVersion: gvk.GroupVersion().String(),
			},
			clock.RealClock{},
		),
	}).SetupWithManager(mgr), unableToCreateController, controllerKey, "ClusterPodPlacementConfig")
	must((&multiarchv1beta1.ClusterPodPlacementConfig{}).SetupWebhookWithManager(mgr), unableToCreateController,
		controllerKey, "ClusterPodPlacementConfigConversionWebhook")
}

func RunClusterPodPlacementConfigOperandControllers(ctx context.Context, mgr ctrl.Manager) ([]func(), error) {
	clientset, err := kubernetes.NewForConfig(mgr.GetConfig())
	if err != nil {
		return nil, err
	}
	recorder, cleanup, err := operandevents.NewRecorder(ctx, clientset, mgr.GetScheme(), utils.OperatorName)
	if err != nil {
		return nil, err
	}
	postFuncs := []func(){cleanup}
	err = (&podplacement.PodReconciler{
		Client:    mgr.GetClient(),
		APIReader: mgr.GetAPIReader(),
		Scheme:    mgr.GetScheme(),
		ClientSet: clientset,
		Recorder:  recorder,
	}).SetupWithManager(mgr)
	if err != nil {
		return postFuncs, err
	}
	return postFuncs, mgr.Add(podplacement.NewGlobalPullSecretSyncer(clientset, globalPullSecretNamespace, globalPullSecretName))
}

func RunClusterPodPlacementConfigOperandWebHook(ctx context.Context, mgr ctrl.Manager) ([]func(), error) {
	clientset, err := kubernetes.NewForConfig(mgr.GetConfig())
	if err != nil {
		return nil, err
	}
	recorder, cleanup, err := operandevents.NewRecorder(ctx, clientset, mgr.GetScheme(), utils.OperatorName)
	if err != nil {
		return nil, err
	}
	pool, err := ants.NewMultiPool(16, 16, ants.LeastTasks,
		ants.WithPreAlloc(true))
	if err != nil {
		return []func(){cleanup}, err
	}

	// ppcCacheSynced returns true once the PodPlacementConfig informer cache has
	// completed its initial list/sync.
	//
	// GetInformerForKind can fail if the manager cache has not yet started (e.g.,
	// the first call arrives before the leader-elected manager is ready).  We retry
	// on every call — once the informer is successfully obtained we short-circuit by
	// caching the HasSynced func in ppcHasSynced.  This avoids a permanent fallback
	// that would occur if sync.Once captured a transient startup error.
	var (
		ppcHasSynced     func() bool
		ppcHasSyncedOnce sync.Mutex
	)
	ppcCacheSynced := func() bool {
		ppcHasSyncedOnce.Lock()
		local := ppcHasSynced
		ppcHasSyncedOnce.Unlock()
		if local != nil {
			return local()
		}
		// Informer not yet obtained — try to get it.
		informer, err := mgr.GetCache().GetInformerForKind(
			context.Background(),
			multiarchv1beta1.GroupVersion.WithKind(multiarchv1beta1.PodPlacementConfigKind),
		)
		if err != nil {
			// Transient failure: cache may not be started yet.
			// Return false so apiReader fallback remains active; retry next call.
			setupLog.V(1).Info("PodPlacementConfig informer not yet available; retrying on next call",
				"error", err)
			return false
		}
		// Persist the resolved HasSynced function so future calls skip GetInformerForKind.
		ppcHasSyncedOnce.Lock()
		ppcHasSynced = informer.HasSynced
		ppcHasSyncedOnce.Unlock()
		return informer.HasSynced()
	}

	handler := podplacement.NewPodSchedulingGateMutatingWebHook(ctx, mgr.GetClient(), mgr.GetAPIReader(), ppcCacheSynced, clientset, mgr.GetScheme(),
		recorder, pool)
	mgr.GetWebhookServer().Register("/add-pod-scheduling-gate", &webhook.Admission{Handler: handler})
	return []func(){func() {
		if err := handler.ShutdownEventJobs(30 * time.Second); err != nil {
			setupLog.Error(err, "timed out draining webhook event jobs; outstanding jobs were canceled and joined")
		}
	}, cleanup}, nil
}

func RunPodPlacementConfigWebHook(mgr ctrl.Manager) {
	mgr.GetWebhookServer().Register("/validate-multiarch-openshift-io-v1beta1-podplacementconfig",
		&webhook.Admission{Handler: podplacementconfig.NewPodPlacementConfigWebhook(mgr.GetAPIReader(), mgr.GetScheme())})
}

func RunENoExecEventControllers(ctx context.Context, mgr ctrl.Manager) ([]func(), error) {
	clientset, err := kubernetes.NewForConfig(mgr.GetConfig())
	if err != nil {
		return nil, err
	}
	recorder, cleanup, err := operandevents.NewRecorder(ctx, clientset, mgr.GetScheme(), utils.EnoexecControllerName)
	if err != nil {
		return nil, err
	}
	err = enoexeceventhandler.NewReconciler(
		mgr.GetClient(),
		clientset,
		mgr.GetScheme(),
		recorder,
	).SetupWithManager(mgr)
	return []func(){cleanup}, err
}

func validateFlags() error {
	if !enableOperator && !enableClusterPodPlacementConfigOperandControllers && !enableClusterPodPlacementConfigOperandWebHook && !enableENoExecEventControllers {
		return errors.New("at least one of the following flags must be set: --enable-operator, --enable-ppc-controllers, --enable-ppc-webhook, --enable-enoexec-event-controllers")
	}
	// no more than one of the flags can be set
	if btoi(enableOperator)+btoi(enableClusterPodPlacementConfigOperandControllers)+btoi(enableClusterPodPlacementConfigOperandWebHook)+btoi(enableENoExecEventControllers) > 1 {
		return errors.New("only one of the following flags can be set: --enable-operator, --enable-ppc-controllers, --enable-ppc-webhook, --enable-enoexec-event-controllers")
	}
	if initialLogLevel < 0 || initialLogLevel > 10 {
		return fmt.Errorf("initial-log-level must be in range [0,10], got %d", initialLogLevel)
	}
	return nil
}

func bindFlags() {
	flag.StringVar(&metricsAddr, "metrics-bind-address", ":8080", "The address the metric endpoint binds to.")
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "The address the probe endpoint binds to.")
	flag.BoolVar(&enableLeaderElection, "leader-elect", false,
		"Enable leader election for controller manager. "+
			"Enabling this will ensure there is only one active controller manager.")
	flag.StringVar(&certDir, "cert-dir", "/var/run/manager/tls", "The directory where the TLS certs are stored")
	// TODO: Change the defaults to match a local secret; the OCP specific settings will be provided by the operator
	flag.StringVar(&globalPullSecretNamespace, "global-pull-secret-namespace", "openshift-config", "The namespace where the global pull secret is stored")
	flag.StringVar(&globalPullSecretName, "global-pull-secret-name", "pull-secret", "The name of the global pull secret")
	flag.StringVar(&registryCertificatesConfigMapName, "registry-certificates-configmap-name", "image-registry-certificates", "The name of the configmap that contains the registry certificates")
	flag.BoolVar(&enableClusterPodPlacementConfigOperandWebHook, "enable-ppc-webhook", false, "Enable the pod placement config operand webhook")
	flag.BoolVar(&enableClusterPodPlacementConfigOperandControllers, "enable-ppc-controllers", false, "Enable the pod placement config operand controllers")
	flag.BoolVar(&enableOperator, "enable-operator", false, "Enable the operator")
	flag.BoolVar(&enableCPPCInformer, "enable-cppc-informer", false, "Enable informer for ClusterPodPlacementConfig")
	flag.BoolVar(&enableENoExecEventControllers, "enable-enoexec-event-controllers", false, "Enable the ENoExecEvent controllers")
	// This may be deprecated in the future. It is used to support the current way of setting the log level for operands
	// If operands will start to support a controller that watches the ClusterPodPlacementConfig, this flag may be removed
	// and the log level will be set in the ClusterPodPlacementConfig at runtime (with no need for reconciliation)
	flag.IntVar(&initialLogLevel, "initial-log-level", common.LogVerbosityLevelNormal.ToZapLevelInt(), "Initial log level (0-10). Converted to zap. CRD levels: 0=Normal, 1=Debug, 2=Trace, 3=TraceAll")
	klog.InitFlags(nil)
	flag.Parse()
	// Set the Log Level as AtomicLevel to allow runtime changes
	// Safe to convert: initialLogLevel is validated to be in range [0,10] by validateFlags(),
	// so -initialLogLevel is in range [-10,0] which fits in int8 range [-128,127]
	utils.AtomicLevel = zapuber.NewAtomicLevelAt(zapcore.Level(int8(-initialLogLevel))) // #nosec G115 -- conversion is safe, value validated to be in range [0,10]
	zapLogger := zap.New(zap.Level(utils.AtomicLevel), zap.UseDevMode(false))
	klog.SetLogger(zapLogger)
	ctrllog.SetLogger(zapLogger)
}

func must(err error, msg string, keysAndValues ...interface{}) {
	if err != nil {
		setupLog.Error(err, msg, keysAndValues...)
		os.Exit(1)
	}
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}
