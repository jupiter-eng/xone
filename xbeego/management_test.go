package xbeego

import (
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jupiter-eng/xone/internal/config"
	"github.com/jupiter-eng/xone/internal/testkit"
)

// What XManagement.Port changes in xbeego. The port itself is tested in xmanagement.

func TestManagementPort_LeavesMetricPathToTheApplication(t *testing.T) {
	// With the endpoint on this port as well, a route of the application's own on the path fails
	// startup. The path is /app-metrics for the reason given in TestMain, which registers the route.
	m := withMetrics(t)
	spans := recording(t)
	lines := captureLog(t)
	testkit.UseConfigEnv(t, "XBeego:\n  MetricPath: /app-metrics\nXManagement:\n  Port: 9090\n")

	x := New()
	if w := do(t, x, "GET", "/app-metrics", nil); w.Code != 200 || w.Body.String() != "mine" {
		t.Errorf("the application's own route must answer, got=%d %q", w.Code, w.Body.String())
	}
	if x.confErr != nil {
		t.Errorf("there is no collision left to report, got=%v", x.confErr)
	}

	// It is a path like any other from here on, and recording goes by Metric as before.
	access(t, lines())
	if n := len(spans()); n != 1 {
		t.Errorf("it must open a span, got=%d", n)
	}
	if out := testkit.Scrape(m.Handler); !strings.Contains(out, `http_requests_total{method="GET",route="/app-metrics",status="200"} 1`) {
		t.Errorf("it must be counted, got=\n%s", out)
	}
}

func TestManagementPort_MetricFalseStillCountsNothing(t *testing.T) {
	// Where the metrics are served and whether requests are counted are two settings: moving the first must not turn
	// the second back on.
	m := withMetrics(t)
	testkit.UseConfigEnv(t, "XBeego:\n  Metric: false\nXManagement:\n  Port: 9090\n")
	if w := do(t, New(), "GET", "/ping", nil); w.Code != 200 {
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
			if w := do(t, New().WithConfig(c.conf), "GET", "/metrics", nil); w.Code != c.want {
				t.Errorf("GET /metrics want=%d got=%d", c.want, w.Code)
			}
		})
	}
}

func TestWithConfig_AssemblesWithoutReadingTheConfigFile(t *testing.T) {
	// xone.WithConfigPath names the file only once Run is called. Had assembling this server read
	// the one found by default, for XManagement or anything else, Run would refuse to start.
	testkit.UseConfigEnv(t, "XManagement:\n  Port: 9090\n")
	New().WithConfig(DefaultConfig()).Handler()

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
		"a path of its own":      {"XBeego:\n" + own + moved, 1},
		"the default path":       {moved, 0},
		"metrics off":            {"XBeego:\n  Metric: false\n" + own + moved, 0},
		"no management port set": {"XBeego:\n" + own, 0},
	} {
		t.Run(name, func(t *testing.T) {
			testkit.UseConfigEnv(t, c.yml)
			lines := captureLog(t)
			New().Handler()
			n := 0
			for _, l := range lines() {
				if strings.Contains(l["msg"].(string), "MetricPath has no effect") {
					n++
					if l["level"] != "WARN" || l["path"] != "/internal/metrics" {
						t.Errorf("it must be a WARN that names the path, got=%v", l)
					}
				}
			}
			if n != c.want {
				t.Errorf("warnings want=%d got=%d", c.want, n)
			}
		})
	}
}
