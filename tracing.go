// SPDX-FileCopyrightText: (c) Mauve Mailorder Software GmbH & Co. KG, 2022. Licensed under [MIT](LICENSE) license.
//
// SPDX-License-Identifier: MIT

package main

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"os"
	"strings"
	"time"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracegrpc"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/exporters/stdout/stdouttrace"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.43.0"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"
)

const (
	// protocolGRPC is the OTLP protocol using gRPC
	protocolGRPC = "grpc"

	// protocolHTTP is the OTLP protocol using HTTP with protobuf encoding
	protocolHTTP = "http/protobuf"

	// defaultTracesPath is the path OTLP/HTTP receivers accept spans at
	defaultTracesPath = "/v1/traces"
)

var (
	tracer = otel.GetTracerProvider().Tracer(
		"github.com/MauveSoftware/ilo_exporter",
		trace.WithInstrumentationVersion(version),
		trace.WithSchemaURL(semconv.SchemaURL),
	)

	// propagator reads the trace context of incoming requests (W3C Trace Context and Baggage)
	propagator = propagation.NewCompositeTextMapPropagator(propagation.TraceContext{}, propagation.Baggage{})
)

func initTracing(ctx context.Context, logger *slog.Logger) (func(), error) {
	if !*tracingEnabled {
		return initTracingWithNoop()
	}

	var exp sdktrace.SpanExporter
	switch *tracingProvider {
	case "stdout":
		logger.Info("Initialize tracing", "provider", "stdout")

		var err error
		exp, err = stdouttrace.New(stdouttrace.WithPrettyPrint())
		if err != nil {
			return nil, fmt.Errorf("failed to create stdout exporter: %w", err)
		}
	case "collector":
		cfg, err := newCollectorConfig(*tracingCollectorProtocol, *tracingCollectorEndpoint, *tracingGRPCEndpoint, os.Getenv)
		if err != nil {
			return nil, err
		}

		logger.Info("Initialize tracing", "provider", "collector", "protocol", cfg.protocol, "endpoint", cfg.endpointForLog())

		exp, err = newCollectorExporter(ctx, cfg)
		if err != nil {
			return nil, err
		}
	default:
		logger.Warn("Invalid value for tracing.provider, disabling tracing", "provider", *tracingProvider)
		return initTracingWithNoop()
	}

	res, err := newResource(ctx)
	if errors.Is(err, resource.ErrPartialResource) {
		logger.Warn("Tracing resource is incomplete", "err", err)
	} else if err != nil {
		return nil, fmt.Errorf("failed to create tracing resource: %w", err)
	}

	// the sampler is not set, so OTEL_TRACES_SAMPLER applies (default: parentbased_always_on)
	tp := sdktrace.NewTracerProvider(
		sdktrace.WithBatcher(exp),
		sdktrace.WithResource(res),
	)
	otel.SetTracerProvider(tp)
	otel.SetTextMapPropagator(propagator)
	otel.SetErrorHandler(otel.ErrorHandlerFunc(func(err error) {
		logger.Warn("OpenTelemetry error", "err", err)
	}))

	return shutdownTraceProvider(tp.Shutdown, logger), nil
}

func initTracingWithNoop() (func(), error) {
	tp := noop.NewTracerProvider()
	otel.SetTracerProvider(tp)

	return func() {}, nil
}

// collectorConfig configures the export of spans to an OpenTelemetry collector or backend using OTLP.
// Settings not configured here (headers, certificates, compression, timeout) are read from the
// OTEL_EXPORTER_OTLP_* environment variables by the exporters.
type collectorConfig struct {
	// protocol is protocolGRPC or protocolHTTP
	protocol string

	// endpoint is a URL (http: plaintext, https: TLS), host:port (plaintext) or empty
	// (OTEL_EXPORTER_OTLP_TRACES_ENDPOINT, OTEL_EXPORTER_OTLP_ENDPOINT or the default of the exporter)
	endpoint string
}

// newCollectorConfig validates the collector flags. The protocol defaults to OTEL_EXPORTER_OTLP_TRACES_PROTOCOL,
// OTEL_EXPORTER_OTLP_PROTOCOL or gRPC. grpcEndpoint is the value of the deprecated -tracing.collector.grpc-endpoint.
func newCollectorConfig(protocol, endpoint, grpcEndpoint string, getenv func(string) string) (collectorConfig, error) {
	if grpcEndpoint != "" {
		if endpoint != "" {
			return collectorConfig{}, errors.New("-tracing.collector.endpoint and -tracing.collector.grpc-endpoint are mutually exclusive")
		}
		if protocol != "" && protocol != protocolGRPC {
			return collectorConfig{}, fmt.Errorf("-tracing.collector.grpc-endpoint requires protocol %s (got %q)", protocolGRPC, protocol)
		}

		protocol, endpoint = protocolGRPC, grpcEndpoint
	}

	if protocol == "" {
		protocol = strings.TrimSpace(getenv("OTEL_EXPORTER_OTLP_TRACES_PROTOCOL"))
	}
	if protocol == "" {
		protocol = strings.TrimSpace(getenv("OTEL_EXPORTER_OTLP_PROTOCOL"))
	}
	if protocol == "" {
		protocol = protocolGRPC
	}

	if protocol != protocolGRPC && protocol != protocolHTTP {
		return collectorConfig{}, fmt.Errorf("invalid tracing protocol %q (valid: %s, %s)", protocol, protocolGRPC, protocolHTTP)
	}

	if isEndpointURL(endpoint) {
		if _, err := parseEndpointURL(endpoint); err != nil {
			return collectorConfig{}, err
		}
	}

	return collectorConfig{protocol: protocol, endpoint: endpoint}, nil
}

// endpointForLog returns the endpoint without credentials
func (c collectorConfig) endpointForLog() string {
	if c.endpoint == "" {
		return "(environment or default)"
	}

	if isEndpointURL(c.endpoint) {
		if u, err := parseEndpointURL(c.endpoint); err == nil {
			return u.Redacted()
		}
	}

	return c.endpoint
}

// isEndpointURL reports whether an endpoint is given as URL (otherwise host:port or empty)
func isEndpointURL(endpoint string) bool {
	return strings.Contains(endpoint, "://")
}

// parseEndpointURL parses an endpoint given as URL
func parseEndpointURL(endpoint string) (*url.URL, error) {
	u, err := url.Parse(endpoint)
	if err != nil {
		return nil, fmt.Errorf("invalid tracing endpoint: %w", err)
	}

	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("invalid tracing endpoint %q: expected http(s)://host[:port][/path] or host:port", u.Redacted())
	}

	return u, nil
}

// newCollectorExporter creates an OTLP exporter for the protocol and endpoint of cfg
func newCollectorExporter(ctx context.Context, cfg collectorConfig) (sdktrace.SpanExporter, error) {
	switch cfg.protocol {
	case protocolHTTP:
		var opts []otlptracehttp.Option
		switch {
		case isEndpointURL(cfg.endpoint):
			u, err := parseEndpointURL(cfg.endpoint)
			if err != nil {
				return nil, err
			}

			// a URL without path targets the root path, receivers expect spans at /v1/traces
			if u.Path == "" || u.Path == "/" {
				u.Path = defaultTracesPath
			}
			opts = append(opts, otlptracehttp.WithEndpointURL(u.String()))
		case cfg.endpoint != "":
			opts = append(opts, otlptracehttp.WithEndpoint(cfg.endpoint), otlptracehttp.WithInsecure())
		}

		exp, err := otlptracehttp.New(ctx, opts...)
		if err != nil {
			return nil, fmt.Errorf("failed to create OTLP/HTTP exporter: %w", err)
		}
		return exp, nil

	case protocolGRPC:
		var opts []otlptracegrpc.Option
		switch {
		case isEndpointURL(cfg.endpoint):
			u, err := parseEndpointURL(cfg.endpoint)
			if err != nil {
				return nil, err
			}

			opts = append(opts, otlptracegrpc.WithEndpointURL(u.String()))
		case cfg.endpoint != "":
			opts = append(opts, otlptracegrpc.WithEndpoint(cfg.endpoint), otlptracegrpc.WithInsecure())
		}

		exp, err := otlptracegrpc.New(ctx, opts...)
		if err != nil {
			return nil, fmt.Errorf("failed to create OTLP/gRPC exporter: %w", err)
		}
		return exp, nil

	default:
		return nil, fmt.Errorf("invalid tracing protocol %q", cfg.protocol)
	}
}

func shutdownTraceProvider(shutdownFunc func(ctx context.Context) error, logger *slog.Logger) func() {
	return func() {
		// the context passed to initTracing is already canceled on shutdown, so use a new one to flush pending spans
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		if err := shutdownFunc(ctx); err != nil {
			logger.Error("Failed to shutdown TracerProvider", "err", err)
		}
	}
}

// newResource describes the exporter. OTEL_SERVICE_NAME and OTEL_RESOURCE_ATTRIBUTES take precedence,
// e.g. to tell instances apart.
func newResource(ctx context.Context) (*resource.Resource, error) {
	return resource.New(ctx,
		resource.WithSchemaURL(semconv.SchemaURL),
		resource.WithTelemetrySDK(),
		resource.WithAttributes(
			semconv.ServiceName("ilo_exporter"),
			semconv.ServiceVersion(version),
		),
		resource.WithFromEnv(),
	)
}

// metricsHandler wraps the handler of the metrics endpoint in a server span. A trace context sent by the
// client (e.g. by Prometheus with tracing enabled) is continued.
func metricsHandler(h http.Handler, tp trace.TracerProvider) http.Handler {
	return otelhttp.NewHandler(h, "metrics",
		otelhttp.WithTracerProvider(tp),
		otelhttp.WithPropagators(propagator),
	)
}

// instrumentTransport creates a client span for every request sent to an iLO (including retries and session
// requests). The trace context is not sent to the iLO.
func instrumentTransport(rt http.RoundTripper, tp trace.TracerProvider) http.RoundTripper {
	return otelhttp.NewTransport(rt,
		otelhttp.WithTracerProvider(tp),
		otelhttp.WithPropagators(propagation.NewCompositeTextMapPropagator()),
		otelhttp.WithClientTrace(connectionTrace),
	)
}

// connectionTrace records the progress of a request as events of its span, which tells the time waiting for a
// connection (limited by -api.max-concurrent-requests) apart from the time the iLO takes to respond.
// Headers are not recorded, since they contain credentials (Authorization, X-Auth-Token).
func connectionTrace(ctx context.Context) *httptrace.ClientTrace {
	span := trace.SpanFromContext(ctx)

	return &httptrace.ClientTrace{
		GetConn: func(string) {
			span.AddEvent("GetConn")
		},
		GotConn: func(info httptrace.GotConnInfo) {
			span.AddEvent("GotConn", trace.WithAttributes(
				attribute.Bool("reused", info.Reused),
				attribute.Bool("was_idle", info.WasIdle),
			))
		},
		ConnectDone: func(_, _ string, err error) {
			span.AddEvent("ConnectDone", errorAttributes(err)...)
		},
		TLSHandshakeDone: func(_ tls.ConnectionState, err error) {
			span.AddEvent("TLSHandshakeDone", errorAttributes(err)...)
		},
		WroteRequest: func(info httptrace.WroteRequestInfo) {
			span.AddEvent("WroteRequest", errorAttributes(info.Err)...)
		},
		GotFirstResponseByte: func() {
			span.AddEvent("GotFirstResponseByte")
		},
	}
}

// errorAttributes returns the event options describing err (none if err is nil)
func errorAttributes(err error) []trace.EventOption {
	if err == nil {
		return nil
	}

	return []trace.EventOption{trace.WithAttributes(attribute.String("error", err.Error()))}
}

// recordError marks the span as failed if err is not nil
func recordError(span trace.Span, err error) {
	if err == nil {
		return
	}

	span.RecordError(err)
	span.SetStatus(codes.Error, err.Error())
}
