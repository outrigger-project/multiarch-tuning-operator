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

package v1beta1

import (
	"context"
	"errors"
	"fmt"

	"github.com/openshift/multiarch-tuning-operator/api/common"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	"github.com/openshift/multiarch-tuning-operator/pkg/utils"
)

// +kubebuilder:webhook:path=/validate-multiarch-openshift-io-v1beta1-clusterpodplacementconfig,mutating=false,failurePolicy=fail,sideEffects=None,groups=multiarch.openshift.io,resources=clusterpodplacementconfigs,verbs=create;update;delete,versions=v1beta1,name=validate-clusterpodplacementconfig.multiarch.openshift.io,admissionReviewVersions=v1
// +kubebuilder:webhook:path=/mutate-multiarch-openshift-io-v1beta1-clusterpodplacementconfig,mutating=true,failurePolicy=fail,sideEffects=None,groups=multiarch.openshift.io,resources=clusterpodplacementconfigs,verbs=create,versions=v1beta1,name=mutate-clusterpodplacementconfig.multiarch.openshift.io,admissionReviewVersions=v1

func (c *ClusterPodPlacementConfig) SetupWebhookWithManager(mgr ctrl.Manager) error {
	return ctrl.NewWebhookManagedBy(mgr, &ClusterPodPlacementConfig{}).
		WithDefaulter(&ClusterPodPlacementConfigDefaulter{}).
		WithValidator(&ClusterPodPlacementConfigValidator{
			Client:    mgr.GetClient(),
			APIReader: mgr.GetAPIReader(),
		}).
		Complete()
}

// ClusterPodPlacementConfigDefaulter protects cleanup before the object is persisted.
// +kubebuilder:object:generate=false
type ClusterPodPlacementConfigDefaulter struct{}

func (*ClusterPodPlacementConfigDefaulter) Default(_ context.Context, cppc *ClusterPodPlacementConfig) error {
	// Adding this only in reconciliation can race a DELETE that already read an unprotected object.
	controllerutil.AddFinalizer(cppc, utils.PodPlacementFinalizerName)
	return nil
}

// ClusterPodPlacementConfigValidator validates ClusterPodPlacementConfig resources
// +kubebuilder:object:generate=false
type ClusterPodPlacementConfigValidator struct {
	Client    client.Client
	APIReader client.Reader
}

func (v *ClusterPodPlacementConfigValidator) ValidateCreate(ctx context.Context, obj *ClusterPodPlacementConfig) (warnings admission.Warnings, err error) {
	return v.validate(obj)
}

func (v *ClusterPodPlacementConfigValidator) ValidateUpdate(ctx context.Context, oldObj, newObj *ClusterPodPlacementConfig) (warnings admission.Warnings, err error) {
	return v.validate(newObj)
}

func (v *ClusterPodPlacementConfigValidator) ValidateDelete(ctx context.Context, obj *ClusterPodPlacementConfig) (warnings admission.Warnings, err error) {
	// Check if any local PodPlacementConfig exists. If exists, deny deletion of ClusterPodPlacementConfig.
	existingPPCs := &PodPlacementConfigList{}
	if err := v.Client.List(ctx, existingPPCs); err != nil {
		return nil, fmt.Errorf("failed to list existing PodPlacementConfigs: %w", err)
	}
	// Confirm an empty cache result before allowing irreversible deletion.
	if len(existingPPCs.Items) == 0 {
		if err := v.APIReader.List(ctx, existingPPCs); err != nil {
			return nil, fmt.Errorf("failed to list existing PodPlacementConfigs from API server: %w", err)
		}
	}
	if len(existingPPCs.Items) != 0 {
		return nil, fmt.Errorf("cannot delete ClusterPodPlacementConfig while local PodPlacementConfigs still exist")
	}
	return nil, nil
}

func (v *ClusterPodPlacementConfigValidator) validate(cppc *ClusterPodPlacementConfig) (warnings admission.Warnings, err error) {
	if cppc.Name != common.SingletonResourceObjectName {
		return nil, fmt.Errorf("ClusterPodPlacementConfig must be named %q", common.SingletonResourceObjectName)
	}
	if cppc.Spec.Plugins == nil || cppc.Spec.Plugins.NodeAffinityScoring == nil {
		return nil, nil
	}
	// Verify unique Architecture terms
	platforms := make(map[string]struct{})
	for _, term := range cppc.Spec.Plugins.NodeAffinityScoring.Platforms {
		if _, ok := platforms[term.Architecture]; ok {
			return nil, errors.New("duplicate architecture in the .spec.plugins.nodeAffinityScoring.platforms list")
		}
		platforms[term.Architecture] = struct{}{}
	}
	return nil, nil
}
