package daemon

import (
	"bufio"
	"context"
	json "encoding/json/v2"
	"errors"
	"io"
	"time"

	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/tracking"
)

func (c Client) AddComment(ctx context.Context, owner project.ID, task tracking.TaskID, draft tracking.CommentDraft) (tracking.Comment, error) {
	p := commentDraft{taskScope{projectScope{owner}, task}, draft}
	valid := func(comment tracking.Comment) bool {
		return p.matchesComment(comment) && comment.Body == draft.Body && comment.Provenance == draft.Provenance.Normalized()
	}
	return callTracking(ctx, c, commentAdd, p, valid, true)
}

func (c Client) GetComment(ctx context.Context, owner project.ID, task tracking.TaskID, id tracking.CommentID) (tracking.Comment, error) {
	p := commentScope{taskScope{projectScope{owner}, task}, id}
	valid := func(comment tracking.Comment) bool { return p.matchesComment(comment) && comment.ID == id }
	return callTracking(ctx, c, commentGet, p, valid, false)
}

func (c Client) ListComments(ctx context.Context, owner project.ID, task tracking.TaskID, page tracking.PageRequest) (tracking.Page[tracking.Comment], error) {
	limit, err := page.EffectiveLimit()
	p := evidencePage{taskScope{projectScope{owner}, task}, page}
	if err != nil || !p.valid() {
		return tracking.Page[tracking.Comment]{}, tracking.ErrInvalid
	}
	valid := validPageResult(limit, page.Cursor, p.matchesComment, func(v tracking.Comment) tracking.CommentID { return v.ID })
	return callTracking(ctx, c, commentList, p, valid, false)
}

func (c Client) GetArtifactVersion(ctx context.Context, owner project.ID, task tracking.TaskID, id tracking.ArtifactID, version uint64) (tracking.ArtifactVersion, error) {
	p := artifactVersionScope{artifactScope{taskScope{projectScope{owner}, task}, id}, version}
	return callTracking(ctx, c, artifactGetVersion, p, p.matchesVersion, false)
}

func (c Client) ListArtifacts(ctx context.Context, owner project.ID, task tracking.TaskID, page tracking.PageRequest) (tracking.Page[tracking.ArtifactVersion], error) {
	limit, err := page.EffectiveLimit()
	p := evidencePage{taskScope{projectScope{owner}, task}, page}
	if err != nil || !p.valid() {
		return tracking.Page[tracking.ArtifactVersion]{}, tracking.ErrInvalid
	}
	valid := validPageResult(limit, page.Cursor, p.matchesArtifact, func(v tracking.ArtifactVersion) tracking.ArtifactID { return v.ID })
	return callTracking(ctx, c, artifactList, p, valid, false)
}

func (c Client) ListArtifactVersions(ctx context.Context, owner project.ID, task tracking.TaskID, id tracking.ArtifactID, page tracking.PageRequest) (tracking.Page[tracking.ArtifactVersion], error) {
	limit, err := page.EffectiveLimit()
	p := artifactPage{artifactScope{taskScope{projectScope{owner}, task}, id}, page}
	if err != nil || !p.valid() || !id.Valid() {
		return tracking.Page[tracking.ArtifactVersion]{}, tracking.ErrInvalid
	}
	return callTracking(ctx, c, artifactListVersions, p, consecutiveVersions(limit, page.Cursor, p.matchesID), false)
}

// CreateArtifact uploads one complete body and returns its immutable version 1.
func (c Client) CreateArtifact(ctx context.Context, owner project.ID, task tracking.TaskID, draft tracking.ArtifactDraft, content ArtifactContent, body io.Reader) (tracking.ArtifactVersion, error) {
	return c.writeArtifact(ctx, artifactCreate, artifactUpload{taskScope{projectScope{owner}, task}, nil, draft, &content.Size, content.SHA256}, content, body)
}

// AppendArtifact uploads one complete new version under the requested ID.
func (c Client) AppendArtifact(ctx context.Context, owner project.ID, task tracking.TaskID, id tracking.ArtifactID, draft tracking.ArtifactDraft, content ArtifactContent, body io.Reader) (tracking.ArtifactVersion, error) {
	return c.writeArtifact(ctx, artifactAppend, artifactUpload{taskScope{projectScope{owner}, task}, &id, draft, &content.Size, content.SHA256}, content, body)
}

func (p taskScope) valid() bool {
	return p.ProjectID.Valid() && p.TaskID.Valid()
}

func (p taskScope) matchesComment(c tracking.Comment) bool {
	return c.Valid() && c.ProjectID == p.ProjectID && c.TaskID == p.TaskID
}

func (p taskScope) matchesArtifact(v tracking.ArtifactVersion) bool {
	return v.Valid() && v.ProjectID == p.ProjectID && v.TaskID == p.TaskID
}

func (p artifactScope) matchesID(v tracking.ArtifactVersion) bool {
	return p.matchesArtifact(v) && v.ID == p.ArtifactID
}

func (p artifactVersionScope) matchesVersion(v tracking.ArtifactVersion) bool {
	return p.matchesID(v) && v.Version == p.Version
}

func (p artifactUpload) matchesUpload(v tracking.ArtifactVersion) bool {
	return p.matchesArtifact(v) && v.Title == p.Title && v.Provenance == p.Provenance.Normalized() &&
		v.Size == *p.Size && v.SHA256 == p.SHA256 &&
		(p.ArtifactID == nil && v.Version == 1 || p.ArtifactID != nil && v.ID == *p.ArtifactID && v.Version > 1)
}

func (c Client) writeArtifact(ctx context.Context, method string, params artifactUpload, manifest ArtifactContent, source io.Reader) (tracking.ArtifactVersion, error) {
	if source == nil {
		return tracking.ArtifactVersion{}, tracking.ErrInvalid
	}
	if err := manifest.validate(); err != nil {
		return tracking.ArtifactVersion{}, err
	}
	conn, reader, closeConn, err := c.startArtifact(ctx, method, params)
	if err != nil {
		return tracking.ArtifactVersion{}, err
	}
	defer closeConn()
	if err := readUploadReady(ctx, reader); err != nil {
		return tracking.ArtifactVersion{}, err
	}
	transfer, cancel := context.WithDeadline(ctx, conn.end)
	defer cancel()
	body := checkArtifactBody(transfer, artifactInputReader{transfer, source}, manifest, requireArtifactEOF)
	if _, err := io.Copy(conn, body); err != nil {
		if transfer.Err() != nil {
			return tracking.ArtifactVersion{}, transfer.Err()
		}
		if body.err != nil {
			return tracking.ArtifactVersion{}, body.err
		}
		return tracking.ArtifactVersion{}, conn.uploadTransportError(ctx, reader, err, false)
	}
	n, err := io.WriteString(conn, artifactCompletion)
	if err == nil {
		err = conn.CloseWrite()
	}
	if err != nil {
		return tracking.ArtifactVersion{}, conn.uploadTransportError(ctx, reader, err, n == len(artifactCompletion))
	}
	_ = conn.SetReadDeadline(conn.progressDeadline())
	return readTrackingResult(ctx, reader, method, params.matchesUpload, true)
}

func (c artifactSocket) uploadTransportError(ctx context.Context, reader *bufio.Reader, writeErr error, completionSent bool) error {
	if !completionSent && ctx.Err() == nil {
		// A daemon that stops reading the body can still have a terminal
		// rejection pending. A result cannot be trusted before completion.
		_ = c.SetReadDeadline(c.progressDeadline())
		if frame, err := readTrackingFrame(ctx, reader, maxTrackingResponse, false); err == nil {
			if _, err := decodeTrackingReply(frame, "", false); err != nil && !errors.Is(err, ErrProtocol) {
				return err
			}
		}
	}
	return trackingTransportError(ctx, writeErr, completionSent)
}

func readUploadReady(ctx context.Context, reader *bufio.Reader) error {
	frame, err := readTrackingFrame(ctx, reader, maxTrackingResponse, false)
	if err != nil {
		return err
	}
	var ready Health
	if json.Unmarshal(frame, &ready, json.RejectUnknownMembers(true)) == nil &&
		ready.Version == protocolVersion && ready.Status == uploadReady {
		return nil
	}
	if _, err := decodeTrackingReply(frame, "", false); err != nil {
		return err
	}
	return ErrProtocol
}

// ExportArtifact verifies the exact response scope, version and streamed body.
// Bytes can reach destination before verification completes. The caller must
// treat them as unverified until ExportArtifact returns successfully.
func (c Client) ExportArtifact(ctx context.Context, owner project.ID, task tracking.TaskID, id tracking.ArtifactID, version uint64, destination io.Writer) (tracking.ArtifactVersion, error) {
	if destination == nil {
		return tracking.ArtifactVersion{}, tracking.ErrInvalid
	}
	p := artifactVersionScope{artifactScope{taskScope{projectScope{owner}, task}, id}, version}
	conn, reader, closeConn, err := c.startArtifact(ctx, artifactExport, p)
	if err != nil {
		return tracking.ArtifactVersion{}, err
	}
	defer closeConn()
	// The daemon verifies the file before starting its response.
	_ = conn.SetReadDeadline(conn.end)
	if _, err := reader.Peek(1); err != nil {
		return tracking.ArtifactVersion{}, trackingTransportError(ctx, err, false)
	}
	_ = conn.SetReadDeadline(conn.progressDeadline())
	result, err := readTrackingResult(ctx, reader, artifactExport, p.matchesVersion, false)
	if err != nil {
		return tracking.ArtifactVersion{}, err
	}
	manifest := ArtifactContent{result.Size, result.SHA256}
	if err := manifest.validate(); err != nil {
		return tracking.ArtifactVersion{}, errors.Join(ErrProtocol, err)
	}
	transfer, cancel := context.WithDeadline(ctx, conn.end)
	defer cancel()
	body := checkArtifactBody(transfer, artifactSocketReader{conn, reader}, manifest, receiveArtifactCompletion)
	if _, err := io.Copy(destination, body); err != nil {
		if transfer.Err() != nil {
			return tracking.ArtifactVersion{}, transfer.Err()
		}
		if body.err != nil {
			return tracking.ArtifactVersion{}, errors.Join(ErrProtocol, err)
		}
		return tracking.ArtifactVersion{}, err
	}
	return result, nil
}

func (c Client) startArtifact(ctx context.Context, method string, params any) (artifactSocket, *bufio.Reader, func(), error) {
	if err := ctx.Err(); err != nil {
		return artifactSocket{}, nil, nil, err
	}
	frame, err := trackingRequest(method, params)
	if err != nil {
		return artifactSocket{}, nil, nil, err
	}
	conn, err := c.dialTracking(ctx)
	if err != nil {
		return artifactSocket{}, nil, nil, err
	}
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	closeConn := func() { stop(); _ = conn.Close() }
	link := artifactSocket{conn, time.Now().Add(artifactTransferTime)}
	if _, err := link.Write(frame); err != nil {
		closeConn()
		return artifactSocket{}, nil, nil, trackingTransportError(ctx, err, false)
	}
	_ = link.SetReadDeadline(link.progressDeadline())
	return link, bufio.NewReaderSize(conn, maxFrame), closeConn, nil
}
