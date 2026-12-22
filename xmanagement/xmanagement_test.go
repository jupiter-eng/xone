package xmanagement

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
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

func TestEnabled(t *testing.T) {
	for name, c := range map[string]struct {
		yml  string
		want bool
	}{
		"no block":           {"XApp:\n  Name: demo\n", false},
		"an empty block":     {"XManagement:\n", false},
		"a host alone":       {"XManagement:\n  Host: 127.0.0.1\n", false},
		"a port":             {"XManagement:\n  Port: 9090\n", true},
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

func TestNew_RejectsAPortOutOfRange(t *testing.T) {
	for _, port := range []int{-1, 65536} {
		_, _, err := New(Config{Port: port}, answer(""))
		if !xerror.Is(err, "xmanagement") || !strings.Contains(err.Error(), "Port must be 0-65535") {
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
	if s.ReadHeaderTimeout <= 0 || s.IdleTimeout <= 0 {
		t.Errorf("half a request header or an idle connection must not hold a connection forever, got=%v %v", s.ReadHeaderTimeout, s.IdleTimeout)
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
	if !xerror.Is(err, "xmanagement") || !strings.Contains(err.Error(), "listen on "+other.Addr+" failed") {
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
	for range 2 { // another xone.Run
		if code, _ := get(t, opened(t), "/ping"); code != 200 {
			t.Errorf("got=%d", code)
		}
		if err := closeXManagement(context.Background()); err != nil {
			t.Fatal(err)
		}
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
