package ignitionpayload

import (
	"context"
	"errors"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/support/statuspatching"

	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	ctrl "sigs.k8s.io/controller-runtime"
)

func setPayloadGenerated(cr *hyperv1.IgnitionPayload, observedGen int64) {
	apimeta.SetStatusCondition(&cr.Status.Conditions, metav1.Condition{
		Type: hyperv1.IgnitionPayloadPayloadGeneratedCondition, Status: metav1.ConditionTrue, Reason: hyperv1.AsExpectedReason,
		Message: "payload generated for the current config", ObservedGeneration: observedGen,
	})
}

// generationFailed records PayloadGenerated=False with reason for a failure to generate the payload
// for the spec generation this reconcile processed, then returns err so the reconcile requeues. It
// covers input failures (InputsUnavailable: a referenced object that does not exist yet, a release
// lookup failure, a missing HostedControlPlane), render failures (RenderFailed: the MCO rejects
// content validation accepted), and a new generation's userData Secret that cannot be written
// (UserDataUnavailable). Recording the observed generation lets a consumer that gates its
// writes on observedGeneration write the spec that fixes the failure (e.g. one that drops a reference
// to a deleted ConfigMap, or corrects a config the render rejects); status.current is left untouched
// and stays servable.
func (r *Reconciler) generationFailed(ctx context.Context, cr *hyperv1.IgnitionPayload, observedGen int64, reason string, err error) (ctrl.Result, error) {
	if patchErr := statuspatching.PatchStatusCondition(ctx, r.Client, cr, &cr.Status.Conditions, metav1.Condition{
		Type:               hyperv1.IgnitionPayloadPayloadGeneratedCondition,
		Status:             metav1.ConditionFalse,
		Reason:             reason,
		Message:            conditionMessage(err),
		ObservedGeneration: observedGen,
	}); patchErr != nil {
		return ctrl.Result{}, errors.Join(err, patchErr)
	}
	return ctrl.Result{}, err
}

// maxConditionMessageLength bounds a PayloadGenerated failure message, well below the API's 32768
// character limit for a condition message: a render failure can carry a subprocess's full output,
// and a message over the limit would make the API reject the patch, leaving the failure — and the
// spec generation it was processed for — unacknowledged.
const maxConditionMessageLength = 4096

// conditionMessage returns err's text bounded to maxConditionMessageLength characters. The
// reconcile still returns the full error, so the controller logs it in full.
func conditionMessage(err error) string {
	const suffix = "... (truncated; see the ignition-payload-controller logs for the full error)"
	msg := []rune(err.Error())
	if len(msg) <= maxConditionMessageLength {
		return string(msg)
	}
	return string(msg[:maxConditionMessageLength-len([]rune(suffix))]) + suffix
}
