package xecho

import (
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/labstack/echo/v4"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/jupiter-eng/xone/internal/config"
	"github.com/jupiter-eng/xone/internal/testkit"
	"github.com/jupiter-eng/xone/xmetric"
)

// What XManagement.Port changes in xecho. The port itself is tested in xmanagement.

func TestManagementPort_LeavesMetricPathToTheApplication(t *testing.T) {
	// With the endpoint on this port as well, a route of the application's own on the path fails
	// startup.
	m, closer, err := xmetric.New(xmetric.Config{})
	if err != nil {
		t.Fatal(err)
	}
	defer closer.Close()
	m.Install()
	exp := tracetest.NewInMemoryExporter()
	old := otel.GetTracerProvider()
	otel.SetTracerProvider(sdktrace.NewTracerProvider(sdktrace.WithSyncer(exp)))
	t.Cleanup(func() { otel.SetTracerProvider(old) })
	buf := captureLog(t)
	testkit.UseConfigEnv(t, "XManagement:\n  Port: 9090\n")

	x := New().WithRoutes(func(e *echo.Echo) {
		e.GET("/metrics", func(c echo.Context) error { return c.String(200, "mine") })
	})
	if w := doRequest(t, x.Engine(), "GET", "/metrics"); w.Code != 200 || w.Body.String() != "mine" {
		t.Errorf("the application's own route must answer, got=%d %q", w.Code, w.Body.String())
	}
	if x.confErr != nil {
		t.Errorf("there is no collision left to report, got=%v", x.confErr)
	}

	// It is a path like any other from here on, and recording goes by Metric as before.
	if !strings.Contains(buf.String(), `"msg":"request completed"`) {
		t.Errorf("it must be access-logged, got=%s", buf.String())
	}
	if n := len(exp.GetSpans()); n != 1 {
		t.Errorf("it must open a span, got=%d", n)
	}
	if out := testkit.Scrape(m.Handler); !strings.Contains(out, `http_requests_total{method="GET",route="/metrics",status="200"} 1`) {
		t.Errorf("it must be counted, got=\n%s", out)
	}
}

func TestManagementPort_MetricFalseStillCountsNothing(t *testing.T) {
	// Where the metrics are served and whether requests are counted are two settings: moving the first must not turn
	// the second back on.
	m, closer, err := xmetric.New(xmetric.Config{})
	if err != nil {
		t.Fatal(err)
	}
	defer closer.Close()
	m.Install()
	testkit.UseConfigEnv(t, "XEcho:\n  Metric: false\nXManagement:\n  Port: 9090\n")
	x := New().WithRoutes(func(e *echo.Echo) { e.GET("/ping", func(c echo.Context) error { return c.String(200, "pong") }) })
	if w := doRequest(t, x.Engine(), "GET", "/ping"); w.Code != 200 {
		t.Fatalf("got=%d", w.Code)
	}
	if out := testkit.Scrape(m.Handler); strings.Contains(out, "http_requests_total") {
		t.Errorf("got=\n%s", out)
	}
}

func TestManagementPort_FollowsTheConfigFileAlone(t *testing.T) {
	// A server configured entirely in code reads no file and keeps its endpoint, while one that
	// starts from CurrentConfig has read it.
	testkit.UseConfigEnv(t, "XManagement:\n  Port: 9090\n")
	for name, c := range map[string]struct {
		conf Config
		want int
	}{
		"from CurrentConfig": {CurrentConfig(), 404},
		"from DefaultConfig": {DefaultConfig(), 200},
	} {
		t.Run(name, func(t *testing.T) {
			c.conf.Log = false
			if w := doRequest(t, New().WithConfig(c.conf).Engine(), "GET", "/metrics"); w.Code != c.want {
				t.Errorf("GET /metrics want=%d got=%d", c.want, w.Code)
			}
		})
	}
}

func TestWithConfig_AssemblesWithoutReadingTheConfigFile(t *testing.T) {
	// xone.WithConfigPath names the file only once Run is called. Had assembling this server read
	// the one found by default, for XManagement or anything else, Run would refuse to start.
	testkit.UseConfigEnv(t, "XManagement:\n  Port: 9090\n")
	New().WithConfig(DefaultConfig()).Engine()

	named := filepath.Join(t.TempDir(), "named.yml")
	if err := os.WriteFile(named, []byte("XApp:\n  Name: demo\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := config.Ensure(named, slog.Default()); err != nil {
		t.Errorf("a config was read before this one: %v", err)
	}
}

func TestManagementPort_WarnsAboutAMetricPathWithNoEffect(t *testing.T) {
	// Whoever scrapes the configured path finds nothing there from now on, and only this line says
	// where the metrics went.
	const own, moved = "  MetricPath: /internal/metrics\n", "XManagement:\n  Port: 9090\n"
	for name, c := range map[string]struct {
		yml  string
		want int
	}{
		"a path of its own":      {"XEcho:\n" + own + moved, 1},
		"the default path":       {moved, 0},
		"metrics off":            {"XEcho:\n  Metric: false\n" + own + moved, 0},
		"no management port set": {"XEcho:\n" + own, 0},
	} {
		t.Run(name, func(t *testing.T) {
			testkit.UseConfigEnv(t, c.yml)
			buf := captureLog(t)
			New().Engine()
			out := buf.String()
			if n := strings.Count(out, "MetricPath has no effect"); n != c.want {
				t.Errorf("warnings want=%d got=%d", c.want, n)
			}
			if c.want > 0 && !strings.Contains(out, `"level":"WARN","msg":"xecho MetricPath has no effect, the metrics are at /metrics on XManagement.Port","path":"/internal/metrics"`) {
				t.Errorf("it must be a WARN that names the path, got=%s", out)
			}
		})
	}
}
