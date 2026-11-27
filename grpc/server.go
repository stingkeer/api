// Package apigrpc exposes registered go.aew.app/api.v1 HTTP routes over gRPC
// without going through a local network loopback, and provides a typed client
// SDK for calling those routes from other Go services.
package apigrpc

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"

	"golang.org/x/net/http2"
	"golang.org/x/net/http2/h2c"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"go.aew.app/api.v1/grpc/pb"
	ihttp "go.aew.app/api.v1/http"
)

type serverConfig struct {
	handler            http.Handler
	grpcOpts           []grpc.ServerOption
	streamChunkSize    int
	forwardMetadata    map[string]struct{}
	forwardAllMetadata bool
	tlsConfig          *tls.Config
}

// ServerOption customizes the gRPC bridge server.
type ServerOption func(*serverConfig)

// WithHandler overrides the underlying http.Handler invoked by the gRPC bridge.
// By default it invokes the framework's HTTP pipeline (ihttp.DoHttp).
func WithHandler(h http.Handler) ServerOption {
	return func(c *serverConfig) {
		if h != nil {
			c.handler = h
		}
	}
}

// WithGRPCServerOptions appends native google.golang.org/grpc.ServerOption
// values when constructing a gRPC server via NewGRPCServer, StartService,
// Serve, or StartHybridService.
func WithGRPCServerOptions(opts ...grpc.ServerOption) ServerOption {
	return func(c *serverConfig) {
		c.grpcOpts = append(c.grpcOpts, opts...)
	}
}

// WithStreamChunkSize sets the maximum payload size per InvokeStream response
// chunk (defaults to 64 KiB).
func WithStreamChunkSize(size int) ServerOption {
	return func(c *serverConfig) {
		if size > 0 {
			c.streamChunkSize = size
		}
	}
}

// WithForwardMetadata forwards the specified incoming gRPC metadata keys into
// the synthesized HTTP request headers when those headers are not already set
// explicitly on ApiRequest.Headers.
func WithForwardMetadata(keys ...string) ServerOption {
	return func(c *serverConfig) {
		if c.forwardMetadata == nil {
			c.forwardMetadata = make(map[string]struct{}, len(keys))
		}
		for _, k := range keys {
			if k != "" {
				c.forwardMetadata[strings.ToLower(k)] = struct{}{}
			}
		}
	}
}

// WithForwardAllMetadata forwards all non-pseudo, non-gRPC-internal incoming
// gRPC metadata entries into HTTP request headers when not already present on
// ApiRequest.Headers.
func WithForwardAllMetadata(enable bool) ServerOption {
	return func(c *serverConfig) {
		c.forwardAllMetadata = enable
	}
}

// WithTLSConfig configures TLS for StartHybridService.
func WithTLSConfig(cfg *tls.Config) ServerOption {
	return func(c *serverConfig) {
		c.tlsConfig = cfg
	}
}

func buildServerConfig(opts ...ServerOption) serverConfig {
	cfg := serverConfig{
		handler:         http.HandlerFunc(ihttp.DoHttp),
		streamChunkSize: defaultStreamChunkSize,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	return cfg
}

// Server implements pb.ApiBridgeServer by dispatching incoming gRPC calls
// directly into the in-process HTTP API handler.
type Server struct {
	pb.UnimplementedApiBridgeServer
	cfg serverConfig
}

// NewServer constructs an ApiBridgeServer ready to be registered on a
// *grpc.Server.
func NewServer(opts ...ServerOption) *Server {
	return &Server{cfg: buildServerConfig(opts...)}
}

// Register attaches the API bridge service to an existing *grpc.Server.
func Register(s *grpc.Server, opts ...ServerOption) *Server {
	srv := NewServer(opts...)
	pb.RegisterApiBridgeServer(s, srv)
	return srv
}

// NewGRPCServer creates a new *grpc.Server with ApiBridgeServer registered.
func NewGRPCServer(opts ...ServerOption) *grpc.Server {
	cfg := buildServerConfig(opts...)
	gs := grpc.NewServer(cfg.grpcOpts...)
	pb.RegisterApiBridgeServer(gs, &Server{cfg: cfg})
	return gs
}

// Serve accepts incoming gRPC connections on ln and serves all registered
// HTTP API routes via ApiBridge.
func Serve(ln net.Listener, opts ...ServerOption) error {
	gs := NewGRPCServer(opts...)
	return gs.Serve(ln)
}

// StartService listens on addr and serves all registered HTTP API routes over
// gRPC.
func StartService(addr string, opts ...ServerOption) error {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	return Serve(ln, opts...)
}

// NewHybridHandler returns an http.Handler that serves both standard HTTP/1.1+2
// traffic and gRPC traffic on the same port. Plaintext HTTP/2 (h2c) is enabled
// automatically so non-TLS gRPC clients can share the HTTP port as well.
func NewHybridHandler(httpHandler http.Handler, grpcServer *grpc.Server) http.Handler {
	if httpHandler == nil {
		httpHandler = http.HandlerFunc(ihttp.DoHttp)
	}
	mixed := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor == 2 && strings.HasPrefix(r.Header.Get("Content-Type"), "application/grpc") {
			grpcServer.ServeHTTP(w, r)
			return
		}
		httpHandler.ServeHTTP(w, r)
	})
	return h2c.NewHandler(mixed, &http2.Server{})
}

// StartHybridService starts a single listener on addr serving both HTTP API
// requests and gRPC ApiBridge requests on the same port.
func StartHybridService(addr string, opts ...ServerOption) error {
	cfg := buildServerConfig(opts...)
	gs := grpc.NewServer(cfg.grpcOpts...)
	pb.RegisterApiBridgeServer(gs, &Server{cfg: cfg})

	httpSrv := &http.Server{
		Addr:      addr,
		Handler:   NewHybridHandler(cfg.handler, gs),
		TLSConfig: cfg.tlsConfig,
	}
	if cfg.tlsConfig != nil {
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			return err
		}
		defer ln.Close()
		tlsCfg := cfg.tlsConfig.Clone()
		ensureNextProto(tlsCfg, "h2")
		ensureNextProto(tlsCfg, "http/1.1")
		return httpSrv.Serve(tls.NewListener(ln, tlsCfg))
	}
	return httpSrv.ListenAndServe()
}

func ensureNextProto(cfg *tls.Config, proto string) {
	for _, p := range cfg.NextProtos {
		if p == proto {
			return
		}
	}
	cfg.NextProtos = append(cfg.NextProtos, proto)
}

// Invoke handles unary HTTP-over-gRPC requests in memory.
func (s *Server) Invoke(ctx context.Context, req *pb.ApiRequest) (*pb.ApiResponse, error) {
	if req == nil {
		return nil, status.Error(codes.InvalidArgument, "request is nil")
	}

	var body io.Reader
	if len(req.Body) > 0 {
		body = bytes.NewReader(req.Body)
	}

	httpReq, err := s.buildHTTPRequest(ctx, req.Method, req.Path, req.Query, req.Headers, body, int64(len(req.Body)))
	if err != nil {
		return nil, status.Errorf(codes.InvalidArgument, "build http request: %v", err)
	}

	rec := newMemoryResponseWriter()
	s.cfg.handler.ServeHTTP(rec, httpReq)

	return &pb.ApiResponse{
		StatusCode:  int32(rec.statusCode),
		Headers:     headerToProto(rec.header),
		ContentType: rec.header.Get("Content-Type"),
		Body:        rec.body.Bytes(),
	}, nil
}

// InvokeStream handles full-duplex streaming HTTP-over-gRPC calls, enabling
// large uploads (e.g. multipart.Reader) and streaming downloads (e.g. api.NewStream)
// without buffering the entire payload in memory.
func (s *Server) InvokeStream(stream pb.ApiBridge_InvokeStreamServer) error {
	first, err := stream.Recv()
	if err != nil {
		if errors.Is(err, io.EOF) {
			return status.Error(codes.InvalidArgument, "missing stream request metadata")
		}
		return err
	}
	meta := first.GetMeta()
	if meta == nil {
		return status.Error(codes.InvalidArgument, "first stream frame must contain meta")
	}

	pr, pw := io.Pipe()
	defer pr.Close()

	// Pump incoming request body chunks into the pipe concurrently while the
	// HTTP handler executes. When InvokeStream returns, gRPC cancels the stream
	// context which unblocks stream.Recv if the handler returned early without
	// draining the request body.
	go func() {
		for {
			chunk, recvErr := stream.Recv()
			if recvErr != nil {
				if errors.Is(recvErr, io.EOF) {
					_ = pw.Close()
				} else {
					_ = pw.CloseWithError(recvErr)
				}
				return
			}
			switch payload := chunk.Payload.(type) {
			case *pb.StreamRequestChunk_Data:
				if len(payload.Data) == 0 {
					continue
				}
				if _, wErr := pw.Write(payload.Data); wErr != nil {
					// Handler already closed the request body (io.ErrClosedPipe).
					return
				}
			case *pb.StreamRequestChunk_Meta:
				_ = pw.CloseWithError(status.Error(codes.InvalidArgument, "duplicate meta frame in stream request"))
				return
			}
		}
	}()

	httpReq, err := s.buildHTTPRequest(stream.Context(), meta.Method, meta.Path, meta.Query, meta.Headers, pr, -1)
	if err != nil {
		return status.Errorf(codes.InvalidArgument, "build http request: %v", err)
	}

	rw := newStreamResponseWriter(stream, s.cfg.streamChunkSize)
	s.cfg.handler.ServeHTTP(rw, httpReq)
	return rw.Finish()
}

func (s *Server) buildHTTPRequest(
	ctx context.Context,
	method string,
	rawPath string,
	query map[string]*pb.StringList,
	headers map[string]*pb.StringList,
	body io.Reader,
	contentLength int64,
) (*http.Request, error) {
	method = strings.ToUpper(strings.TrimSpace(method))
	if method == "" {
		method = http.MethodGet
	}
	rawPath = strings.TrimSpace(rawPath)
	if rawPath == "" {
		rawPath = "/"
	}
	if !strings.HasPrefix(rawPath, "/") {
		rawPath = "/" + rawPath
	}

	u, err := url.Parse(rawPath)
	if err != nil {
		return nil, fmt.Errorf("invalid path %q: %w", rawPath, err)
	}

	if len(query) > 0 {
		q := u.Query()
		for k, list := range query {
			if list == nil {
				continue
			}
			for _, v := range list.Values {
				q.Add(k, v)
			}
		}
		u.RawQuery = q.Encode()
	}

	target := "http://grpc.local" + u.RequestURI()
	httpReq, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		return nil, err
	}
	httpReq.ContentLength = contentLength
	httpReq.RequestURI = u.RequestURI()

	// Apply explicit HTTP headers from the protobuf request.
	for k, list := range headers {
		if list == nil {
			continue
		}
		for _, v := range list.Values {
			httpReq.Header.Add(k, v)
		}
	}

	// Optionally forward incoming gRPC metadata without overwriting explicit headers.
	s.applyForwardedMetadata(ctx, httpReq.Header)

	if host := httpReq.Header.Get("Host"); host != "" {
		httpReq.Host = host
	}
	return httpReq, nil
}

func (s *Server) applyForwardedMetadata(ctx context.Context, h http.Header) {
	if !s.cfg.forwardAllMetadata && len(s.cfg.forwardMetadata) == 0 {
		return
	}
	md, ok := metadata.FromIncomingContext(ctx)
	if !ok {
		return
	}
	for k, vals := range md {
		lk := strings.ToLower(k)
		if strings.HasPrefix(lk, ":") || strings.HasPrefix(lk, "grpc-") || lk == "content-type" || lk == "user-agent" || lk == "te" {
			continue
		}
		if !s.cfg.forwardAllMetadata {
			if _, allow := s.cfg.forwardMetadata[lk]; !allow {
				continue
			}
		}
		if len(h.Values(k)) > 0 {
			continue
		}
		for _, v := range vals {
			h.Add(k, v)
		}
	}
}
