# xmanagement

A port of its own for what a process shows its operators rather than its users: the metrics, to begin with.

- Set `XManagement.Port` and `/metrics` is served there instead of on the application's port
- A process with no web server, such as a Kafka consumer, can be scraped the same way
- A handler of the application's own, pprof for one, goes on the same port with one call
- Off by default: with no `Port`, xgin / xecho / xbeego serve the metrics on the application's port

## Quick start

```yaml
# conf/application.yml
XManagement:
  Port: 9090
```

`curl localhost:9090/metrics` shows the metrics. A process using xgin, xecho, xbeego, xgorm, xredis, xhttp, xcache or
xkafka imports nothing for it: they all bring [xmetric](../xmetric/README.md) along. Any other process imports
`github.com/jupiter-eng/xone/xmetric` itself.

Anything else for the operators goes on the port with `Handle`:

```go
import (
	"net/http"
	_ "net/http/pprof" // registers itself on http.DefaultServeMux

	"github.com/jupiter-eng/xone"
	"github.com/jupiter-eng/xone/xgin"
	"github.com/jupiter-eng/xone/xmanagement"
)

func main() {
	xmanagement.Handle("/debug/pprof/", http.DefaultServeMux)
	xone.MustRun(xgin.New().WithRoutes(routes))
}
```

## Configuration

```yaml
XManagement:
  Port: 9090       # the metrics are at :9090/metrics; 0, the default, leaves them on the application's port
  Host: 0.0.0.0    # the address to listen on; this is the default
```

- **The port has neither TLS nor authentication**, and the middleware of the application's port does not cover it. Keep
  it inside the internal network with a firewall or a NetworkPolicy, or listen on `127.0.0.1` for a sidecar alone.
- The path is always `/metrics`: no route of the application's shares the port, so there is nothing to move it away from.
- This block decides where the metrics are served and nothing else about them. Their prefix, constant labels and buckets
  are set in `XMetric`, and each component's own `Metric` decides whether it records any: see
  [Observability, "Metrics"](../docs/observability.md#metrics).
- Several instances on one machine need a port each: `Port: ${MANAGEMENT_PORT:9090}`, without quotes, which would make it
  a string and fail startup.

## API

| Function | Description |
|---|---|
| `Handle(pattern string, h http.Handler)` | Puts a handler on the port. The pattern is one of `http.ServeMux`, and registering the same one twice panics; `/metrics` is taken by xmetric. Without a `Port` it has no effect |
| `Enabled() bool` | Whether the config file sets a port. This is how a web framework decides to leave the metrics to it |
| `New(cfg, h) (*http.Server, io.Closer, error)` | The pure constructor: binds the port and serves `h`; touches no globals, reads no config file, usable outside the framework. `Port: 0` binds a free one, which `Addr` names |

## Notes

### What a `Port` changes for a web service

| | With `XManagement.Port` set |
|---|---|
| `XGin.MetricPath` (deprecated) | Has no effect: the path on the application's port belongs to the application, and is access-logged and traced like any other. A value other than the default is reported with one WARN at startup |
| `XGin.Metric` | Decides whether requests are counted, as before. With `false`, the port still exports every other metric |
| `XMetric` | Applies as before: no name, prefix, label or bucket changes |
| The scrapes | Are in no access log, trace or metric; the series with `route="/metrics"` ends |

XEcho and XBeego are the same. The port is read from the config file, so a server configured entirely in code does not
follow it: `WithConfig(xgin.DefaultConfig())` still serves the metrics on its own port, while a config that started from
`xgin.CurrentConfig()` does not.

### Moving a running service

1. Upgrade every xone module in use to the same version. A new xmetric next to an older xgin serves the metrics on
   **both** ports.
2. Add the new port to the scrape targets.
3. Set `XManagement.Port` and deploy.
4. Check that the application's port no longer answers, then remove the old target.

To go back to a version without this module, remove the `XManagement` block first: that version does not know the key
and refuses to start.

## Observability

| Message | Level | Fields |
|---|---|---|
| `xmanagement listening` | INFO | `addr`; printed once the port is bound |
| `xmanagement http server error` | WARN | `error`: the line net/http reported (`http.Server.ErrorLog`), such as a handler that panicked |
| `xmanagement stopped serving` | ERROR | `addr`, `error`; the listener failed, and the process runs on without the port |

## Behavior (measured)

- **It is up before the clients connect and goes down after them**, so the metrics can be scraped while a database is slow
  to answer at startup, and while the last requests finish on shutdown.
- **It closes without waiting for connections.** `http.Server.Shutdown` takes a connection that has sent nothing yet for a
  busy one during its first 5 seconds: with one such connection open, it returned after 5.9s on Go 1.27.2 and 5.3s on
  Go 1.24.0, out of the one stop budget every component shares. `Close` returned at once. A scrape cut short is made
  again by the scraper.
- **A client that stalls inside the request header is cut off after 10s** (`ReadHeaderTimeout`), and an idle connection
  after 60s (`IdleTimeout`), as in xgin. There is no write timeout: the 30-second CPU profile pprof takes by default
  arrives whole.

## Troubleshooting

| Error text | Cause | What to do |
|---|---|---|
| `xmanagement start failed, err=[listen on 0.0.0.0:9090 failed: ... address already in use]` | Something else on the machine holds the port, often another instance of the same service | Give each a port of its own, see [Configuration](#configuration) |
| `xone xgin start failed, err=[listen on ... address already in use]`, after `xmanagement listening` on the same port | `XManagement.Port` is the application's port | Set two different ports |
| `config keys [XManagement] are not read by anyone` | Nothing in the process brings xmetric along, or its version does not have this module yet | Import `github.com/jupiter-eng/xone/xmetric`, or upgrade every xone module |
