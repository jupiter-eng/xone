package middleware

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/jupiter-eng/xone/internal/testkit"
)

// ---- SetRoute ----

// gatewayEngine routes nothing of its own: every request reaches h through NoRoute, the way a
// gateway matching against a table of its own receives them.
func gatewayEngine(h gin.HandlerFunc) *gin.Engine {
	e := gin.New()
	e.Use(LogScope(), Trace(), Log(), Metric(), Recover(nil))
	e.NoRoute(h)
	return e
}

// spanRoute returns the span's http.route attribute.
func spanRoute(s tracetest.SpanStub) string {
	for _, kv := range s.Attributes {
		if kv.Key == "http.route" {
			return kv.Value.Emit()
		}
	}
	return ""
}

// accessRoute returns the route field of the one access log line.
func accessRoute(t *testing.T, lines []map[string]any) any {
	t.Helper()
	var access []map[string]any
	for _, l := range lines {
		if l["msg"] == "request completed" {
			access = append(access, l)
		}
	}
	if len(access) != 1 {
		t.Fatalf("exactly one access log line should be written, got=%d", len(access))
	}
	return access[0]["route"]
}

func TestSetRoute_RequestThroughNoRouteRecordedUnderTheDeclaredRoute(t *testing.T) {
	// Without it a gateway records every request as unmatched, and observing by route is lost.
	lines := capture(t)
	spans := recording(t)
	m := withMetrics(t)
	const route = "/billing/api/v1/bills/{billId}"
	gatewayEngine(func(c *gin.Context) {
		SetRoute(c, route)
		c.Status(200)
	}).ServeHTTP(httptest.NewRecorder(), get("/billing/api/v1/bills/123"))

	if out := testkit.Scrape(m.Handler); !strings.Contains(out,
		`http_requests_total{method="GET",route="`+route+`",status="200"} 1`) {
		t.Errorf("the metric should carry the declared route\ngot=\n%s", out)
	}
	got := spans()
	if len(got) != 1 {
		t.Fatalf("exactly one span should be produced, got=%d", len(got))
	}
	if got[0].Name != "GET "+route || spanRoute(got[0]) != route {
		t.Errorf("the span should be renamed to the declared route, got name=%q http.route=%q", got[0].Name, spanRoute(got[0]))
	}
	if r := accessRoute(t, lines()); r != route {
		t.Errorf("the access log should carry the declared route, got=%v", r)
	}
}

func TestSetRoute_NotCalledLeavesUnmatched(t *testing.T) {
	spans := recording(t)
	m := withMetrics(t)
	_ = capture(t)
	gatewayEngine(func(c *gin.Context) { c.Status(404) }).ServeHTTP(httptest.NewRecorder(), get("/nope/1"))

	if out := testkit.Scrape(m.Handler); !strings.Contains(out, `route="unmatched"`) {
		t.Errorf("without SetRoute the request stays unmatched\ngot=\n%s", out)
	}
	if got := spans(); len(got) != 1 || got[0].Name != "GET unmatched" {
		t.Errorf("without SetRoute the span keeps its name, got=%v", got)
	}
}

func TestSetRoute_EmptyRouteIgnored(t *testing.T) {
	m := withMetrics(t)
	serve(t, get("/hello/1"), []gin.HandlerFunc{Metric()}, func(c *gin.Context) {
		SetRoute(c, "")
		c.Status(200)
	})
	if out := testkit.Scrape(m.Handler); !strings.Contains(out, `route="/hello/:id"`) {
		t.Errorf("an empty route should fall back to gin's match\ngot=\n%s", out)
	}
}

func TestSetRoute_LeavesFullPathAlone(t *testing.T) {
	// Callers decide on c.FullPath() (audit exclusions, permission tables): recording a route must
	// not change gin's own answer.
	var full string
	serve(t, get("/hello/1"), []gin.HandlerFunc{Trace(), Metric()}, func(c *gin.Context) {
		SetRoute(c, "/other")
		full = c.FullPath()
		c.Status(200)
	})
	if full != "/hello/:id" {
		t.Errorf("FullPath should still be gin's match, got=%q", full)
	}
}

func TestSetRoute_CallerKeysDoNotCollide(t *testing.T) {
	m := withMetrics(t)
	serve(t, get("/hello/1"), []gin.HandlerFunc{Metric()}, func(c *gin.Context) {
		c.Set("route", "/from-caller")
		c.Set("routeKey", "/from-caller")
		c.Status(200)
	})
	out := testkit.Scrape(m.Handler)
	if strings.Contains(out, "/from-caller") || !strings.Contains(out, `route="/hello/:id"`) {
		t.Errorf("a caller's own keys should not be taken as the route\ngot=\n%s", out)
	}
}

func TestSetRoute_PanicAfterSetRouteRecordedUnderIt(t *testing.T) {
	m := withMetrics(t)
	_ = capture(t)
	gatewayEngine(func(c *gin.Context) {
		SetRoute(c, "/orders/{id}")
		panic("boom")
	}).ServeHTTP(httptest.NewRecorder(), get("/orders/1"))

	if out := testkit.Scrape(m.Handler); !strings.Contains(out, `route="/orders/{id}",status="500"`) {
		t.Errorf("a panic should be counted under the declared route\ngot=\n%s", out)
	}
}

func TestSetRoute_AbortAfterSetRouteRecordedUnderIt(t *testing.T) {
	// httputil.ReverseProxy aborts with http.ErrAbortHandler when the upstream goes away mid-response,
	// which passes through every layer carrying a panic.
	spans := recording(t)
	m := withMetrics(t)
	_ = capture(t)
	func() {
		defer func() {
			if got := recover(); got != http.ErrAbortHandler {
				t.Fatalf("ErrAbortHandler should travel all the way to net/http, got=%v", got)
			}
		}()
		gatewayEngine(func(c *gin.Context) {
			SetRoute(c, "/stream/{id}")
			c.String(200, "partial")
			panic(http.ErrAbortHandler)
		}).ServeHTTP(httptest.NewRecorder(), get("/stream/1"))
	}()

	if out := testkit.Scrape(m.Handler); !strings.Contains(out, `route="/stream/{id}",status="499"`) {
		t.Errorf("an abort should be counted as 499 under the declared route\ngot=\n%s", out)
	}
	if got := spans(); len(got) != 1 || got[0].Name != "GET /stream/{id}" {
		t.Errorf("the aborted span should carry the declared route, got=%v", got)
	}
}

// onStart records the name every span starts with, which is what a SpanProcessor sees in OnStart.
type onStart struct{ names *[]string }

func (p onStart) OnStart(_ context.Context, s sdktrace.ReadWriteSpan) {
	*p.names = append(*p.names, s.Name())
}
func (onStart) OnEnd(sdktrace.ReadOnlySpan)      {}
func (onStart) Shutdown(context.Context) error   { return nil }
func (onStart) ForceFlush(context.Context) error { return nil }

// startNames installs a tracing setup of its own and returns a function yielding the names the
// spans started with.
func startNames(t *testing.T) func() []string {
	t.Helper()
	var names []string
	tp := sdktrace.NewTracerProvider(sdktrace.WithSampler(sdktrace.AlwaysSample()),
		sdktrace.WithSpanProcessor(onStart{names: &names}))
	old := otel.GetTracerProvider()
	otel.SetTracerProvider(tp)
	t.Cleanup(func() { otel.SetTracerProvider(old) })
	return func() []string { return names }
}

func TestSetRoute_SpanStartsUnderTheRouteKnownBeforeTheHandler(t *testing.T) {
	// Pins what the documentation promises: OnStart sees the first name, OnEnd the final one.
	started := startNames(t)
	gatewayEngine(func(c *gin.Context) {
		SetRoute(c, "/orders/{id}")
		c.Status(200)
	}).ServeHTTP(httptest.NewRecorder(), get("/orders/1"))

	if got := started(); len(got) != 1 || got[0] != "GET unmatched" {
		t.Errorf("the span should start under the route known before the handler ran, got=%q", got)
	}
}
