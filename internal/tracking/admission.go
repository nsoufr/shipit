package tracking

import (
	"cmp"
	"errors"

	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
)

// SelectAndReserve claims the first eligible task in a project by priority,
// creation instant, and task ID as observed in one read snapshot. A paused
// project or an intact snapshot with no eligible task returns zero, false, nil. The
// selected evidence and reservation membership must still match at publication.
func (r *Reservations) SelectAndReserve(owner project.ID, proofs DependencyProofReader) (Reservation, bool, error) {
	return r.selectAndReserve(owner, proofs, nil, nil, false, false, nil)
}

// SelectInvestigation reserves only Backlog and Shaping work. prepare checks
// project prerequisites outside the bbolt snapshot. The original selection
// and capacity conditions are still required when the claim is published.
func (r *Reservations) SelectInvestigation(owner project.ID, proofs DependencyProofReader, prepare func(Task) error) (Reservation, bool, error) {
	return r.selectAndReserve(owner, proofs, investigationPhase, prepare, false, false, nil)
}

// SelectBuild uses the same admission snapshot and limits as investigation.
func (r *Reservations) SelectBuild(owner project.ID, proofs DependencyProofReader, prepare func(Task) error) (Reservation, bool, error) {
	return r.selectAndReserve(owner, proofs, func(phase Phase) bool { return phase == PhaseBuild }, prepare, false, false, nil)
}

// ErrQATaskPrerequisite identifies a verified task-specific gap recorded
// during preparation. QA considers the next task in the current pass.
var ErrQATaskPrerequisite = errors.New("QA task prerequisite unavailable")

func (r *Reservations) SelectQABaseline(owner project.ID, proofs DependencyProofReader, prepare func(Task) error) (Reservation, bool, error) {
	return r.selectAndReserve(owner, proofs, func(phase Phase) bool { return phase == PhaseQA }, prepare, true, false, nil)
}

// SelectQA admits a baseline or its independent correctness review, in task priority order.
func (r *Reservations) SelectQA(owner project.ID, proofs DependencyProofReader, prepare func(Task) error) (Reservation, bool, error) {
	return r.selectAndReserve(owner, proofs, func(phase Phase) bool { return phase == PhaseQA }, prepare, true, true, nil)
}

// SelectQAProcedures selects runnable baseline, correctness and specialized work
// together, preserving priority and fencing the specific selected procedure.
func (r *Reservations) SelectQAProcedures(owner project.ID, proofs DependencyProofReader, prepare func(Task, QASpecializedKind) error) (Reservation, bool, error) {
	return r.selectAndReserve(owner, proofs, func(phase Phase) bool { return phase == PhaseQA }, nil, true, true, prepare)
}

func (r *Reservations) selectAndReserve(owner project.ID, proofs DependencyProofReader, accepts func(Phase) bool, prepare func(Task) error, qa, correctness bool, specialized func(Task, QASpecializedKind) error) (Reservation, bool, error) {
	limits, err := r.limits(owner)
	if err != nil {
		return Reservation{}, false, err
	}
	eligibility := r.local.Eligibility(proofs)
	skipped := make(map[TaskID]bool)
	for {
		var admission reservationAdmission
		err = r.local.db.ReadRecords(func(view store.RecordView) error {
			control, conditions, err := readProjectExecution(view, owner)
			if err != nil || control.State != ExecutionEnabled {
				return err
			}
			filter := accepts
			if accepts != nil {
				_, cfg := r.settings.Flow(owner)
				checked := eligibilityRecords{view: view, conditions: conditions}
				definition, err := effectiveLegacyFlow(&checked, cfg, owner)
				if err != nil {
					return err
				}
				filter = func(phase Phase) bool {
					_, replaced := (FlowView{Definition: definition}).autopilotPhase(string(phase))
					return accepts(phase) && !replaced
				}
				conditions = checked.conditions
			}
			winner, err := eligibility.selectTask(view, control, conditions, filter, qa, correctness, specialized != nil, skipped)
			if err != nil || !winner.Eligible() {
				return err
			}
			admission, err = readReservationAdmission(view, control, winner.Task, winner.conditions, limits)
			admission.specialized = winner.qaSpecialized
			return err
		})
		if err != nil || admission.task.ID == "" {
			return Reservation{}, false, err
		}
		if specialized != nil {
			err = specialized(admission.task, admission.specialized)
		} else if prepare != nil {
			err = prepare(admission.task)
		}
		if err != nil {
			if qa && errors.Is(err, ErrQATaskPrerequisite) {
				skipped[admission.task.ID] = true
				continue
			}
			return Reservation{}, false, err
		}
		claim, err := r.publishAdmission(admission)
		return claim, err == nil, err
	}
}

func (e *ExecutionEligibility) selectTask(view store.RecordView, control ExecutionControl, conditions []store.Condition, accepts func(Phase) bool, qa, correctness, specialized bool, skipped map[TaskID]bool) (EligibilitySnapshot, error) {
	owner := control.ProjectID
	graph, rawGraph, err := readTaskGraph(view, owner)
	if err != nil {
		return EligibilitySnapshot{}, err
	}
	conditions = append(conditions, store.Condition{Namespace: relationshipNamespace, Key: string(owner), Expected: rawGraph})

	// An active delivery owns its task and consumes one slot. Keep the
	// snapshot conditions when selecting a different task for the free slot.
	observed := eligibilityRecords{view: view, conditions: conditions}
	delivery, err := readDeliveryIndex(&observed, deliveryActive, string(owner))
	if err != nil {
		return EligibilitySnapshot{}, err
	}
	conditions = observed.conditions

	namespace, after := taskNamespace(owner), ""
	var winner EligibilitySnapshot
	var head reservationHead
	var seen reservationObservation
	for {
		rows, scanErr := view.Scan(namespace, after, MaxPageSize)
		for _, row := range rows {
			task, err := decodeReservationTask(namespace, row.Key, row.Value)
			if err != nil {
				return EligibilitySnapshot{}, err
			}
			candidate, active, err := e.inspect(view, control, graph, task, row.Value, conditions, correctness && task.Status == StatusRunning)
			if err != nil {
				return EligibilitySnapshot{}, err
			}
			// Each scanned task key is unique and the claim belongs to that task.
			if active.claim.ID != "" {
				head = active.head
				seen.active++
				seen.noteMutation(active.claim.ReservedAt)
			}
			if task.ID != delivery.Subject.Task && !skipped[task.ID] && candidate.Eligible() && (accepts == nil || accepts(task.Phase)) &&
				(!winner.Eligible() || precedesForAdmission(task, winner.Task)) {
				if qa {
					observed := eligibilityRecords{view: view, conditions: candidate.conditions}
					row, err := readLatestQABaseline(&observed, owner, task.ID)
					if err != nil {
						return EligibilitySnapshot{}, err
					}
					held, err := readNativeSession(&observed, owner, task.ID)
					if err != nil {
						return EligibilitySnapshot{}, err
					}
					if task.Status == StatusRunning {
						ready, err := correctnessReady(&observed, task, row)
						if err != nil {
							return EligibilitySnapshot{}, err
						}
						if !ready {
							if !specialized {
								continue
							}
							candidate.qaSpecialized, err = specializedQAReady(&observed, task, row)
							if err != nil {
								return EligibilitySnapshot{}, err
							}
							if candidate.qaSpecialized == "" {
								continue
							}
						}
					} else {
						if row.blocks(task) {
							continue
						}
						review, err := readLatestQAStage(&observed, owner, task.ID, true)
						if err != nil {
							return EligibilitySnapshot{}, err
						}
						if review.RunID != "" && review.Outcome == "" {
							continue
						}
						pending, err := pendingSpecializedQA(&observed, owner, task.ID)
						if err != nil {
							return EligibilitySnapshot{}, err
						}
						if pending {
							continue
						}
					}
					if held != nil && held.Held() {
						continue
					}
					candidate.conditions = observed.conditions
				}
				winner = candidate
			}
		}
		if scanErr != nil || len(rows) < MaxPageSize {
			return winner, cmp.Or(scanErr, seen.validate(head))
		}
		after = rows[len(rows)-1].Key
	}
}

func precedesForAdmission(task, other Task) bool {
	if task.Priority != other.Priority {
		return task.Priority < other.Priority
	}
	if order := task.CreatedAt.Compare(other.CreatedAt); order != 0 {
		return order < 0
	}
	return task.ID < other.ID
}
