package apigrpc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"reflect"
	"strings"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	"go.aew.app/api.v1/grpc/pb"
)

// Client calls remote HTTP API routes exposed via ApiBridge over gRPC.
type Client struct {
	raw  pb.ApiBridgeClient
	conn *grpc.ClientConn
}

// NewClient wraps an existing gRPC connection (managed by the caller).
func NewClient(cc grpc.ClientConnInterface) *Client {
	return &Client{raw: pb.NewApiBridgeClient(cc)}
}

// Dial connects to a gRPC ApiBridge server using the provided gRPC dial options.
func Dial(target string, opts ...grpc.DialOption) (*Client, error) {
	conn, err := grpc.NewClient(target, opts...)
	if err != nil {
		return nil, err
	}
	return &Client{
		raw:  pb.NewApiBridgeClient(conn),
		conn: conn,
	}, nil
}

// DialInsecure connects to a plaintext gRPC ApiBridge server (convenience for
// internal mesh / local development).
func DialInsecure(target string, opts ...grpc.DialOption) (*Client, error) {
	allOpts := make([]grpc.DialOption, 0, len(opts)+1)
	allOpts = append(allOpts, grpc.WithTransportCredentials(insecure.NewCredentials()))
	allOpts = append(allOpts, opts...)
	return Dial(target, allOpts...)
}

// Raw returns the underlying generated pb.ApiBridgeClient.
func (c *Client) Raw() pb.ApiBridgeClient {
	return c.raw
}

// Close closes the underlying *grpc.ClientConn if this Client created it via
// Dial or DialInsecure.
func (c *Client) Close() error {
	if c.conn != nil {
		return c.conn.Close()
	}
	return nil
}

// Response is the decoded response from a unary ApiBridge.Invoke call.
type Response struct {
	StatusCode  int
	Headers     http.Header
	ContentType string
	Body        []byte
}

// String returns the response body as a string.
func (r *Response) String() string {
	return string(r.Body)
}

// Header returns the first value associated with the given header key.
func (r *Response) Header(key string) string {
	return r.Headers.Get(key)
}

// Cookies parses and returns the cookies set in the Set-Cookie headers.
func (r *Response) Cookies() []*http.Cookie {
	resp := &http.Response{Header: r.Headers}
	return resp.Cookies()
}

// JSON unmarshals the response body into out.
func (r *Response) JSON(out any) error {
	return json.Unmarshal(r.Body, out)
}

// StreamResponse represents a streaming response from ApiBridge.InvokeStream.
// Callers MUST close Body when done reading.
type StreamResponse struct {
	StatusCode  int
	Headers     http.Header
	ContentType string
	Body        io.ReadCloser
}

// Header returns the first value associated with the given header key.
func (r *StreamResponse) Header(key string) string {
	return r.Headers.Get(key)
}

type callConfig struct {
	query           url.Values
	headers         http.Header
	body            []byte
	bodyErr         error
	grpcOpts        []grpc.CallOption
	streamChunkSize int
}

// CallOption configures an individual API invocation on Client.
type CallOption func(*callConfig)

// WithQuery appends a query parameter.
func WithQuery(key, value string) CallOption {
	return func(c *callConfig) {
		if c.query == nil {
			c.query = make(url.Values)
		}
		c.query.Add(key, value)
	}
}

// WithQueries merges a url.Values map into the request query parameters.
func WithQueries(values url.Values) CallOption {
	return func(c *callConfig) {
		if c.query == nil {
			c.query = make(url.Values, len(values))
		}
		for k, vs := range values {
			for _, v := range vs {
				c.query.Add(k, v)
			}
		}
	}
}

// WithHeader appends an HTTP request header.
func WithHeader(key, value string) CallOption {
	return func(c *callConfig) {
		if c.headers == nil {
			c.headers = make(http.Header)
		}
		c.headers.Add(key, value)
	}
}

// WithHeaders merges an http.Header map into the request headers.
func WithHeaders(h http.Header) CallOption {
	return func(c *callConfig) {
		if c.headers == nil {
			c.headers = make(http.Header, len(h))
		}
		for k, vs := range h {
			for _, v := range vs {
				c.headers.Add(k, v)
			}
		}
	}
}

// WithCookie attaches a Cookie header entry to the request.
func WithCookie(cookie *http.Cookie) CallOption {
	return func(c *callConfig) {
		if cookie == nil {
			return
		}
		if c.headers == nil {
			c.headers = make(http.Header)
		}
		s := fmt.Sprintf("%s=%s", cookie.Name, cookie.Value)
		if existing := c.headers.Get("Cookie"); existing != "" {
			c.headers.Set("Cookie", existing+"; "+s)
		} else {
			c.headers.Set("Cookie", s)
		}
	}
}

// WithBody sets the raw request body bytes.
func WithBody(b []byte) CallOption {
	return func(c *callConfig) {
		c.body = b
	}
}

// WithBodyString sets the request body from a string.
func WithBodyString(s string) CallOption {
	return func(c *callConfig) {
		c.body = []byte(s)
	}
}

// WithJSONBody marshals v as JSON and sets Content-Type to application/json
// unless a Content-Type header was already explicitly provided.
func WithJSONBody(v any) CallOption {
	return func(c *callConfig) {
		if v == nil {
			return
		}
		b, err := json.Marshal(v)
		if err != nil {
			c.bodyErr = fmt.Errorf("marshal json body: %w", err)
			return
		}
		c.body = b
		if c.headers == nil {
			c.headers = make(http.Header)
		}
		if c.headers.Get("Content-Type") == "" {
			c.headers.Set("Content-Type", "application/json;charset=utf-8")
		}
	}
}

// WithContentType sets the request Content-Type header.
func WithContentType(ct string) CallOption {
	return func(c *callConfig) {
		if c.headers == nil {
			c.headers = make(http.Header)
		}
		c.headers.Set("Content-Type", ct)
	}
}

// WithGRPCCallOptions forwards native google.golang.org/grpc.CallOption values.
func WithGRPCCallOptions(opts ...grpc.CallOption) CallOption {
	return func(c *callConfig) {
		c.grpcOpts = append(c.grpcOpts, opts...)
	}
}

// WithClientStreamChunkSize sets the chunk size used when streaming request
// bodies in DoStream (defaults to 64 KiB).
func WithClientStreamChunkSize(size int) CallOption {
	return func(c *callConfig) {
		if size > 0 {
			c.streamChunkSize = size
		}
	}
}

func buildCallConfig(opts ...CallOption) (*callConfig, error) {
	cfg := &callConfig{
		streamChunkSize: defaultStreamChunkSize,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(cfg)
		}
	}
	if cfg.bodyErr != nil {
		return nil, cfg.bodyErr
	}
	return cfg, nil
}

// Do invokes the remote HTTP API route via unary gRPC and returns the raw
// Response regardless of HTTP status code. Only transport / encoding errors are
// returned as a non-nil error.
func (c *Client) Do(ctx context.Context, method, path string, opts ...CallOption) (*Response, error) {
	cfg, err := buildCallConfig(opts...)
	if err != nil {
		return nil, err
	}
	pbResp, err := c.raw.Invoke(ctx, &pb.ApiRequest{
		Method:  strings.ToUpper(strings.TrimSpace(method)),
		Path:    path,
		Query:   valuesToProto(cfg.query),
		Headers: headerToProto(cfg.headers),
		Body:    cfg.body,
	}, cfg.grpcOpts...)
	if err != nil {
		return nil, err
	}
	return &Response{
		StatusCode:  int(pbResp.StatusCode),
		Headers:     protoToHeader(pbResp.Headers),
		ContentType: pbResp.ContentType,
		Body:        pbResp.Body,
	}, nil
}

// DoStream invokes the remote HTTP API route via bidirectional streaming gRPC.
// body may be nil for requests without a body (e.g. streaming downloads).
// The caller MUST close the returned StreamResponse.Body.
func (c *Client) DoStream(ctx context.Context, method, path string, body io.Reader, opts ...CallOption) (*StreamResponse, error) {
	cfg, err := buildCallConfig(opts...)
	if err != nil {
		return nil, err
	}

	streamCtx, cancel := context.WithCancel(ctx)
	stream, err := c.raw.InvokeStream(streamCtx, cfg.grpcOpts...)
	if err != nil {
		cancel()
		return nil, err
	}

	if err := stream.Send(&pb.StreamRequestChunk{
		Payload: &pb.StreamRequestChunk_Meta{
			Meta: &pb.StreamRequestMeta{
				Method:  strings.ToUpper(strings.TrimSpace(method)),
				Path:    path,
				Query:   valuesToProto(cfg.query),
				Headers: headerToProto(cfg.headers),
			},
		},
	}); err != nil {
		cancel()
		return nil, err
	}

	// Stream the request body in the background so large uploads and
	// concurrent response reading do not deadlock on flow control.
	go func() {
		defer func() { _ = stream.CloseSend() }()
		if body == nil && len(cfg.body) == 0 {
			return
		}
		if body == nil {
			_ = sendBytesInChunks(stream, cfg.body, cfg.streamChunkSize)
			return
		}
		buf := make([]byte, cfg.streamChunkSize)
		for {
			n, rErr := body.Read(buf)
			if n > 0 {
				chunk := make([]byte, n)
				copy(chunk, buf[:n])
				if sErr := stream.Send(&pb.StreamRequestChunk{
					Payload: &pb.StreamRequestChunk_Data{Data: chunk},
				}); sErr != nil {
					return
				}
			}
			if rErr != nil {
				return
			}
		}
	}()

	first, err := stream.Recv()
	if err != nil {
		cancel()
		return nil, err
	}
	meta := first.GetMeta()
	if meta == nil {
		cancel()
		return nil, errors.New("api grpc stream: first response frame missing meta")
	}

	pr, pw := io.Pipe()
	go func() {
		defer cancel()
		for {
			chunk, rErr := stream.Recv()
			if rErr != nil {
				if errors.Is(rErr, io.EOF) {
					_ = pw.Close()
				} else {
					_ = pw.CloseWithError(rErr)
				}
				return
			}
			if data := chunk.GetData(); len(data) > 0 {
				if _, wErr := pw.Write(data); wErr != nil {
					return
				}
			}
		}
	}()

	return &StreamResponse{
		StatusCode:  int(meta.StatusCode),
		Headers:     protoToHeader(meta.Headers),
		ContentType: meta.ContentType,
		Body: &cancelReadCloser{
			ReadCloser: pr,
			cancel:     cancel,
		},
	}, nil
}

type cancelReadCloser struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (c *cancelReadCloser) Close() error {
	c.cancel()
	return c.ReadCloser.Close()
}

func sendBytesInChunks(stream pb.ApiBridge_InvokeStreamClient, data []byte, chunkSize int) error {
	for len(data) > 0 {
		n := len(data)
		if n > chunkSize {
			n = chunkSize
		}
		if err := stream.Send(&pb.StreamRequestChunk{
			Payload: &pb.StreamRequestChunk_Data{Data: data[:n]},
		}); err != nil {
			return err
		}
		data = data[n:]
	}
	return nil
}

// Call invokes an HTTP API route over gRPC and decodes a 2xx response into T.
// Non-2xx responses return *HTTPError.
//
// Decoding rules match go.aew.app/api.v1's default serializer:
//   - T == string: returns string(body) directly (raw text responses)
//   - T == []byte: returns body directly
//   - otherwise: json.Unmarshal into T (zero value when body is empty)
func Call[T any](ctx context.Context, c *Client, method, path string, opts ...CallOption) (T, error) {
	var zero T
	resp, err := c.Do(ctx, method, path, opts...)
	if err != nil {
		return zero, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return zero, &HTTPError{
			StatusCode:  resp.StatusCode,
			Headers:     resp.Headers,
			ContentType: resp.ContentType,
			Body:        resp.Body,
		}
	}
	return decodeBody[T](resp.Body)
}

func decodeBody[T any](body []byte) (T, error) {
	var out T
	rt := reflect.TypeOf((*T)(nil)).Elem()
	if rt.Kind() == reflect.String && rt.PkgPath() == "" {
		reflect.ValueOf(&out).Elem().SetString(string(body))
		return out, nil
	}
	if rt.Kind() == reflect.Slice && rt.Elem().Kind() == reflect.Uint8 && rt.PkgPath() == "" {
		cp := make([]byte, len(body))
		copy(cp, body)
		reflect.ValueOf(&out).Elem().SetBytes(cp)
		return out, nil
	}
	if len(body) == 0 {
		return out, nil
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return out, fmt.Errorf("decode response into %s: %w", rt.String(), err)
	}
	return out, nil
}

// Get is shorthand for Call[T](ctx, c, http.MethodGet, path, opts...).
func Get[T any](ctx context.Context, c *Client, path string, opts ...CallOption) (T, error) {
	return Call[T](ctx, c, http.MethodGet, path, opts...)
}

// Post is shorthand for Call[T] with http.MethodPost and an optional JSON body.
// If body is []byte or string it is sent raw; otherwise it is JSON-encoded.
func Post[T any](ctx context.Context, c *Client, path string, body any, opts ...CallOption) (T, error) {
	return callWithBody[T](ctx, c, http.MethodPost, path, body, opts...)
}

// Put is shorthand for Call[T] with http.MethodPut and an optional body.
func Put[T any](ctx context.Context, c *Client, path string, body any, opts ...CallOption) (T, error) {
	return callWithBody[T](ctx, c, http.MethodPut, path, body, opts...)
}

// Patch is shorthand for Call[T] with http.MethodPatch and an optional body.
func Patch[T any](ctx context.Context, c *Client, path string, body any, opts ...CallOption) (T, error) {
	return callWithBody[T](ctx, c, http.MethodPatch, path, body, opts...)
}

// Delete is shorthand for Call[T](ctx, c, http.MethodDelete, path, opts...).
func Delete[T any](ctx context.Context, c *Client, path string, opts ...CallOption) (T, error) {
	return Call[T](ctx, c, http.MethodDelete, path, opts...)
}

func callWithBody[T any](ctx context.Context, c *Client, method, path string, body any, opts ...CallOption) (T, error) {
	allOpts := make([]CallOption, 0, len(opts)+1)
	if body != nil {
		switch b := body.(type) {
		case []byte:
			allOpts = append(allOpts, WithBody(b))
		case string:
			allOpts = append(allOpts, WithBodyString(b))
		default:
			allOpts = append(allOpts, WithJSONBody(b))
		}
	}
	allOpts = append(allOpts, opts...)
	return Call[T](ctx, c, method, path, allOpts...)
}
