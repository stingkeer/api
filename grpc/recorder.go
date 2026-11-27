package apigrpc

import (
	"bytes"
	"net/http"
	"net/url"

	"go.aew.app/api.v1/grpc/pb"
)

const defaultStreamChunkSize = 64 * 1024

// memoryResponseWriter is a lightweight in-memory http.ResponseWriter used to
// capture responses produced by the API HTTP pipeline for unary gRPC calls.
type memoryResponseWriter struct {
	header      http.Header
	body        bytes.Buffer
	statusCode  int
	wroteHeader bool
}

func newMemoryResponseWriter() *memoryResponseWriter {
	return &memoryResponseWriter{
		header:     make(http.Header),
		statusCode: http.StatusOK,
	}
}

func (w *memoryResponseWriter) Header() http.Header {
	return w.header
}

func (w *memoryResponseWriter) WriteHeader(statusCode int) {
	if w.wroteHeader {
		return
	}
	if statusCode <= 0 {
		statusCode = http.StatusOK
	}
	w.statusCode = statusCode
	w.wroteHeader = true
}

func (w *memoryResponseWriter) Write(p []byte) (int, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	return w.body.Write(p)
}

func (w *memoryResponseWriter) Flush() {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
}

// streamResponseWriter implements http.ResponseWriter and streams response
// metadata and body chunks directly onto an ApiBridge_InvokeStreamServer.
type streamResponseWriter struct {
	stream      pb.ApiBridge_InvokeStreamServer
	header      http.Header
	statusCode  int
	wroteHeader bool
	metaSent    bool
	chunkSize   int
	sendErr     error
}

func newStreamResponseWriter(stream pb.ApiBridge_InvokeStreamServer, chunkSize int) *streamResponseWriter {
	if chunkSize <= 0 {
		chunkSize = defaultStreamChunkSize
	}
	return &streamResponseWriter{
		stream:     stream,
		header:     make(http.Header),
		statusCode: http.StatusOK,
		chunkSize:  chunkSize,
	}
}

func (w *streamResponseWriter) Header() http.Header {
	return w.header
}

func (w *streamResponseWriter) WriteHeader(statusCode int) {
	if w.wroteHeader {
		return
	}
	if statusCode <= 0 {
		statusCode = http.StatusOK
	}
	w.statusCode = statusCode
	w.wroteHeader = true
}

func (w *streamResponseWriter) ensureMetaSent() error {
	if w.metaSent {
		return w.sendErr
	}
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	w.metaSent = true
	w.sendErr = w.stream.Send(&pb.StreamResponseChunk{
		Payload: &pb.StreamResponseChunk_Meta{
			Meta: &pb.StreamResponseMeta{
				StatusCode:  int32(w.statusCode),
				Headers:     headerToProto(w.header),
				ContentType: w.header.Get("Content-Type"),
			},
		},
	})
	return w.sendErr
}

func (w *streamResponseWriter) Write(p []byte) (int, error) {
	if w.sendErr != nil {
		return 0, w.sendErr
	}
	if err := w.ensureMetaSent(); err != nil {
		return 0, err
	}
	written := 0
	for len(p) > 0 {
		n := len(p)
		if n > w.chunkSize {
			n = w.chunkSize
		}
		chunk := make([]byte, n)
		copy(chunk, p[:n])
		if err := w.stream.Send(&pb.StreamResponseChunk{
			Payload: &pb.StreamResponseChunk_Data{Data: chunk},
		}); err != nil {
			w.sendErr = err
			return written, err
		}
		written += n
		p = p[n:]
	}
	return written, nil
}

func (w *streamResponseWriter) Flush() {
	_ = w.ensureMetaSent()
}

func (w *streamResponseWriter) Finish() error {
	if w.sendErr != nil {
		return w.sendErr
	}
	return w.ensureMetaSent()
}

func headerToProto(h http.Header) map[string]*pb.StringList {
	if len(h) == 0 {
		return nil
	}
	out := make(map[string]*pb.StringList, len(h))
	for k, vals := range h {
		copied := make([]string, len(vals))
		copy(copied, vals)
		out[k] = &pb.StringList{Values: copied}
	}
	return out
}

func protoToHeader(m map[string]*pb.StringList) http.Header {
	h := make(http.Header, len(m))
	for k, list := range m {
		if list == nil {
			continue
		}
		for _, v := range list.Values {
			h.Add(k, v)
		}
	}
	return h
}

func valuesToProto(v url.Values) map[string]*pb.StringList {
	if len(v) == 0 {
		return nil
	}
	out := make(map[string]*pb.StringList, len(v))
	for k, vals := range v {
		copied := make([]string, len(vals))
		copy(copied, vals)
		out[k] = &pb.StringList{Values: copied}
	}
	return out
}
