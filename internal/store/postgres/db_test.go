package postgres

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

type testMTLSPKI struct {
	caCertPEM     []byte
	caPool        *x509.CertPool
	serverCertPEM []byte
	serverKeyPEM  []byte
	serverPair    tls.Certificate
	clientCertPEM []byte
	clientKeyPEM  []byte
	clientPair    tls.Certificate
	clientCN      string
}

func newTestMTLSPKI(t *testing.T, clientCN string) testMTLSPKI {
	t.Helper()
	now := time.Now().UTC()

	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate CA key: %v", err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "test-pg-ca"},
		NotBefore:             now.Add(-5 * time.Minute),
		NotAfter:              now.Add(24 * time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, caKey.Public(), caKey)
	if err != nil {
		t.Fatalf("create CA cert: %v", err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatalf("parse CA cert: %v", err)
	}
	caCertPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})
	caPool := x509.NewCertPool()
	caPool.AddCert(caCert)

	signLeaf := func(serial int64, tmpl *x509.Certificate) ([]byte, []byte, tls.Certificate) {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatalf("generate leaf key: %v", err)
		}
		tmpl.SerialNumber = big.NewInt(serial)
		tmpl.NotBefore = now.Add(-5 * time.Minute)
		tmpl.NotAfter = now.Add(24 * time.Hour)
		tmpl.KeyUsage = x509.KeyUsageDigitalSignature
		der, err := x509.CreateCertificate(rand.Reader, tmpl, caCert, key.Public(), caKey)
		if err != nil {
			t.Fatalf("create leaf cert: %v", err)
		}
		keyDER, err := x509.MarshalPKCS8PrivateKey(key)
		if err != nil {
			t.Fatalf("marshal leaf key: %v", err)
		}
		certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
		keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
		pair, err := tls.X509KeyPair(certPEM, keyPEM)
		if err != nil {
			t.Fatalf("load key pair: %v", err)
		}
		return certPEM, keyPEM, pair
	}

	serverCertPEM, serverKeyPEM, serverPair := signLeaf(2, &x509.Certificate{
		Subject:     pkix.Name{CommonName: "test-pg-server"},
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses: []net.IP{net.ParseIP("127.0.0.1")},
	})
	clientCertPEM, clientKeyPEM, clientPair := signLeaf(3, &x509.Certificate{
		Subject:     pkix.Name{CommonName: clientCN},
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	})

	return testMTLSPKI{
		caCertPEM:     caCertPEM,
		caPool:        caPool,
		serverCertPEM: serverCertPEM,
		serverKeyPEM:  serverKeyPEM,
		serverPair:    serverPair,
		clientCertPEM: clientCertPEM,
		clientKeyPEM:  clientKeyPEM,
		clientPair:    clientPair,
		clientCN:      clientCN,
	}
}

func TestBuildPoolConfigPlainSocketPinnedSettings(t *testing.T) {
	// Populate hostile ambient libpq variables to verify buildPoolConfig pins
	// sslcertmode=disable and every other connection setting.
	hostileEnv := map[string]string{
		"PGHOST":               "foreign.invalid",
		"PGPORT":               "6543",
		"PGDATABASE":           "foreign_db",
		"PGUSER":               "foreign_user",
		"PGPASSWORD":           "ambient-secret",
		"PGPASSFILE":           "/nonexistent/pgpass",
		"PGAPPNAME":            "foreign-app",
		"PGCONNECT_TIMEOUT":    "99",
		"PGSSLMODE":            "verify-full",
		"PGSSLCERTMODE":        "require",
		"PGSSLCERT":            "/nonexistent/client.crt",
		"PGSSLKEY":             "/nonexistent/client.key",
		"PGSSLROOTCERT":        "/nonexistent/ca.crt",
		"PGSSLPASSWORD":        "ambient-ssl-pass",
		"PGSSLSNI":             "1",
		"PGSSLNEGOTIATION":     "direct",
		"PGTARGETSESSIONATTRS": "read-only",
		"PGTZ":                 "Pacific/Auckland",
		"PGOPTIONS":            "-c fsync=off",
		"PGMINPROTOCOLVERSION": "3.2",
		"PGMAXPROTOCOLVERSION": "3.2",
		"PGCHANNELBINDING":     "require",
		"PGREQUIREAUTH":        "scram-sha-256",
	}
	for k, v := range hostileEnv {
		t.Setenv(k, v)
	}

	poolCfg, err := buildPoolConfig(Config{
		SocketDir: "/tmp/qm-sock",
		Port:      5432,
		Database:  DefaultDatabase,
		Role:      RoleApp,
	})
	if err != nil {
		t.Fatalf("buildPoolConfig plain socket: %v", err)
	}

	cc := poolCfg.ConnConfig
	if cc.Host != "/tmp/qm-sock" {
		t.Errorf("Host = %q, want /tmp/qm-sock", cc.Host)
	}
	if cc.Port != 5432 {
		t.Errorf("Port = %d, want 5432", cc.Port)
	}
	if cc.Database != DefaultDatabase {
		t.Errorf("Database = %q, want %q", cc.Database, DefaultDatabase)
	}
	if cc.User != RoleApp {
		t.Errorf("User = %q, want %q", cc.User, RoleApp)
	}
	if cc.Password != "" {
		t.Errorf("Password = %q, want empty", cc.Password)
	}
	if cc.TLSConfig != nil {
		t.Errorf("TLSConfig = %+v, want nil", cc.TLSConfig)
	}
	if cc.Fallbacks != nil {
		t.Errorf("Fallbacks = %+v, want nil", cc.Fallbacks)
	}
	if cc.SSLCertMode != "disable" {
		t.Errorf("SSLCertMode = %q, want disable", cc.SSLCertMode)
	}
	if cc.SSLNegotiation != "postgres" {
		t.Errorf("SSLNegotiation = %q, want postgres", cc.SSLNegotiation)
	}
	if cc.ChannelBinding != "prefer" {
		t.Errorf("ChannelBinding = %q, want prefer", cc.ChannelBinding)
	}
	if cc.RequireAuth != "" {
		t.Errorf("RequireAuth = %q, want empty", cc.RequireAuth)
	}
	if cc.MinProtocolVersion != "3.0" || cc.MaxProtocolVersion != "3.0" {
		t.Errorf("protocol versions = %q..%q, want 3.0..3.0", cc.MinProtocolVersion, cc.MaxProtocolVersion)
	}
	if cc.ConnectTimeout != defaultConnectTimeout {
		t.Errorf("ConnectTimeout = %v, want %v", cc.ConnectTimeout, defaultConnectTimeout)
	}
	if len(cc.RuntimeParams) != 1 || cc.RuntimeParams["application_name"] != defaultApplicationName {
		t.Errorf("RuntimeParams = %v, want only application_name=%q", cc.RuntimeParams, defaultApplicationName)
	}

	dsn := cc.ConnString()
	for _, want := range []string{
		"sslmode=disable",
		"sslcertmode=disable",
		"sslrootcert=''",
		"sslcert=''",
		"sslkey=''",
		"sslpassword=''",
		"sslsni=0",
		"sslnegotiation=postgres",
		"passfile=''",
		"options=''",
		"timezone=''",
		"target_session_attrs=any",
		"channel_binding=prefer",
		"require_auth=''",
		"min_protocol_version=3.0",
		"max_protocol_version=3.0",
	} {
		if !strings.Contains(dsn, want) {
			t.Errorf("DSN %q missing pinned setting %q", dsn, want)
		}
	}

	// An explicitly empty PGSSLCERTMODE is rejected by pgx unless overridden in the DSN.
	t.Setenv("PGSSLCERTMODE", "")
	poolCfg, err = buildPoolConfig(Config{
		SocketDir: "/tmp/qm-sock",
		Port:      5432,
		Database:  DefaultDatabase,
		Role:      RoleApp,
	})
	if err != nil {
		t.Fatalf("buildPoolConfig with empty PGSSLCERTMODE: %v", err)
	}
	if poolCfg.ConnConfig.SSLCertMode != "disable" {
		t.Errorf("SSLCertMode = %q, want disable", poolCfg.ConnConfig.SSLCertMode)
	}
}

func TestBuildPoolConfigSSLCertMode(t *testing.T) {
	pki := newTestMTLSPKI(t, "qm-host-unit")

	cases := []struct {
		name            string
		envSSLCertMode  string
		cfg             Config
		wantSSLCertMode string
		wantTLSNonNil   bool
		wantCertCount   int
		wantGetClient   bool
	}{
		{
			name:           "plain host without TLSConfig keeps sslcertmode=disable",
			envSSLCertMode: "require",
			cfg: Config{
				Host:     "127.0.0.1",
				Port:     5432,
				Database: DefaultDatabase,
				Role:     RoleWorker,
			},
			wantSSLCertMode: "disable",
		},
		{
			name:           "server-only TLSConfig with nil Certificates keeps sslcertmode=disable",
			envSSLCertMode: "require",
			cfg: Config{
				Host:     "127.0.0.1",
				Port:     5432,
				Database: DefaultDatabase,
				Role:     RoleWorker,
				TLSConfig: &tls.Config{
					MinVersion: tls.VersionTLS13,
					RootCAs:    pki.caPool,
					ServerName: "127.0.0.1",
				},
			},
			wantSSLCertMode: "disable",
			wantTLSNonNil:   true,
		},
		{
			name:           "server-only TLSConfig with empty Certificates keeps sslcertmode=disable",
			envSSLCertMode: "require",
			cfg: Config{
				Host:     "127.0.0.1",
				Port:     5432,
				Database: DefaultDatabase,
				Role:     RoleWorker,
				TLSConfig: &tls.Config{
					MinVersion:   tls.VersionTLS13,
					Certificates: []tls.Certificate{},
					RootCAs:      pki.caPool,
					ServerName:   "127.0.0.1",
				},
			},
			wantSSLCertMode: "disable",
			wantTLSNonNil:   true,
		},
		{
			name:           "TLSConfig with static Certificates sets sslcertmode=require",
			envSSLCertMode: "disable",
			cfg: Config{
				Host:     "127.0.0.1",
				Port:     5432,
				Database: DefaultDatabase,
				Role:     RoleWorker,
				TLSConfig: &tls.Config{
					MinVersion:   tls.VersionTLS13,
					MaxVersion:   tls.VersionTLS13,
					Certificates: []tls.Certificate{pki.clientPair},
					RootCAs:      pki.caPool,
					ServerName:   "127.0.0.1",
				},
			},
			wantSSLCertMode: "require",
			wantTLSNonNil:   true,
			wantCertCount:   1,
		},
		{
			name:           "TLSConfig with GetClientCertificate sets sslcertmode=require",
			envSSLCertMode: "disable",
			cfg: Config{
				Host:     "127.0.0.1",
				Port:     5432,
				Database: DefaultDatabase,
				Role:     RoleWorker,
				TLSConfig: &tls.Config{
					MinVersion: tls.VersionTLS13,
					MaxVersion: tls.VersionTLS13,
					GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
						return &pki.clientPair, nil
					},
					RootCAs:    pki.caPool,
					ServerName: "127.0.0.1",
				},
			},
			wantSSLCertMode: "require",
			wantTLSNonNil:   true,
			wantGetClient:   true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("PGSSLCERTMODE", tc.envSSLCertMode)

			poolCfg, err := buildPoolConfig(tc.cfg)
			if err != nil {
				t.Fatalf("buildPoolConfig: %v", err)
			}
			cc := poolCfg.ConnConfig
			if cc.SSLCertMode != tc.wantSSLCertMode {
				t.Errorf("SSLCertMode = %q, want %q", cc.SSLCertMode, tc.wantSSLCertMode)
			}
			if !strings.Contains(cc.ConnString(), "sslcertmode="+tc.wantSSLCertMode) {
				t.Errorf("DSN %q missing sslcertmode=%s", cc.ConnString(), tc.wantSSLCertMode)
			}
			if cc.Fallbacks != nil {
				t.Errorf("Fallbacks = %+v, want nil", cc.Fallbacks)
			}
			if tc.wantTLSNonNil {
				if cc.TLSConfig == nil {
					t.Fatal("TLSConfig = nil, want non-nil")
				}
				if cc.TLSConfig == tc.cfg.TLSConfig {
					t.Error("TLSConfig was not cloned")
				}
				if len(cc.TLSConfig.Certificates) != tc.wantCertCount {
					t.Errorf("len(TLSConfig.Certificates) = %d, want %d", len(cc.TLSConfig.Certificates), tc.wantCertCount)
				}
				if (cc.TLSConfig.GetClientCertificate != nil) != tc.wantGetClient {
					t.Errorf("GetClientCertificate != nil is %v, want %v", cc.TLSConfig.GetClientCertificate != nil, tc.wantGetClient)
				}
			} else if cc.TLSConfig != nil {
				t.Errorf("TLSConfig = %+v, want nil", cc.TLSConfig)
			}
		})
	}
}

type stubPGHandshake struct {
	peerCertCount int
	clientCN      string
	err           error
}

// startStubTLSPG accepts PostgreSQL SSLRequest connections, performs a TLS 1.3
// handshake with serverTLS, reads the startup packet, and responds with
// AuthenticationOk + ReadyForQuery so pgx.ConnectConfig runs its full
// sslcertmode negotiation and verification path.
func startStubTLSPG(t *testing.T, serverTLS *tls.Config) (int, <-chan stubPGHandshake) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen loopback: %v", err)
	}
	results := make(chan stubPGHandshake, 8)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			raw, err := ln.Accept()
			if err != nil {
				return
			}
			wg.Add(1)
			go func(c net.Conn) {
				defer wg.Done()
				defer c.Close()
				_ = c.SetDeadline(time.Now().Add(5 * time.Second))

				var sslReq [8]byte
				if _, err := io.ReadFull(c, sslReq[:]); err != nil {
					results <- stubPGHandshake{err: fmt.Errorf("read SSLRequest: %w", err)}
					return
				}
				if binary.BigEndian.Uint32(sslReq[:4]) != 8 || binary.BigEndian.Uint32(sslReq[4:]) != 80877103 {
					results <- stubPGHandshake{err: fmt.Errorf("unexpected SSLRequest %x", sslReq)}
					return
				}
				if _, err := c.Write([]byte{'S'}); err != nil {
					results <- stubPGHandshake{err: fmt.Errorf("write SSL accept: %w", err)}
					return
				}

				tlsConn := tls.Server(c, serverTLS.Clone())
				if err := tlsConn.Handshake(); err != nil {
					results <- stubPGHandshake{err: fmt.Errorf("TLS handshake: %w", err)}
					return
				}
				state := tlsConn.ConnectionState()
				res := stubPGHandshake{peerCertCount: len(state.PeerCertificates)}
				if len(state.PeerCertificates) > 0 {
					res.clientCN = state.PeerCertificates[0].Subject.CommonName
				}

				var lenBuf [4]byte
				if _, err := io.ReadFull(tlsConn, lenBuf[:]); err != nil {
					res.err = fmt.Errorf("read startup length: %w", err)
					results <- res
					return
				}
				msgLen := int(binary.BigEndian.Uint32(lenBuf[:]))
				if msgLen < 8 || msgLen > 10000 {
					res.err = fmt.Errorf("invalid startup length %d", msgLen)
					results <- res
					return
				}
				if _, err := io.CopyN(io.Discard, tlsConn, int64(msgLen-4)); err != nil {
					res.err = fmt.Errorf("read startup body: %w", err)
					results <- res
					return
				}

				// AuthenticationOk ('R', len=8, code=0) + ReadyForQuery ('Z', len=5, status='I').
				reply := []byte{
					'R', 0, 0, 0, 8, 0, 0, 0, 0,
					'Z', 0, 0, 0, 5, 'I',
				}
				if _, err := tlsConn.Write(reply); err != nil {
					res.err = fmt.Errorf("write startup reply: %w", err)
				}
				results <- res
				// Drain until the client closes so pgx reads the full response cleanly.
				_, _ = io.Copy(io.Discard, tlsConn)
			}(raw)
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		wg.Wait()
	})
	return ln.Addr().(*net.TCPAddr).Port, results
}

func TestBuildPoolConfigMTLSWireHandshake(t *testing.T) {
	t.Parallel()
	pki := newTestMTLSPKI(t, "qm-host-wire")

	t.Run("static Certificates presents client cert to mTLS server", func(t *testing.T) {
		t.Parallel()
		port, results := startStubTLSPG(t, &tls.Config{
			MinVersion:   tls.VersionTLS13,
			MaxVersion:   tls.VersionTLS13,
			Certificates: []tls.Certificate{pki.serverPair},
			ClientAuth:   tls.RequireAndVerifyClientCert,
			ClientCAs:    pki.caPool,
		})

		poolCfg, err := buildPoolConfig(Config{
			Host:     "127.0.0.1",
			Port:     port,
			Database: DefaultDatabase,
			Role:     RoleWorker,
			TLSConfig: &tls.Config{
				MinVersion:   tls.VersionTLS13,
				MaxVersion:   tls.VersionTLS13,
				Certificates: []tls.Certificate{pki.clientPair},
				RootCAs:      pki.caPool,
				ServerName:   "127.0.0.1",
			},
		})
		if err != nil {
			t.Fatalf("buildPoolConfig: %v", err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		conn, err := pgx.ConnectConfig(ctx, poolCfg.ConnConfig)
		if err != nil {
			t.Fatalf("pgx.ConnectConfig over mTLS: %v", err)
		}
		_ = conn.Close(ctx)

		res := <-results
		if res.err != nil {
			t.Fatalf("server handshake error: %v", res.err)
		}
		if res.peerCertCount != 1 || res.clientCN != pki.clientCN {
			t.Fatalf("server saw peerCertCount=%d clientCN=%q, want 1 / %q", res.peerCertCount, res.clientCN, pki.clientCN)
		}
	})

	t.Run("GetClientCertificate presents client cert to mTLS server", func(t *testing.T) {
		t.Parallel()
		port, results := startStubTLSPG(t, &tls.Config{
			MinVersion:   tls.VersionTLS13,
			MaxVersion:   tls.VersionTLS13,
			Certificates: []tls.Certificate{pki.serverPair},
			ClientAuth:   tls.RequireAndVerifyClientCert,
			ClientCAs:    pki.caPool,
		})

		var calls atomic.Int32
		poolCfg, err := buildPoolConfig(Config{
			Host:     "127.0.0.1",
			Port:     port,
			Database: DefaultDatabase,
			Role:     RoleWorker,
			TLSConfig: &tls.Config{
				MinVersion: tls.VersionTLS13,
				MaxVersion: tls.VersionTLS13,
				GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
					calls.Add(1)
					return &pki.clientPair, nil
				},
				RootCAs:    pki.caPool,
				ServerName: "127.0.0.1",
			},
		})
		if err != nil {
			t.Fatalf("buildPoolConfig: %v", err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		conn, err := pgx.ConnectConfig(ctx, poolCfg.ConnConfig)
		if err != nil {
			t.Fatalf("pgx.ConnectConfig over mTLS (GetClientCertificate): %v", err)
		}
		_ = conn.Close(ctx)

		if calls.Load() == 0 {
			t.Fatal("GetClientCertificate callback was not called")
		}
		res := <-results
		if res.err != nil {
			t.Fatalf("server handshake error: %v", res.err)
		}
		if res.peerCertCount != 1 || res.clientCN != pki.clientCN {
			t.Fatalf("server saw peerCertCount=%d clientCN=%q, want 1 / %q", res.peerCertCount, res.clientCN, pki.clientCN)
		}
	})

	t.Run("sslcertmode=require fails closed when server does not request client cert", func(t *testing.T) {
		t.Parallel()
		port, results := startStubTLSPG(t, &tls.Config{
			MinVersion:   tls.VersionTLS13,
			MaxVersion:   tls.VersionTLS13,
			Certificates: []tls.Certificate{pki.serverPair},
			ClientAuth:   tls.NoClientCert,
		})

		poolCfg, err := buildPoolConfig(Config{
			Host:     "127.0.0.1",
			Port:     port,
			Database: DefaultDatabase,
			Role:     RoleWorker,
			TLSConfig: &tls.Config{
				MinVersion:   tls.VersionTLS13,
				MaxVersion:   tls.VersionTLS13,
				Certificates: []tls.Certificate{pki.clientPair},
				RootCAs:      pki.caPool,
				ServerName:   "127.0.0.1",
			},
		})
		if err != nil {
			t.Fatalf("buildPoolConfig: %v", err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		conn, err := pgx.ConnectConfig(ctx, poolCfg.ConnConfig)
		if conn != nil {
			_ = conn.Close(ctx)
		}
		if err == nil {
			t.Fatal("expected sslcertmode=require failure when server omits client cert request, got nil")
		}
		if !strings.Contains(err.Error(), "server did not request an SSL certificate") {
			t.Fatalf("unexpected error %v, want sslcertmode=require refusal", err)
		}
		<-results
	})

	t.Run("server-only TLSConfig connects to non-mTLS TLS server", func(t *testing.T) {
		t.Parallel()
		port, results := startStubTLSPG(t, &tls.Config{
			MinVersion:   tls.VersionTLS13,
			MaxVersion:   tls.VersionTLS13,
			Certificates: []tls.Certificate{pki.serverPair},
			ClientAuth:   tls.NoClientCert,
		})

		poolCfg, err := buildPoolConfig(Config{
			Host:     "127.0.0.1",
			Port:     port,
			Database: DefaultDatabase,
			Role:     RoleWorker,
			TLSConfig: &tls.Config{
				MinVersion: tls.VersionTLS13,
				MaxVersion: tls.VersionTLS13,
				RootCAs:    pki.caPool,
				ServerName: "127.0.0.1",
			},
		})
		if err != nil {
			t.Fatalf("buildPoolConfig: %v", err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		conn, err := pgx.ConnectConfig(ctx, poolCfg.ConnConfig)
		if err != nil {
			t.Fatalf("pgx.ConnectConfig server-only TLS: %v", err)
		}
		_ = conn.Close(ctx)

		res := <-results
		if res.err != nil {
			t.Fatalf("server handshake error: %v", res.err)
		}
		if res.peerCertCount != 0 {
			t.Fatalf("server saw %d client certs, want 0", res.peerCertCount)
		}
	})
}

func freeTestLoopbackPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Skipf("no loopback TCP available: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port
}

func writePrivateTestFile(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatalf("chmod %s: %v", path, err)
	}
}

func TestOpenMTLSWithHostPort(t *testing.T) {
	const clientCN = "qm-host-test"
	pki := newTestMTLSPKI(t, clientCN)

	// Create certs before startEphemeralPG so LIFO cleanup stops PostgreSQL
	// before t.TempDir removes the cert files.
	certDir := t.TempDir()
	caPath := filepath.Join(certDir, "ca.crt")
	serverCertPath := filepath.Join(certDir, "server.crt")
	serverKeyPath := filepath.Join(certDir, "server.key")
	writePrivateTestFile(t, caPath, pki.caCertPEM)
	writePrivateTestFile(t, serverCertPath, pki.serverCertPEM)
	writePrivateTestFile(t, serverKeyPath, pki.serverKeyPEM)

	port := freeTestLoopbackPort(t)
	extraConf := fmt.Sprintf(`
listen_addresses = '127.0.0.1'
ssl = on
ssl_min_protocol_version = 'TLSv1.3'
ssl_cert_file = %s
ssl_key_file = %s
ssl_ca_file = %s
`, pgQuoteLiteral(serverCertPath), pgQuoteLiteral(serverKeyPath), pgQuoteLiteral(caPath))

	pg := startEphemeralPG(t, pgClusterOpts{
		Port:      port,
		ExtraConf: extraConf,
	})
	adminDB := pg.migrateAndSeedIdentity(t)

	// Append the mTLS hostssl rule and CN -> qm_worker mapping, then reload.
	hbaPath := filepath.Join(pg.pgData, "pg_hba.conf")
	hbaRaw, err := os.ReadFile(hbaPath)
	if err != nil {
		t.Fatalf("read pg_hba.conf: %v", err)
	}
	hbaLine := fmt.Sprintf("hostssl %s %s 127.0.0.1/32 cert clientcert=verify-full map=qm_hosts\n", pgAuthIdent(pg.database), RoleWorker)
	writePrivateTestFile(t, hbaPath, append(hbaRaw, []byte(hbaLine)...))

	identPath := filepath.Join(pg.pgData, "pg_ident.conf")
	identRaw, err := os.ReadFile(identPath)
	if err != nil {
		t.Fatalf("read pg_ident.conf: %v", err)
	}
	identLine := fmt.Sprintf("qm_hosts %s %s\n", clientCN, RoleWorker)
	writePrivateTestFile(t, identPath, append(identRaw, []byte(identLine)...))

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	var beforeReload string
	if err := adminDB.Pool().QueryRow(ctx, `SELECT extract(epoch FROM pg_conf_load_time())::text`).Scan(&beforeReload); err != nil {
		t.Fatalf("read pg_conf_load_time before reload: %v", err)
	}
	if _, err := adminDB.Pool().Exec(ctx, `SELECT pg_reload_conf()`); err != nil {
		t.Fatalf("pg_reload_conf: %v", err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		var afterReload string
		if err := adminDB.Pool().QueryRow(ctx, `SELECT extract(epoch FROM pg_conf_load_time())::text`).Scan(&afterReload); err != nil {
			t.Fatalf("read pg_conf_load_time after reload: %v", err)
		}
		if afterReload != beforeReload {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for pg_reload_conf")
		}
		time.Sleep(50 * time.Millisecond)
	}

	assertPGStatSSL := func(t *testing.T, q queryRower) {
		t.Helper()
		var role, tlsVersion, clientDN string
		var ssl bool
		if err := q.QueryRow(ctx, `
SELECT current_user::text, s.ssl, coalesce(s.version, ''), coalesce(s.client_dn, '')
FROM pg_stat_ssl s
WHERE s.pid = pg_backend_pid()`).Scan(&role, &ssl, &tlsVersion, &clientDN); err != nil {
			t.Fatalf("query pg_stat_ssl: %v", err)
		}
		if role != RoleWorker {
			t.Errorf("current_user = %q, want %q", role, RoleWorker)
		}
		if !ssl || tlsVersion != "TLSv1.3" {
			t.Errorf("pg_stat_ssl ssl=%v version=%q, want true / TLSv1.3", ssl, tlsVersion)
		}
		if !strings.Contains(clientDN, "CN="+clientCN) {
			t.Errorf("client_dn = %q, want CN=%s", clientDN, clientCN)
		}
	}

	t.Run("Open and DialDedicated with TLSConfig.Certificates over Host/Port", func(t *testing.T) {
		t.Setenv("PGSSLCERTMODE", "disable")
		db, err := Open(ctx, Config{
			Host:     "127.0.0.1",
			Port:     pg.port,
			Database: pg.database,
			Role:     RoleWorker,
			TLSConfig: &tls.Config{
				MinVersion:   tls.VersionTLS13,
				MaxVersion:   tls.VersionTLS13,
				Certificates: []tls.Certificate{pki.clientPair},
				RootCAs:      pki.caPool,
				ServerName:   "127.0.0.1",
			},
			ExpectedInstallationID: pg.installationID,
			ExpectedHistoryLineage: pg.historyLineage,
			RequireIdentityTable:   true,
			MaxConns:               2,
		})
		if err != nil {
			t.Fatalf("Open over Host/Port mTLS: %v", err)
		}
		defer db.Close()

		assertPGStatSSL(t, db.Pool())

		ded, err := db.DialDedicated(ctx)
		if err != nil {
			t.Fatalf("DialDedicated over Host/Port mTLS: %v", err)
		}
		defer func() { _ = ded.Close(context.Background()) }()
		assertPGStatSSL(t, ded)
	})

	t.Run("Open with TLSConfig.GetClientCertificate over Host/Port", func(t *testing.T) {
		t.Setenv("PGSSLCERTMODE", "disable")
		var calls atomic.Int32
		db, err := Open(ctx, Config{
			Host:     "127.0.0.1",
			Port:     pg.port,
			Database: pg.database,
			Role:     RoleWorker,
			TLSConfig: &tls.Config{
				MinVersion: tls.VersionTLS13,
				MaxVersion: tls.VersionTLS13,
				GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
					calls.Add(1)
					return &pki.clientPair, nil
				},
				RootCAs:    pki.caPool,
				ServerName: "127.0.0.1",
			},
			ExpectedInstallationID: pg.installationID,
			ExpectedHistoryLineage: pg.historyLineage,
			RequireIdentityTable:   true,
			MaxConns:               2,
		})
		if err != nil {
			t.Fatalf("Open over Host/Port mTLS (GetClientCertificate): %v", err)
		}
		defer db.Close()

		if calls.Load() == 0 {
			t.Fatal("GetClientCertificate callback was not called")
		}
		assertPGStatSSL(t, db.Pool())
	})

	t.Run("Open without client cert is rejected by mTLS server", func(t *testing.T) {
		db, err := Open(ctx, Config{
			Host:     "127.0.0.1",
			Port:     pg.port,
			Database: pg.database,
			Role:     RoleWorker,
			TLSConfig: &tls.Config{
				MinVersion: tls.VersionTLS13,
				MaxVersion: tls.VersionTLS13,
				RootCAs:    pki.caPool,
				ServerName: "127.0.0.1",
			},
			ExpectedInstallationID: pg.installationID,
			ExpectedHistoryLineage: pg.historyLineage,
			RequireIdentityTable:   true,
			MaxConns:               2,
		})
		if db != nil {
			db.Close()
		}
		if err == nil {
			t.Fatal("expected mTLS server to reject connection without client certificate")
		}
		if !strings.Contains(err.Error(), "requires a valid client certificate") {
			t.Fatalf("unexpected error %v, want client certificate rejection", err)
		}
	})

	t.Run("plain Unix socket still connects without TLSConfig", func(t *testing.T) {
		t.Setenv("PGSSLCERTMODE", "require")
		db, err := Open(ctx, pg.baseConfig(RoleWorker))
		if err != nil {
			t.Fatalf("Open plain socket as %s: %v", RoleWorker, err)
		}
		defer db.Close()

		var ssl bool
		if err := db.Pool().QueryRow(ctx, `SELECT s.ssl FROM pg_stat_ssl s WHERE s.pid = pg_backend_pid()`).Scan(&ssl); err != nil {
			t.Fatalf("query pg_stat_ssl on socket: %v", err)
		}
		if ssl {
			t.Fatal("expected plain Unix socket connection to have ssl=false")
		}
	})
}
