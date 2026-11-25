package platform

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"angelcloud/backend/api"
	edgev1 "angelcloud/backend/api/edge/v1"
	runnerv1 "angelcloud/backend/api/runner/v1"
	storagev1 "angelcloud/backend/api/storage/v1"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/router"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/security"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
)

const (
	runnerTokenTTL     = time.Hour
	runnerAuthAttempts = 30
	protocolVersionV1  = 1
	// DefaultGRPCListen is the process default: plaintext on loopback, with no extra flags.
	// An explicit empty --grpcListen still leaves the listener off.
	DefaultGRPCListen = "127.0.0.1:7443"
)

// GRPCConfig is the runner control listener. An empty Listen leaves gRPC off.
// TLS is optional. Supplying a certificate and key enables TLS on the listener.
type GRPCConfig struct {
	Listen   string
	CertFile string
	KeyFile  string
}

type runnerIDKey struct{}
type tokenExpKey struct{}

type runnerServer struct {
	runnerv1.UnimplementedRunnerServer
	p        *Platform
	instance string
	limit    *attemptLimit
	broker   *sessionBroker
	draining atomic.Bool

	mu sync.Mutex
	gs *grpc.Server
	wg sync.WaitGroup
}

func newRunnerServer(p *Platform) *runnerServer {
	return &runnerServer{
		p:        p,
		instance: randomHex(8),
		limit:    &attemptLimit{hits: map[string][]time.Time{}},
		broker:   newSessionBroker(),
	}
}

func (p *Platform) runnerRPC() *runnerServer {
	p.grpcOnce.Do(func() { p.runnerSrv = newRunnerServer(p) })
	return p.runnerSrv
}

// SetGRPC stores the listener settings. Call it before the app starts.
func (p *Platform) SetGRPC(cfg GRPCConfig) { p.grpcCfg = cfg }

func (p *Platform) serveGRPC() error {
	cfg := p.grpcCfg
	if cfg.Listen == "" {
		return nil
	}
	_, err := loopbackListen(cfg.Listen)
	if err != nil {
		return err
	}
	var creds credentials.TransportCredentials
	switch {
	case cfg.CertFile != "" || cfg.KeyFile != "":
		if cfg.CertFile == "" || cfg.KeyFile == "" {
			return errors.New("grpc certificate and key must both be set")
		}
		creds, err = credentials.NewServerTLSFromFile(cfg.CertFile, cfg.KeyFile)
		if err != nil {
			return fmt.Errorf("grpc certificate: %w", err)
		}
	}
	return p.runnerRPC().serve(cfg.Listen, creds)
}

func (p *Platform) stopGRPC() {
	if p.runnerSrv == nil {
		return
	}
	p.runnerSrv.shutdown()
}

func loopbackListen(addr string) (bool, error) {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false, fmt.Errorf("grpc listen address: %w", err)
	}
	if strings.EqualFold(host, "localhost") {
		return true, nil
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return false, fmt.Errorf("grpc listen host %q is not an IP address", host)
	}
	return ip.IsLoopback(), nil
}

func (s *runnerServer) serverOptions() []grpc.ServerOption {
	return []grpc.ServerOption{
		grpc.UnaryInterceptor(s.unary),
		grpc.StreamInterceptor(s.stream),
		grpc.MaxConcurrentStreams(64),
		grpc.KeepaliveParams(keepalive.ServerParameters{Time: 30 * time.Second, Timeout: 10 * time.Second}),
		grpc.KeepaliveEnforcementPolicy(keepalive.EnforcementPolicy{MinTime: 10 * time.Second, PermitWithoutStream: true}),
	}
}

func (s *runnerServer) serve(addr string, creds credentials.TransportCredentials) error {
	lis, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	opts := s.serverOptions()
	if creds != nil {
		opts = append(opts, grpc.Creds(creds))
	}
	gs := grpc.NewServer(opts...)
	runnerv1.RegisterRunnerServer(gs, s)
	edgev1.RegisterEdgeServer(gs, &edgeServer{p: s.p})
	storagev1.RegisterStorageControlServer(gs, &storageControl{p: s.p})
	s.mu.Lock()
	s.gs = gs
	s.mu.Unlock()
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		_ = gs.Serve(lis)
	}()
	return nil
}

func (s *runnerServer) shutdown() {
	s.draining.Store(true)
	s.broker.cancelAll()
	s.mu.Lock()
	gs := s.gs
	s.mu.Unlock()
	if gs == nil {
		return
	}
	done := make(chan struct{})
	go func() {
		gs.GracefulStop()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		gs.Stop()
		<-done
	}
	s.wg.Wait()
}

func (s *runnerServer) unary(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
	if strings.HasPrefix(info.FullMethod, "/angelcloud.edge.v1.Edge/") {
		return handler(ctx, req)
	}
	if isPublicRPC(info.FullMethod) {
		if !s.limit.allow(info.FullMethod+" "+peerIP(ctx), runnerAuthAttempts, time.Minute) {
			return nil, status.Error(codes.ResourceExhausted, "too many attempts")
		}
		return handler(ctx, req)
	}
	ctx, err := s.authenticate(ctx)
	if err != nil {
		return nil, err
	}
	return handler(ctx, req)
}

func (s *runnerServer) stream(srv any, ss grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
	if strings.HasPrefix(info.FullMethod, "/angelcloud.edge.v1.Edge/") {
		return handler(srv, ss)
	}
	ctx, err := s.authenticate(ss.Context())
	if err != nil {
		return err
	}
	return handler(srv, &authStream{ServerStream: ss, ctx: ctx})
}

type authStream struct {
	grpc.ServerStream
	ctx context.Context
}

func (s *authStream) Context() context.Context { return s.ctx }

func isPublicRPC(method string) bool {
	return method == runnerv1.Runner_Enroll_FullMethodName || method == runnerv1.Runner_Authenticate_FullMethodName
}

func (s *runnerServer) authenticate(ctx context.Context) (context.Context, error) {
	token := bearerToken(ctx)
	if token == "" {
		return ctx, status.Error(codes.Unauthenticated, "runner authentication required")
	}
	rec, err := s.p.app.FindAuthRecordByToken(token, core.TokenTypeAuth)
	if err != nil || rec.Collection().Name != "runners" {
		return ctx, status.Error(codes.Unauthenticated, "runner authentication required")
	}
	exp, err := tokenExpiry(token)
	if err != nil || !exp.After(time.Now()) {
		return ctx, status.Error(codes.Unauthenticated, "runner authentication required")
	}
	ctx = context.WithValue(ctx, runnerIDKey{}, rec)
	ctx = context.WithValue(ctx, tokenExpKey{}, exp)
	return ctx, nil
}

func runnerFromContext(ctx context.Context) *core.Record {
	rec, _ := ctx.Value(runnerIDKey{}).(*core.Record)
	return rec
}

func expiryFromContext(ctx context.Context) (time.Time, bool) {
	exp, ok := ctx.Value(tokenExpKey{}).(time.Time)
	return exp, ok
}

func bearerToken(ctx context.Context) string {
	md, ok := metadata.FromIncomingContext(ctx)
	if !ok {
		return ""
	}
	vals := md.Get("authorization")
	if len(vals) == 0 {
		return ""
	}
	v := strings.TrimSpace(vals[0])
	const prefix = "bearer "
	if len(v) < len(prefix) || !strings.EqualFold(v[:len(prefix)], prefix) {
		return ""
	}
	return strings.TrimSpace(v[len(prefix):])
}

func tokenExpiry(token string) (time.Time, error) {
	claims, err := security.ParseUnverifiedJWT(token)
	if err != nil {
		return time.Time{}, err
	}
	switch v := claims["exp"].(type) {
	case float64:
		return time.Unix(int64(v), 0), nil
	case int64:
		return time.Unix(v, 0), nil
	default:
		return time.Time{}, errors.New("token has no expiry")
	}
}

func peerAddr(ctx context.Context) string {
	p, ok := peer.FromContext(ctx)
	if !ok || p.Addr == nil {
		return "unknown"
	}
	return p.Addr.String()
}

// peerIP is the caller's address without its port, so each new connection from the same
// host shares one rate limit.
func peerIP(ctx context.Context) string {
	addr := peerAddr(ctx)
	if host, _, err := net.SplitHostPort(addr); err == nil {
		return host
	}
	return addr
}

func (s *runnerServer) Enroll(ctx context.Context, req *runnerv1.EnrollRequest) (*runnerv1.EnrollResponse, error) {
	if s.draining.Load() {
		return nil, status.Error(codes.Unavailable, "shutting down")
	}
	resp, err := enrollRunner(ctx, s.p.app, api.RegisterRequest{
		Token: req.GetToken(), Name: req.GetName(), MachineArch: req.GetMachineArch(),
		OSVersion: int(req.GetOsVersion()), CPUCount: int(req.GetCpuCount()),
		MemoryBytes: req.GetMemoryBytes(), PrivateAddress: req.GetPrivateAddress(),
	})
	if err != nil {
		return nil, rpcError(s, err)
	}
	return &runnerv1.EnrollResponse{RunnerId: resp.RunnerID, Name: resp.Name, Secret: resp.Secret, PoolId: resp.PoolID}, nil
}

func (s *runnerServer) Authenticate(ctx context.Context, req *runnerv1.AuthenticateRequest) (*runnerv1.AuthenticateResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, status.FromContextError(err).Err()
	}
	if s.draining.Load() {
		return nil, status.Error(codes.Unavailable, "shutting down")
	}
	if req.GetName() == "" || req.GetSecret() == "" {
		return nil, status.Error(codes.InvalidArgument, "name and secret are required")
	}
	rec, err := s.p.app.FindFirstRecordByData("runners", "name", req.GetName())
	if err != nil || !rec.ValidatePassword(req.GetSecret()) {
		return nil, status.Error(codes.Unauthenticated, "invalid credentials")
	}
	token, err := rec.NewStaticAuthToken(runnerTokenTTL)
	if err != nil {
		s.p.app.Logger().Error("runner token", "error", err)
		return nil, status.Error(codes.Internal, "could not issue a token")
	}
	exp, err := tokenExpiry(token)
	if err != nil {
		s.p.app.Logger().Error("runner token expiry", "error", err)
		return nil, status.Error(codes.Internal, "could not issue a token")
	}
	return &runnerv1.AuthenticateResponse{AccessToken: token, RunnerId: rec.Id, ExpiresUnix: exp.Unix()}, nil
}

func rpcError(s *runnerServer, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) {
		return status.Error(codes.Canceled, "cancelled")
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return status.Error(codes.DeadlineExceeded, "deadline exceeded")
	}
	var apiErr *router.ApiError
	if errors.As(err, &apiErr) {
		var code codes.Code
		switch apiErr.Status {
		case 400:
			code = codes.InvalidArgument
		case 401:
			code = codes.Unauthenticated
		case 403:
			code = codes.PermissionDenied
		case 404:
			code = codes.NotFound
		case 409:
			code = codes.Aborted
		case 429:
			code = codes.ResourceExhausted
		case 503:
			code = codes.Unavailable
		default:
			s.p.app.Logger().Error("runner rpc", "error", err)
			return status.Error(codes.Internal, "request failed")
		}
		return status.Error(code, apiErr.Message)
	}
	s.p.app.Logger().Error("runner rpc", "error", err)
	return status.Error(codes.Internal, "request failed")
}

type attemptLimit struct {
	mu        sync.Mutex
	hits      map[string][]time.Time
	lastPrune time.Time
}

func (l *attemptLimit) allow(key string, n int, window time.Duration) bool {
	now := time.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	// Drop keys with no recent attempt, at most once per window, so the map doesn't grow
	// with every address that ever called.
	if now.Sub(l.lastPrune) >= window {
		for k, at := range l.hits {
			if len(at) == 0 || now.Sub(at[len(at)-1]) >= window {
				delete(l.hits, k)
			}
		}
		l.lastPrune = now
	}
	old := l.hits[key]
	kept := make([]time.Time, 0, len(old)+1)
	for _, at := range old {
		if now.Sub(at) < window {
			kept = append(kept, at)
		}
	}
	if len(kept) >= n {
		l.hits[key] = kept
		return false
	}
	l.hits[key] = append(kept, now)
	return true
}
