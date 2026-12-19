package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
	"github.com/travisjeffery/herdr-quartermaster/internal/store/postgres"
)

// loopbackStorePolicy stands in for the Tailnet in tests: an ephemeral
// store can listen on 127.0.0.1 but not on a Tailnet address.
var loopbackStorePolicy = storeTLSNetPolicy{Name: "loopback", Prefixes: []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32")}}

func tlsTestPaths(t *testing.T) storePaths {
	t.Helper()
	root := t.TempDir()
	cfg := filepath.Join(root, "cfg")
	if err := ensureStorePrivateDir(filepath.Join(cfg, "certs"), os.Getuid()); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(cfg, 0o700); err != nil {
		t.Fatal(err)
	}
	return storePaths{
		DataDir: filepath.Join(root, "d"), PGData: filepath.Join(root, "d", "pg18"), BackupDir: filepath.Join(root, "b"),
		ConfigDir: cfg, SocketDir: "/run/user/1000/qm-pg", Database: "quartermaster", Port: 5432, PGMajor: 18,
	}
}

func TestStoreTLSNetPolicyListen(t *testing.T) {
	ok := []string{"100.64.0.1", "100.127.255.254", "fd7a:115c:a1e0::1", "fd7a:115c:a1e0:ab12:4843:cd96:6258:b240", "::ffff:100.100.1.2"}
	got, err := tailnetStorePolicy.parseListen([]string{strings.Join(ok[:2], ","), ok[2], ok[3], ok[4]})
	if err != nil {
		t.Fatalf("Tailnet addresses refused: %v", err)
	}
	if len(got) != 5 || got[4].String() != "100.100.1.2" {
		t.Fatalf("parsed %v", got)
	}
	for _, bad := range []string{
		"*", "0.0.0.0", "::", "127.0.0.1", "::1", "192.168.1.10", "10.0.0.5", "100.63.255.255", "100.128.0.0",
		"fd7a:115c:a1e1::1", "fe80::1%eth0", "desktop.tailnet.ts.net", "localhost", "100.64.0.1/10",
	} {
		if _, err := tailnetStorePolicy.parseListen([]string{bad}); err == nil {
			t.Errorf("listen %q accepted, want refused", bad)
		}
	}
	if _, err := tailnetStorePolicy.parseListen([]string{"100.64.0.1,100.64.0.1"}); err == nil || !strings.Contains(err.Error(), "twice") {
		t.Errorf("duplicate listen: %v", err)
	}
	if _, err := tailnetStorePolicy.parseListen([]string{" , "}); err == nil {
		t.Error("empty listen accepted")
	}
}

func TestStoreTLSRenderManagedConfigs(t *testing.T) {
	paths := tlsTestPaths(t)

	// Never enabled: byte-identical to what store init has always written.
	cfgs, err := renderManagedStoreConfigs(paths, true, "alice", storeTLSState{}, tailnetStorePolicy)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{renderPostgreSQLConf(paths, true), renderPGHBAConf("quartermaster", "alice"), renderPGIdentConf("alice")}
	for i, c := range cfgs {
		if c.Content != want[i] {
			t.Errorf("%s differs from the local-only rendering:\n%s", c.Path, c.Content)
		}
	}

	revokedAt := time.Now()
	st := storeTLSState{
		Remote: &storeTLSRemote{Listen: []string{"100.101.102.103", "fd7a:115c:a1e0::7"}},
		Certs: []storeTLSIssued{
			{Host: "server", CN: "qm-host-server", Serial: "11"},
			{Host: "laptop", CN: "qm-host-laptop", Serial: "12", RevokedAt: &revokedAt},
			{Host: "server", CN: "qm-host-server", Serial: "13"},
		},
	}
	cfgs, err = renderManagedStoreConfigs(paths, true, "alice", st, tailnetStorePolicy)
	if err != nil {
		t.Fatal(err)
	}
	conf := parsePGConf(cfgs[0].Content)
	certs := paths.CertsDir()
	for k, v := range map[string]string{
		"listen_addresses":         "'100.101.102.103,fd7a:115c:a1e0::7'",
		"ssl":                      "on",
		"ssl_min_protocol_version": "'TLSv1.3'",
		"ssl_cert_file":            pgConfQuote(filepath.Join(certs, "server.crt")),
		"ssl_key_file":             pgConfQuote(filepath.Join(certs, "server.key")),
		"ssl_ca_file":              pgConfQuote(filepath.Join(certs, "worker-ca.crt")),
		"ssl_crl_file":             pgConfQuote(filepath.Join(certs, "worker-ca.crl")),
		"fsync":                    "on",
		"unix_socket_permissions":  "0700",
	} {
		got := conf[k]
		if i := strings.Index(got, "#"); i >= 0 {
			got = strings.TrimSpace(got[:i])
		}
		if got != v {
			t.Errorf("postgresql.conf %s = %q, want %q", k, got, v)
		}
	}
	if n := strings.Count(cfgs[0].Content, "listen_addresses ="); n != 1 {
		t.Errorf("postgresql.conf sets listen_addresses %d times", n)
	}

	hba := nonCommentLines(cfgs[1].Content)
	wantHBA := [][]string{
		{"local", "quartermaster", "all", "peer", "map=qm_local"},
		{"local", "postgres", "alice", "peer"},
		{"local", "replication", "alice", "peer"},
		{"hostssl", "quartermaster", "qm_worker", "100.64.0.0/10", "cert", "clientcert=verify-full", "map=qm_hosts"},
		{"hostssl", "quartermaster", "qm_worker", "fd7a:115c:a1e0::/48", "cert", "clientcert=verify-full", "map=qm_hosts"},
		{"local", "all", "all", "reject"},
		{"host", "all", "all", "0.0.0.0/0", "reject"},
		{"host", "all", "all", "::/0", "reject"},
	}
	if len(hba) != len(wantHBA) {
		t.Fatalf("pg_hba.conf rules:\n%s", strings.Join(hba, "\n"))
	}
	for i, w := range wantHBA {
		if got := strings.Fields(hba[i]); !slices.Equal(got, w) {
			t.Errorf("pg_hba.conf rule %d = %q, want %q", i, got, w)
		}
	}

	var hostMaps []string
	for _, line := range nonCommentLines(cfgs[2].Content) {
		f := strings.Fields(line)
		if f[0] == "qm_hosts" {
			if len(f) != 3 || f[2] != "qm_worker" {
				t.Errorf("qm_hosts maps to something other than qm_worker: %q", line)
			}
			hostMaps = append(hostMaps, f[1])
		}
	}
	if !slices.Equal(hostMaps, []string{"qm-host-server"}) {
		t.Errorf("qm_hosts mappings = %q, want only the unrevoked server", hostMaps)
	}

	// A tampered state that widens the listen addresses fails closed.
	for _, bad := range []string{"0.0.0.0", "*", "192.168.1.2"} {
		st.Remote.Listen = []string{bad}
		if _, err := renderManagedStoreConfigs(paths, true, "alice", st, tailnetStorePolicy); err == nil {
			t.Errorf("listen %q rendered, want refused", bad)
		}
	}
}

func TestStoreTLSCertificates(t *testing.T) {
	now := time.Now().UTC()
	ca, caPEM, keyPEM, err := createStoreTLSCA("qm-test", now)
	if err != nil {
		t.Fatal(err)
	}
	if !ca.Cert.IsCA || ca.Cert.MaxPathLen != 0 || !ca.Cert.MaxPathLenZero || len(ca.Cert.SubjectKeyId) == 0 {
		t.Fatalf("CA template: %+v", ca.Cert)
	}
	if _, err := parseStoreTLSCertPEM(caPEM, "ca"); err != nil {
		t.Fatal(err)
	}
	if _, err := parseStoreTLSKeyPEM(keyPEM, "key"); err != nil {
		t.Fatal(err)
	}
	roots := storeTLSPool(ca.Cert)

	listen := []netip.Addr{netip.MustParseAddr("100.64.1.2"), netip.MustParseAddr("fd7a:115c:a1e0::2")}
	serverPEM, _, err := ca.issueServer(listen, []string{"desk.example.ts.net"}, now)
	if err != nil {
		t.Fatal(err)
	}
	server, _ := parseStoreTLSCertPEM(serverPEM, "server")
	for _, name := range []string{"100.64.1.2", "fd7a:115c:a1e0::2", "desk.example.ts.net"} {
		if _, err := server.Verify(x509.VerifyOptions{Roots: roots, DNSName: name}); err != nil {
			t.Errorf("server certificate for %s: %v", name, err)
		}
	}
	if _, err := server.Verify(x509.VerifyOptions{Roots: roots, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}); err == nil {
		t.Error("server certificate verifies for client auth")
	}

	key, _ := newStoreTLSKey()
	client, _, err := ca.issueClient("server", key.Public(), now, 30)
	if err != nil {
		t.Fatal(err)
	}
	if client.Subject.CommonName != "qm-host-server" || client.IsCA {
		t.Errorf("client subject %v IsCA=%v", client.Subject, client.IsCA)
	}
	if _, err := client.Verify(x509.VerifyOptions{Roots: roots, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}); err != nil {
		t.Errorf("client certificate: %v", err)
	}
	if _, err := client.Verify(x509.VerifyOptions{Roots: roots}); err == nil {
		t.Error("client certificate verifies as a server certificate")
	}
	if d := client.NotAfter.Sub(now); d < 29*24*time.Hour || d > 31*24*time.Hour {
		t.Errorf("client lifetime %v", d)
	}
	if long, _, _ := ca.issueClient("server", key.Public(), now, 100000); !long.NotAfter.Equal(ca.Cert.NotAfter) {
		t.Errorf("client outlives the CA: %v > %v", long.NotAfter, ca.Cert.NotAfter)
	}

	at := now
	crlPEM, err := ca.signCRL(7, []storeTLSIssued{{Host: "server", CN: "qm-host-server", Serial: client.SerialNumber.String(), RevokedAt: &at}}, now)
	if err != nil {
		t.Fatal(err)
	}
	block, _ := pem.Decode(crlPEM)
	crl, err := x509.ParseRevocationList(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	if err := crl.CheckSignatureFrom(ca.Cert); err != nil {
		t.Fatal(err)
	}
	if crl.Number.Int64() != 7 || len(crl.RevokedCertificateEntries) != 1 || crl.RevokedCertificateEntries[0].SerialNumber.Cmp(client.SerialNumber) != 0 {
		t.Errorf("CRL %d entries %+v", crl.Number, crl.RevokedCertificateEntries)
	}
	if crl.NextUpdate.Before(now.Add(360 * 24 * time.Hour)) {
		t.Errorf("CRL next update %v", crl.NextUpdate)
	}

	csr := func(cn string) []byte {
		der, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{Subject: pkix.Name{CommonName: cn}}, key)
		if err != nil {
			t.Fatal(err)
		}
		return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der})
	}
	if pub, err := publicKeyFromCSR(csr("qm-host-server"), "server"); err != nil || !samePublicKey(pub, key.Public()) {
		t.Errorf("CSR: %v", err)
	}
	if _, err := publicKeyFromCSR(csr(""), "server"); err != nil {
		t.Errorf("CSR without CN: %v", err)
	}
	if _, err := publicKeyFromCSR(csr("qm-host-other"), "server"); err == nil {
		t.Error("CSR for another host accepted")
	}
	tampered := csr("qm-host-server")
	blk, _ := pem.Decode(tampered)
	blk.Bytes[len(blk.Bytes)-3] ^= 0xff
	if _, err := publicKeyFromCSR(pem.EncodeToMemory(blk), "server"); err == nil {
		t.Error("CSR with a broken signature accepted")
	}
	weak, _ := ecdsa.GenerateKey(elliptic.P224(), rand.Reader)
	if der, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{}, weak); err == nil {
		if _, err := publicKeyFromCSR(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der}), "server"); err == nil {
			t.Error("P-224 CSR accepted")
		}
	}
}

// writeTestBundle issues a bundle for host from a fresh CA, pointing at server.
func writeTestBundle(t *testing.T, host, server string) (string, storeTLSCA) {
	t.Helper()
	now := time.Now().UTC()
	ca, _, _, err := createStoreTLSCA("qm-test", now)
	if err != nil {
		t.Fatal(err)
	}
	key, _ := newStoreTLSKey()
	cert, certPEM, err := ca.issueClient(host, key.Public(), now, 30)
	if err != nil {
		t.Fatal(err)
	}
	keyPEM, _ := storeTLSKeyPEM(key)
	dir := filepath.Join(t.TempDir(), "bundle")
	if err := prepareStoreTLSBundleDir(dir, os.Getuid()); err != nil {
		t.Fatal(err)
	}
	meta, _ := json.Marshal(storeTLSBundle{
		Version: 1, Host: host, CN: storeHostCN(host), Server: server, Port: 5432, Database: "quartermaster",
		Role: "qm_worker", InstallationID: "qm-test", Serial: cert.SerialNumber.String(), NotAfter: cert.NotAfter,
	})
	for name, data := range map[string][]byte{
		storeTLSBundleCAName: storeTLSPEM("CERTIFICATE", ca.Cert.Raw), storeTLSBundleCertName: certPEM,
		storeTLSBundleKeyName: keyPEM, storeTLSBundleMetaName: meta,
	} {
		if err := writeStorePrivateFile(filepath.Join(dir, name), data); err != nil {
			t.Fatal(err)
		}
	}
	return dir, ca
}

func editBundleMeta(t *testing.T, dir string, edit func(*storeTLSBundle)) {
	t.Helper()
	raw, _ := os.ReadFile(filepath.Join(dir, storeTLSBundleMetaName))
	var b storeTLSBundle
	if err := json.Unmarshal(raw, &b); err != nil {
		t.Fatal(err)
	}
	edit(&b)
	raw, _ = json.Marshal(b)
	if err := writeStorePrivateFile(filepath.Join(dir, storeTLSBundleMetaName), raw); err != nil {
		t.Fatal(err)
	}
}

func TestRemoteWorkerStoreConfig(t *testing.T) {
	ctx := context.Background()
	uid := os.Getuid()
	dir, _ := writeTestBundle(t, "server", "100.64.9.9")
	cfg, b, err := remoteWorkerStoreConfig(ctx, dir, uid, tailnetStorePolicy, nil)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Role != "" || cfg.Host != "" || cfg.SocketDir != "" || b.Host != "server" || b.addr.String() != "100.64.9.9" {
		t.Errorf("config %+v", cfg)
	}
	for _, want := range []string{"host='100.64.9.9'", "user='qm_worker'", "dbname='quartermaster'", "sslcertmode=require", "require_auth=none", "passfile=''", "sslmode=disable"} {
		if !strings.Contains(cfg.ConnString, want) {
			t.Errorf("connection string lacks %s: %s", want, cfg.ConnString)
		}
	}
	tc := cfg.TLSConfig
	if tc == nil || tc.MinVersion != 0x0304 || tc.MaxVersion != 0x0304 || len(tc.Certificates) != 1 || tc.RootCAs == nil || tc.ServerName != "100.64.9.9" || tc.InsecureSkipVerify {
		t.Errorf("TLS config %+v", tc)
	}
	if cfg.ExpectedInstallationID != "qm-test" {
		t.Errorf("installation id %q", cfg.ExpectedInstallationID)
	}

	// A server outside the Tailnet is refused before any connection.
	editBundleMeta(t, dir, func(b *storeTLSBundle) { b.Server = "192.168.1.5" })
	if _, _, err := remoteWorkerStoreConfig(ctx, dir, uid, tailnetStorePolicy, nil); err == nil || !strings.Contains(err.Error(), "outside Tailnet") {
		t.Errorf("non-Tailnet server: %v", err)
	}
	// A name is resolved here and every address must be on the Tailnet.
	editBundleMeta(t, dir, func(b *storeTLSBundle) { b.Server = "desk.example.ts.net" })
	resolveTo := func(addrs ...string) storeTLSResolver {
		return func(context.Context, string) ([]netip.Addr, error) {
			var out []netip.Addr
			for _, a := range addrs {
				out = append(out, netip.MustParseAddr(a))
			}
			return out, nil
		}
	}
	cfg, _, err = remoteWorkerStoreConfig(ctx, dir, uid, tailnetStorePolicy, resolveTo("100.70.1.1"))
	if err != nil || !strings.Contains(cfg.ConnString, "host='100.70.1.1'") || cfg.TLSConfig.ServerName != "desk.example.ts.net" {
		t.Errorf("name on the Tailnet: %v %+v", err, cfg)
	}
	if _, _, err := remoteWorkerStoreConfig(ctx, dir, uid, tailnetStorePolicy, resolveTo("100.70.1.1", "203.0.113.4")); err == nil {
		t.Error("name resolving off the Tailnet accepted")
	}
	// Only qm_worker, never another role.
	editBundleMeta(t, dir, func(b *storeTLSBundle) { b.Server = "100.64.9.9"; b.Role = "qm_authority" })
	if _, _, err := remoteWorkerStoreConfig(ctx, dir, uid, tailnetStorePolicy, nil); err == nil || !strings.Contains(err.Error(), "only as qm_worker") {
		t.Errorf("qm_authority bundle: %v", err)
	}
	editBundleMeta(t, dir, func(b *storeTLSBundle) { b.Role = "qm_worker"; b.CN = "qm-host-other" })
	if _, _, err := remoteWorkerStoreConfig(ctx, dir, uid, tailnetStorePolicy, nil); err == nil {
		t.Error("bundle naming another CN accepted")
	}
	editBundleMeta(t, dir, func(b *storeTLSBundle) { b.CN = "qm-host-server" })
	if err := os.Chmod(filepath.Join(dir, storeTLSBundleKeyName), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := remoteWorkerStoreConfig(ctx, dir, uid, tailnetStorePolicy, nil); err == nil || !strings.Contains(err.Error(), "0600") {
		t.Errorf("world-readable key: %v", err)
	}
	if err := os.Chmod(filepath.Join(dir, storeTLSBundleKeyName), 0o600); err != nil {
		t.Fatal(err)
	}
	// A CA that did not sign the client certificate is refused.
	other, _ := writeTestBundle(t, "server", "100.64.9.9")
	caRaw, _ := os.ReadFile(filepath.Join(other, storeTLSBundleCAName))
	if err := writeStorePrivateFile(filepath.Join(dir, storeTLSBundleCAName), caRaw); err != nil {
		t.Fatal(err)
	}
	if _, _, err := remoteWorkerStoreConfig(ctx, dir, uid, tailnetStorePolicy, nil); err == nil {
		t.Error("client certificate from another CA accepted")
	}
}

func TestEvaluateStoreRemoteListen(t *testing.T) {
	enabled := storeTLSState{Remote: &storeTLSRemote{Listen: []string{"100.64.1.2", "fd7a:115c:a1e0::2"}}}
	for _, c := range []struct {
		name   string
		listen string
		ssl    string
		min    string
		st     storeTLSState
		want   string // "" no check, "pass", "fail"
	}{
		{"local only", "", "off", "TLSv1.2", storeTLSState{}, ""},
		{"enabled, restart pending", "", "on", "TLSv1.3", enabled, "pass"},
		{"enabled and listening", "100.64.1.2,fd7a:115c:a1e0::2", "on", "TLSv1.3", enabled, "pass"},
		{"listening while disabled", "100.64.1.2", "on", "TLSv1.3", storeTLSState{}, "fail"},
		{"loopback", "127.0.0.1", "on", "TLSv1.3", enabled, "fail"},
		{"LAN", "192.168.1.2", "on", "TLSv1.3", enabled, "fail"},
		{"wildcard", "*", "on", "TLSv1.3", enabled, "fail"},
		{"another Tailnet address", "100.64.1.3", "on", "TLSv1.3", enabled, "fail"},
		{"ssl off", "100.64.1.2", "off", "TLSv1.3", enabled, "fail"},
		{"TLS 1.2 allowed", "100.64.1.2", "on", "TLSv1.2", enabled, "fail"},
		{"TLS minimum hidden from the role", "100.64.1.2", "on", "", enabled, "pass"},
		{"ssl off, minimum hidden", "100.64.1.2", "off", "", enabled, "fail"},
	} {
		got := evaluateStoreRemoteListen(storeDurabilitySnapshot{ListenAddresses: c.listen, SSL: c.ssl, SSLMinProtocol: c.min}, c.st, tailnetStorePolicy)
		switch {
		case c.want == "" && len(got) != 0:
			t.Errorf("%s: unexpected %+v", c.name, got)
		case c.want != "" && (len(got) != 1 || got[0].Name != "remote_listen" || got[0].OK != (c.want == "pass")):
			t.Errorf("%s: got %+v, want %s", c.name, got, c.want)
		}
	}
}

func TestStoreTLSHostProblems(t *testing.T) {
	cfg := hostsConfig()
	h := cfg.Hosts["server"]
	h.StoreAccess = storeAccessTailnetMTLS
	cfg.Hosts["server"] = h
	now := time.Now()
	if got := storeTLSHostProblems(cfg, storeTLSState{}, now); len(got) != 1 || !strings.Contains(got[0], "holds no valid certificate") {
		t.Errorf("tailnet host without certificate: %q", got)
	}
	st := storeTLSState{Certs: []storeTLSIssued{{Host: "server", CN: "qm-host-server", Serial: "5", NotAfter: now.Add(365 * 24 * time.Hour)}}}
	if got := storeTLSHostProblems(cfg, st, now); len(got) != 0 {
		t.Errorf("healthy host: %q", got)
	}
	off := false
	h.Enabled = &off
	cfg.Hosts["server"] = h
	if got := storeTLSHostProblems(cfg, st, now); len(got) != 1 || !strings.Contains(got[0], "hosts.server is disabled") || !strings.Contains(got[0], "store tls revoke --host server") {
		t.Errorf("unrevoked certificate for a disabled host: %q", got)
	}
	revokedAt := now
	revokedState := storeTLSState{Certs: []storeTLSIssued{{Host: "server", CN: "qm-host-server", Serial: "5", NotAfter: now.Add(365 * 24 * time.Hour), RevokedAt: &revokedAt}}}
	if got := storeTLSHostProblems(cfg, revokedState, now); len(got) != 0 {
		t.Errorf("revoked certificate for a disabled host: %q", got)
	}
	// An unset store_access means tailnet-mtls now, so the same host is healthy.
	h.Enabled = nil
	h.StoreAccess = ""
	cfg.Hosts["server"] = h
	if got := storeTLSHostProblems(cfg, st, now); len(got) != 0 {
		t.Errorf("host with unset store_access: %q", got)
	}
}

func TestStoreTLSIssueRefusesHostsWithoutTailnetAccess(t *testing.T) {
	cfg := hostsConfig()
	off := false
	parked := serverHost()
	parked.Machine, parked.SSH = "parked", "parked.local"
	parked.StoreAccess = storeAccessTailnetMTLS
	parked.Enabled = &off
	cfg.Hosts["parked"] = parked
	e := storeOpsEnv{Cfg: cfg, Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}}
	for _, c := range []struct {
		o    storeTLSIssueOptions
		want string
	}{
		{storeTLSIssueOptions{Out: "/tmp/x", Days: 30}, "--host is required"},
		{storeTLSIssueOptions{Host: "local", Out: "/tmp/x", Days: 30}, "not a remote host"},
		{storeTLSIssueOptions{Host: "server", Days: 30}, "--out is required"},
		{storeTLSIssueOptions{Host: "server", Out: "/tmp/x", Days: 0}, "--days"},
		{storeTLSIssueOptions{Host: "server", Out: "/tmp/x", Days: 9999}, "--days"},
		{storeTLSIssueOptions{Host: "nope", Out: "/tmp/x", Days: 30}, "no [hosts.nope]"},
		{storeTLSIssueOptions{Host: "parked", Out: "/tmp/x", Days: 30}, "hosts.parked is disabled"},
	} {
		if _, err := storeTLSIssue(e, storePathFlags{}, c.o, tailnetStorePolicy); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%+v: %v, want %q", c.o, err, c.want)
		}
	}
}

func TestStoreTLSCLIHelp(t *testing.T) {
	var out bytes.Buffer
	if err := storeCmd(storeOpsEnv{Stdout: &out, Stderr: &bytes.Buffer{}}, []string{"tls", "help"}); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"store tls enable", "store tls issue", "store tls revoke", "store tls check", "qm_worker"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("store tls help lacks %q", want)
		}
	}
	if err := storeCmd(storeOpsEnv{Stdout: &out, Stderr: &bytes.Buffer{}}, []string{"tls", "frobnicate"}); err == nil {
		t.Error("unknown subcommand accepted")
	}
	out.Reset()
	if err := storeCmd(storeOpsEnv{Stdout: &out, Stderr: &bytes.Buffer{}}, []string{"help"}); err != nil || !strings.Contains(out.String(), "store tls") {
		t.Errorf("store help: %v\n%s", err, out.String())
	}
}

// ============================================================================
// Ephemeral PostgreSQL: mutual TLS as qm_worker, CRL revocation, and
// non-Tailnet sources refused.
// ============================================================================

func freeLoopbackPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Skipf("no loopback TCP: %v", err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

func newTLSStoreFixture(t *testing.T) *ephemeralPGFixture {
	t.Helper()
	bins := requireLocalPostgres(t)
	port := freeLoopbackPort(t)
	root, err := trackedShortTempDir("qmtls", port)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	stateDir := filepath.Join(root, "st")
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("QUARTERMASTER_STATE_DIR", stateDir)
	// Hostile ambient libpq settings must never steer any connection.
	t.Setenv("PGHOST", "/nonexistent/foreign-pg-socket")
	t.Setenv("PGPORT", "65432")
	t.Setenv("PGSSLMODE", "disable")
	t.Setenv("PGOPTIONS", "-c fsync=off")
	flags := storePathFlags{
		dataDir:   filepath.Join(root, "d"),
		configDir: filepath.Join(root, "c"),
		backupDir: filepath.Join(root, "b"),
		socketDir: filepath.Join(root, "s"),
		database:  storeDefaultDatabase,
		port:      port,
	}
	paths, err := resolveStorePathsOn(defaultPlatform, flags, bins.Major)
	if err != nil {
		t.Fatal(err)
	}
	return &ephemeralPGFixture{root: root, flags: flags, paths: paths, bins: bins, stateDir: stateDir, configDir: flags.configDir, logFile: filepath.Join(root, "pg.log")}
}

// connectWorker opens a qm_worker pool from a host's bundle over TLS,
// returning the error when the store refuses it.
func connectWorker(ctx context.Context, t *testing.T, bundle string, edit func(*postgres.Config)) (*postgres.DB, error) {
	t.Helper()
	cfg, _, err := remoteWorkerStoreConfig(ctx, bundle, os.Getuid(), loopbackStorePolicy, nil)
	if err != nil {
		t.Fatalf("bundle %s: %v", bundle, err)
	}
	cfg.MaxConns = 2
	if edit != nil {
		edit(&cfg)
	}
	openCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	return postgres.Open(openCtx, cfg)
}

// requireRefused asserts that the store refuses a connection from bundle with
// an error naming one of wants.
//
// A refusal the server decides while verifying the client's certificate (a
// revoked or untrusted one) races the client. Under TLS 1.3 the client's
// handshake ends once it has sent its certificate, so pgx writes the startup
// message while the server is still checking it. The server then sends its
// alert and closes with the client's handshake tail unread, which resets the
// connection. When the reset beats the client's write, the write fails with
// ECONNRESET or EPIPE and the alert naming the reason is never read. That is
// still a refusal but says nothing about why, so retry it until the reason is
// seen. A connection that succeeds, or any other error, fails at once.
func requireRefused(ctx context.Context, t *testing.T, what, bundle string, edit func(*postgres.Config), wants ...string) {
	t.Helper()
	const attempts = 10
	var err error
	for n := 1; n <= attempts; n++ {
		var db *postgres.DB
		db, err = connectWorker(ctx, t, bundle, edit)
		if err == nil {
			db.Close()
			t.Fatalf("%s: connected, want refused", what)
		}
		t.Logf("%s: refused (attempt %d): %v", what, n, err)
		for _, w := range wants {
			if strings.Contains(err.Error(), w) {
				return
			}
		}
		if !hungUpBeforeReason(err) {
			t.Fatalf("%s: refused with %v, want one of %q", what, err, wants)
		}
	}
	t.Fatalf("%s: the server hung up before naming a reason on all %d attempts (last: %v), want one of %q", what, attempts, err, wants)
}

// hungUpBeforeReason reports whether a refused connection ended in a reset
// before the client read the server's reason (see requireRefused).
func hungUpBeforeReason(err error) bool {
	return errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE)
}

func TestStoreTLSIntegrationMutualTLS(t *testing.T) {
	fx := newTLSStoreFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	opsEnv := storeOpsEnv{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}}
	initRes, err := storeInit(opsEnv, fx.flags, false)
	if err != nil {
		t.Fatalf("storeInit: %v", err)
	}
	fx.startPG(t)

	openAdmin := func() *postgres.DB {
		t.Helper()
		db, err := postgres.Open(ctx, postgres.Config{
			SocketDir: fx.paths.SocketDir, Port: fx.paths.Port, Database: fx.paths.Database,
			ExpectedInstallationID: initRes.InstallationID, ExpectedPGData: fx.paths.PGData,
		})
		if err != nil {
			t.Fatalf("open admin: %v", err)
		}
		t.Cleanup(db.Close)
		return db
	}
	adminDB := openAdmin()
	if _, err := adminDB.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	if _, err := adminDB.EnsureIdentity(ctx, initRes.InstallationID, "lin-tls"); err != nil {
		t.Fatalf("EnsureIdentity: %v", err)
	}
	adminDB.Close()

	cfg := hostsConfig()
	// hostsConfig's server would want a certificate too, now that an unset
	// store_access means tailnet-mtls.
	delete(cfg.Hosts, "server")
	for _, h := range []string{"alpha", "bravo", "charlie"} {
		hc := serverHost()
		hc.Machine, hc.SSH, hc.StoreAccess = h, h+".local", storeAccessTailnetMTLS
		cfg.Hosts[h] = hc
	}
	e := storeOpsEnv{Cfg: cfg, Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}, Ctx: ctx}

	// Before enable, the store listens on no TCP port at all.
	if _, err := connectWorker(ctx, t, mustBundleFor(t, "alpha"), nil); err == nil {
		t.Fatal("connected over TCP before store tls enable")
	}

	// The CLI path only ever takes Tailnet addresses.
	if _, err := storeTLSEnable(e, fx.flags, storeTLSEnableOptions{Listen: []string{"127.0.0.1"}}, tailnetStorePolicy); err == nil || !strings.Contains(err.Error(), "outside Tailnet") {
		t.Fatalf("enable on loopback with the Tailnet policy: %v", err)
	}
	en, err := storeTLSEnable(e, fx.flags, storeTLSEnableOptions{Listen: []string{"127.0.0.1"}}, loopbackStorePolicy)
	if err != nil {
		t.Fatalf("enable: %v", err)
	}
	if !en.CACreated || !en.Reload.Reloaded || !slices.Contains(en.Reload.PendingRestart, "listen_addresses") {
		t.Fatalf("enable result %+v", en)
	}
	for _, f := range []string{"worker-ca.key", "server.key", "worker-ca.crt", "server.crt", "worker-ca.crl", "tls.json"} {
		if err := checkStorePrivateFile(filepath.Join(fx.paths.CertsDir(), f), os.Getuid()); err != nil {
			t.Errorf("%s: %v", f, err)
		}
	}
	fx.stopPG()
	fx.startPG(t)
	adminDB = openAdmin()

	bundles := map[string]string{}
	for _, h := range []string{"alpha", "charlie"} {
		out := filepath.Join(fx.root, "bundle-"+h)
		res, err := storeTLSIssue(e, fx.flags, storeTLSIssueOptions{Host: h, Out: out, Days: 90}, loopbackStorePolicy)
		if err != nil {
			t.Fatalf("issue %s: %v", h, err)
		}
		if res.CN != "qm-host-"+h || len(res.Files) != 4 {
			t.Fatalf("issue %s: %+v", h, res)
		}
		bundles[h] = out
	}
	// bravo signs its own request; its key never leaves the "host".
	bravoKey, _ := newStoreTLSKey()
	csrDER, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{Subject: pkix.Name{CommonName: "qm-host-bravo"}}, bravoKey)
	if err != nil {
		t.Fatal(err)
	}
	csrPath := filepath.Join(fx.root, "bravo.csr")
	if err := os.WriteFile(csrPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: csrDER}), 0o600); err != nil {
		t.Fatal(err)
	}
	bravoOut := filepath.Join(fx.root, "bundle-bravo")
	bravoRes, err := storeTLSIssue(e, fx.flags, storeTLSIssueOptions{Host: "bravo", Out: bravoOut, CSR: csrPath, Days: 90}, loopbackStorePolicy)
	if err != nil {
		t.Fatalf("issue bravo from CSR: %v", err)
	}
	if len(bravoRes.Files) != 3 {
		t.Fatalf("CSR bundle wrote %q, want no key", bravoRes.Files)
	}
	bravoKeyPEM, _ := storeTLSKeyPEM(bravoKey)
	if err := writeStorePrivateFile(filepath.Join(bravoOut, storeTLSBundleKeyName), bravoKeyPEM); err != nil {
		t.Fatal(err)
	}
	bundles["bravo"] = bravoOut
	if _, err := storeTLSIssue(e, fx.flags, storeTLSIssueOptions{Host: "alpha", Out: bundles["alpha"], Days: 30}, loopbackStorePolicy); err == nil || !strings.Contains(err.Error(), "not empty") {
		t.Fatalf("issue into an existing bundle: %v", err)
	}

	// 1. A valid host certificate maps to qm_worker over TLS 1.3.
	check, err := storeTLSCheck(e, bundles["alpha"], loopbackStorePolicy, nil)
	if err != nil {
		t.Fatalf("check alpha: %v", err)
	}
	if !check.OK || check.Role != "qm_worker" || check.TLSVersion != "TLSv1.3" || !strings.Contains(check.ClientDN, "qm-host-alpha") || check.InstallationID != initRes.InstallationID {
		t.Fatalf("check alpha: %+v", check)
	}
	if _, err := storeTLSCheck(e, bundles["alpha"], tailnetStorePolicy, nil); err == nil {
		t.Fatal("check dialed a non-Tailnet store under the Tailnet policy")
	}

	alphaDB, err := connectWorker(ctx, t, bundles["alpha"], nil)
	if err != nil {
		t.Fatalf("connect alpha: %v", err)
	}
	defer alphaDB.Close()
	tasks, err := postgres.NewTaskStore(alphaDB, postgres.TaskStoreOptions{Actor: "alpha"})
	if err != nil {
		t.Fatal(err)
	}
	task, err := tasks.Create(ctx, store.TaskCreateInput{Title: "remote worker task", IDPrefix: "rw"})
	if err != nil {
		t.Fatalf("create over mTLS: %v", err)
	}
	if _, err := tasks.AddNote(ctx, task.ID, "alpha", "note from a remote host"); err != nil {
		t.Fatalf("note over mTLS: %v", err)
	}
	// ... and close it through the task store, but not switch roles or alter
	// the schema.
	if err := tasks.Close(ctx, task.ID, "alpha", "done remotely"); err != nil {
		t.Fatalf("close over mTLS: %v", err)
	}
	for _, sql := range []string{
		`SET ROLE qm_app`,
		`SET ROLE qm_owner`,
		`ALTER TABLE qm_core.tasks ADD COLUMN evil int`,
	} {
		if _, err := alphaDB.Pool().Exec(ctx, sql); err == nil {
			t.Fatalf("qm_worker ran %q", sql)
		}
	}
	var status string
	if err := adminDB.Pool().QueryRow(ctx, `SELECT status FROM qm_core.tasks WHERE id = $1`, task.ID).Scan(&status); err != nil || status != "closed" {
		t.Fatalf("task status %q, %v; want closed", status, err)
	}

	// The same certificate cannot become any other role, and nothing gets in
	// without a certificate or over plaintext.
	for _, role := range []string{"qm_app", "qm_owner", "qm_readonly", fx.flags.database, "postgres"} {
		requireRefused(ctx, t, "role "+role, bundles["alpha"], func(c *postgres.Config) {
			c.ConnString = strings.Replace(c.ConnString, "user='qm_worker'", "user="+pgConnQuote(role), 1)
		}, "pg_hba.conf rejects connection")
	}
	requireRefused(ctx, t, "no client certificate", bundles["alpha"], func(c *postgres.Config) { c.TLSConfig.Certificates = nil }, "requires a valid client certificate")
	requireRefused(ctx, t, "plaintext", bundles["alpha"], func(c *postgres.Config) { c.TLSConfig = nil }, "no encryption")
	requireRefused(ctx, t, "TLS 1.2", bundles["alpha"], func(c *postgres.Config) { c.TLSConfig.MinVersion, c.TLSConfig.MaxVersion = 0x0303, 0x0303 }, "protocol version not supported")
	// A certificate with alpha's CN from a CA the store never trusted is
	// refused by the server at the handshake.
	strangerDir, _ := writeTestBundle(t, "alpha", "127.0.0.1")
	editBundleMeta(t, strangerDir, func(b *storeTLSBundle) { b.Port = fx.paths.Port; b.InstallationID = initRes.InstallationID })
	caRaw, _ := os.ReadFile(filepath.Join(bundles["alpha"], storeTLSBundleCAName))
	workerCA, err := parseStoreTLSCertPEM(caRaw, "worker CA")
	if err != nil {
		t.Fatal(err)
	}
	requireRefused(ctx, t, "foreign CA", strangerDir, func(c *postgres.Config) {
		c.TLSConfig.RootCAs = storeTLSPool(workerCA) // trust the real server
		// Present the foreign certificate even though the server's CA list
		// excludes it (crypto/tls would otherwise send none).
		strangerCert := c.TLSConfig.Certificates[0]
		c.TLSConfig.Certificates = nil
		c.TLSConfig.GetClientCertificate = func(*tls.CertificateRequestInfo) (*tls.Certificate, error) { return &strangerCert, nil }
	}, "unknown certificate authority")
	// Client-side, a bundle whose certificate the bundled CA did not sign is refused.
	if err := writeStorePrivateFile(filepath.Join(strangerDir, storeTLSBundleCAName), caRaw); err != nil {
		t.Fatal(err)
	}
	if _, _, err := remoteWorkerStoreConfig(ctx, strangerDir, os.Getuid(), loopbackStorePolicy, nil); err == nil {
		t.Fatal("foreign client certificate verified against the worker CA")
	}

	// 2. A revoked certificate in the CRL is refused, even while the host is
	// still mapped in pg_ident.conf: the CRL alone keeps it out.
	ca, _, err := loadStoreTLSCA(fx.paths, os.Getuid())
	if err != nil {
		t.Fatal(err)
	}
	st, _, err := loadStoreTLSState(fx.paths)
	if err != nil {
		t.Fatal(err)
	}
	var charlieSerial string
	for _, c := range st.Certs {
		if c.Host == "charlie" {
			charlieSerial = c.Serial
		}
	}
	at := time.Now().UTC()
	crlOnly, err := ca.signCRL(st.CRLNumber+100, []storeTLSIssued{{Host: "charlie", CN: "qm-host-charlie", Serial: charlieSerial, RevokedAt: &at}}, at)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeStorePrivateFile(filepath.Join(fx.paths.CertsDir(), storeTLSCRLName), crlOnly); err != nil {
		t.Fatal(err)
	}
	if _, err := reloadStore(ctx, fx.bins, fx.paths); err != nil {
		t.Fatalf("reload: %v", err)
	}
	if ident, _ := os.ReadFile(fx.paths.PGIdentConf()); !strings.Contains(string(ident), "qm-host-charlie") {
		t.Fatal("charlie should still be mapped while only the CRL revokes it")
	}
	requireRefused(ctx, t, "charlie in the CRL", bundles["charlie"], nil, "revoked certificate")
	if db, err := connectWorker(ctx, t, bundles["bravo"], nil); err != nil {
		t.Fatalf("bravo refused while only charlie is revoked: %v", err)
	} else {
		db.Close()
	}
	// refresh-crl rebuilds the CRL from the recorded state (charlie was
	// never revoked there), so charlie is back.
	if _, err := storeTLSRefreshCRL(e, fx.flags, false, loopbackStorePolicy); err != nil {
		t.Fatalf("refresh-crl: %v", err)
	}
	if db, err := connectWorker(ctx, t, bundles["charlie"], nil); err != nil {
		t.Fatalf("charlie after refresh-crl: %v", err)
	} else {
		db.Close()
	}

	// store tls revoke: the CRL, the mapping, and alpha's live session.
	var alphaPID int
	if err := alphaDB.Pool().QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&alphaPID); err != nil {
		t.Fatal(err)
	}
	rev, err := storeTLSRevoke(e, fx.flags, "alpha", "", false, loopbackStorePolicy)
	if err != nil {
		t.Fatalf("revoke alpha: %v", err)
	}
	if len(rev.Revoked) != 1 || rev.Mapped || !rev.Reload.Reloaded || rev.Reload.SessionsEnded < 1 {
		t.Fatalf("revoke result %+v", rev)
	}
	var alive bool
	if err := adminDB.Pool().QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE pid = $1)`, alphaPID).Scan(&alive); err != nil || alive {
		t.Fatalf("alpha's session survived revocation (alive=%v, %v)", alive, err)
	}
	requireRefused(ctx, t, "revoked alpha", bundles["alpha"], nil, "revoked certificate")
	if ident, _ := os.ReadFile(fx.paths.PGIdentConf()); strings.Contains(string(ident), "qm-host-alpha") {
		t.Fatal("revoked alpha still mapped in pg_ident.conf")
	}
	for _, h := range []string{"bravo", "charlie"} {
		if db, err := connectWorker(ctx, t, bundles[h], nil); err != nil {
			t.Fatalf("%s refused after alpha's revocation: %v", h, err)
		} else {
			db.Close()
		}
	}
	// Revoking again is a no-op that still converges the CRL and mappings.
	again, err := storeTLSRevoke(e, fx.flags, "alpha", "", false, loopbackStorePolicy)
	if err != nil || len(again.Revoked) != 0 || again.CRLNumber <= rev.CRLNumber {
		t.Fatalf("second revoke: %+v %v", again, err)
	}
	if _, err := storeTLSRevoke(e, fx.flags, "delta", "", false, loopbackStorePolicy); err == nil {
		t.Fatal("revoked a host that never had a certificate")
	}
	tlsStatus, err := storeTLSStatus(e, fx.flags)
	if err != nil {
		t.Fatal(err)
	}
	if !tlsStatus.Enabled || tlsStatus.CA == nil || tlsStatus.Server == nil || tlsStatus.CRLNextUpdate == nil || len(tlsStatus.Certs) != 3 {
		t.Fatalf("status %+v", tlsStatus)
	}
	for _, w := range tlsStatus.Warnings {
		if !strings.Contains(w, "alpha") {
			t.Errorf("unexpected status warning %q", w)
		}
	}

	// Doctor checks the files and flags a listen address outside the Tailnet.
	doc, err := storeDoctor(opsEnv, fx.flags, "", false)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range doc.Checks {
		switch c.Name {
		case "remote_tls":
			if !c.OK {
				t.Errorf("doctor remote_tls: %s", c.Detail)
			}
		case "remote_listen":
			if c.OK || !strings.Contains(c.Detail, "127.0.0.1") {
				t.Errorf("doctor remote_listen on loopback = %+v, want a failure", c)
			}
		}
	}

	// 3. The production pg_hba.conf admits only Tailnet sources: the same
	// valid certificate from 127.0.0.1 is refused.
	prodHBA, err := withStoreTLSHBA(renderPGHBAConf(fx.paths.Database, mustOSUser(t)), fx.paths.Database, tailnetStorePolicy)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeStorePrivateFile(fx.paths.PGHBAConf(), []byte(prodHBA)); err != nil {
		t.Fatal(err)
	}
	if _, err := reloadStore(ctx, fx.bins, fx.paths); err != nil {
		t.Fatalf("reload production hba: %v", err)
	}
	requireRefused(ctx, t, "non-Tailnet source", bundles["bravo"], nil, `pg_hba.conf rejects connection for host "127.0.0.1", user "qm_worker"`)
	rules, err := storePSQL(ctx, fx.bins, fx.paths, `SELECT type || ' ' || array_to_string(user_name, ',') || ' ' || coalesce(address, '') || ' ' || coalesce(netmask, '') || ' ' || auth_method FROM pg_hba_file_rules WHERE type LIKE 'host%' ORDER BY rule_number`)
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(rules, "hostssl qm_worker "); n != 2 {
		t.Errorf("production pg_hba.conf has %d hostssl rules, want 2:\n%s", n, rules)
	}
	for _, line := range strings.Split(rules, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasSuffix(line, " reject") {
			continue
		}
		if !strings.HasPrefix(line, "hostssl qm_worker ") || !strings.HasSuffix(line, " cert") ||
			!(strings.Contains(line, "100.64.0.0 255.192.0.0") || strings.Contains(line, "fd7a:115c:a1e0:: ffff:ffff:ffff::")) {
			t.Errorf("production pg_hba.conf admits %q", line)
		}
	}

	// store tls disable: back to local-only, live TCP sessions end.
	if err := writeStorePrivateFile(fx.paths.PGHBAConf(), []byte(mustRender(t, fx, e, loopbackStorePolicy)[1].Content)); err != nil {
		t.Fatal(err)
	}
	if _, err := reloadStore(ctx, fx.bins, fx.paths); err != nil {
		t.Fatal(err)
	}
	bravoDB, err := connectWorker(ctx, t, bundles["bravo"], nil)
	if err != nil {
		t.Fatalf("bravo before disable: %v", err)
	}
	defer bravoDB.Close()
	if err := bravoDB.Pool().Ping(ctx); err != nil {
		t.Fatal(err)
	}
	dis, err := storeTLSDisable(e, fx.flags, false, loopbackStorePolicy)
	if err != nil {
		t.Fatalf("disable: %v", err)
	}
	if !dis.Reload.Reloaded || dis.Reload.SessionsEnded < 1 {
		t.Fatalf("disable result %+v", dis)
	}
	requireRefused(ctx, t, "after disable", bundles["bravo"], nil, "server refused TLS")
	if hba, _ := os.ReadFile(fx.paths.PGHBAConf()); string(hba) != renderPGHBAConf(fx.paths.Database, mustOSUser(t)) {
		t.Fatalf("pg_hba.conf after disable is not the local-only rendering:\n%s", hba)
	}
	fx.stopPG()
	fx.startPG(t)
	doc, err = storeDoctor(opsEnv, fx.flags, "", false)
	if err != nil || !doc.OK {
		t.Fatalf("doctor after disable and restart: %v %+v", err, doc.Checks)
	}
	if doc.Durability.ListenAddresses != "" {
		t.Fatalf("still listening on %q after disable", doc.Durability.ListenAddresses)
	}

	// store init --force-config keeps remote hosts when enabled.
	if _, err := storeTLSEnable(e, fx.flags, storeTLSEnableOptions{Listen: []string{"127.0.0.1"}, NoReload: true}, loopbackStorePolicy); err != nil {
		t.Fatal(err)
	}
	if _, err := storeInit(opsEnv, fx.flags, true); err == nil || !strings.Contains(err.Error(), "outside Tailnet") {
		// store init renders with the Tailnet policy, so a loopback listen
		// in the state fails closed instead of being silently dropped.
		t.Fatalf("store init --force-config with a non-Tailnet listen in tls.json: %v", err)
	}
}

func mustOSUser(t *testing.T) string {
	t.Helper()
	u, err := defaultStoreCurrentUser()
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func mustRender(t *testing.T, fx *ephemeralPGFixture, e storeOpsEnv, policy storeTLSNetPolicy) []storeManagedConfig {
	t.Helper()
	st, _, err := loadStoreTLSState(fx.paths)
	if err != nil {
		t.Fatal(err)
	}
	cfgs, err := renderManagedStoreConfigs(fx.paths, fx.bins.Zstd, mustOSUser(t), st, policy)
	if err != nil {
		t.Fatal(err)
	}
	return cfgs
}

// mustBundleFor is a syntactically valid bundle aimed at loopback port 1,
// for probing that nothing listens before enable.
func mustBundleFor(t *testing.T, host string) string {
	t.Helper()
	dir, _ := writeTestBundle(t, host, "127.0.0.1")
	editBundleMeta(t, dir, func(b *storeTLSBundle) { b.Port = 1 })
	return dir
}

func TestStoreTLSLockSerializesCommands(t *testing.T) {
	paths := tlsTestPaths(t)
	unlock, err := lockStoreTLS(paths)
	if err != nil {
		t.Fatal(err)
	}
	got := make(chan struct{})
	go func() {
		second, err := lockStoreTLS(paths)
		if err != nil {
			t.Error(err)
			close(got)
			return
		}
		second()
		close(got)
	}()
	select {
	case <-got:
		t.Fatal("second store tls command took the lock while the first held it")
	case <-time.After(150 * time.Millisecond):
	}
	unlock()
	select {
	case <-got:
	case <-time.After(5 * time.Second):
		t.Fatal("second store tls command never got the lock")
	}
	if err := checkStorePrivateFile(filepath.Join(paths.CertsDir(), "tls.lock"), os.Getuid()); err != nil {
		t.Errorf("lock file: %v", err)
	}
}

func TestStoreTLSFileProblemsOnlyWhileEnabled(t *testing.T) {
	paths := tlsTestPaths(t)
	uid := os.Getuid()
	now := time.Now().UTC()
	ca, caPEM, keyPEM, err := createStoreTLSCA("qm-test", now)
	if err != nil {
		t.Fatal(err)
	}
	certs := paths.CertsDir()
	for name, data := range map[string][]byte{storeTLSCACertName: caPEM, storeTLSCAKeyName: keyPEM} {
		if err := writeStorePrivateFile(filepath.Join(certs, name), data); err != nil {
			t.Fatal(err)
		}
	}
	// A CRL that went stale a year after being signed.
	stale, err := ca.signCRL(1, nil, now.Add(-400*24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if err := writeStorePrivateFile(filepath.Join(certs, storeTLSCRLName), stale); err != nil {
		t.Fatal(err)
	}
	if got := storeTLSFileProblems(paths, uid, storeTLSState{}, now); len(got) != 0 {
		t.Errorf("disabled remote hosts reported %q", got)
	}
	listen := []netip.Addr{netip.MustParseAddr("100.64.1.2")}
	serverPEM, serverKeyPEM, err := ca.issueServer(listen, nil, now)
	if err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string][]byte{storeTLSServerCertName: serverPEM, storeTLSServerKeyName: serverKeyPEM} {
		if err := writeStorePrivateFile(filepath.Join(certs, name), data); err != nil {
			t.Fatal(err)
		}
	}
	at := now
	enabled := storeTLSState{
		Remote: &storeTLSRemote{Listen: []string{"100.64.1.2"}},
		Certs:  []storeTLSIssued{{Host: "server", CN: "qm-host-server", Serial: "77", RevokedAt: &at}},
	}
	if got := strings.Join(storeTLSFileProblems(paths, uid, enabled, now), "; "); !strings.Contains(got, "CRL expired") {
		t.Errorf("enabled with a stale CRL: %q", got)
	}
	fresh, err := ca.signCRL(2, nil, now)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeStorePrivateFile(filepath.Join(certs, storeTLSCRLName), fresh); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(storeTLSFileProblems(paths, uid, enabled, now), "; "); !strings.Contains(got, "missing from the CRL") {
		t.Errorf("revocation missing from the CRL not reported: %q", got)
	}
	enabled.Remote.Listen = []string{"100.64.1.3"}
	enabled.Certs = nil
	if got := strings.Join(storeTLSFileProblems(paths, uid, enabled, now), "; "); !strings.Contains(got, "does not cover listen address 100.64.1.3") {
		t.Errorf("server certificate not covering a listen address: %q", got)
	}
}

// newFakeStoreTLSEnv sets up a lightweight initialized store layout backed by
// stub PostgreSQL binaries so unit tests exercise store tls and store init
// paths without launching a server.
func newFakeStoreTLSEnv(t *testing.T, cfg Config) (storeOpsEnv, storePathFlags, storePaths) {
	t.Helper()
	root, err := trackedShortTempDir("qmf", storeDefaultPort)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	binDir := filepath.Join(root, "pgbin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"postgres", "initdb", "pg_ctl", "pg_dump", "pg_restore", "psql", "pg_isready", "pg_config"} {
		if err := os.WriteFile(filepath.Join(binDir, name), []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(binDir, "pg_controldata"), []byte("#!/bin/sh\necho 'Data page checksum version:           1'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	flags := storePathFlags{
		dataDir:   filepath.Join(root, "d"),
		configDir: filepath.Join(root, "c"),
		backupDir: filepath.Join(root, "b"),
		socketDir: filepath.Join(root, "s"),
		database:  storeDefaultDatabase,
		port:      storeDefaultPort,
	}
	plat := platformEnv{
		goos:    "linux",
		homeDir: func() (string, error) { return root, nil },
		getuid:  os.Getuid,
		getenv:  fakeEnv(nil),
		lookPath: func(name string) (string, error) {
			cand := filepath.Join(binDir, name)
			if _, err := os.Stat(cand); err == nil {
				return cand, nil
			}
			return "", exec.ErrNotFound
		},
		runCmd: func(_ context.Context, name string, args ...string) ([]byte, error) {
			switch filepath.Base(name) {
			case "postgres":
				return []byte("postgres (PostgreSQL) 18.7\n"), nil
			case "pg_config":
				return []byte("'--with-zstd'\n"), nil
			}
			return nil, fmt.Errorf("unexpected cmd %s %v", name, args)
		},
	}
	paths, err := resolveStorePathsOn(plat, flags, 18)
	if err != nil {
		t.Fatal(err)
	}
	uid := os.Getuid()
	for _, dir := range []string{paths.DataDir, paths.PGData, paths.BackupDir, paths.ConfigDir} {
		if err := ensureStorePrivateDir(dir, uid); err != nil {
			t.Fatal(err)
		}
	}
	if err := writeStorePrivateFile(filepath.Join(paths.PGData, "PG_VERSION"), []byte("18\n")); err != nil {
		t.Fatal(err)
	}
	meta, err := json.MarshalIndent(storeClusterMeta{
		Version:        storeClusterMetaVersion,
		InstallationID: "qm-test",
		PGMajor:        18,
		PGData:         paths.PGData,
		Database:       paths.Database,
		OwnerUser:      "alice",
		CreatedAt:      time.Now().UTC(),
	}, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := writeStorePrivateFile(paths.ClusterMetaPath(), append(meta, '\n')); err != nil {
		t.Fatal(err)
	}
	env := storeOpsEnv{
		Cfg:         cfg,
		Platform:    plat,
		Stdout:      &bytes.Buffer{},
		Stderr:      &bytes.Buffer{},
		CurrentUser: func() (string, error) { return "alice", nil },
	}
	return env, flags, paths
}

func TestStoreTLSWriteCRLPersistsNumberBeforeApplyFailure(t *testing.T) {
	cfg := hostsConfig()
	alpha := serverHost()
	alpha.Machine, alpha.SSH, alpha.StoreAccess = "alpha", "alpha.local", storeAccessTailnetMTLS
	cfg.Hosts["alpha"] = alpha
	env, flags, paths := newFakeStoreTLSEnv(t, cfg)

	now := time.Now().UTC()
	if err := ensureStorePrivateDir(paths.CertsDir(), os.Getuid()); err != nil {
		t.Fatal(err)
	}
	_, caPEM, caKeyPEM, err := createStoreTLSCA("qm-test", now)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeStorePrivateFile(filepath.Join(paths.CertsDir(), storeTLSCACertName), caPEM); err != nil {
		t.Fatal(err)
	}
	if err := writeStorePrivateFile(filepath.Join(paths.CertsDir(), storeTLSCAKeyName), caKeyPEM); err != nil {
		t.Fatal(err)
	}
	initial := storeTLSState{
		Remote:    &storeTLSRemote{Listen: []string{"127.0.0.1"}, EnabledAt: now},
		CRLNumber: 1,
		Certs: []storeTLSIssued{
			{Host: "alpha", CN: "qm-host-alpha", Serial: "101", NotAfter: now.Add(365 * 24 * time.Hour), IssuedAt: now},
		},
	}
	if err := saveStoreTLSState(paths, initial); err != nil {
		t.Fatal(err)
	}

	// refresh-crl writes CRL 2, then apply fails in renderManagedStoreConfigs
	// (before apply's own state save) because 127.0.0.1 is outside Tailnet.
	if _, err := storeTLSRefreshCRL(env, flags, true, tailnetStorePolicy); err == nil || !strings.Contains(err.Error(), "outside Tailnet") {
		t.Fatalf("refresh-crl with mismatched policy: got %v, want outside Tailnet error", err)
	}
	crl, err := readStoreTLSCRL(paths)
	if err != nil {
		t.Fatalf("read CRL after failed refresh-crl: %v", err)
	}
	if crl.Number.Int64() != 2 {
		t.Fatalf("CRL number on disk = %d, want 2", crl.Number.Int64())
	}
	st, ok, err := loadStoreTLSState(paths)
	if err != nil || !ok || st.CRLNumber != 2 {
		t.Fatalf("tls.json CRLNumber after failed apply = %d (ok=%v, err=%v), want 2", st.CRLNumber, ok, err)
	}
	// The next refresh-crl must advance to 3 rather than reusing 2.
	ref, err := storeTLSRefreshCRL(env, flags, true, loopbackStorePolicy)
	if err != nil {
		t.Fatalf("converging refresh-crl: %v", err)
	}
	if ref.CRLNumber != 3 {
		t.Fatalf("converging refresh-crl CRLNumber = %d, want 3", ref.CRLNumber)
	}
	crl, err = readStoreTLSCRL(paths)
	if err != nil || crl.Number.Int64() != 3 {
		t.Fatalf("CRL on disk after converging refresh-crl = %v (err=%v), want 3", crl, err)
	}

	// revoke writes CRL 4 and persists both the revocation and CRLNumber 4
	// before apply fails.
	if _, err := storeTLSRevoke(env, flags, "alpha", "", true, tailnetStorePolicy); err == nil || !strings.Contains(err.Error(), "outside Tailnet") {
		t.Fatalf("revoke with mismatched policy: got %v, want outside Tailnet error", err)
	}
	crl, err = readStoreTLSCRL(paths)
	if err != nil || crl.Number.Int64() != 4 || len(crl.RevokedCertificateEntries) != 1 || crl.RevokedCertificateEntries[0].SerialNumber.String() != "101" {
		t.Fatalf("CRL after failed revoke apply = %+v (err=%v), want number 4 with serial 101", crl, err)
	}
	st, _, err = loadStoreTLSState(paths)
	if err != nil || st.CRLNumber != 4 || len(st.Certs) != 1 || st.Certs[0].RevokedAt == nil {
		t.Fatalf("tls.json after failed revoke apply = %+v (err=%v), want CRLNumber 4 and alpha revoked", st, err)
	}
	// Converging revoke advances to CRL 5 and drops alpha from pg_ident.conf.
	rev, err := storeTLSRevoke(env, flags, "alpha", "", true, loopbackStorePolicy)
	if err != nil {
		t.Fatalf("converging revoke: %v", err)
	}
	if rev.CRLNumber != 5 || rev.Mapped {
		t.Fatalf("converging revoke = %+v, want CRLNumber 5 and unmapped", rev)
	}
	crl, err = readStoreTLSCRL(paths)
	if err != nil || crl.Number.Int64() != 5 || len(crl.RevokedCertificateEntries) != 1 {
		t.Fatalf("CRL after converging revoke = %+v (err=%v), want number 5 with serial 101", crl, err)
	}
	if ident, err := os.ReadFile(paths.PGIdentConf()); err != nil || strings.Contains(string(ident), "qm-host-alpha") {
		t.Fatalf("pg_ident.conf after converging revoke (err=%v):\n%s", err, ident)
	}
}

func TestStoreTLSStatusWarnsForDisabledHost(t *testing.T) {
	cfg := hostsConfig()
	off := false
	parked := serverHost()
	parked.Machine, parked.SSH = "parked", "parked.local"
	parked.StoreAccess = storeAccessTailnetMTLS
	parked.Enabled = &off
	cfg.Hosts["parked"] = parked
	env, flags, paths := newFakeStoreTLSEnv(t, cfg)

	now := time.Now().UTC()
	if err := ensureStorePrivateDir(paths.CertsDir(), os.Getuid()); err != nil {
		t.Fatal(err)
	}
	if err := saveStoreTLSState(paths, storeTLSState{
		Certs: []storeTLSIssued{
			{Host: "parked", CN: "qm-host-parked", Serial: "202", NotAfter: now.Add(365 * 24 * time.Hour), IssuedAt: now},
		},
	}); err != nil {
		t.Fatal(err)
	}
	st, err := storeTLSStatus(env, flags)
	if err != nil || !st.OK {
		t.Fatalf("storeTLSStatus: %+v %v", st, err)
	}
	joined := strings.Join(st.Warnings, "; ")
	if !strings.Contains(joined, "hosts.parked is disabled") || !strings.Contains(joined, "store tls revoke --host parked") {
		t.Fatalf("status warnings = %q, want disabled-host revocation warning", st.Warnings)
	}

	var out bytes.Buffer
	cliEnv := env
	cliEnv.Stdout = &out
	if err := storeTLSCmd(cliEnv, []string{
		"status",
		"--data-dir", flags.dataDir,
		"--config-dir", flags.configDir,
		"--backup-dir", flags.backupDir,
		"--socket-dir", flags.socketDir,
	}); err != nil {
		t.Fatalf("store tls status CLI: %v", err)
	}
	if !strings.Contains(out.String(), "hosts.parked is disabled") {
		t.Fatalf("store tls status output lacks disabled-host warning:\n%s", out.String())
	}
}

func TestStoreTLSApplyRestoresConfigsOnRejection(t *testing.T) {
	fx := newTLSStoreFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	opsEnv := storeOpsEnv{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}}
	if _, err := storeInit(opsEnv, fx.flags, false); err != nil {
		t.Fatalf("storeInit: %v", err)
	}
	fx.startPG(t)

	cfg := hostsConfig()
	alpha := serverHost()
	alpha.Machine, alpha.SSH, alpha.StoreAccess = "alpha", "alpha.local", storeAccessTailnetMTLS
	cfg.Hosts["alpha"] = alpha
	e := storeOpsEnv{Cfg: cfg, Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}, Ctx: ctx}

	readConfigs := func(t *testing.T) (string, string, string) {
		t.Helper()
		conf, err := os.ReadFile(fx.paths.PostgreSQLConf())
		if err != nil {
			t.Fatal(err)
		}
		hba, err := os.ReadFile(fx.paths.PGHBAConf())
		if err != nil {
			t.Fatal(err)
		}
		ident, err := os.ReadFile(fx.paths.PGIdentConf())
		if err != nil {
			t.Fatal(err)
		}
		return string(conf), string(hba), string(ident)
	}

	// 1. Force a pg_hba_file_rules error during store tls enable.
	priorConf, priorHBA, priorIdent := readConfigs(t)
	badHBAPolicy := storeTLSNetPolicy{
		Name:     "loopback",
		Prefixes: []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32"), {}},
	}
	_, err := storeTLSEnable(e, fx.flags, storeTLSEnableOptions{Listen: []string{"127.0.0.1"}}, badHBAPolicy)
	if !errors.Is(err, errStoreConfigRejected) {
		t.Fatalf("enable with bad pg_hba.conf: got %v, want errStoreConfigRejected", err)
	}
	for _, want := range []string{
		"pg_hba.conf",
		"restored the previous postgresql.conf, pg_hba.conf and pg_ident.conf",
		"tls.json stays saved",
		"rerun the command to converge",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("pg_hba rejection error %q missing %q", err.Error(), want)
		}
	}
	gotConf, gotHBA, gotIdent := readConfigs(t)
	if gotConf != priorConf || gotHBA != priorHBA || gotIdent != priorIdent {
		t.Fatalf("configs were not restored after pg_hba_file_rules rejection")
	}
	st, ok, err := loadStoreTLSState(fx.paths)
	if err != nil || !ok || st.Remote == nil || st.CRLNumber != 1 {
		t.Fatalf("tls.json after pg_hba rejection = %+v (ok=%v, err=%v), want Remote saved and CRLNumber 1", st, ok, err)
	}

	// Rerunning with the valid policy converges and advances CRLNumber to 2.
	en, err := storeTLSEnable(e, fx.flags, storeTLSEnableOptions{Listen: []string{"127.0.0.1"}}, loopbackStorePolicy)
	if err != nil || !en.Reload.Reloaded {
		t.Fatalf("converging enable: %+v %v", en, err)
	}
	st, _, err = loadStoreTLSState(fx.paths)
	if err != nil || st.CRLNumber != 2 {
		t.Fatalf("tls.json CRLNumber after converging enable = %d (err=%v), want 2", st.CRLNumber, err)
	}
	crl, err := readStoreTLSCRL(fx.paths)
	if err != nil || crl.Number.Int64() != 2 {
		t.Fatalf("CRL number after converging enable = %v (err=%v), want 2", crl, err)
	}

	// 2. Force a pg_file_settings error via postgresql.auto.conf during store tls issue.
	priorConf, priorHBA, priorIdent = readConfigs(t)
	autoConfPath := filepath.Join(fx.paths.PGData, "postgresql.auto.conf")
	priorAutoConf, err := os.ReadFile(autoConfPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeStorePrivateFile(autoConfPath, append(slices.Clone(priorAutoConf), []byte("\nbogus_guc_name = 1\n")...)); err != nil {
		t.Fatal(err)
	}
	_, err = storeTLSIssue(e, fx.flags, storeTLSIssueOptions{Host: "alpha", Out: filepath.Join(fx.root, "bundle-alpha"), Days: 30}, loopbackStorePolicy)
	if !errors.Is(err, errStoreConfigRejected) {
		t.Fatalf("issue with bad pg_file_settings: got %v, want errStoreConfigRejected", err)
	}
	for _, want := range []string{
		"postgresql.auto.conf",
		"unrecognized configuration parameter",
		"restored the previous postgresql.conf, pg_hba.conf and pg_ident.conf",
		"tls.json stays saved",
		"rerun the command to converge",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("pg_file_settings rejection error %q missing %q", err.Error(), want)
		}
	}
	gotConf, gotHBA, gotIdent = readConfigs(t)
	if gotConf != priorConf || gotHBA != priorHBA || gotIdent != priorIdent {
		t.Fatalf("configs were not restored after pg_file_settings rejection")
	}
	if strings.Contains(gotIdent, "qm-host-alpha") {
		t.Fatalf("restored pg_ident.conf unexpectedly contains qm-host-alpha:\n%s", gotIdent)
	}
	st, _, err = loadStoreTLSState(fx.paths)
	if err != nil || len(st.Certs) != 1 || st.Certs[0].Host != "alpha" {
		t.Fatalf("tls.json after pg_file_settings rejection = %+v (err=%v), want alpha recorded", st, err)
	}

	// Fixing the underlying error and rerunning converges pg_ident.conf from saved tls.json.
	if err := writeStorePrivateFile(autoConfPath, priorAutoConf); err != nil {
		t.Fatal(err)
	}
	ref, err := storeTLSRefreshCRL(e, fx.flags, false, loopbackStorePolicy)
	if err != nil || !ref.Reload.Reloaded {
		t.Fatalf("converging refresh-crl after fixing postgresql.auto.conf: %+v %v", ref, err)
	}
	if _, _, gotIdent = readConfigs(t); !strings.Contains(gotIdent, "qm-host-alpha") {
		t.Fatalf("pg_ident.conf did not converge to include qm-host-alpha:\n%s", gotIdent)
	}
}

func TestStoreInitForceConfigHoldsTLSLock(t *testing.T) {
	t.Run("waits for tls.lock before reading tls.json and rendering", func(t *testing.T) {
		env, flags, paths := newFakeStoreTLSEnv(t, Config{})
		uid := os.Getuid()
		if err := ensureStorePrivateDir(paths.CertsDir(), uid); err != nil {
			t.Fatal(err)
		}
		now := time.Now().UTC()
		if err := saveStoreTLSState(paths, storeTLSState{
			Remote: &storeTLSRemote{Listen: []string{"100.64.1.1"}, EnabledAt: now},
		}); err != nil {
			t.Fatal(err)
		}

		unlock, err := lockStoreTLS(paths)
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() {
			_, err := storeInit(env, flags, true)
			done <- err
		}()

		select {
		case err := <-done:
			t.Fatalf("store init --force-config finished while tls.lock was held (err=%v)", err)
		case <-time.After(150 * time.Millisecond):
		}

		// Update tls.json before releasing the lock; store init must render the
		// post-lock state rather than a snapshot read before locking.
		if err := saveStoreTLSState(paths, storeTLSState{
			Remote: &storeTLSRemote{Listen: []string{"100.64.1.2"}, EnabledAt: now},
			Certs:  []storeTLSIssued{{Host: "alpha", CN: "qm-host-alpha", Serial: "11", NotAfter: now.Add(24 * time.Hour)}},
		}); err != nil {
			t.Fatal(err)
		}
		unlock()

		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("storeInit --force-config: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("store init --force-config did not finish after tls.lock was released")
		}

		conf, err := os.ReadFile(paths.PostgreSQLConf())
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(conf), "'100.64.1.2'") || strings.Contains(string(conf), "'100.64.1.1'") {
			t.Fatalf("postgresql.conf did not render post-lock tls.json:\n%s", conf)
		}
		ident, err := os.ReadFile(paths.PGIdentConf())
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(ident), "qm-host-alpha") {
			t.Fatalf("pg_ident.conf missing post-lock host alpha:\n%s", ident)
		}
		if err := checkStorePrivateFile(filepath.Join(paths.CertsDir(), "tls.lock"), uid); err != nil {
			t.Errorf("tls.lock permissions: %v", err)
		}
		reacquire, err := lockStoreTLS(paths)
		if err != nil {
			t.Fatalf("re-acquire tls.lock after storeInit: %v", err)
		}
		reacquire()
	})

	t.Run("creates certs dir and tls.lock when absent", func(t *testing.T) {
		env, flags, paths := newFakeStoreTLSEnv(t, Config{})
		uid := os.Getuid()
		if _, err := storeInit(env, flags, true); err != nil {
			t.Fatalf("storeInit --force-config: %v", err)
		}
		if err := checkStorePrivateDir(paths.CertsDir(), uid); err != nil {
			t.Errorf("certs dir: %v", err)
		}
		if err := checkStorePrivateFile(filepath.Join(paths.CertsDir(), "tls.lock"), uid); err != nil {
			t.Errorf("tls.lock: %v", err)
		}
		reacquire, err := lockStoreTLS(paths)
		if err != nil {
			t.Fatalf("re-acquire tls.lock: %v", err)
		}
		reacquire()
	})
}
