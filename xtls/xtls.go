// Package xtls holds the one block of TLS configuration the client integrations share.
//
// xgorm, xredis, xhttp and xkafka all have a TLS block of the same shape in their configuration:
//
//	TLS:
//	  Enable: true
//	  CAFile: /etc/ssl/internal-ca.pem   # empty uses the system roots
//	  CertFile: /etc/ssl/client.pem      # set together with KeyFile when the server wants mutual authentication
//	  KeyFile: /etc/ssl/client-key.pem
//	  ServerName: db.internal            # empty takes the host part of the connection address
//	  CAFileVerifyMode: full             # full (default) checks the chain and the name; ca_only checks the chain only
//
// The fields, the defaults, the validation rules and the *tls.Config they build are identical
// across those modules, so they are written once, here. Callers only write it in the config file;
// xtls.Config appears in code only when calling a module's New directly.
//
// Only the few most common items are accepted, the minimum version is fixed at TLS 1.2 and the
// certificate chain is always verified -- **there is no switch to skip it**; a self-signed
// certificate goes into CAFile, and CAFileVerifyMode: ca_only drops only the name check. For
// finer control (cipher suites, custom verification), go around the configuration and build a
// native client; the framework does not stand in the way.
//
// This package has no third-party dependencies.
package xtls

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"slices"
)

// Config is the client side of a TLS setup. Its zero value means no TLS.
type Config struct {
	// Enable turns TLS on. It defaults to false. The fields below only take effect while it is on,
	// and setting them without it fails startup -- that is most likely a forgotten Enable, and
	// connecting in plaintext would be worse than an error.
	Enable bool `yaml:"Enable"`

	// CAFile is the CA certificate used to verify the server certificate (PEM, several are
	// allowed). It defaults to empty, which uses the system roots.
	//
	// When it is set, **only** the CAs in that file are accepted and the system roots no longer
	// take part. A self-signed certificate goes here.
	CAFile string `yaml:"CAFile"`

	// CAFileVerifyMode is how the server certificate is checked against the CAs: full (the
	// default, also when empty) checks the chain, the validity period and the name; ca_only skips
	// the name, for certificates that name no usable host (MySQL's auto-generated one, say).
	// ca_only requires CAFile, which must sign for this server alone; a ServerName under ca_only
	// is only sent as SNI, and Build logs a warning that it is not checked.
	CAFileVerifyMode VerifyMode `yaml:"CAFileVerifyMode"`

	// CertFile is the client certificate (PEM), set together with KeyFile when the server wants
	// mutual authentication. It defaults to empty.
	CertFile string `yaml:"CertFile"`

	// KeyFile is the client private key (PEM), set together with CertFile. It defaults to empty.
	KeyFile string `yaml:"KeyFile"`

	// ServerName is the name the server certificate is verified against. It defaults to empty,
	// which takes the host part of the connection address; set it when connecting by IP to a
	// certificate that names a domain.
	ServerName string `yaml:"ServerName"`
}

// VerifyMode is a value of Config.CAFileVerifyMode.
type VerifyMode string

const (
	// Default is the unset value; it verifies like Full.
	Default VerifyMode = ""
	// Full checks the chain, the validity period and the server name.
	Full VerifyMode = "full"
	// CAOnly checks the chain and the validity period, not the server name.
	CAOnly VerifyMode = "ca_only"
)

// verifyModes are the values Config.CAFileVerifyMode accepts.
var verifyModes = []VerifyMode{Default, Full, CAOnly}

// Validate checks the combinations that do not make sense. Whether the files can be read is left
// to Build.
//
// Each module's Validate calls it, so a misconfigured value fails while the config is being read.
// It returns a plain error, which the layer calling it wraps in an xerror once.
func (c Config) Validate() error {
	if !c.Enable {
		if c != (Config{}) {
			return errors.New("TLS fields are set but TLS.Enable is false; set TLS.Enable: true or remove them")
		}
		return nil
	}
	if (c.CertFile == "") != (c.KeyFile == "") {
		return errors.New("TLS.CertFile and TLS.KeyFile must be set together")
	}
	if !slices.Contains(verifyModes, c.CAFileVerifyMode) {
		return fmt.Errorf("TLS.CAFileVerifyMode must be full or ca_only, got=%q", c.CAFileVerifyMode)
	}
	if c.CAFileVerifyMode == CAOnly && c.CAFile == "" {
		return errors.New("TLS.CAFileVerifyMode: ca_only requires TLS.CAFile; with the system roots any publicly issued certificate would pass")
	}
	return nil
}

// Build assembles a *tls.Config from the configuration; with TLS off it returns nil, which is how
// the caller ends up in plaintext.
//
// Reading the certificate files happens here: an unreadable file, or one holding no certificate,
// is reported here rather than at the first handshake. The ServerName returned is exactly the one
// from the configuration, and empty when it was not set -- the drivers that connect with it (pgx
// and go-sql-driver, filled in by xgorm; go-redis; net/http) each supply it from the connection
// address.
//
// Under CAFileVerifyMode: ca_only the returned config has InsecureSkipVerify on, and the chain is
// checked by its VerifyConnection alone: a caller adding its own check must wrap that function and
// call it, never replace it, or nothing is verified at all.
func (c Config) Build() (*tls.Config, error) {
	if err := c.Validate(); err != nil {
		return nil, err
	}
	if !c.Enable {
		return nil, nil
	}
	cfg := &tls.Config{MinVersion: tls.VersionTLS12, ServerName: c.ServerName}
	if c.CAFile != "" {
		pem, err := os.ReadFile(c.CAFile)
		if err != nil {
			return nil, fmt.Errorf("read TLS.CAFile: %w", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("TLS.CAFile %s contains no PEM certificate", c.CAFile)
		}
		cfg.RootCAs = pool
	}
	if c.CertFile != "" {
		cert, err := tls.LoadX509KeyPair(c.CertFile, c.KeyFile)
		if err != nil {
			return nil, fmt.Errorf("load TLS.CertFile / TLS.KeyFile: %w", err)
		}
		cfg.Certificates = []tls.Certificate{cert}
	}
	if c.CAFileVerifyMode == CAOnly {
		// the built-in check always compares the name; verifyChain redoes it without
		cfg.InsecureSkipVerify = true
		cfg.VerifyConnection = verifyChain(cfg.RootCAs)
		if c.ServerName != "" {
			slog.Warn("xtls ServerName is sent as SNI only, CAFileVerifyMode ca_only does not check the name", "server_name", c.ServerName)
		}
	}
	return cfg, nil
}

// verifyChain runs the x509.Certificate.Verify call at the heart of crypto/tls's certificate check
// without a DNSName, so the chain to roots, the validity period and the server-authentication usage
// are checked and the server name is not. Build turns the built-in check off with
// InsecureSkipVerify, since that one always compares the name. Two things of the built-in check are
// not repeated: it verifies at the current time (a tls.Config.Time set by a caller is not seen),
// and it does not narrow the chains to FIPS-approved ones while FIPS 140-3 mode is on
// (GODEBUG=fips140=on; crypto/tls fipsAllowedChains, go1.27).
func verifyChain(roots *x509.CertPool) func(tls.ConnectionState) error {
	return func(cs tls.ConnectionState) error {
		if len(cs.PeerCertificates) == 0 {
			return errors.New("the server presented no certificate")
		}
		// [0] is the server's certificate; the rest only help build the chain to CAFile
		inter := x509.NewCertPool()
		for _, c := range cs.PeerCertificates[1:] {
			inter.AddCert(c)
		}
		// no DNSName, so Verify skips comparing the certificate with the server's host name
		if _, err := cs.PeerCertificates[0].Verify(x509.VerifyOptions{Roots: roots, Intermediates: inter}); err != nil {
			// the type crypto/tls returns, which the connection probes treat as final
			return &tls.CertificateVerificationError{UnverifiedCertificates: cs.PeerCertificates, Err: err}
		}
		return nil
	}
}
