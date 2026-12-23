// SPDX-FileCopyrightText: (c) Mauve Mailorder Software GmbH & Co. KG, 2022. Licensed under [MIT](LICENSE) license.
//
// SPDX-License-Identifier: MIT

package main

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/MauveSoftware/ilo_exporter/internal/fakeilo"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

// tracedExporter is an exporter recording all spans, served like in production (mux and server span)
type tracedExporter struct {
	*exporter
	recorder *tracetest.SpanRecorder
	handler  http.Handler

	// traceparents contains the traceparent headers of the requests sent to the iLO
	traceparents []string
	mu           sync.Mutex
}

func newTracedExporter(t *testing.T, opts ...testOption) *tracedExporter {
	t.Helper()

	te := &tracedExporter{
		exporter: newTestExporter(t, opts...),
		recorder: tracetest.NewSpanRecorder(),
	}

	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(te.recorder))
	t.Cleanup(func() { _ = tp.Shutdown(context.Background()) })

	te.tracer = tp.Tracer("test")

	base := te.httpClient.Transport
	te.httpClient.Transport = instrumentTransport(roundTripFunc(func(r *http.Request) (*http.Response, error) {
		te.mu.Lock()
		te.traceparents = append(te.traceparents, r.Header.Get("traceparent"))
		te.mu.Unlock()

		return base.RoundTrip(r)
	}), tp)

	mux := http.NewServeMux()
	mux.Handle("/metrics", metricsHandler(te.exporter, tp))
	te.handler = mux

	return te
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

// scrape scrapes host and returns the spans of the scrape
func (te *tracedExporter) scrape(t *testing.T, r *http.Request) spans {
	t.Helper()

	before := len(te.recorder.Ended())

	w := httptest.NewRecorder()
	te.handler.ServeHTTP(w, r)

	return spans(te.recorder.Ended()[before:])
}

func metricsRequest(host string) *http.Request {
	return httptest.NewRequest(http.MethodGet, "/metrics?host="+host, nil)
}

type spans []sdktrace.ReadOnlySpan

// named returns the spans with the given name
func (s spans) named(name string) spans {
	var res spans
	for _, sp := range s {
		if sp.Name() == name {
			res = append(res, sp)
		}
	}

	return res
}

// one returns the only span with the given name
func (s spans) one(t *testing.T, name string) sdktrace.ReadOnlySpan {
	t.Helper()

	res := s.named(name)
	if len(res) != 1 {
		t.Fatalf("expected one span %q, got %d (spans: %s)", name, len(res), s.names())
	}

	return res[0]
}

// httpRequests returns the HTTP client spans of the requests with the given method, regardless of the span name
// chosen by the instrumentation
func (s spans) httpRequests(method string) spans {
	var res spans
	for _, sp := range s {
		if v, _ := attr(sp, "http.request.method"); sp.SpanKind() == trace.SpanKindClient && v.AsString() == method {
			res = append(res, sp)
		}
	}

	return res
}

// oneHTTPRequest returns the only HTTP client span of a request with the given method
func (s spans) oneHTTPRequest(t *testing.T, method string) sdktrace.ReadOnlySpan {
	t.Helper()

	res := s.httpRequests(method)
	if len(res) != 1 {
		t.Fatalf("expected one HTTP %s request, got %d (spans: %s)", method, len(res), s.names())
	}

	return res[0]
}

// childrenOf returns the spans whose parent is p
func (s spans) childrenOf(p sdktrace.ReadOnlySpan) spans {
	var res spans
	for _, sp := range s {
		if sp.Parent().SpanID() == p.SpanContext().SpanID() {
			res = append(res, sp)
		}
	}

	return res
}

// contains reports whether sc is the span context of one of the spans
func (s spans) contains(sc trace.SpanContext) bool {
	for _, sp := range s {
		if sp.SpanContext().SpanID() == sc.SpanID() {
			return true
		}
	}

	return false
}

// withEvent returns the spans having an event with the given name
func (s spans) withEvent(name string) spans {
	var res spans
	for _, sp := range s {
		for _, ev := range sp.Events() {
			if ev.Name == name {
				res = append(res, sp)
				break
			}
		}
	}

	return res
}

func (s spans) names() string {
	names := make([]string, len(s))
	for i, sp := range s {
		names[i] = sp.Name()
	}

	return strings.Join(names, ", ")
}

func attr(sp sdktrace.ReadOnlySpan, key attribute.Key) (attribute.Value, bool) {
	for _, kv := range sp.Attributes() {
		if kv.Key == key {
			return kv.Value, true
		}
	}

	return attribute.Value{}, false
}

func eventAttr(ev sdktrace.Event, key attribute.Key) (attribute.Value, bool) {
	for _, kv := range ev.Attributes {
		if kv.Key == key {
			return kv.Value, true
		}
	}

	return attribute.Value{}, false
}

func expectParent(t *testing.T, child, parent sdktrace.ReadOnlySpan) {
	t.Helper()

	if child.Parent().SpanID() != parent.SpanContext().SpanID() {
		t.Errorf("expected %q to be a child of %q", child.Name(), parent.Name())
	}
}

func TestTraceScrape(t *testing.T) {
	srv := fakeilo.New(t, mockupDir("ilo5"), fakeilo.WithCredentials(testUser, testPassword))
	te := newTracedExporter(t)

	got := te.scrape(t, metricsRequest(srv.Host()))

	server := got.one(t, "GET /metrics")
	if server.SpanKind() != trace.SpanKindServer {
		t.Errorf("expected server span, got %s", server.SpanKind())
	}

	scrape := got.one(t, "HandleMetricsRequest")
	expectParent(t, scrape, server)
	if v, _ := attr(scrape, "ilo.host"); v.AsString() != srv.Host() {
		t.Errorf("got ilo.host %q, want %q", v.AsString(), srv.Host())
	}
	if v, ok := attr(scrape, "ilo.up"); !ok || !v.AsBool() {
		t.Error("expected ilo.up to be true")
	}
	if v, _ := attr(scrape, "ilo.redfish.requests"); v.AsInt64() != int64(len(srv.Requests())) {
		t.Errorf("got ilo.redfish.requests %d, want %d", v.AsInt64(), len(srv.Requests()))
	}
	if v, _ := attr(scrape, "ilo.firmware_version"); v.AsString() == "" {
		t.Error("expected ilo.firmware_version to be set")
	}
	if scrape.Status().Code != codes.Unset {
		t.Errorf("expected status unset for a complete scrape, got %v", scrape.Status())
	}

	collect := got.one(t, "Collector.Collect")
	expectParent(t, collect, scrape)

	topo := got.one(t, "Topology.Get")
	expectParent(t, topo, collect)
	if v, _ := attr(topo, "ilo.topology.cache"); v.AsString() != "miss" {
		t.Errorf("got ilo.topology.cache %q, want miss", v.AsString())
	}

	discover := got.one(t, "Topology.Discover")
	expectParent(t, discover, topo)
	if n := len(got.childrenOf(discover).named("Client.Get")); n != 4 {
		t.Errorf("expected 4 requests of the discovery, got %d", n)
	}

	for _, name := range []string{"system", "manager", "power", "thermal", "battery", "processor", "storage", "memory"} {
		expectParent(t, got.one(t, "Collector."+name), collect)
	}

	// every request sent to the iLO has a client span below a Client.Get span
	requests := got.httpRequests(http.MethodGet)
	if len(requests) != len(srv.Requests()) {
		t.Errorf("got %d HTTP spans, want one per request (%d)", len(requests), len(srv.Requests()))
	}
	gets := got.named("Client.Get")
	for _, r := range requests {
		if !gets.contains(r.Parent()) {
			t.Errorf("expected HTTP span %v to be a child of a Client.Get span", r.Attributes())
		}

		for _, ev := range []string{"GetConn", "GotConn", "WroteRequest", "GotFirstResponseByte"} {
			if len(spans{r}.withEvent(ev)) == 0 {
				t.Errorf("expected event %s on HTTP span", ev)
			}
		}
	}

	for _, sp := range got {
		if sp.SpanContext().TraceID() != server.SpanContext().TraceID() {
			t.Errorf("expected span %q to belong to the trace of the scrape", sp.Name())
		}
	}

	// the second scrape uses the cached topology
	got = te.scrape(t, metricsRequest(srv.Host()))
	if v, _ := attr(got.one(t, "Topology.Get"), "ilo.topology.cache"); v.AsString() != "hit" {
		t.Errorf("got ilo.topology.cache %q, want hit", v.AsString())
	}
	if n := len(got.named("Topology.Discover")); n != 0 {
		t.Errorf("expected no discovery, got %d", n)
	}
}

func TestTraceContextIsContinuedButNotSentToILO(t *testing.T) {
	srv := fakeilo.New(t, mockupDir("ilo6"))
	te := newTracedExporter(t)

	const traceID = "4bf92f3577b34da6a3ce929d0e0e4736"
	r := metricsRequest(srv.Host())
	r.Header.Set("traceparent", "00-"+traceID+"-00f067aa0ba902b7-01")

	got := te.scrape(t, r)

	if id := got.one(t, "GET /metrics").SpanContext().TraceID().String(); id != traceID {
		t.Errorf("got trace ID %s, want the trace ID of the request %s", id, traceID)
	}

	te.mu.Lock()
	defer te.mu.Unlock()
	if len(te.traceparents) == 0 {
		t.Fatal("expected requests to the iLO")
	}
	for _, tp := range te.traceparents {
		if tp != "" {
			t.Fatalf("expected no traceparent header in requests to the iLO, got %s", tp)
		}
	}
}

func TestTraceFailedScrape(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	host := l.Addr().String()
	_ = l.Close()

	te := newTracedExporter(t)
	got := te.scrape(t, metricsRequest(host))

	scrape := got.one(t, "HandleMetricsRequest")
	if scrape.Status().Code != codes.Error {
		t.Errorf("expected status error, got %v", scrape.Status())
	}
	if v, ok := attr(scrape, "ilo.up"); !ok || v.AsBool() {
		t.Error("expected ilo.up to be false")
	}
	if v, _ := attr(scrape, "ilo.failed_collectors"); !strings.Contains(strings.Join(v.AsStringSlice(), ","), "system") {
		t.Errorf("expected system in ilo.failed_collectors, got %v", v.AsStringSlice())
	}

	req := got.oneHTTPRequest(t, http.MethodGet)
	if req.Status().Code != codes.Error {
		t.Errorf("expected failed HTTP span, got %v", req.Status())
	}
	if len(spans{req}.withEvent("ConnectDone")) == 0 {
		t.Error("expected ConnectDone event on the failed request")
	}
}

func TestTraceResourceNotReady(t *testing.T) {
	srv := fakeilo.New(t, mockupDir("ilo7-dl380a"), fakeilo.WithNotReady(notReadyPath, 1, 0))
	te := newTracedExporter(t, withExporter(func(e *exporter) { e.noExpand = true }))

	got := te.scrape(t, metricsRequest(srv.Host()))

	retried := got.named("Client.Get").withEvent("resource not ready")
	if len(retried) != 1 {
		t.Fatalf("expected one request with not ready event, got %d", len(retried))
	}

	get := retried[0]
	if v, _ := attr(get, "url.full"); !strings.HasSuffix(strings.TrimSuffix(v.AsString(), "/"), "/Storage/DA000002") {
		t.Errorf("expected not ready event for the storage, got %s", v.AsString())
	}
	if v, _ := attr(get, "redfish.retries"); v.AsInt64() != 1 {
		t.Errorf("got redfish.retries %d, want 1", v.AsInt64())
	}
	if get.Status().Code == codes.Error {
		t.Errorf("expected the retried request to succeed, got %v", get.Status())
	}
	if n := len(got.childrenOf(get).httpRequests(http.MethodGet)); n != 2 {
		t.Errorf("expected 2 HTTP spans for the retried request, got %d", n)
	}
}

func TestTraceExpandFallback(t *testing.T) {
	srv := fakeilo.New(t, mockupDir("ilo7-dl380a"), fakeilo.WithNotReady(notReadyPath, 1, 1))
	te := newTracedExporter(t)

	got := te.scrape(t, metricsRequest(srv.Host()))

	fallback := got.withEvent("expand fallback")
	if len(fallback) != 1 {
		t.Fatalf("expected one span with expand fallback event, got %d", len(fallback))
	}

	for _, ev := range fallback[0].Events() {
		if ev.Name != "expand fallback" {
			continue
		}

		if v, _ := eventAttr(ev, "reason"); v.AsString() != "not_ready" {
			t.Errorf("got reason %q, want not_ready", v.AsString())
		}
		if v, _ := eventAttr(ev, "path"); !strings.Contains(v.AsString(), "DA000002") {
			t.Errorf("expected path of the storage, got %q", v.AsString())
		}
	}
}

func TestTraceSessionLogin(t *testing.T) {
	srv := fakeilo.New(t, mockupDir("ilo6"), fakeilo.WithCredentials(testUser, testPassword), fakeilo.WithoutBasicAuth())
	te := newTracedExporter(t, withSessions())

	got := te.scrape(t, metricsRequest(srv.Host()))

	if !got.named("Client.Get").contains(got.oneHTTPRequest(t, http.MethodPost).Parent()) {
		t.Error("expected the login to be a child of a Client.Get span")
	}
	if len(got.named("Client.Get").withEvent("session login")) == 0 {
		t.Error("expected session login event")
	}

	srv.ExpireSessions()
	got = te.scrape(t, metricsRequest(srv.Host()))
	if len(got.named("Client.Get").withEvent("session expired")) == 0 {
		t.Error("expected session expired event")
	}
	if n := len(got.httpRequests(http.MethodPost)); n != 1 {
		t.Errorf("expected one login after expiry, got %d", n)
	}
}

func TestTraceRejectedRequest(t *testing.T) {
	f, err := parseTargetFilter("10.0.0.0/8")
	if err != nil {
		t.Fatal(err)
	}
	te := newTracedExporter(t, withExporter(func(e *exporter) { e.targets = f }))

	got := te.scrape(t, metricsRequest("192.168.0.1"))

	server := got.one(t, "GET /metrics")
	if v, _ := attr(server, "http.response.status_code"); v.AsInt64() != http.StatusForbidden {
		t.Errorf("got status code %d, want %d", v.AsInt64(), http.StatusForbidden)
	}
	if n := len(got.named("HandleMetricsRequest")); n != 0 {
		t.Errorf("expected no scrape span for a rejected request, got %d", n)
	}
}
