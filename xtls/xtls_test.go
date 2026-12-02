package xtls

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"log"
	"log/slog"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// pki is a CA built for the test together with one server certificate it signs (127.0.0.1 / svc.internal) and one client certificate.
type pki struct {
	caFile, certFile, keyFile string
	server                    tls.Certificate
	pool                      *x509.CertPool
}

func newPKI(t *testing.T) pki {
	t.Helper()
	dir := t.TempDir()
	caKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	caTpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "xtls-test-ca"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTpl, caTpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	ca, _ := x509.ParseCertificate(caDER)
	issue := func(serial int64, usage x509.ExtKeyUsage) ([]byte, *ecdsa.PrivateKey) {
		key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		tpl := &x509.Certificate{
			SerialNumber: big.NewInt(serial), Subject: pkix.Name{CommonName: "svc.internal"},
			NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
			DNSNames: []string{"svc.internal"}, IPAddresses: []net.IP{net.ParseIP("127.0.0.1")},
			ExtKeyUsage: []x509.ExtKeyUsage{usage}, KeyUsage: x509.KeyUsageDigitalSignature,
		}
		der, err := x509.CreateCertificate(rand.Reader, tpl, ca, &key.PublicKey, caKey)
		if err != nil {
			t.Fatal(err)
		}
		return der, key
	}
	write := func(name, typ string, der []byte) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, pem.EncodeToMemory(&pem.Block{Type: typ, Bytes: der}), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	srvDER, srvKey := issue(2, x509.ExtKeyUsageServerAuth)
	cliDER, cliKey := issue(3, x509.ExtKeyUsageClientAuth)
	cliKeyDER, _ := x509.MarshalECPrivateKey(cliKey)
	pool := x509.NewCertPool()
	pool.AddCert(ca)
	return pki{
		caFile:   write("ca.pem", "CERTIFICATE", caDER),
		certFile: write("client.pem", "CERTIFICATE", cliDER),
		keyFile:  write("client-key.pem", "EC PRIVATE KEY", cliKeyDER),
		server:   tls.Certificate{Certificate: [][]byte{srvDER}, PrivateKey: srvKey},
		pool:     pool,
	}
}

// handshake starts a TLS listener, performs one handshake with client, and returns the error seen on the client side and the negotiated version.
func handshake(t *testing.T, srv, client *tls.Config) (uint16, error) {
	t.Helper()
	ln, err := tls.Listen("tcp", "127.0.0.1:0", srv)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		_ = c.(*tls.Conn).Handshake()
		c.Close()
	}()
	conn, err := tls.Dial("tcp", ln.Addr().String(), client)
	if err != nil {
		return 0, err
	}
	defer conn.Close()
	// Under TLS 1.3 the session ticket follows the handshake and is taken in only by a read; the
	// server closes right after the handshake, so the read returns at once
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, _ = conn.Read(make([]byte, 1))
	return conn.ConnectionState().Version, nil
}

func TestValidate_NonsensicalCombosFailAtConfigRead(t *testing.T) {
	for name, c := range map[string]Config{
		"CAFile set without Enable":             {CAFile: "ca.pem"},
		"ServerName set without Enable":         {ServerName: "db.internal"},
		"client certificate set without Enable": {CertFile: "c.pem", KeyFile: "k.pem"},
		"only CertFile":                         {Enable: true, CertFile: "c.pem"},
		"only KeyFile":                          {Enable: true, KeyFile: "k.pem"},
		"CAFileVerifyMode set without Enable":   {CAFileVerifyMode: CAOnly},
		"an unknown CAFileVerifyMode":           {Enable: true, CAFile: "ca.pem", CAFileVerifyMode: "none"},
		"ca_only without CAFile":                {Enable: true, CAFileVerifyMode: CAOnly},
	} {
		if err := c.Validate(); err == nil {
			t.Errorf("%s: must be an error", name)
		}
	}
	for name, c := range map[string]Config{
		"the zero value":                {},
		"Enable alone":                  {Enable: true},
		"a matching client certificate": {Enable: true, CertFile: "c.pem", KeyFile: "k.pem"},
		"full spelled out":              {Enable: true, CAFileVerifyMode: Full, ServerName: "db.internal"},
		"ca_only with CAFile":           {Enable: true, CAFile: "ca.pem", CAFileVerifyMode: CAOnly},
		"ca_only with ServerName":       {Enable: true, CAFile: "ca.pem", CAFileVerifyMode: CAOnly, ServerName: "db.internal"},
	} {
		if err := c.Validate(); err != nil {
			t.Errorf("%s: must not be an error, got=%v", name, err)
		}
	}
}

func TestBuild_NilWhenDisabled(t *testing.T) {
	cfg, err := Config{}.Build()
	if cfg != nil || err != nil {
		t.Fatalf("with TLS off it must return nil, nil, got=%v, %v", cfg, err)
	}
}

func TestBuild_ErrorsOnFieldsSetWhileDisabled(t *testing.T) {
	if _, err := (Config{CAFile: "ca.pem"}).Build(); err == nil {
		t.Fatal("Build must validate first too: calling it directly must not hand back a nil that quietly goes plaintext")
	}
}

func TestBuild_MinTLS12AndVerifies(t *testing.T) {
	p := newPKI(t)
	cfg, err := Config{Enable: true, CAFile: p.caFile, ServerName: "svc.internal"}.Build()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.MinVersion != tls.VersionTLS12 {
		t.Errorf("MinVersion must be TLS 1.2, got=%x", cfg.MinVersion)
	}
	if cfg.InsecureSkipVerify {
		t.Error("certificate verification must not be skipped")
	}
	if cfg.ServerName != "svc.internal" {
		t.Errorf("ServerName must be carried over as it is, got=%q", cfg.ServerName)
	}

	// The server will only speak TLS 1.1: the handshake must fail.
	old := &tls.Config{Certificates: []tls.Certificate{p.server}, MaxVersion: tls.VersionTLS11}
	if _, err := handshake(t, old, cfg); err == nil {
		t.Error("the handshake must fail when the server goes no higher than TLS 1.1")
	}
}

func TestBuild_CAFileTrustsSelfSignedCert(t *testing.T) {
	p := newPKI(t)
	srv := &tls.Config{Certificates: []tls.Certificate{p.server}}
	cases := []struct {
		name string
		cfg  Config
		ok   bool
	}{
		{"CAFile matches", Config{Enable: true, CAFile: p.caFile, ServerName: "127.0.0.1"}, true},
		{"verified against the domain on the certificate", Config{Enable: true, CAFile: p.caFile, ServerName: "svc.internal"}, true},
		{"without CAFile the system roots are used and a self-signed certificate fails", Config{Enable: true, ServerName: "svc.internal"}, false},
		{"ServerName does not match", Config{Enable: true, CAFile: p.caFile, ServerName: "other.internal"}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cfg, err := c.cfg.Build()
			if err != nil {
				t.Fatal(err)
			}
			if _, err := handshake(t, srv, cfg); c.ok != (err == nil) {
				t.Fatalf("want ok=%v, got err=%v", c.ok, err)
			}
		})
	}
}

func TestBuild_ClientCert(t *testing.T) {
	p := newPKI(t)
	srv := &tls.Config{
		Certificates: []tls.Certificate{p.server},
		ClientAuth:   tls.RequireAndVerifyClientCert, ClientCAs: p.pool,
	}
	cfg, err := Config{Enable: true, CAFile: p.caFile, CertFile: p.certFile, KeyFile: p.keyFile, ServerName: "svc.internal"}.Build()
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Certificates) != 1 {
		t.Fatalf("exactly one client certificate must be carried, got=%d", len(cfg.Certificates))
	}
	if _, err := handshake(t, srv, cfg); err != nil {
		t.Fatalf("the handshake must succeed with a client certificate: %v", err)
	}
}

func TestBuild_ErrorsOnUnreadableFile(t *testing.T) {
	p := newPKI(t)
	missing := filepath.Join(t.TempDir(), "nope.pem")
	junk := filepath.Join(t.TempDir(), "junk.pem")
	if err := os.WriteFile(junk, []byte("not a certificate"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		cfg  Config
		want string
	}{
		"CAFile does not exist":                  {Config{Enable: true, CAFile: missing}, "TLS.CAFile"},
		"CAFile holds no certificate":            {Config{Enable: true, CAFile: junk}, "contains no PEM certificate"},
		"the client certificate cannot be read":  {Config{Enable: true, CertFile: missing, KeyFile: missing}, "TLS.CertFile"},
		"the key does not match the certificate": {Config{Enable: true, CertFile: p.certFile, KeyFile: p.caFile}, "TLS.KeyFile"},
	} {
		_, err := c.cfg.Build()
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: the error must contain %q, got=%v", name, c.want, err)
		}
	}
}

// namelessServer is a server certificate shaped like MySQL's auto-generated one: no SAN, a fixed CN.
func namelessServer(t *testing.T, ca *x509.Certificate, caKey *ecdsa.PrivateKey, notAfter time.Time, usage ...x509.ExtKeyUsage) tls.Certificate {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tpl := &x509.Certificate{
		SerialNumber: big.NewInt(9), Subject: pkix.Name{CommonName: "Auto_Generated_Server_Certificate"},
		NotBefore: time.Now().Add(-2 * time.Hour), NotAfter: notAfter, ExtKeyUsage: usage,
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, ca, &key.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

// selfSignedCA is a fresh CA with a fixed CN, so two of them differ only by key.
func selfSignedCA(t *testing.T) (*x509.Certificate, *ecdsa.PrivateKey, string) {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "Auto_Generated_CA_Certificate"},
		NotBefore: time.Now().Add(-2 * time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	ca, _ := x509.ParseCertificate(der)
	p := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(p, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	return ca, key, p
}

func TestBuild_CAOnlyChecksTheChainButNotTheName(t *testing.T) {
	ca, caKey, caFile := selfSignedCA(t)
	otherCA, otherKey, otherCAFile := selfSignedCA(t)
	valid := namelessServer(t, ca, caKey, time.Now().Add(time.Hour))
	cases := []struct {
		name   string
		server tls.Certificate
		cfg    Config
		ok     bool
	}{
		{"a certificate naming no host passes with its own CA", valid, Config{Enable: true, CAFile: caFile, CAFileVerifyMode: CAOnly}, true},
		{"the same certificate fails the full check", valid, Config{Enable: true, CAFile: caFile, ServerName: "127.0.0.1"}, false},
		{"trusting another CA with the same name rejects it", valid, Config{Enable: true, CAFile: otherCAFile, CAFileVerifyMode: CAOnly}, false},
		{"a certificate from another CA with the same name is rejected",
			namelessServer(t, otherCA, otherKey, time.Now().Add(time.Hour)), Config{Enable: true, CAFile: caFile, CAFileVerifyMode: CAOnly}, false},
		{"an expired certificate is rejected",
			namelessServer(t, ca, caKey, time.Now().Add(-time.Hour)), Config{Enable: true, CAFile: caFile, CAFileVerifyMode: CAOnly}, false},
		{"a certificate meant for clients only is rejected",
			namelessServer(t, ca, caKey, time.Now().Add(time.Hour), x509.ExtKeyUsageClientAuth), Config{Enable: true, CAFile: caFile, CAFileVerifyMode: CAOnly}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cfg, err := c.cfg.Build()
			if err != nil {
				t.Fatal(err)
			}
			if _, err := handshake(t, &tls.Config{Certificates: []tls.Certificate{c.server}}, cfg); c.ok != (err == nil) {
				t.Fatalf("want ok=%v, got err=%v", c.ok, err)
			}
		})
	}
}

func TestBuild_CAOnlyFollowsIntermediates(t *testing.T) {
	root, rootKey, rootFile := selfSignedCA(t)
	interKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	interTpl := &x509.Certificate{
		SerialNumber: big.NewInt(5), Subject: pkix.Name{CommonName: "intermediate"},
		NotBefore: time.Now().Add(-2 * time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	interDER, err := x509.CreateCertificate(rand.Reader, interTpl, root, &interKey.PublicKey, rootKey)
	if err != nil {
		t.Fatal(err)
	}
	inter, _ := x509.ParseCertificate(interDER)
	leaf := namelessServer(t, inter, interKey, time.Now().Add(time.Hour))
	leaf.Certificate = append(leaf.Certificate, interDER)
	cfg, err := Config{Enable: true, CAFile: rootFile, CAFileVerifyMode: CAOnly}.Build()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := handshake(t, &tls.Config{Certificates: []tls.Certificate{leaf}}, cfg); err != nil {
		t.Fatalf("a chain through the intermediate the server sent must pass: %v", err)
	}
}

// Under CAOnly a ServerName is sent as SNI but never compared, and Build says so.
func TestBuild_CAOnlyWarnsThatServerNameIsNotChecked(t *testing.T) {
	ca, caKey, caFile := selfSignedCA(t)
	var buf bytes.Buffer
	old, oldOut := slog.Default(), log.Writer()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	// SetDefault also points the log package at the new handler, and restoring the built-in default
	// does not point it back (log/slog SetDefault, go1.27): without the second line every later log
	// and slog record of this test binary still lands in buf
	t.Cleanup(func() {
		slog.SetDefault(old)
		log.SetOutput(oldOut)
	})

	cfg, err := Config{Enable: true, CAFile: caFile, CAFileVerifyMode: CAOnly, ServerName: "other.internal"}.Build()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), "level=WARN") || !strings.Contains(buf.String(), "server_name=other.internal") {
		t.Fatalf("Build must warn that ServerName is not checked, logged=%q", buf.String())
	}
	var sni string
	srv := &tls.Config{
		Certificates: []tls.Certificate{namelessServer(t, ca, caKey, time.Now().Add(time.Hour))},
		GetConfigForClient: func(h *tls.ClientHelloInfo) (*tls.Config, error) {
			sni = h.ServerName
			return nil, nil
		},
	}
	if _, err := handshake(t, srv, cfg); err != nil {
		t.Fatalf("a ServerName the certificate does not name must not fail CAOnly: %v", err)
	}
	if sni != "other.internal" {
		t.Fatalf("ServerName must still be sent as SNI, the server saw %q", sni)
	}
}

// The chain check must also run on a resumed session: TLS 1.2 resumes from a session ticket and
// TLS 1.3 from a PSK, two separate paths in crypto/tls.
func TestBuild_CAOnlyChecksResumedSessions(t *testing.T) {
	ca, caKey, caFile := selfSignedCA(t)
	server := namelessServer(t, ca, caKey, time.Now().Add(time.Hour))
	for _, v := range []uint16{tls.VersionTLS12, tls.VersionTLS13} {
		t.Run(tls.VersionName(v), func(t *testing.T) {
			cfg, err := Config{Enable: true, CAFile: caFile, CAFileVerifyMode: CAOnly}.Build()
			if err != nil {
				t.Fatal(err)
			}
			if cfg.VerifyConnection == nil {
				t.Fatal("CAOnly must check the chain in VerifyConnection, which also runs on resumption")
			}
			cfg.ClientSessionCache = tls.NewLRUClientSessionCache(1)
			srv := &tls.Config{Certificates: []tls.Certificate{server}, MinVersion: v, MaxVersion: v}
			calls, resumed := 0, false
			verify := cfg.VerifyConnection
			cfg.VerifyConnection = func(cs tls.ConnectionState) error {
				calls++
				resumed = resumed || cs.DidResume
				return verify(cs)
			}
			for range 2 {
				if _, err := handshake(t, srv, cfg); err != nil {
					t.Fatal(err)
				}
			}
			if !resumed {
				t.Fatal("the second handshake did not resume, so this test checks nothing about resumption")
			}
			if calls != 2 {
				t.Fatalf("the chain must be checked on every handshake including the resumed one, checked %d times", calls)
			}
		})
	}
}

// The connection probes stop retrying on this error type.
func TestBuild_CAOnlyRejectionIsACertificateVerificationError(t *testing.T) {
	ca, caKey, _ := selfSignedCA(t)
	_, _, otherCAFile := selfSignedCA(t)
	cfg, err := Config{Enable: true, CAFile: otherCAFile, CAFileVerifyMode: CAOnly}.Build()
	if err != nil {
		t.Fatal(err)
	}
	_, err = handshake(t, &tls.Config{Certificates: []tls.Certificate{namelessServer(t, ca, caKey, time.Now().Add(time.Hour))}}, cfg)
	var verr *tls.CertificateVerificationError
	if !errors.As(err, &verr) {
		t.Fatalf("want a *tls.CertificateVerificationError, got %T: %v", err, err)
	}
}

func TestBuild_FullIsTheDefaultVerifyMode(t *testing.T) {
	p := newPKI(t)
	for _, v := range []VerifyMode{Default, Full} {
		cfg, err := Config{Enable: true, CAFile: p.caFile, CAFileVerifyMode: v}.Build()
		if err != nil {
			t.Fatal(err)
		}
		if cfg.InsecureSkipVerify || cfg.VerifyConnection != nil {
			t.Errorf("CAFileVerifyMode=%q must leave crypto/tls's full check in place", v)
		}
	}
}
