package e2e

import (
	"fmt"
	"net"
	"net/http"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/jupiter-eng/xone/e2e/harness"
)

// The management port in a real process, for each of the three web integrations. What no unit test reaches is the two
// ports together: one process serves both, and one signal takes them down one after the other.

// webServices starts the e2e service of each integration. All three have /ping and /slow?ms=.
var webServices = map[string]func(testing.TB, harness.Options) *harness.Process{
	"xgin":   harness.Start,
	"xecho":  harness.StartEcho,
	"xbeego": harness.StartBeego,
}

func managementBlock(port int) string {
	return fmt.Sprintf("XManagement:\n  Host: 127.0.0.1\n  Port: %d\n", port)
}

func TestManagementPort_ServesTheMetricsUntilTheLastRequestIsDone(t *testing.T) {
	harness.Require(t)
	for name, start := range webServices {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			port := harness.FreePort(t)
			url := fmt.Sprintf("http://127.0.0.1:%d/metrics", port)
			p := start(t, harness.Options{Spans: true, Overlay: managementBlock(port)})

			m := waitMetricsAt(t, url, `e2e_http_requests_total{route="/ping"} >= 1`, func(m harness.Metrics) bool {
				return m.Sum("e2e_http_requests_total", "route", "/ping") >= 1
			})
			if !m.Has("go_goroutines") {
				t.Error("the runtime's own metrics belong on the port as well")
			}

			// The application's port has no such path left, and asking for it is a request like any other. That one is
			// in the access log and the spans, and the scrapes that came before it are not.
			if r := p.Get(t, "/metrics"); r.Status != http.StatusNotFound {
				t.Errorf("the application's port must not serve the metrics any more, got=%d", r.Status)
			}
			logged := func(l harness.Log) bool { return l.Msg() == "request completed" && l.Str("path") == "/metrics" }
			p.WaitLog(t, waitFor, logged)
			if n := len(p.FindLogs(logged)); n != 1 {
				t.Errorf("access log lines for /metrics want=1 got=%d", n)
			}
			traced := func(s harness.Span) bool { return s.Str("url.path") == "/metrics" }
			p.WaitSpan(t, waitFor, traced)
			n := 0
			for _, s := range p.Spans(t) {
				if traced(s) {
					n++
				}
			}
			if n != 1 {
				t.Errorf("spans for /metrics want=1 got=%d", n)
			}
			if s := harness.ScrapeMetrics(t, url).Find("e2e_http_requests_total", "route", "/metrics"); len(s) != 0 {
				t.Errorf("a scrape must not count as a request, got=%v", s)
			}

			// A request is running when the signal arrives, and the port shows it until it is done
			slow := make(chan harness.Response, 1)
			go func() {
				r, err := p.Request(t.Context(), http.MethodGet, "/slow?ms=3000", nil)
				if err != nil {
					r.Body = []byte("error: " + err.Error())
				}
				slow <- r
			}()
			waitMetricsAt(t, url, "e2e_slow_inflight == 1", func(m harness.Metrics) bool { return m.Sum("e2e_slow_inflight") == 1 })
			p.Signal(syscall.SIGTERM)
			for deadline := time.Now().Add(waitFor); ; time.Sleep(10 * time.Millisecond) {
				conn, err := net.Dial("tcp", strings.TrimPrefix(p.Base, "http://"))
				if err != nil {
					break // the application's port is closed: the shutdown is under way
				}
				conn.Close()
				if time.Now().After(deadline) {
					t.Fatalf("the application's port still accepts connections %v after the signal", waitFor)
				}
			}
			if n := harness.ScrapeMetrics(t, url).Sum("e2e_slow_inflight"); n != 1 {
				t.Errorf("the request must still be running at this scrape, or it proves nothing, got=%v", n)
			}

			exit, ok := p.Wait(20 * time.Second)
			if !ok || exit.Code != 0 || exit.Signal != nil {
				t.Fatalf("it did not exit with 0 after the SIGTERM: %v\n%s", exit, p.Output())
			}
			if r := <-slow; r.Status != http.StatusOK || strings.Contains(string(r.Body), "cancelled") {
				t.Errorf("the request in flight should have been finished, got=%v", r)
			}
		})
	}
}

func TestManagementPort_TakenFailsTheStart(t *testing.T) {
	harness.Require(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	taken, own := ln.Addr().(*net.TCPAddr).Port, harness.FreePort(t)
	for name, c := range map[string]struct {
		port int
		want string
	}{
		"by another process": {taken, fmt.Sprintf("xmanagement start failed, err=[listen on 127.0.0.1:%d failed", taken)},
		// The management port comes up first, so it is the application's that finds the port taken
		"by the application, set to the same port": {own, fmt.Sprintf("xecho start failed, err=[listen on 127.0.0.1:%d failed", own)},
	} {
		t.Run(name, func(t *testing.T) {
			p := harness.StartEcho(t, harness.Options{Port: own, NoWait: true, Overlay: managementBlock(c.port)})
			if exit, ok := p.Wait(20 * time.Second); !ok || exit.Code != 1 {
				t.Fatalf("it should have exited with 1, got=%v\n%s", exit, p.Output())
			}
			faultMustContain(t, "stderr", p.Stderr(), c.want, "address already in use")
		})
	}
}
