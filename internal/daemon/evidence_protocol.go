package daemon

import (
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"math"

	"github.com/contribyard/shipit/internal/tracking"
)

const (
	commentAdd           = "comment.add"
	commentGet           = "comment.get"
	commentList          = "comment.list"
	artifactCreate       = "artifact.create"
	artifactAppend       = "artifact.append"
	artifactGetVersion   = "artifact.get_version"
	artifactList         = "artifact.list"
	artifactListVersions = "artifact.list_versions"
	artifactExport       = "artifact.export"
)

type commentDraft struct {
	taskScope
	tracking.CommentDraft
}

type commentScope struct {
	taskScope
	CommentID tracking.CommentID `json:"comment_id"`
}

type evidencePage struct {
	taskScope
	tracking.PageRequest
}

type artifactScope struct {
	taskScope
	ArtifactID tracking.ArtifactID `json:"artifact_id"`
}

type artifactVersionScope struct {
	artifactScope
	Version uint64 `json:"version"`
}

type artifactPage struct {
	artifactScope
	tracking.PageRequest
}

type artifactUpload struct {
	taskScope
	ArtifactID *tracking.ArtifactID `json:"artifact_id,omitempty"`
	tracking.ArtifactDraft
	Size   *int64 `json:"size"`
	SHA256 string `json:"sha256"`
}

func dispatchComments(ctx context.Context, local *tracking.Local, req request) (any, errorCode) {
	switch req.Method {
	case commentAdd:
		return track(ctx, req.Params, func(p commentDraft) (tracking.Comment, error) {
			return local.AddComment(p.ProjectID, p.TaskID, p.CommentDraft)
		})
	case commentGet:
		return track(ctx, req.Params, func(p commentScope) (tracking.Comment, error) {
			return local.GetComment(p.ProjectID, p.TaskID, p.CommentID)
		})
	case commentList:
		return track(ctx, req.Params, func(p evidencePage) (tracking.Page[tracking.Comment], error) {
			return local.ListComments(p.ProjectID, p.TaskID, p.PageRequest)
		})
	default:
		return nil, codeUnknownMethod
	}
}

func isArtifactMethod(method string) bool {
	switch method {
	case artifactCreate, artifactAppend, artifactGetVersion, artifactList, artifactListVersions, artifactExport:
		return true
	default:
		return false
	}
}

func dispatchArtifactMetadata(ctx context.Context, artifacts *tracking.Artifacts, req request) (any, errorCode) {
	switch req.Method {
	case artifactGetVersion:
		return track(ctx, req.Params, func(p artifactVersionScope) (tracking.ArtifactVersion, error) {
			return artifacts.GetArtifactVersion(p.ProjectID, p.TaskID, p.ArtifactID, p.Version)
		})
	case artifactList:
		return track(ctx, req.Params, func(p evidencePage) (tracking.Page[tracking.ArtifactVersion], error) {
			return artifacts.ListArtifacts(p.ProjectID, p.TaskID, p.PageRequest)
		})
	default: // artifactListVersions
		return track(ctx, req.Params, func(p artifactPage) (tracking.Page[tracking.ArtifactVersion], error) {
			return artifacts.ListArtifactVersions(p.ProjectID, p.TaskID, p.ArtifactID, p.PageRequest)
		})
	}
}

var evidenceProvenanceDecoder = json.WithUnmarshalers(json.UnmarshalFunc(decodeEvidenceProvenance))

func decodeEvidenceProvenance(data []byte, p *tracking.Provenance) error {
	type fields tracking.Provenance
	if !validParams(jsontext.Value(data)) {
		return ErrProtocol
	}
	return json.Unmarshal(data, (*fields)(p), json.RejectUnknownMembers(true))
}

func decodeCommentResult(data []byte, c *tracking.Comment) error {
	type fields tracking.Comment
	if !validParams(jsontext.Value(data)) {
		return ErrProtocol
	}
	return json.Unmarshal(data, (*fields)(c), json.RejectUnknownMembers(true), evidenceProvenanceDecoder)
}

func decodeArtifactResult(data []byte, v *tracking.ArtifactVersion) error {
	type fields tracking.ArtifactVersion
	var reply struct {
		fields
		Size *int64 `json:"size"`
	}
	if json.Unmarshal(data, &reply, json.RejectUnknownMembers(true), evidenceProvenanceDecoder) != nil || reply.Size == nil {
		return ErrProtocol
	}
	*v = tracking.ArtifactVersion(reply.fields)
	v.Size = *reply.Size
	return nil
}

func consecutiveVersions(limit int, cursor string, validItem func(tracking.ArtifactVersion) bool) func(tracking.Page[tracking.ArtifactVersion]) bool {
	return func(page tracking.Page[tracking.ArtifactVersion]) bool {
		items := page.Items
		if len(items) > limit || page.NextCursor != "" && (len(items) != limit || page.NextCursor == cursor) {
			return false
		}
		if len(items) == 0 {
			return cursor != ""
		}
		if (items[0].Version == 1) != (cursor == "") ||
			page.NextCursor != "" && items[len(items)-1].Version == math.MaxUint64 {
			return false
		}
		for i, item := range items {
			if !validItem(item) {
				return false
			}
			if i > 0 {
				previous := items[i-1]
				if !updatedRevision(previous.Version, item.Version) || item.RecordedAt.Before(previous.RecordedAt) {
					return false
				}
			}
		}
		return true
	}
}
