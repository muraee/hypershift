package ignitionpayload

import (
	"context"
	"errors"

	hyperv1 "github.com/openshift/hypershift/api/hypershift/v1beta1"
	"github.com/openshift/hypershift/support/statuspatching"

	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func setPayloadGenerated(cr *hyperv1.IgnitionPayload, observedGen int64) {
	apimeta.SetStatusCondition(&cr.Status.Conditions, metav1.Condition{
		Type: hyperv1.IgnitionPayloadPayloadGeneratedCondition, Status: metav1.ConditionTrue, Reason: hyperv1.AsExpectedReason,
		Message: "payload generated for the current config", ObservedGeneration: observedGen,
	})
}

// generationError is a failure to generate the payload for the processed spec, recorded as
// PayloadGenerated=False with reason.
type generationError struct {
	reason string
	err    error
	// retry returns the error so the reconcile requeues. An invalid config does not retry: only a
	// spec change, which triggers its own reconcile, can fix it.
	retry bool
}

func (e *generationError) Error() string { return e.err.Error() }
func (e *generationError) Unwrap() error { return e.err }

func retryableFailure(reason string, err error) *generationError {
	return &generationError{reason: reason, err: err, retry: true}
}

// recordGenerationFailure records PayloadGenerated=False for the spec generation this reconcile
// processed and returns the error to retry, if any. Recording the observed generation lets a
// consumer that gates its writes on observedGeneration write the spec that fixes the failure (for
// example one that drops a reference to a deleted ConfigMap, or corrects a config the render
// rejects). status.current is left untouched and stays servable.
func (r *Reconciler) recordGenerationFailure(ctx context.Context, p *generatorReconcile, failure *generationError) error {
	patchErr := statuspatching.PatchStatusCondition(ctx, r.Client, p.cr, &p.cr.Status.Conditions, metav1.Condition{
		Type:               hyperv1.IgnitionPayloadPayloadGeneratedCondition,
		Status:             metav1.ConditionFalse,
		Reason:             failure.reason,
		Message:            truncatedConditionMessage(failure),
		ObservedGeneration: p.observedGen,
	})
	switch {
	case !failure.retry:
		return patchErr
	case patchErr != nil:
		return errors.Join(failure.err, patchErr)
	default:
		return failure.err
	}
}

// maxConditionMessageLength bounds a PayloadGenerated failure message, well below the API's 32768
// character limit for a condition message: a render failure can carry a subprocess's full output,
// and a message over the limit would make the API reject the patch, leaving the failure — and the
// spec generation it was processed for — unacknowledged.
const maxConditionMessageLength = 4096

// truncatedConditionMessage returns err's text bounded to maxConditionMessageLength characters. The
// reconcile still returns the full error, so the controller logs it in full.
func truncatedConditionMessage(err error) string {
	const suffix = "... (truncated; see the ignition-payload-controller logs for the full error)"
	msg := []rune(err.Error())
	if len(msg) <= maxConditionMessageLength {
		return string(msg)
	}
	return string(msg[:maxConditionMessageLength-len([]rune(suffix))]) + suffix
}
