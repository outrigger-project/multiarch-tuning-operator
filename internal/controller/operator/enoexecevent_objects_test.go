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
			},
		},
	}
	if rules := vap.Spec.MatchConstraints.ResourceRules; len(rules) != 1 || !reflect.DeepEqual(rules[0], wantRule) {
		t.Errorf("resourceRules = %+v, want exactly [%+v]", rules, wantRule)
	}

	if vap.Spec.FailurePolicy == nil || *vap.Spec.FailurePolicy != admissionv1.Fail {
		t.Errorf("failurePolicy = %v, want %q", vap.Spec.FailurePolicy, admissionv1.Fail)
	}

	// utils.Namespace() is read from NAMESPACE at process init, so the expected
	// username is derived from it rather than from a hardcoded namespace.
	wantExpression := fmt.Sprintf(`request.userInfo.username == "system:serviceaccount:%s:%s"`,
		utils.Namespace(), utils.EnoexecDaemonSet)
	// Denied creates must say who is allowed, otherwise the 403 gives no pointer to the cause.
	const wantMessage = "only the enoexec-event-daemon service account may create ENoExecEvents"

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
	// No selectors and no exclusions: a stray selector could take the CREATE-only rule out of scope.
	if vap.Spec.MatchConstraints.NamespaceSelector != nil {
		t.Errorf("namespaceSelector = %+v, want nil", vap.Spec.MatchConstraints.NamespaceSelector)
	}
	if vap.Spec.MatchConstraints.ObjectSelector != nil {
		t.Errorf("objectSelector = %+v, want nil", vap.Spec.MatchConstraints.ObjectSelector)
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
