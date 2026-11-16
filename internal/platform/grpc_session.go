package platform

import (
	"context"
	"errors"
	"io"
	"sync"

	runnerv1 "angelcloud/backend/api/runner/v1"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

const (
	snapshotInlineMax = 3 << 20
	snapshotPartSize  = 256 << 10
	snapshotPartMax   = 256
	ackQueue          = 32
)

type sessionBroker struct {
	mu    sync.Mutex
	cur   map[string]*controlSession
	gen   map[string]uint64
	locks map[string]*sync.Mutex
}

func newSessionBroker() *sessionBroker {
	return &sessionBroker{cur: map[string]*controlSession{}, gen: map[string]uint64{}, locks: map[string]*sync.Mutex{}}
}

func (b *sessionBroker) runnerLock(id string) *sync.Mutex {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.locks[id] == nil {
		b.locks[id] = &sync.Mutex{}
	}
	return b.locks[id]
}

func (b *sessionBroker) replace(runnerID string, cancel context.CancelFunc, capabilities ...runnerv1.Capability) *controlSession {
	lock := b.runnerLock(runnerID)
	lock.Lock()
	defer lock.Unlock()
	b.mu.Lock()
	b.gen[runnerID]++
	sess := &controlSession{
		id: randomHex(16), runnerID: runnerID, generation: b.gen[runnerID], cancel: cancel,
		acks: make(chan *runnerv1.BackendToRunner, ackQueue), snaps: newSnapSlot(),
		capabilities: append([]runnerv1.Capability(nil), capabilities...),
	}
	old := b.cur[runnerID]
	b.cur[runnerID] = sess
	b.mu.Unlock()
	if old != nil && old.cancel != nil {
		old.cancel()
	}
	return sess
}

func (b *sessionBroker) current(id string) *controlSession {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.cur[id]
}

func (b *sessionBroker) isCurrent(s *controlSession) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.cur[s.runnerID] == s
}

func (b *sessionBroker) end(s *controlSession) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.cur[s.runnerID] == s {
		delete(b.cur, s.runnerID)
	}
}

func (b *sessionBroker) cancelAll() {
	b.mu.Lock()
	all := make([]*controlSession, 0, len(b.cur))
	for _, s := range b.cur {
		all = append(all, s)
	}
	b.mu.Unlock()
	for _, s := range all {
		if s.cancel != nil {
			s.cancel()
		}
	}
}

type controlSession struct {
	id         string
	runnerID   string
	generation uint64
	cancel     context.CancelFunc
	acks       chan *runnerv1.BackendToRunner
	snaps      *snapSlot
	// What the runner said it can do, in its hello. Never changes.
	capabilities []runnerv1.Capability
}

type snapSlot struct {
	mu     sync.Mutex
	latest *runnerv1.Snapshot
	kick   chan struct{}
}

func newSnapSlot() *snapSlot {
	return &snapSlot{kick: make(chan struct{}, 1)}
}

func (s *snapSlot) set(snap *runnerv1.Snapshot) {
	s.mu.Lock()
	s.latest = snap
	s.mu.Unlock()
	select {
	case s.kick <- struct{}{}:
	default:
	}
}

func (s *snapSlot) take() *runnerv1.Snapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	snap := s.latest
	s.latest = nil
	return snap
}

func (s *runnerServer) Connect(stream runnerv1.Runner_ConnectServer) error {
	if s.draining.Load() {
		return status.Error(codes.Unavailable, "shutting down")
	}
	runner := runnerFromContext(stream.Context())
	if runner == nil {
		return status.Error(codes.Unauthenticated, "runner authentication required")
	}
	s.wg.Add(1)
	defer s.wg.Done()

	msg, err := stream.Recv()
	if err != nil {
		return err
	}
	hello := msg.GetHello()
	if hello == nil {
		return status.Error(codes.InvalidArgument, "the first message must be hello")
	}
	if !protocolV1(hello.GetProtocolVersions()) {
		return status.Error(codes.FailedPrecondition, "protocol version 1 is required")
	}

	ctx := stream.Context()
	if exp, ok := expiryFromContext(ctx); ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, exp)
		defer cancel()
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	sess := s.broker.replace(runner.Id, cancel, hello.GetCapabilities()...)
	defer func() {
		s.broker.end(sess)
		s.p.failGRPCSession(sess)
	}()

	if err := stream.Send(&runnerv1.BackendToRunner{Body: &runnerv1.BackendToRunner_Welcome{Welcome: &runnerv1.Welcome{
		ProtocolVersion: protocolVersionV1, SessionId: sess.id, Generation: sess.generation,
		HeartbeatIntervalSeconds: 10, MaxFileOperations: 64, ServerInstance: s.instance,
		Capabilities: []runnerv1.Capability{
			runnerv1.Capability_CAPABILITY_DESIRED_STATE,
			runnerv1.Capability_CAPABILITY_FILES,
			runnerv1.Capability_CAPABILITY_SHELL,
			runnerv1.Capability_CAPABILITY_SERVICE_RPC,
		},
	}}}); err != nil {
		return err
	}
	snap, err := snapshot(s.p.app, runner.Id)
	if err != nil {
		s.p.app.Logger().Error("runner snapshot", "runner", runner.Id, "error", err)
		return status.Error(codes.Unavailable, "desired state is unavailable")
	}
	body, err := snapshotProto(snap)
	if err != nil {
		s.p.app.Logger().Error("runner snapshot", "runner", runner.Id, "error", err)
		return status.Error(codes.Unavailable, "desired state is unavailable")
	}
	if err := s.sendSnapshot(stream, runner.Id, body); err != nil {
		return err
	}
	s.p.noteRunnerSeen(runner.Id)

	errc := make(chan error, 2)
	var pushes sync.WaitGroup
	pushes.Add(1)
	go func() { errc <- s.writeLoop(ctx, stream, sess) }()
	s.p.replayGRPC(ctx, sess)
	go func() { errc <- s.readLoop(ctx, stream, sess, runner) }()
	go func() {
		defer pushes.Done()
		s.pushSnapshots(ctx, sess, runner.Id, snap.Revision)
	}()
	err = <-errc
	cancel()
	<-errc
	pushes.Wait()
	if errors.Is(err, context.Canceled) || errors.Is(err, io.EOF) {
		return status.Error(codes.Aborted, "session closed")
	}
	return err
}

func protocolV1(versions []uint32) bool {
	for _, v := range versions {
		if v == protocolVersionV1 {
			return true
		}
	}
	return false
}

func (s *runnerServer) writeLoop(ctx context.Context, stream runnerv1.Runner_ConnectServer, sess *controlSession) error {
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case msg := <-sess.acks:
			if err := stream.Send(msg); err != nil {
				return err
			}
			continue
		default:
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case msg := <-sess.acks:
			if err := stream.Send(msg); err != nil {
				return err
			}
		case <-sess.snaps.kick:
			if snap := sess.snaps.take(); snap != nil {
				if err := s.sendSnapshot(stream, sess.runnerID, snap); err != nil {
					return err
				}
			}
		}
	}
}

// sendSnapshot sends desired state. One that is too large is logged and skipped: the runner
// keeps what it has, and its heartbeats, shells and files, rather than losing the session.
func (s *runnerServer) sendSnapshot(stream runnerv1.Runner_ConnectServer, runnerID string, snap *runnerv1.Snapshot) error {
	err := writeSnapshot(stream.Send, snap)
	if status.Code(err) == codes.ResourceExhausted {
		s.p.app.Logger().Error("runner snapshot is too large to send", "runner", runnerID, "revision", snap.GetRevision())
		return nil
	}
	return err
}

func (s *runnerServer) readLoop(ctx context.Context, stream runnerv1.Runner_ConnectServer, sess *controlSession, runner *core.Record) error {
	recv := make(chan *runnerv1.RunnerToBackend, 1)
	errc := make(chan error, 1)
	go func() {
		for {
			msg, err := stream.Recv()
			if err != nil {
				errc <- err
				return
			}
			select {
			case recv <- msg:
			case <-ctx.Done():
				return
			}
		}
	}()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-errc:
			return err
		case msg := <-recv:
			if err := s.handleControl(ctx, sess, runner, msg); err != nil {
				return err
			}
		}
	}
}

func (s *runnerServer) handleControl(ctx context.Context, sess *controlSession, runner *core.Record, msg *runnerv1.RunnerToBackend) error {
	if msg.GetHello() != nil {
		return status.Error(codes.InvalidArgument, "hello is only valid as the first message")
	}
	if hb := msg.GetHeartbeat(); hb != nil {
		return s.takeHeartbeat(ctx, runner.Id, hb)
	}
	if rep := msg.GetStatusReport(); rep != nil {
		return pushAck(ctx, sess, s.takeReport(ctx, sess, runner, rep))
	}
	if result := msg.GetFileResult(); result != nil {
		s.acceptFileResult(runner.Id, result)
		return nil
	}
	if result := msg.GetServiceRpcResponse(); result != nil {
		s.p.acceptServiceRPC(runner.Id, result)
		return nil
	}
	if result := msg.GetGitProbeResult(); result != nil {
		s.p.acceptGitProbeResult(runner.Id, result)
		return nil
	}
	return status.Error(codes.InvalidArgument, "empty control message")
}

func (s *runnerServer) takeHeartbeat(ctx context.Context, runnerID string, hb *runnerv1.Heartbeat) error {
	rec, err := s.p.app.FindRecordById("runners", runnerID)
	if err != nil {
		return status.Error(codes.Unauthenticated, "runner authentication required")
	}
	s.p.noteRunnerSeen(runnerID)
	if _, err := applyHeartbeat(ctx, s.p.app, rec, heartbeatFromProto(hb)); err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		s.p.app.Logger().Error("runner heartbeat", "runner", runnerID, "error", err)
	}
	return nil
}

func (s *runnerServer) takeReport(ctx context.Context, sess *controlSession, runner *core.Record, rep *runnerv1.StatusReport) *runnerv1.ReportAck {
	if rep.GetReportId() == "" {
		return reportAck(rep.GetReportId(), false, runnerv1.ErrorReason_ERROR_REASON_INVALID_ARGUMENT, "report id is required")
	}
	if rep.GetSessionGeneration() != sess.generation || !s.broker.isCurrent(sess) {
		return reportAck(rep.GetReportId(), false, runnerv1.ErrorReason_ERROR_REASON_STALE_SESSION, "stale session")
	}
	lock := s.broker.runnerLock(runner.Id)
	lock.Lock()
	defer lock.Unlock()
	if !s.broker.isCurrent(sess) {
		return reportAck(rep.GetReportId(), false, runnerv1.ErrorReason_ERROR_REASON_STALE_SESSION, "stale session")
	}
	err := s.applyReport(ctx, runner, rep)
	if err == nil {
		return reportAck(rep.GetReportId(), true, runnerv1.ErrorReason_ERROR_REASON_UNSPECIFIED, "")
	}
	reason, message := reportFailure(s, err)
	return reportAck(rep.GetReportId(), false, reason, message)
}

func (s *runnerServer) applyReport(ctx context.Context, runner *core.Record, rep *runnerv1.StatusReport) error {
	if cell := rep.GetCell(); cell != nil {
		rec, err := recordOwnedBy(s.p.app, runner.Id, "cells", cell.GetCellId(), "runner")
		if err != nil {
			return err
		}
		body, err := cellReportFromProto(cell)
		if err != nil {
			return status.Error(codes.InvalidArgument, "invalid status")
		}
		return applyCellStatus(ctx, s.p.app, rec, body)
	}
	if rel := rep.GetRelease(); rel != nil {
		rec, err := recordOwnedBy(s.p.app, runner.Id, "releases", rel.GetReleaseId(), "runner")
		if err != nil {
			return err
		}
		body, err := releaseReportFromProto(rel)
		if err != nil {
			return status.Error(codes.InvalidArgument, "invalid status")
		}
		return applyReleaseStatus(ctx, s.p.app, rec, body)
	}
	if rt := rep.GetRuntime(); rt != nil {
		rec, err := loadPoolRuntimeVersion(s.p.app, runner, rt.GetRuntimeVersionId())
		if err != nil {
			return err
		}
		body, err := runtimeReportFromProto(rt)
		if err != nil {
			return status.Error(codes.InvalidArgument, "invalid status")
		}
		return applyRuntimeVersionStatus(ctx, s.p.app, runner.Id, rec, body)
	}
	if git := rep.GetGit(); git != nil {
		return applyGitGeneration(s.p.app, runner.Id, git.GetServiceId(), git.GetGeneration(), git.GetError())
	}
	if vol := rep.GetVolume(); vol != nil {
		rec, err := recordOwnedBy(s.p.app, runner.Id, "volumes", vol.GetVolumeId(), "runner")
		if err != nil {
			return err
		}
		body, err := volumeReportFromProto(vol)
		if err != nil {
			return status.Error(codes.InvalidArgument, "invalid status")
		}
		return applyVolumeStatus(ctx, s.p.app, rec, body)
	}
	return status.Error(codes.InvalidArgument, "status report is empty")
}

func (s *runnerServer) pushSnapshots(ctx context.Context, sess *controlSession, runnerID string, last int64) {
	for {
		changed := s.p.notifier.wait()
		select {
		case <-ctx.Done():
			return
		default:
		}
		// Most wake-ups change nothing a runner sees: heartbeats and status reports. Building
		// a snapshot reads the full desired state, so only build one for a new revision.
		if rev, err := CurrentRevision(s.p.app); err == nil && rev == last {
			select {
			case <-ctx.Done():
				return
			case <-changed:
			}
			continue
		}
		snap, err := snapshot(s.p.app, runnerID)
		if err != nil {
			s.p.app.Logger().Error("runner snapshot", "runner", runnerID, "error", err)
		} else if snap.Revision != last {
			body, convErr := snapshotProto(snap)
			if convErr != nil {
				s.p.app.Logger().Error("runner snapshot", "runner", runnerID, "error", convErr)
			} else {
				last = snap.Revision
				sess.snaps.set(body)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-changed:
		}
	}
}

func pushAck(ctx context.Context, sess *controlSession, ack *runnerv1.ReportAck) error {
	msg := &runnerv1.BackendToRunner{Body: &runnerv1.BackendToRunner_ReportAck{ReportAck: ack}}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case sess.acks <- msg:
		return nil
	}
}

func reportAck(id string, accepted bool, reason runnerv1.ErrorReason, message string) *runnerv1.ReportAck {
	return &runnerv1.ReportAck{ReportId: id, Accepted: accepted, Reason: reason, Message: message}
}

func reportFailure(s *runnerServer, err error) (runnerv1.ErrorReason, string) {
	if _, ok := status.FromError(err); !ok {
		err = rpcError(s, err)
	}
	st, _ := status.FromError(err)
	switch st.Code() {
	case codes.InvalidArgument:
		return runnerv1.ErrorReason_ERROR_REASON_INVALID_ARGUMENT, st.Message()
	case codes.NotFound:
		return runnerv1.ErrorReason_ERROR_REASON_NOT_FOUND, st.Message()
	case codes.PermissionDenied:
		return runnerv1.ErrorReason_ERROR_REASON_PERMISSION_DENIED, st.Message()
	case codes.Unauthenticated:
		return runnerv1.ErrorReason_ERROR_REASON_UNAUTHENTICATED, st.Message()
	case codes.Aborted:
		return runnerv1.ErrorReason_ERROR_REASON_FAILED_PRECONDITION, st.Message()
	case codes.ResourceExhausted:
		return runnerv1.ErrorReason_ERROR_REASON_RESOURCE_EXHAUSTED, st.Message()
	case codes.Unavailable:
		return runnerv1.ErrorReason_ERROR_REASON_UNAVAILABLE, st.Message()
	case codes.Canceled:
		return runnerv1.ErrorReason_ERROR_REASON_CANCELLED, st.Message()
	default:
		return runnerv1.ErrorReason_ERROR_REASON_INTERNAL, "request failed"
	}
}

func writeSnapshot(send func(*runnerv1.BackendToRunner) error, snap *runnerv1.Snapshot) error {
	body, err := proto.Marshal(snap)
	if err != nil {
		return err
	}
	if len(body) <= snapshotInlineMax {
		return send(&runnerv1.BackendToRunner{Body: &runnerv1.BackendToRunner_Snapshot{Snapshot: snap}})
	}
	n := (len(body) + snapshotPartSize - 1) / snapshotPartSize
	if n > snapshotPartMax {
		return status.Error(codes.ResourceExhausted, "snapshot is too large")
	}
	id := randomHex(8)
	for i := 0; i < n; i++ {
		end := min((i+1)*snapshotPartSize, len(body))
		if err := send(&runnerv1.BackendToRunner{Body: &runnerv1.BackendToRunner_SnapshotPart{SnapshotPart: &runnerv1.SnapshotPart{
			SnapshotId: id, Revision: snap.GetRevision(), Index: uint32(i), Count: uint32(n), Payload: body[i*snapshotPartSize : end],
		}}}); err != nil {
			return err
		}
	}
	return nil
}
