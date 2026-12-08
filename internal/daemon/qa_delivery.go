package daemon

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/scm"
	"github.com/contribyard/shipit/internal/scm/publication"
	"github.com/contribyard/shipit/internal/store"
	"github.com/contribyard/shipit/internal/tracking"
)

const qaDeliveryDelay = time.Minute

func (w qaBaselineWorker) deliverQAVerdicts(ctx context.Context, settings config.Config) error {
	local := w.runner.resources.local
	for cursor := ""; ctx.Err() == nil; {
		page, err := local.ListQAVerdicts(tracking.PageRequest{Cursor: cursor})
		if err != nil {
			return err
		}
		for _, verdict := range page.Items {
			if err := w.deliverQA(ctx, settings, verdict, scm.PublishReport); err != nil {
				return err
			}
			if verdict.Outcome == tracking.QAVerdictPass {
				if err := w.deliverQA(ctx, settings, verdict, scm.PublishReview); err != nil {
					return err
				}
			}
		}
		if cursor = page.NextCursor; cursor == "" {
			return nil
		}
	}
	return ctx.Err()
}

func (w qaBaselineWorker) deliverQA(ctx context.Context, settings config.Config, verdict tracking.QAVerdict, kind scm.PublicationKind) error {
	return w.deliverQAAt(ctx, settings, verdict, kind, time.Now().UTC())
}

func (w qaBaselineWorker) deliverQAAt(ctx context.Context, settings config.Config, verdict tracking.QAVerdict,
	kind scm.PublicationKind, now time.Time) error {
	local := w.runner.resources.local
	intent := verdict.Publication(kind)
	prior, err := local.GetQADelivery(intent.ID)
	if err != nil {
		return err
	}
	if prior.Blocked || now.Before(prior.RetryAt) || prior.Result.Status == publication.Confirmed {
		return local.NoticeQADelivery(verdict, intent, prior)
	}
	var intakeAuthority error
	if !prior.Dispatched {
		control, err := local.GetProjectExecution(intent.Project)
		if err != nil || control.State != tracking.ExecutionEnabled {
			return err
		}
		if verdict.Outcome == tracking.QAVerdictPass {
			intakeAuthority = local.CheckQAIntakeDelivery(verdict)
			if intakeAuthority != nil && !errors.Is(intakeAuthority, tracking.ErrQASourceChanged) {
				return intakeAuthority
			}
		}
	}
	binding, bound := settings.BuildBinding(intent.Project)
	upstream, connectionErr := w.connectBuild(binding)
	var next tracking.QADelivery
	switch {
	case intakeAuthority != nil:
		next = qaUndispatchedDelivery(intakeAuthority, now)
	case verdict.Scope == (scm.PublicationScope{}):
		next = tracking.QADelivery{Blocked: true, Reason: "No trusted upstream credentials were pinned for the original verdict."}
	case !bound || binding.Repository != intent.Pull.Repository || binding.TokenEnv != verdict.TokenEnv ||
		connectionErr != nil || upstream.publisher.Scope() != verdict.Scope || strings.Contains(intent.Body, upstream.token):
		next = prior
		next.Reason = "The pinned upstream or credential reference is unavailable."
		next.RetryAt = now.Add(qaDeliveryDelay)
	default:
		next, prior, err = w.sendQAVerdict(ctx, verdict, intent, upstream, prior, now)
		if err != nil {
			return err
		}
	}
	if err := local.RecordQADelivery(verdict, intent, prior, next); err != nil {
		return err
	}
	return local.NoticeQADelivery(verdict, intent, next)
}

func (w qaBaselineWorker) sendQAVerdict(ctx context.Context, verdict tracking.QAVerdict, intent scm.Publication,
	upstream buildConnection, prior tracking.QADelivery, now time.Time) (tracking.QADelivery, tracking.QADelivery, error) {
	local := w.runner.resources.local
	service := publication.New(w.db, upstream.publisher)
	var result publication.Result
	var remoteErr error
	if !prior.Dispatched {
		result, remoteErr = service.PublishWithDispatch(ctx, intent, func(conditions []store.Condition,
			changes []store.Change, events []store.NewEvent) error {
			return local.CommitQADispatch(verdict, intent, prior, conditions, changes, events)
		})
		current, err := local.GetQADelivery(intent.ID)
		if err != nil {
			return prior, prior, err
		}
		prior = current
		if !prior.Dispatched {
			switch {
			case errors.Is(remoteErr, tracking.ErrQASourceChanged):
				return qaUndispatchedDelivery(remoteErr, now), prior, nil
			case errors.Is(remoteErr, tracking.ErrQADeliveryPaused), errors.Is(remoteErr, store.ErrConflict),
				errors.Is(remoteErr, tracking.ErrConflict):
				return prior, prior, nil
			case ctx.Err() != nil, errors.Is(remoteErr, store.ErrCorrupt), errors.Is(remoteErr, publication.ErrIntentConflict):
				return prior, prior, remoteErr
			default:
				return qaUndispatchedDelivery(remoteErr, now), prior, nil
			}
		}
	}
	next := tracking.QADelivery{Dispatched: true, Result: result}
	if result.Status != publication.Confirmed {
		reconciled, readErr := service.Reconcile(ctx, intent)
		next.Result = reconciled
		if reconciled.Status != publication.Confirmed {
			if reconciled.ID == "" || reconciled.Status != publication.Uncertain {
				next.Result = prior.Result
			}
			next.Reason = "The remote write remains uncertain. " + qaPublicationReason(errors.Join(remoteErr, readErr))
			next.RetryAt = now.Add(qaDeliveryDelay)
		}
	}
	return next, prior, nil
}

func qaUndispatchedDelivery(err error, now time.Time) tracking.QADelivery {
	reason := qaPublicationReason(err)
	var provider *scm.Error
	if errors.Is(err, tracking.ErrQASourceChanged) {
		return tracking.QADelivery{Blocked: true, Reason: tracking.QASourceChangedReason}
	}
	if errors.Is(err, tracking.ErrQADeliveryRevoked) {
		return tracking.QADelivery{Blocked: true, Reason: "Local task or review authority changed before dispatch."}
	}
	if errors.As(err, &provider) && (provider.Kind == scm.Incoherent || provider.Operation == "QA peer approval eligibility") {
		return tracking.QADelivery{Blocked: true, Reason: reason}
	}
	return tracking.QADelivery{Reason: reason, RetryAt: now.Add(qaDeliveryDelay)}
}

func qaPublicationReason(err error) string {
	var provider *scm.Error
	if errors.As(err, &provider) {
		if provider.Kind == scm.Permission && provider.Operation == "QA peer approval eligibility" {
			return "Peer approval is unavailable because the PR author is the publishing actor or the author is unknown."
		}
		return "GitHub reported " + string(provider.Kind) + "."
	}
	return "No verified provider receipt is available."
}
