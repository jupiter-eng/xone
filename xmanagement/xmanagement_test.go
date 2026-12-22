package xmanagement

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	_ "net/http/pprof"
	"strings"
	"testing"
	"time"

	"github.com/jupiter-eng/xone/internal/hook"
	"github.com/jupiter-eng/xone/internal/testkit"
	"github.com/jupiter-eng/xone/xerror"
	"github.com/jupiter-eng/xone/xonetest"
)

func answer(body string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, body) })
}

// get requests path on addr over a connection of its own, so nothing is left pooled for a closed server.
func get(t *testing.T, addr, path string) (int, string) {
	t.Helper()
	c := http.Client{Transport: &http.Transport{DisableKeepAlives: true}, Timeout: 5 * time.Second}
	resp, err := c.Get("http://" + addr + path)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, string(b)
}

func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	return &buf
}

// keepGlobals gives this test a mux of its own and leaves no port open behind it.
func keepGlobals(t *testing.T) {
	t.Helper()
	old := mux
	mux, closer = http.NewServeMux(), nil
	t.Cleanup(func() {
		if err := closeXManagement(context.Background()); err != nil {
			t.Error(err)
		}
		mux, closer = old, nil
	})
}

// opened starts the port through the hook, on a free one, and returns its address.
func opened(t *testing.T) string {
	t.Helper()
	port := testkit.FreePort(t)
	xonetest.UseConfigYAML(t, fmt.Sprintf("XManagement:\n  Host: 127.0.0.1\n  Port: %d\n", port))
	if err := initXManagement(context.Background()); err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("127.0.0.1:%d", port)
}

func TestConfig_DefaultsOpenNoPort(t *testing.T) {
	if got, want := DefaultConfig(), (Config{Host: "0.0.0.0"}); got != want {
		t.Errorf("got=%+v want=%+v", got, want)
	}
}

func TestConfig_PortRange(t *testing.T) {
	for port, valid := range map[int]bool{-1: false, 0: true, 1: true, 65535: true, 65536: false} {
		if err := (Config{Port: port}).Validate(); (err == nil) != valid {
			t.Errorf("port %d: valid want=%v got=%v", port, valid, err)
		}
	}
}

func TestEnabled(t *testing.T) {
	for name, c := range map[string]struct {
		yml  string
		want bool
	}{
		"no block":           {"XApp:\n  Name: demo\n", false},
		"an empty block":     {"XManagement:\n", false},
		"a host alone":       {"XManagement:\n  Host: 127.0.0.1\n", false},
		"a port":             {"XManagement:\n  Port: 9090\n", true},
		"a port from ${VAR}": {"XManagement:\n  Port: ${XONE_TEST_UNSET:9090}\n", true},
		"a port not allowed": {"XManagement:\n  Port: 70000\n", false},
		"a misspelled field": {"XManagement:\n  Port: 9090\n  Hots: 127.0.0.1\n", false},
	} {
		t.Run(name, func(t *testing.T) {
			testkit.UseConfigEnv(t, c.yml) // not loaded yet, as when a web framework asks before xone.Run
			if got := Enabled(); got != c.want {
				t.Errorf("got=%v want=%v", got, c.want)
			}
		})
	}
}

func TestNew_ServesTheHandlerUntilClosed(t *testing.T) {
	s, closer, err := New(Config{Host: "127.0.0.1"}, answer("mine")) // Port 0: a free one, named by Addr
	if err != nil {
		t.Fatal(err)
	}
	if code, body := get(t, s.Addr, "/anything"); code != 200 || body != "mine" {
		t.Errorf("got=%d %q", code, body)
	}
	if err := closer.Close(); err != nil {
		t.Fatal(err)
	}
	if conn, err := net.Dial("tcp", s.Addr); err == nil {
		conn.Close()
		t.Error("the port must refuse connections once it is closed")
	}
}

func TestNew_ClosedRightAwayLeavesThePortFree(t *testing.T) {
	// http.Server learns of the listener once its goroutine runs, which it does not yet in 9 rounds out of 10. Dialing
	// instead of listening again never noticed: by then the goroutine has had its turn.
	for range 20 {
		s, closer, err := New(Config{Host: "127.0.0.1"}, answer(""))
		if err != nil {
			t.Fatal(err)
		}
		if err := closer.Close(); err != nil {
			t.Fatal(err)
		}
		ln, err := net.Listen("tcp", s.Addr)
		if err != nil {
			t.Fatalf("the port must be free once Close has returned: %v", err)
		}
		ln.Close()
	}
}

func TestNew_ListensOnTheHostGivenAlone(t *testing.T) {
	// The port has neither TLS nor authentication: on every interface in spite of Host, it would show the network what
	// was meant for a sidecar alone.
	for _, host := range []string{"127.0.0.1", "::1"} {
		t.Run(host, func(t *testing.T) {
			s, closer, err := New(Config{Host: host}, answer(""))
			if err != nil {
				if strings.Contains(err.Error(), "listen on [::1]:0 failed") {
					t.Skip("no IPv6 on this machine, which refused an address put together correctly:", err)
				}
				t.Fatal(err)
			}
			defer closer.Close()
			if got, _, _ := net.SplitHostPort(s.Addr); got != host {
				t.Errorf("want=%s got=%s", host, s.Addr)
			}
		})
	}
}

func TestNew_RejectsAPortOutOfRange(t *testing.T) {
	for _, port := range []int{-1, 65536} {
		_, _, err := New(Config{Port: port}, answer(""))
		if !xerror.Is(err, "xmanagement") || !strings.Contains(err.Error(), "xmanagement config failed, err=[invalid config: Port must be 0-65535") {
			t.Errorf("port %d must be rejected with an error naming the field, got=%v", port, err)
		}
	}
}

func TestNew_BoundsSlowClientsButNotALongResponse(t *testing.T) {
	s, closer, err := New(Config{Host: "127.0.0.1"}, answer(""))
	if err != nil {
		t.Fatal(err)
	}
	defer closer.Close()
	if s.ReadHeaderTimeout != 10*time.Second || s.IdleTimeout != 60*time.Second {
		t.Errorf("half a request header is cut off after 10s and an idle connection after 60s, got=%v %v", s.ReadHeaderTimeout, s.IdleTimeout)
	}
	if s.WriteTimeout != 0 {
		t.Errorf("a CPU profile takes 30s to answer and must not be cut off, got=%v", s.WriteTimeout)
	}
}

func TestNew_ServerErrorsReachSlogUnderAFixedMessage(t *testing.T) {
	buf := captureLog(t)
	s, closer, err := New(Config{Host: "127.0.0.1"}, answer(""))
	if err != nil {
		t.Fatal(err)
	}
	defer closer.Close()
	s.ErrorLog.Print("http: panic serving 127.0.0.1:1234: boom")
	if out := buf.String(); !strings.Contains(out, `"level":"WARN","msg":"xmanagement http server error"`) {
		t.Errorf("got=%s", out)
	}
}

func TestServe_LogsAListenerThatFailedAndNotAClose(t *testing.T) {
	// Logged on a close as well, every deploy would count into log_errors_total. Not logged on a failure, nothing would
	// say that the port is gone, since the process runs on.
	for name, c := range map[string]struct {
		stop func(*http.Server, net.Listener) error
		want int
	}{
		"closed":              {func(s *http.Server, _ net.Listener) error { return s.Close() }, 0},
		"the listener failed": {func(_ *http.Server, ln net.Listener) error { return ln.Close() }, 1},
	} {
		t.Run(name, func(t *testing.T) {
			buf := captureLog(t)
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer ln.Close()
			s := &http.Server{}
			if err := c.stop(s, ln); err != nil {
				t.Fatal(err)
			}
			serve(s, ln, "127.0.0.1:9090")
			if n := strings.Count(buf.String(), `"level":"ERROR","msg":"xmanagement stopped serving","addr":"127.0.0.1:9090","error":"`); n != c.want {
				t.Errorf("lines want=%d got=%s", c.want, buf.String())
			}
		})
	}
}

func TestHandle_PanicsOnAPatternRegisteredTwice(t *testing.T) {
	// /metrics is xmetric's: an application that takes it as well must hear of it rather than lose one of the two.
	keepGlobals(t)
	Handle("/metrics", answer("the framework's"))
	defer func() {
		if recover() == nil {
			t.Error("the second registration must panic")
		}
	}()
	Handle("/metrics", answer("mine"))
}

func TestHandle_IsTheOnlyWayOntoThePort(t *testing.T) {
	// Any dependency may register on http.DefaultServeMux, as net/http/pprof, imported above, does. The port has no
	// authentication, so the profiles are there once they were put there by name and not before.
	if _, pattern := mux.Handler(httptest.NewRequest("GET", "/debug/pprof/", nil)); pattern != "" {
		t.Errorf("importing net/http/pprof must not be enough, matched=%q", pattern)
	}
	keepGlobals(t)
	Handle("/debug/pprof/", http.DefaultServeMux)
	if code, _ := get(t, opened(t), "/debug/pprof/cmdline"); code != 200 {
		t.Errorf("got=%d", code)
	}
}

func TestInitXManagement_LogsWhereItListens(t *testing.T) {
	keepGlobals(t)
	buf := captureLog(t)
	addr := opened(t)
	if out := buf.String(); !strings.Contains(out, `"level":"INFO","msg":"xmanagement listening","addr":"`+addr+`"`) {
		t.Errorf("got=%s", out)
	}
}

func TestInitXManagement_ServesWhatHandleRegistered(t *testing.T) {
	keepGlobals(t)
	Handle("/before", answer("before"))
	addr := opened(t)
	Handle("/after", answer("after")) // a hook of the application's own runs after the port is up

	for path, want := range map[string]string{"/before": "before", "/after": "after"} {
		if code, body := get(t, addr, path); code != 200 || body != want {
			t.Errorf("%s: got=%d %q", path, code, body)
		}
	}
	if code, _ := get(t, addr, "/nothing"); code != 404 {
		t.Errorf("a path nobody registered must be a 404, got=%d", code)
	}
}

func TestInitXManagement_OpensNothingWithoutAPort(t *testing.T) {
	for name, yml := range map[string]string{
		"no block":     "XApp:\n  Name: demo\n",
		"a host alone": "XManagement:\n  Host: 127.0.0.1\n",
	} {
		t.Run(name, func(t *testing.T) {
			keepGlobals(t)
			buf := captureLog(t)
			xonetest.UseConfigYAML(t, yml)
			if err := initXManagement(context.Background()); err != nil {
				t.Fatal(err)
			}
			if closer != nil || strings.Contains(buf.String(), "listening") {
				t.Errorf("no port may be opened, got=%s", buf.String())
			}
			if err := closeXManagement(context.Background()); err != nil {
				t.Errorf("there is nothing to close and nothing to report, got=%v", err)
			}
		})
	}
}

func TestInitXManagement_FailsStartupOnAPortAlreadyTaken(t *testing.T) {
	// Logged and carried on with, the service would run with nobody able to scrape it.
	keepGlobals(t)
	other, otherCloser, err := New(Config{Host: "127.0.0.1"}, answer(""))
	if err != nil {
		t.Fatal(err)
	}
	defer otherCloser.Close()
	_, port, _ := net.SplitHostPort(other.Addr)
	xonetest.UseConfigYAML(t, "XManagement:\n  Host: 127.0.0.1\n  Port: "+port+"\n")

	err = initXManagement(context.Background())
	if !xerror.Is(err, "xmanagement") || !strings.Contains(err.Error(), "xmanagement start failed, err=[listen on "+other.Addr+" failed") {
		t.Errorf("the error must name the address, got=%v", err)
	}
}

func TestInitXManagement_FailsStartupOnAnInvalidBlock(t *testing.T) {
	for name, yml := range map[string]string{
		"a port out of range": "XManagement:\n  Port: 70000\n",
		"a misspelled field":  "XManagement:\n  Prot: 9090\n",
	} {
		t.Run(name, func(t *testing.T) {
			keepGlobals(t)
			xonetest.UseConfigYAML(t, yml)
			if err := initXManagement(context.Background()); err == nil {
				t.Error("startup must fail")
			}
		})
	}
}

func TestCloseXManagement_DoesNotWaitForASilentConnection(t *testing.T) {
	// http.Server.Shutdown takes a connection that has sent nothing for a busy one during its first 5s, and that wait
	// would come out of the stop budget every other component shares.
	keepGlobals(t)
	addr := opened(t)
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	get(t, addr, "/") // accepted after conn, so conn has been accepted too

	start := time.Now()
	if err := closeXManagement(context.Background()); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > time.Second {
		t.Errorf("closing must not wait for it, took=%v", d)
	}
}

func TestInitXManagement_OpensAgainInTheSameProcess(t *testing.T) {
	keepGlobals(t)
	Handle("/ping", answer("pong"))
	addr := opened(t)
	if err := closeXManagement(context.Background()); err != nil {
		t.Fatal(err)
	}
	// Another xone.Run reads the same port, which is free only if the first one really closed it
	if err := initXManagement(context.Background()); err != nil {
		t.Fatal(err)
	}
	if code, _ := get(t, addr, "/ping"); code != 200 {
		t.Errorf("got=%d", code)
	}
}

func TestHooks_UpBeforeTheClientsAndDownAfterThem(t *testing.T) {
	var start, stop *hook.Entry
	for _, e := range hook.Start() {
		if e.Name == "xmanagement.initXManagement" {
			start = &e
		}
	}
	for _, e := range hook.Stop() {
		if e.Name == "xmanagement.closeXManagement" {
			stop = &e
		}
	}
	if start == nil || stop == nil {
		t.Fatal("both hooks must be registered")
	}
	if start.Stage >= hook.StageClient || stop.Stage != start.Stage {
		t.Errorf("start stage=%v stop stage=%v", start.Stage, stop.Stage)
	}
}
