package daemon

import (
	"encoding/json/jsontext"
	json "encoding/json/v2"

	"github.com/contribyard/shipit/internal/tracking"
)

var workflowSubjectDecoders = json.JoinUnmarshalers(
	json.UnmarshalFunc(decodePlanSubject),
	json.UnmarshalFunc(decodePRSubject),
)

func decodePlanSubject(data []byte, plan *tracking.PlanVersion) error {
	type fields tracking.PlanVersion
	if json.Unmarshal(data, (*fields)(plan), json.RejectUnknownMembers(true)) != nil ||
		*plan == (tracking.PlanVersion{}) || !plan.Valid() {
		return ErrProtocol
	}
	return nil
}

func decodePRSubject(data []byte, pr *tracking.PRRevision) error {
	type fields tracking.PRRevision
	if json.Unmarshal(data, (*fields)(pr), json.RejectUnknownMembers(true)) != nil ||
		*pr == (tracking.PRRevision{}) || !pr.Valid() {
		return ErrProtocol
	}
	return nil
}

func decodeHumanDecision(data []byte, decision *tracking.HumanDecision) error {
	type fields tracking.HumanDecision
	return decodeWorkflowRecord(data, (*fields)(decision), workflowSubjectDecoders)
}

func decodeDecisionReceipt(data []byte, receipt *DecisionReceipt) error {
	type fields DecisionReceipt
	records := json.JoinUnmarshalers(json.UnmarshalFunc(decodeTaskResult), json.UnmarshalFunc(decodeHumanDecision))
	return decodeWorkflowRecord(data, (*fields)(receipt), records)
}

func decodeSplitReceipt(data []byte, receipt *tracking.SplitReceipt) error {
	type fields tracking.SplitReceipt
	records := json.JoinUnmarshalers(json.UnmarshalFunc(decodeTaskResult), relationshipIDDecoder)
	return decodeWorkflowRecord(data, (*fields)(receipt), records)
}

var relationshipIDDecoder = json.UnmarshalFunc(decodeRelationshipID)

func decodeRelationshipID(data []byte, id *tracking.TaskID) error {
	if json.Unmarshal(data, (*string)(id)) != nil || !id.Valid() {
		return ErrProtocol
	}
	return nil
}

func decodeRelationshipSnapshot(data []byte, graph *RelationshipSnapshot) error {
	type fields RelationshipSnapshot
	return decodeWorkflowRecord(data, (*fields)(graph), relationshipIDDecoder)
}

func decodeRelationshipChange(data []byte, change *RelationshipChange) error {
	type fields RelationshipChange
	return decodeWorkflowRecord(data, (*fields)(change), relationshipIDDecoder)
}

func decodeWorkflowRecord(data []byte, result any, decoders *json.Unmarshalers) error {
	if !validParams(jsontext.Value(data)) {
		return ErrProtocol
	}
	return json.Unmarshal(data, result, json.RejectUnknownMembers(true), json.WithUnmarshalers(decoders))
}
