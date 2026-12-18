package xgin

import (
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/jupiter-eng/xone/xgin/middleware"
	"github.com/jupiter-eng/xone/xmetric"
)

// ---- MetricEndpoint ----

func endpointOff(c *Config) { c.MetricEndpoint = false }

func TestMetricEndpoint_OffLeavesMetricPathToTheApplication(t *testing.T) {
	// A server facing the outside must not answer /metrics; the path is then the application's, and
	// a request on it is logged and traced like any other.
	buf := captureLog(t)
	exp := tracetest.NewInMemoryExporter()
	old := otel.GetTracerProvider()
	otel.SetTracerProvider(sdktrace.NewTracerProvider(sdktrace.WithSyncer(exp)))
	t.Cleanup(func() { otel.SetTracerProvider(old) })
	var reached string
	g := New().WithConfig(configWith(endpointOff)).WithRoutes(func(e *gin.Engine) {
		e.NoRoute(func(c *gin.Context) {
			reached = c.Request.URL.Path
			c.String(404, "gateway")
		})
	})

	w := doRequest(t, g.Engine(), "GET", "/metrics")
	if reached != "/metrics" || w.Code != 404 || w.Body.String() != "gateway" {
		t.Fatalf("/metrics should reach the application's NoRoute, got code=%d body=%q", w.Code, w.Body.String())
	}
	if w.Header().Get(middleware.TraceIDHeader) == "" || len(exp.GetSpans()) != 1 {
		t.Errorf("with the endpoint off, a request on MetricPath should be traced like any other, spans=%d", len(exp.GetSpans()))
	}
	if !strings.Contains(buf.String(), "/metrics") {
		t.Errorf("with the endpoint off, a request on MetricPath should be access-logged: %s", buf.String())
	}
}

func TestMetricEndpoint_OffAllowsACatchAllRoute(t *testing.T) {
	// With the endpoint served, gin refuses /*path beside /metrics; off, nothing stands in the way.
	g := New().WithConfig(configWith(endpointOff)).WithRoutes(func(e *gin.Engine) {
		e.Any("/*path", func(c *gin.Context) { c.Status(204) })
	})
	if w := doRequest(t, g.Engine(), "GET", "/metrics"); w.Code != 204 {
		t.Errorf("the catch-all route should answer /metrics, got=%d", w.Code)
	}
	if g.confErr != nil {
		t.Errorf("a catch-all route should not be a config error with the endpoint off: %v", g.confErr)
	}
}

func TestMetricEndpoint_OffStillRecordsAndAnInternalServerExportsIt(t *testing.T) {
	public := New().WithConfig(configWith(endpointOff)).WithRoutes(func(e *gin.Engine) {
		e.GET("/orders/:id", func(c *gin.Context) { c.Status(200) })
	})
	doRequest(t, public.Engine(), "GET", "/orders/1")

	internal := New().WithConfig(configWith(func(c *Config) { c.Port, c.Metric = 9090, false })).
		WithRoutes(func(e *gin.Engine) { e.GET("/metrics", gin.WrapH(xmetric.Handler())) })
	body := doRequest(t, internal.Engine(), "GET", "/metrics").Body.String()
	if !strings.Contains(body, `route="/orders/:id"`) {
		t.Errorf("the internal server should export the requests the public one recorded\ngot=\n%s", body)
	}
}

func TestMetricEndpoint_HasNoEffectWithMetricOff(t *testing.T) {
	g := New().WithConfig(configWith(func(c *Config) { c.Metric, c.MetricEndpoint = false, true }))
	if w := doRequest(t, g.Engine(), "GET", "/metrics"); w.Code == 200 {
		t.Error("with Metric off there is no endpoint, whatever MetricEndpoint says")
	}
}

func TestMetricEndpoint_OffDoesNotValidateMetricPath(t *testing.T) {
	c := DefaultConfig()
	c.MetricEndpoint, c.MetricPath = false, "metrics"
	if err := c.Validate(); err != nil {
		t.Errorf("MetricPath is unused with the endpoint off and should not be checked: %v", err)
	}
}
