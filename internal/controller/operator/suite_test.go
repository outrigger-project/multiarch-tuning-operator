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
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"sigs.k8s.io/kustomize/api/resmap"

	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/klog/v2"

	"sigs.k8s.io/kustomize/api/krusty"
	"sigs.k8s.io/kustomize/kyaml/filesys"

	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/tools/clientcmd/api"
	"k8s.io/utils/clock"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/webhook"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"go.uber.org/zap/zapcore"

	"github.com/openshift/library-go/pkg/operator/events"

	apiv1beta1 "github.com/openshift/multiarch-tuning-operator/api/v1beta1"
	ppc "github.com/openshift/multiarch-tuning-operator/internal/controller/podplacementconfig"
	"github.com/openshift/multiarch-tuning-operator/pkg/e2e"
	testingutils "github.com/openshift/multiarch-tuning-operator/pkg/testing/framework"
	"github.com/openshift/multiarch-tuning-operator/pkg/utils"
	"github.com/openshift/multiarch-tuning-operator/pkg/webhookserver"
	//+kubebuilder:scaffold:imports
)

// These tests use Ginkgo (BDD-style Go testing framework). Refer to
// http://onsi.github.io/ginkgo/ to learn more about Ginkgo.

var (
	cfg       *rest.Config
	k8sClient client.Client
	// enoexecDaemonClient impersonates the enoexec-event-daemon service account, the only identity the
	// ENoExecEvent ValidatingAdmissionPolicy allows to create ENoExecEvents.
	enoexecDaemonClient client.Client
	stopMgr             context.CancelFunc
	mgrStopped          chan struct{}
	testEnv             *envtest.Environment
	ctx                 context.Context
	suiteLog            = ctrl.Log.WithName("setup")
	// simulateMonitoringCheckFailure makes the monitoring availability check of the reconciler fail while set.
	simulateMonitoringCheckFailure atomic.Bool
	// simulateVAPUnavailable makes the ValidatingAdmissionPolicy availability check report the API as absent while set.
	simulateVAPUnavailable atomic.Bool
	// simulateVAPCheckError makes the same check fail with a discovery error while set.
	simulateVAPCheckError atomic.Bool
)

func init() {
	e2e.CommonInit()
}

func TestOperator(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Operator Integration Suite", Label("integration", "operator"))
}

var _ = BeforeAll

var _ = SynchronizedBeforeSuite(func() []byte {
	suiteLog = zap.New(zap.WriteTo(GinkgoWriter), zap.UseDevMode(true), zap.Level(zapcore.Level(-4)))
	ctx = context.TODO()
	logf.SetLogger(suiteLog)
	SetDefaultEventuallyPollingInterval(5 * time.Millisecond)
	SetDefaultEventuallyTimeout(5 * time.Second)
	startTestEnv()
	testingutils.EnsureNamespaces(ctx, k8sClient, "test-namespace")
	runManager()
	kc := testingutils.FromEnvTestConfig(cfg)
	data, err := json.Marshal(kc)
	Expect(err).NotTo(HaveOccurred(), "failed to marshal sharedData")
	return data
}, func(data []byte) {
	suiteLog = zap.New(zap.WriteTo(GinkgoWriter), zap.UseDevMode(true), zap.Level(zapcore.Level(-4)))
	ctx = context.TODO()
	logf.SetLogger(suiteLog)
	SetDefaultEventuallyPollingInterval(5 * time.Millisecond)
	SetDefaultEventuallyTimeout(5 * time.Second)
	var err error
	var kc api.Config
	err = json.Unmarshal(data, &kc)
	Expect(err).NotTo(HaveOccurred(), "failed to unmarshal sharedData")
	// Sync test cluster environment
	ocg := clientcmd.NewDefaultClientConfig(kc, &clientcmd.ConfigOverrides{})
	cfg, err = ocg.ClientConfig()
	Expect(err).NotTo(HaveOccurred())
	Expect(cfg).NotTo(BeNil())

	k8sClient, err = client.New(cfg, client.Options{Scheme: scheme.Scheme})
	Expect(err).NotTo(HaveOccurred())
	Expect(k8sClient).NotTo(BeNil())

	// The ENoExecEvent ValidatingAdmissionPolicy only lets the enoexec-event-daemon service account create
	// ENoExecEvents, so specs that create them impersonate that identity. The system:masters group keeps the
	// impersonated client authorized independently of the RBAC the operator mints.
	daemonCfg := rest.CopyConfig(cfg)
	daemonCfg.Impersonate = rest.ImpersonationConfig{
		UserName: fmt.Sprintf("system:serviceaccount:%s:%s", utils.Namespace(), utils.EnoexecDaemonSet),
		Groups:   []string{"system:masters"},
	}
	enoexecDaemonClient, err = client.New(daemonCfg, client.Options{Scheme: scheme.Scheme})
	Expect(err).NotTo(HaveOccurred())
	Expect(enoexecDaemonClient).NotTo(BeNil())
})

var _ = SynchronizedAfterSuite(func() {}, func() {
	By("tearing down the test environment")
	if stopMgr != nil {
		stopMgr()
	}
	if mgrStopped != nil {
		select {
		case <-mgrStopped:
			suiteLog.Info("Manager stopped successfully")
		case <-time.After(10 * time.Second):
			suiteLog.Error(nil, "Timeout waiting for manager to stop")
		}
	}
	err := testEnv.Stop()
	Expect(err).NotTo(HaveOccurred())
})

func startTestEnv() {
	By("bootstrapping test environment")
	testEnv = &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join("..", "..", "..", "config", "crd", "bases")},
		ErrorIfCRDPathMissing: true,
		BinaryAssetsDirectory: getFirstFoundEnvTestBinaryDir(),
		WebhookInstallOptions: envtest.WebhookInstallOptions{
			Paths: []string{filepath.Join("..", "..", "..", "config", "webhook", "manifests.yaml")},
		},
	}
	var err error
	// cfg is defined in this file globally.
	cfg, err = testEnv.Start()
	Expect(err).NotTo(HaveOccurred())
	Expect(cfg).NotTo(BeNil())

	k8sClient, err = client.New(cfg, client.Options{Scheme: scheme.Scheme})
	Expect(err).NotTo(HaveOccurred())
	Expect(k8sClient).NotTo(BeNil())
	//+kubebuilder:scaffold:scheme

	klog.Info("Applying CRDs to the test environment")
	kustomizer := krusty.MakeKustomizer(krusty.MakeDefaultOptions())
	resMap, err := kustomizer.Run(filesys.MakeFsOnDisk(), filepath.Join("..", "..", "..", "config", "crd"))
	Expect(err).NotTo(HaveOccurred())
	err = applyResources(resMap)
	Expect(err).NotTo(HaveOccurred())
}

func applyResources(resources resmap.ResMap) error {
	// Create a universal decoder for deserializing the resources
	decoder := scheme.Codecs.UniversalDeserializer()
	for _, res := range resources.Resources() {
		raw, err := res.AsYAML()
		Expect(err).NotTo(HaveOccurred())

		if len(raw) == 0 {
			continue // Skip empty resource, continue processing others
		}

		// Decode the resource from the buffer
		obj, _, err := decoder.Decode(raw, nil, nil)
		if err != nil {
			return err
		}

		// Check if the resource already exists
		existingObj := obj.DeepCopyObject().(client.Object)
		err = k8sClient.Get(context.TODO(), client.ObjectKey{
			Name:      existingObj.GetName(),
			Namespace: existingObj.GetNamespace(),
		}, existingObj)

		if err != nil && !errors.IsNotFound(err) {
			// Return error if it's not a "not found" error
			return err
		}
		if err == nil {
			// Resource exists, update it
			obj.(client.Object).SetResourceVersion(existingObj.GetResourceVersion())
			err = k8sClient.Update(ctx, obj.(client.Object))
			if err != nil {
				return err
			}
		} else {
			// Resource does not exist, create it
			err = k8sClient.Create(ctx, obj.(client.Object))
			if err != nil {
				return err
			}
		}
	}

	return nil
}

func runManager() {
	By("Creating the manager")
	webhookServer := webhookserver.WithSecurityHeaders(webhook.NewServer(webhook.Options{
		Port:    testEnv.WebhookInstallOptions.LocalServingPort,
		Host:    testEnv.WebhookInstallOptions.LocalServingHost,
		CertDir: testEnv.WebhookInstallOptions.LocalServingCertDir,
	}))
	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme:                 scheme.Scheme,
		HealthProbeBindAddress: ":4980",
		Logger:                 suiteLog,
		WebhookServer:          webhookServer,
	})
	Expect(err).NotTo(HaveOccurred())

	suiteLog.Info("Manager created")

	clientset := kubernetes.NewForConfigOrDie(cfg)

	By("Setting up ClusterPodPlacementConfig controller")
	// Let specs simulate a failure of the monitoring availability check. monitoringAvailableFunc is replaced once,
	// before the manager starts, so that specs only toggle an atomic flag while the reconciler is running.
	defaultMonitoringAvailableFunc := monitoringAvailableFunc
	monitoringAvailableFunc = func(ctx context.Context, r *ClusterPodPlacementConfigReconciler) (bool, error) {
		if simulateMonitoringCheckFailure.Load() {
			return false, errors.NewServiceUnavailable("simulated monitoring availability check failure")
		}
		return defaultMonitoringAvailableFunc(ctx, r)
	}
	// Same pattern for the ValidatingAdmissionPolicy API availability check.
	defaultVAPAvailableFunc := vapAvailableFunc
	vapAvailableFunc = func(ctx context.Context, r *ClusterPodPlacementConfigReconciler) (bool, error) {
		if simulateVAPUnavailable.Load() {
			return false, nil
		}
		if simulateVAPCheckError.Load() {
			return false, errors.NewServiceUnavailable("simulated ValidatingAdmissionPolicy availability check failure")
		}
		return defaultVAPAvailableFunc(ctx, r)
	}
	ctrlref, err := events.GetControllerReferenceForCurrentPod(context.TODO(), clientset, utils.Namespace(), nil)
	if err != nil {
		suiteLog.Error(err, "unable to get controller reference for current pod (falling back to namespace)")
	}
	Expect((&ClusterPodPlacementConfigReconciler{
		Client:        mgr.GetClient(),
		APIReader:     mgr.GetAPIReader(),
		Scheme:        mgr.GetScheme(),
		ClientSet:     clientset,
		DynamicClient: dynamic.NewForConfigOrDie(cfg),
		Recorder:      events.NewKubeRecorder(clientset.CoreV1().Events(utils.Namespace()), utils.OperatorName, ctrlref, clock.RealClock{}),
	}).SetupWithManager(mgr)).NotTo(HaveOccurred())
	Expect((&apiv1beta1.ClusterPodPlacementConfig{}).SetupWebhookWithManager(mgr)).NotTo(HaveOccurred())

	By("Setting up podplacementconfig validating webhook")
	mgr.GetWebhookServer().Register("/validate-multiarch-openshift-io-v1beta1-podplacementconfig", &webhook.Admission{
		Handler: ppc.NewPodPlacementConfigWebhook(mgr.GetAPIReader(), mgr.GetScheme())})

	err = mgr.AddReadyzCheck("readyz", healthz.Ping)
	Expect(err).NotTo(HaveOccurred())

	By("Starting the manager")
	mgrStopped = make(chan struct{})
	go func() {
		defer close(mgrStopped)
		var mgrCtx context.Context
		mgrCtx, stopMgr = context.WithCancel(ctx)
		err = mgr.Start(mgrCtx)
		Expect(err).NotTo(HaveOccurred())
	}()

	By("Waiting for the manager to be ready...")
	Eventually(func(g Gomega) {
		resp, err := http.Get("http://127.0.0.1:4980/readyz")
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(resp.StatusCode).To(Equal(http.StatusOK))
	}).MustPassRepeatedly(3).Should(
		Succeed(), "manager is not ready yet")
	suiteLog.Info("Manager is ready")
}

// getFirstFoundEnvTestBinaryDir returns the first envtest asset directory under bin/k8s.
// An empty result leaves discovery to KUBEBUILDER_ASSETS, which make unit sets.
func getFirstFoundEnvTestBinaryDir() string {
	basePath := filepath.Join("..", "..", "..", "bin", "k8s")
	entries, err := os.ReadDir(basePath)
	if err != nil {
		return ""
	}
	for _, entry := range entries {
		if entry.IsDir() {
			return filepath.Join(basePath, entry.Name())
		}
	}
	return ""
}
