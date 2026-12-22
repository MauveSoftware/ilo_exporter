// SPDX-FileCopyrightText: (c) Mauve Mailorder Software GmbH & Co. KG, 2022. Licensed under [MIT](LICENSE) license.
//
// SPDX-License-Identifier: MIT

package main

import (
	"context"
	"encoding/pem"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	collectortrace "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/proto"
)

func TestNewCollectorConfig(t *testing.T) {
	tests := []struct {
		name         string
		protocol     string
		endpoint     string
		grpcEndpoint string
		env          map[string]string
		want         collectorConfig
		wantErr      string
	}{
		{
			name: "defaults",
			want: collectorConfig{protocol: protocolGRPC},
		},
		{
			name:     "flags",
			protocol: protocolHTTP,
			endpoint: "https://otel.example.com:4318",
			want:     collectorConfig{protocol: protocolHTTP, endpoint: "https://otel.example.com:4318"},
		},
		{
			name: "protocol from generic environment variable",
			env:  map[string]string{"OTEL_EXPORTER_OTLP_PROTOCOL": protocolHTTP},
			want: collectorConfig{protocol: protocolHTTP},
		},
		{
			name: "protocol from signal specific environment variable",
			env: map[string]string{
				"OTEL_EXPORTER_OTLP_TRACES_PROTOCOL": protocolHTTP,
				"OTEL_EXPORTER_OTLP_PROTOCOL":        protocolGRPC,
			},
			want: collectorConfig{protocol: protocolHTTP},
		},
		{
			name:     "flag takes precedence over environment variable",
			protocol: protocolGRPC,
			env:      map[string]string{"OTEL_EXPORTER_OTLP_TRACES_PROTOCOL": protocolHTTP},
			want:     collectorConfig{protocol: protocolGRPC},
		},
		{
			name:         "deprecated gRPC endpoint",
			grpcEndpoint: "collector:4317",
			env:          map[string]string{"OTEL_EXPORTER_OTLP_PROTOCOL": protocolHTTP},
			want:         collectorConfig{protocol: protocolGRPC, endpoint: "collector:4317"},
		},
		{
			name:         "deprecated gRPC endpoint with endpoint",
			endpoint:     "collector:4317",
			grpcEndpoint: "collector:4317",
			wantErr:      "mutually exclusive",
		},
		{
			name:         "deprecated gRPC endpoint with HTTP",
			protocol:     protocolHTTP,
			grpcEndpoint: "collector:4317",
			wantErr:      "requires protocol grpc",
		},
		{
			name:     "unsupported protocol",
			protocol: "http/json",
			wantErr:  "invalid tracing protocol",
		},
		{
			name:     "unsupported scheme",
			endpoint: "ftp://collector:4318",
			wantErr:  "invalid tracing endpoint",
		},
		{
			name:     "URL without host",
			endpoint: "http:///v1/traces",
			wantErr:  "invalid tracing endpoint",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := newCollectorConfig(tt.protocol, tt.endpoint, tt.grpcEndpoint, func(key string) string {
				return tt.env[key]
			})

			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("got error %v, want error containing %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got != tt.want {
				t.Errorf("got %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestEndpointForLogHidesCredentials(t *testing.T) {
	cfg := collectorConfig{protocol: protocolHTTP, endpoint: "https://user:secret@otel.example.com:4318"}

	if got := cfg.endpointForLog(); strings.Contains(got, "secret") {
		t.Errorf("expected the password to be redacted, got %s", got)
	}
}

// otlpRequest is an export request received by a fake OTLP/HTTP receiver
type otlpRequest struct {
	path        string
	contentType string
	header      string
	spans       int
}

// newOTLPHTTPReceiver starts a fake OTLP/HTTP receiver. start is httptest.NewServer or httptest.NewTLSServer.
func newOTLPHTTPReceiver(t *testing.T, start func(http.Handler) *httptest.Server) (*httptest.Server, <-chan otlpRequest) {
	t.Helper()

	received := make(chan otlpRequest, 10)
	srv := start(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}

		req := &collectortrace.ExportTraceServiceRequest{}
		if err := proto.Unmarshal(body, req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}

		received <- otlpRequest{
			path:        r.URL.Path,
			contentType: r.Header.Get("Content-Type"),
			header:      r.Header.Get("X-Test-Token"),
			spans:       countSpans(req),
		}

		w.Header().Set("Content-Type", "application/x-protobuf")
		b, _ := proto.Marshal(&collectortrace.ExportTraceServiceResponse{})
		_, _ = w.Write(b)
	}))
	t.Cleanup(srv.Close)

	return srv, received
}

func countSpans(req *collectortrace.ExportTraceServiceRequest) int {
	n := 0
	for _, rs := range req.GetResourceSpans() {
		for _, ss := range rs.GetScopeSpans() {
			n += len(ss.GetSpans())
		}
	}

	return n
}

// exportSpan sends a single span using the exporter of cfg
func exportSpan(t *testing.T, cfg collectorConfig) {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	exp, err := newCollectorExporter(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}

	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exp))
	_, span := tp.Tracer("test").Start(ctx, "test")
	span.End()

	if err := tp.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
}

func receive[T any](t *testing.T, ch <-chan T) T {
	t.Helper()

	select {
	case v := <-ch:
		return v
	case <-time.After(10 * time.Second):
		t.Fatal("no export received")
		var zero T
		return zero
	}
}

func TestExportOTLPHTTP(t *testing.T) {
	tests := []struct {
		name     string
		endpoint func(srvURL string) string
		wantPath string
	}{
		{
			name:     "URL without path",
			endpoint: func(u string) string { return u },
			wantPath: "/v1/traces",
		},
		{
			name:     "URL with root path",
			endpoint: func(u string) string { return u + "/" },
			wantPath: "/v1/traces",
		},
		{
			name:     "URL with path",
			endpoint: func(u string) string { return u + "/otlp/v1/traces" },
			wantPath: "/otlp/v1/traces",
		},
		{
			name:     "host and port",
			endpoint: func(u string) string { return strings.TrimPrefix(u, "http://") },
			wantPath: "/v1/traces",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("OTEL_EXPORTER_OTLP_HEADERS", "x-test-token=secret")
			srv, received := newOTLPHTTPReceiver(t, httptest.NewServer)

			exportSpan(t, collectorConfig{protocol: protocolHTTP, endpoint: tt.endpoint(srv.URL)})

			got := receive(t, received)
			if got.path != tt.wantPath {
				t.Errorf("got path %s, want %s", got.path, tt.wantPath)
			}
			if got.contentType != "application/x-protobuf" {
				t.Errorf("got content type %s, want application/x-protobuf", got.contentType)
			}
			if got.header != "secret" {
				t.Errorf("expected header from OTEL_EXPORTER_OTLP_HEADERS, got %q", got.header)
			}
			if got.spans != 1 {
				t.Errorf("got %d spans, want 1", got.spans)
			}
		})
	}
}

func TestExportOTLPHTTPS(t *testing.T) {
	srv, received := newOTLPHTTPReceiver(t, httptest.NewTLSServer)

	ca := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("OTEL_EXPORTER_OTLP_CERTIFICATE", ca)

	exportSpan(t, collectorConfig{protocol: protocolHTTP, endpoint: srv.URL})

	if got := receive(t, received); got.path != "/v1/traces" || got.spans != 1 {
		t.Errorf("got %+v, want 1 span at /v1/traces", got)
	}
}

// traceService is a fake OTLP/gRPC receiver
type traceService struct {
	collectortrace.UnimplementedTraceServiceServer
	received chan otlpRequest
}

func (s *traceService) Export(ctx context.Context, req *collectortrace.ExportTraceServiceRequest) (*collectortrace.ExportTraceServiceResponse, error) {
	r := otlpRequest{spans: countSpans(req)}
	if md, ok := metadata.FromIncomingContext(ctx); ok && len(md.Get("x-test-token")) > 0 {
		r.header = md.Get("x-test-token")[0]
	}

	s.received <- r
	return &collectortrace.ExportTraceServiceResponse{}, nil
}

func TestExportOTLPGRPC(t *testing.T) {
	tests := []struct {
		name     string
		endpoint func(addr string) string
	}{
		{name: "host and port", endpoint: func(a string) string { return a }},
		{name: "URL", endpoint: func(a string) string { return "http://" + a }},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("OTEL_EXPORTER_OTLP_HEADERS", "x-test-token=secret")

			l, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}

			svc := &traceService{received: make(chan otlpRequest, 10)}
			gs := grpc.NewServer()
			collectortrace.RegisterTraceServiceServer(gs, svc)
			go func() { _ = gs.Serve(l) }()
			t.Cleanup(gs.Stop)

			exportSpan(t, collectorConfig{protocol: protocolGRPC, endpoint: tt.endpoint(l.Addr().String())})

			got := receive(t, svc.received)
			if got.spans != 1 {
				t.Errorf("got %d spans, want 1", got.spans)
			}
			if got.header != "secret" {
				t.Errorf("expected header from OTEL_EXPORTER_OTLP_HEADERS, got %q", got.header)
			}
		})
	}
}
