package xmanagement

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"time"

	"github.com/jupiter-eng/xone/internal/web"
	"github.com/jupiter-eng/xone/xconfig"
	"github.com/jupiter-eng/xone/xerror"
	"github.com/jupiter-eng/xone/xhook"
)

// mux holds what was put on the port, see Handle.
var mux = http.NewServeMux()

// Handle puts h on the management port. The pattern is one of http.ServeMux, and registering the same one twice panics
// as it does there.
//
// An integration calls it from its init, as xmetric does for /metrics, and an application from main. While
// XManagement.Port is not set it has no effect.
func Handle(pattern string, h http.Handler) { mux.Handle(pattern, h) }

// New binds the port and serves h on it until the io.Closer returned is closed, which drops every connection at once and
// leaves the port free.
//
// The port is bound by the time New returns, so one already taken is an error here rather than a service left running
// that nobody can scrape. Port 0 binds a free one, which Addr on the server returned names.
func New(cfg Config, h http.Handler) (*http.Server, io.Closer, error) {
	if err := cfg.Validate(); err != nil {
		return nil, nil, xerror.Newf("xmanagement", "config", "invalid config: %w", err)
	}
	addr := net.JoinHostPort(cfg.Host, strconv.Itoa(cfg.Port))
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, nil, xerror.Newf("xmanagement", "start", "listen on %s failed: %w", addr, err)
	}
	s := &http.Server{
		Addr:    ln.Addr().String(),
		Handler: h,
		// The defaults of the web frameworks. There is no WriteTimeout, which would cut off a 30s CPU profile
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       60 * time.Second,
		ErrorLog:          web.ErrorLog("xmanagement"),
	}
	slog.Info("xmanagement listening", "addr", addr)
	go serve(s, ln, addr)
	return s, closerFunc(func() error {
		// The server closes the listener too, but only once Serve has told it of one: closed right after New, it would
		// leave the port bound for a moment longer
		defer ln.Close()
		return s.Close()
	}), nil
}

type closerFunc func() error

func (f closerFunc) Close() error { return f() }

// serve blocks until s is closed. A listener that fails before that is logged, since nothing else says the port is gone.
func serve(s *http.Server, ln net.Listener, addr string) {
	if err := s.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
		slog.Error("xmanagement stopped serving", "addr", addr, "error", err)
	}
}

// closer closes the port initXManagement opened, nil while there is none.
var closer io.Closer

// init puts the port up before the clients and takes it down after them, so a slow start and a slow stop can both be
// observed.
func init() {
	xhook.BeforeStart(initXManagement, xhook.At(xhook.StageTelemetry))
	xhook.BeforeStop(closeXManagement) // the stage follows the start hook above
}

// initXManagement opens the port, when one is configured.
func initXManagement(context.Context) error {
	c := DefaultConfig()
	if err := xconfig.Unmarshal(ConfigKey, &c); err != nil || c.Port == 0 {
		return err
	}
	_, cl, err := New(c, mux)
	closer = cl
	return err
}

// closeXManagement does not wait for the connections: a scrape cut short is made again, while http.Server.Shutdown
// waits 5s for one that has not sent a request yet, out of the one stop budget every component shares.
func closeXManagement(context.Context) error {
	if closer == nil {
		return nil
	}
	return closer.Close()
}
