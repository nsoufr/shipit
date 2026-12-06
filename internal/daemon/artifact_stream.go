package daemon

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"hash"
	"io"
	"net"
	"time"

	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/tracking"
)

const (
	// MaxArtifactBytes is the largest artifact body carried by the local API.
	MaxArtifactBytes      = 1 << 30
	artifactTransferTime  = 2 * time.Minute
	artifactCompletion    = "shipit-artifact-complete\n"
	uploadReady           = "upload_ready"
	maxEmptyArtifactReads = 100
)

var (
	ErrInvalidTransfer  = errors.New("artifact body did not match the declared size, digest or completion")
	ErrArtifactTooLarge = errors.New("artifact body exceeds the local API size limit")
)

// ArtifactContent describes the exact bytes supplied to an upload.
type ArtifactContent struct {
	Size   int64
	SHA256 string
}

func (c ArtifactContent) validate() error {
	switch {
	case c.Size < 0 || !project.ID(c.SHA256).Valid():
		return tracking.ErrInvalid
	case c.Size > MaxArtifactBytes:
		return ErrArtifactTooLarge
	default:
		return nil
	}
}

type artifactSocket struct {
	*net.UnixConn
	end time.Time
}

func (c artifactSocket) Write(p []byte) (int, error) {
	_ = c.SetWriteDeadline(c.progressDeadline())
	return c.UnixConn.Write(p)
}

func (c artifactSocket) progressDeadline() time.Time {
	next := time.Now().Add(ioTimeout)
	if c.end.Before(next) {
		return c.end
	}
	return next
}

type artifactSocketReader struct {
	link   artifactSocket
	reader *bufio.Reader
}

func (r artifactSocketReader) Read(p []byte) (int, error) {
	_ = r.link.SetReadDeadline(r.link.progressDeadline())
	return r.reader.Read(p)
}

type artifactInputReader struct {
	ctx    context.Context
	source io.Reader
}

func (r artifactInputReader) Read(p []byte) (int, error) {
	for range maxEmptyArtifactReads {
		if err := r.ctx.Err(); err != nil {
			return 0, err
		}
		n, err := r.source.Read(p)
		if n != 0 || err != nil || len(p) == 0 {
			return n, err
		}
	}
	return 0, io.ErrNoProgress
}

// An upload may commit only after this reader returns EOF. A body error stays
// available even when the artifact store reports its generic write error.
type checkedArtifactBody struct {
	ctx       context.Context
	source    io.Reader
	manifest  ArtifactContent
	remaining int64
	digest    hash.Hash
	start     func() error
	finish    func(io.Reader) error
	err       error
}

func checkArtifactBody(ctx context.Context, source io.Reader, manifest ArtifactContent, finish func(io.Reader) error) *checkedArtifactBody {
	return &checkedArtifactBody{ctx: ctx, source: source, manifest: manifest, remaining: manifest.Size, digest: sha256.New(), finish: finish}
}

func (b *checkedArtifactBody) Read(p []byte) (int, error) {
	if err := b.ctx.Err(); err != nil {
		b.err = err
		return 0, err
	}
	if b.start != nil {
		err := b.start()
		b.start = nil
		if err != nil {
			b.err = err
			return 0, err
		}
	}
	if b.remaining != 0 {
		n, err := b.source.Read(p[:min(int64(len(p)), b.remaining)])
		b.remaining -= int64(n)
		_, _ = b.digest.Write(p[:n])
		if len(p) != 0 && n == 0 && err == nil {
			err = io.ErrNoProgress
		}
		if err != nil && !(err == io.EOF && b.remaining == 0) {
			b.err = errors.Join(ErrInvalidTransfer, err)
			return n, b.err
		}
		return n, nil
	}
	if hex.EncodeToString(b.digest.Sum(nil)) != b.manifest.SHA256 {
		b.err = ErrInvalidTransfer
		return 0, b.err
	}
	if err := b.finish(b.source); err != nil {
		b.err = errors.Join(ErrInvalidTransfer, err)
		return 0, b.err
	}
	if err := b.ctx.Err(); err != nil {
		b.err = err
		return 0, err
	}
	return 0, io.EOF
}

func requireArtifactEOF(r io.Reader) error {
	var extra [1]byte
	n, err := r.Read(extra[:])
	switch {
	case n != 0:
		return ErrInvalidTransfer
	case err == io.EOF:
		return nil
	case err == nil:
		return io.ErrNoProgress
	default:
		return err
	}
}

func receiveArtifactCompletion(r io.Reader) error {
	var end [len(artifactCompletion)]byte
	if _, err := io.ReadFull(r, end[:]); err != nil {
		return err
	}
	if string(end[:]) != artifactCompletion {
		return ErrInvalidTransfer
	}
	return requireArtifactEOF(r)
}

func serveArtifact(ctx context.Context, conn *net.UnixConn, reader *bufio.Reader, local *tracking.Local, dataDir string, req request) {
	reply := response{Version: protocolVersion}
	artifacts, err := tracking.OpenArtifacts(local, dataDir)
	if err != nil {
		reply.Result, reply.Error = resultOrError(nil, err)
		_ = writeTrackingReply(conn, reply, maxTrackingResponse)
		return
	}
	switch req.Method {
	case artifactCreate, artifactAppend, artifactExport:
		end := time.Now().Add(artifactTransferTime)
		ctx, cancel := context.WithDeadline(ctx, end)
		defer cancel()
		link := artifactSocket{conn, end}
		if req.Method == artifactExport {
			serveArtifactExport(ctx, link, artifacts, req)
			return
		}
		reply.Result, reply.Error = serveArtifactUpload(ctx, link, reader, artifacts, req)
		_ = writeTrackingReply(link, reply, maxTrackingResponse)
	default:
		reply.Result, reply.Error = dispatchArtifactMetadata(ctx, artifacts, req)
		_ = writeTrackingReply(conn, reply, maxTrackingResponse)
	}
}

func serveArtifactUpload(ctx context.Context, conn artifactSocket, reader *bufio.Reader, artifacts *tracking.Artifacts, req request) (any, errorCode) {
	var p artifactUpload
	if !decodeParams(req.Params, &p) || p.Size == nil || (req.Method == artifactAppend) != (p.ArtifactID != nil) {
		return nil, codeInvalidRequest
	}
	manifest := ArtifactContent{*p.Size, p.SHA256}
	if err := manifest.validate(); err != nil {
		return resultOrError(nil, err)
	}
	body := checkArtifactBody(ctx, artifactSocketReader{conn, reader}, manifest, receiveArtifactCompletion)
	body.start = func() error {
		return writeFrame(conn, response{Version: protocolVersion, Status: uploadReady})
	}
	var version tracking.ArtifactVersion
	var err error
	if p.ArtifactID == nil {
		version, err = artifacts.CreateArtifact(p.ProjectID, p.TaskID, p.ArtifactDraft, body)
	} else {
		version, err = artifacts.AppendArtifact(p.ProjectID, p.TaskID, *p.ArtifactID, p.ArtifactDraft, body)
	}
	return resultOrError(version, errors.Join(err, body.err))
}

func serveArtifactExport(ctx context.Context, conn artifactSocket, artifacts *tracking.Artifacts, req request) {
	reply := response{Version: protocolVersion}
	var p artifactVersionScope
	if !decodeParams(req.Params, &p) {
		reply.Error = codeInvalidRequest
		_ = writeTrackingReply(conn, reply, maxTrackingResponse)
		return
	}
	version, err := artifacts.GetArtifactVersion(p.ProjectID, p.TaskID, p.ArtifactID, p.Version)
	if err == nil && version.Size > MaxArtifactBytes {
		err = ErrArtifactTooLarge
	}
	var source io.ReadCloser
	if err == nil {
		source, err = artifacts.OpenArtifactContentContext(ctx, p.ProjectID, p.TaskID, p.ArtifactID, p.Version)
	}
	if err != nil {
		reply.Result, reply.Error = resultOrError(nil, err)
		_ = writeTrackingReply(conn, reply, maxTrackingResponse)
		return
	}
	defer source.Close()

	reply.Result = version
	if err := writeTrackingReply(conn, reply, maxTrackingResponse); err != nil {
		return
	}
	body := checkArtifactBody(ctx, source, ArtifactContent{version.Size, version.SHA256}, requireArtifactEOF)
	if _, err := io.Copy(conn, body); err == nil {
		_, _ = io.WriteString(conn, artifactCompletion)
	}
}
