package operator

import (
	"fmt"
	"reflect"
	"slices"
	"testing"

	admissionv1 "k8s.io/api/admissionregistration/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/openshift/multiarch-tuning-operator/api/v1beta1"
	"github.com/openshift/multiarch-tuning-operator/pkg/utils"
)

func TestBuildValidatingAdmissionPolicy(t *testing.T) {
	vap := buildValidatingAdmissionPolicy()

	if vap.Name != utils.EnoexecVAPName {
		t.Errorf("name = %q, want %q", vap.Name, utils.EnoexecVAPName)
	}
	// TypeMeta is required for the apply path to resolve the GroupKind and skip unchanged objects.
	if vap.APIVersion != admissionv1.SchemeGroupVersion.String() || vap.Kind != ValidatingAdmissionPolicyKind {
		t.Errorf("typeMeta = %q/%q, want %q/%q", vap.APIVersion, vap.Kind,
			admissionv1.SchemeGroupVersion.String(), ValidatingAdmissionPolicyKind)
	}

	if vap.Spec.MatchConstraints == nil {
		t.Fatal("matchConstraints is nil")
	}
	// CREATE only: the handler marks events as error through updates, as a different service account.
	wantRule := admissionv1.NamedRuleWithOperations{
		RuleWithOperations: admissionv1.RuleWithOperations{
			Operations: []admissionv1.OperationType{admissionv1.Create},
			Rule: admissionv1.Rule{
				APIGroups:   []string{"multiarch.openshift.io"},
				APIVersions: []string{"*"},
				Resources:   []string{"enoexecevents"},
				Scope:       utils.NewPtr(admissionv1.AllScopes),
			},
		},
	}
	if rules := vap.Spec.MatchConstraints.ResourceRules; len(rules) != 1 || !reflect.DeepEqual(rules[0], wantRule) {
		t.Errorf("resourceRules = %+v, want exactly [%+v]", rules, wantRule)
	}

	if vap.Spec.FailurePolicy == nil || *vap.Spec.FailurePolicy != admissionv1.Fail {
		t.Errorf("failurePolicy = %v, want %q", vap.Spec.FailurePolicy, admissionv1.Fail)
	}

	// The apiserver defaults these, so the builder sets them explicitly: the built object must equal the stored
	// one, or the apply path rewrites the policy on every reconcile.
	if mp := vap.Spec.MatchConstraints.MatchPolicy; mp == nil || *mp != admissionv1.Equivalent {
		t.Errorf("matchPolicy = %v, want %q", mp, admissionv1.Equivalent)
	}

	// utils.Namespace() is read from NAMESPACE at process init, so the expected
	// username is derived from it rather than from a hardcoded namespace.
	wantExpression := fmt.Sprintf(`request.userInfo.username == "system:serviceaccount:%s:%s"`,
		utils.Namespace(), utils.EnoexecDaemonSet)
	// Denied creates must say who is allowed, otherwise the 403 gives no pointer to the cause.
	wantMessage := fmt.Sprintf("only the %s service account may create ENoExecEvents", utils.EnoexecDaemonSet)

	if len(vap.Spec.Validations) != 1 {
		t.Fatalf("validations = %+v, want exactly one", vap.Spec.Validations)
	}
	validation := vap.Spec.Validations[0]
	if validation.Expression != wantExpression {
		t.Errorf("validations[0].expression = %q, want %q", validation.Expression, wantExpression)
	}
	if validation.Message != wantMessage {
		t.Errorf("validations[0].message = %q, want %q", validation.Message, wantMessage)
	}
	// Validation.Reason is a closed enum: only Forbidden, Invalid and RequestEntityTooLarge are
	// accepted by the API server, and a rejected value makes the whole policy fail to create.
	if validation.Reason == nil || *validation.Reason != metav1.StatusReasonForbidden {
		t.Errorf("validations[0].reason = %v, want %q", validation.Reason, metav1.StatusReasonForbidden)
	}
	if len(vap.Spec.AuditAnnotations) != 0 {
		t.Errorf("auditAnnotations = %+v, want empty", vap.Spec.AuditAnnotations)
	}
	// Empty selectors (the apiserver default) and no exclusions: anything non-empty could take the CREATE-only
	// rule out of scope.
	for name, selector := range map[string]*metav1.LabelSelector{
		"namespaceSelector": vap.Spec.MatchConstraints.NamespaceSelector,
		"objectSelector":    vap.Spec.MatchConstraints.ObjectSelector,
	} {
		if selector == nil {
			t.Errorf("%s = nil, want an empty selector", name)
			continue
		}
		if len(selector.MatchLabels) != 0 || len(selector.MatchExpressions) != 0 {
			t.Errorf("%s = %+v, want an empty selector", name, selector)
		}
	}
	if len(vap.Spec.MatchConstraints.ExcludeResourceRules) != 0 {
		t.Errorf("excludeResourceRules = %+v, want empty", vap.Spec.MatchConstraints.ExcludeResourceRules)
	}
}

func TestBuildValidatingAdmissionPolicyBinding(t *testing.T) {
	binding := buildValidatingAdmissionPolicyBinding()

	if binding.Name != utils.EnoexecVAPName {
		t.Errorf("name = %q, want %q", binding.Name, utils.EnoexecVAPName)
	}
	if binding.APIVersion != admissionv1.SchemeGroupVersion.String() || binding.Kind != ValidatingAdmissionPolicyBindingKind {
		t.Errorf("typeMeta = %q/%q, want %q/%q", binding.APIVersion, binding.Kind,
			admissionv1.SchemeGroupVersion.String(), ValidatingAdmissionPolicyBindingKind)
	}
	if binding.Spec.PolicyName != utils.EnoexecVAPName {
		t.Errorf("policyName = %q, want %q", binding.Spec.PolicyName, utils.EnoexecVAPName)
	}
	if want := []admissionv1.ValidationAction{admissionv1.Deny}; !reflect.DeepEqual(binding.Spec.ValidationActions, want) {
		t.Errorf("validationActions = %+v, want %+v", binding.Spec.ValidationActions, want)
	}
	// No namespaceSelector: the policy covers all namespaces; events created outside the
	// operator namespace are already ignored by the handler.
	if binding.Spec.MatchResources != nil {
		t.Errorf("matchResources = %+v, want nil", binding.Spec.MatchResources)
	}
}

func TestBuildRoleENoExecEventControllerDoesNotCreateEvents(t *testing.T) {
	role := buildRoleENoExecEventController()

	for _, rule := range role.Rules {
		for _, resource := range rule.Resources {
			if resource != v1beta1.ENoExecEventResource {
				continue
			}
			// The ENoExecEvent ValidatingAdmissionPolicy only allows the daemon service account to create
			// events: granting CREATE here would be dead RBAC.
			if slices.Contains(rule.Verbs, CREATE) {
				t.Errorf("rule for %s grants %q, want it absent", resource, CREATE)
			}
			if !slices.Contains(rule.Verbs, UPDATE) {
				t.Errorf("rule for %s grants %v, want %q (the handler marks events as errored)", resource, rule.Verbs, UPDATE)
			}
		}
	}
}
