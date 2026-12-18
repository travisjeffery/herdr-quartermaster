package main

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/travisjeffery/herdr-quartermaster/internal/store/postgres"
)

// Optional remote worker hosts on the dedicated PostgreSQL store
// (docs/design/postgres-store-rfc.md §2.4, decision D4).
//
// Off by default: the store listens on its Unix socket only. `quartermaster
// store tls enable` adds Tailnet listen addresses, TLS 1.3 and a worker CA;
// pg_hba.conf then admits exactly one kind of TCP connection, hostssl from
// the Tailnet's address ranges as qm_worker with a client certificate
// (cert clientcert=verify-full), and pg_ident.conf's qm_hosts map turns each
// certificate's CN (qm-host-<name>) into qm_worker. Every other TCP
// connection is rejected. Each host gets its own certificate (`store tls
// issue`); revoking one host adds its certificates to the CRL, drops its
// mapping, reloads the server and ends its live sessions without touching any
// other host (`store tls revoke`). Remote hosts can never connect as
// qm_app, qm_owner or a superuser.
//
// The forced-command SSH bd-proxy stays the default for hosts that do not set
// [hosts.<name>] store_access = "tailnet-mtls" (docs/design/worker-hosts.md).

const (
	storeTLSStateName      = "tls.json"
	storeTLSCACertName     = "worker-ca.crt"
	storeTLSCAKeyName      = "worker-ca.key"
	storeTLSCRLName        = "worker-ca.crl"
	storeTLSServerCertName = "server.crt"
	storeTLSServerKeyName  = "server.key"

	storeTLSBundleMetaName = "store.json"
	storeTLSBundleCAName   = "ca.crt"
	storeTLSBundleCertName = "client.crt"
	storeTLSBundleKeyName  = "client.key"

	storeTLSIdentMap      = "qm_hosts"
	storeTLSStateVersion  = 1
	storeTLSBundleVersion = 1

	storeTLSCAValidity      = 10 * 365 * 24 * time.Hour
	storeTLSServerValidity  = 825 * 24 * time.Hour
	storeTLSCRLValidity     = 365 * 24 * time.Hour
	storeTLSRenewWithin     = 30 * 24 * time.Hour
	storeTLSClockSkew       = 5 * time.Minute
	storeTLSHostDefaultDays = 365
	storeTLSHostMaxDays     = 825
	storeTLSReloadWait      = 10 * time.Second

	storeTLSDefaultBundleDir = "/run/qm-secrets/pg"
)

var storeTLSDNSNameRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)+$`)

// storeTLSNetPolicy says where remote worker connections may come from and
// where the store may listen. Every CLI path uses tailnetStorePolicy; tests
// substitute loopback to stand in for a Tailnet interface.
type storeTLSNetPolicy struct {
	Name     string
	Prefixes []netip.Prefix
}

var tailnetStorePolicy = storeTLSNetPolicy{
	Name: "Tailnet",
	Prefixes: []netip.Prefix{
		netip.MustParsePrefix("100.64.0.0/10"),
		netip.MustParsePrefix("fd7a:115c:a1e0::/48"),
	},
}

func (p storeTLSNetPolicy) contains(a netip.Addr) bool {
	a = a.Unmap()
	if !a.IsValid() || a.IsUnspecified() || a.Zone() != "" {
		return false
	}
	for _, pfx := range p.Prefixes {
		if pfx.Contains(a) {
			return true
		}
	}
	return false
}

func (p storeTLSNetPolicy) describe() string {
	var s []string
	for _, pfx := range p.Prefixes {
		s = append(s, pfx.String())
	}
	return fmt.Sprintf("%s (%s)", p.Name, strings.Join(s, ", "))
}

// parseListen turns --listen values (repeatable, comma-separated) into
// literal IP addresses inside the policy: never a wildcard, a host name or
// an address outside it.
func (p storeTLSNetPolicy) parseListen(raw []string) ([]netip.Addr, error) {
	var out []netip.Addr
	for _, r := range raw {
		for tok := range strings.SplitSeq(r, ",") {
			tok = strings.TrimSpace(tok)
			if tok == "" {
				continue
			}
			a, err := netip.ParseAddr(tok)
			if err != nil {
				return nil, fmt.Errorf("listen address %q is not an IP address (wildcards and host names are refused)", tok)
			}
			a = a.Unmap()
			if !p.contains(a) {
				return nil, fmt.Errorf("listen address %s is outside %s", a, p.describe())
			}
			if slices.Contains(out, a) {
				return nil, fmt.Errorf("listen address %s given twice", a)
			}
			out = append(out, a)
		}
	}
	if len(out) == 0 {
		return nil, errors.New("no listen addresses")
	}
	return out, nil
}

func validStoreTLSServerName(name string) error {
	if len(name) > 253 || !storeTLSDNSNameRE.MatchString(name) {
		return fmt.Errorf("server name %q is not a lowercase DNS name (wildcards are refused)", name)
	}
	return nil
}

// ============================================================================
// State: certs/tls.json
// ============================================================================

// storeTLSState records whether remote worker hosts are enabled and every
// client certificate the worker CA has issued, so any of them can be
// revoked. It lives in the 0700 certs directory as a 0600 file.
type storeTLSState struct {
	Version   int              `json:"version"`
	Remote    *storeTLSRemote  `json:"remote,omitempty"`
	CRLNumber int64            `json:"crl_number"`
	Certs     []storeTLSIssued `json:"certs,omitempty"`
}

type storeTLSRemote struct {
	Listen      []string  `json:"listen"`
	ServerNames []string  `json:"server_names,omitempty"`
	EnabledAt   time.Time `json:"enabled_at"`
}

type storeTLSIssued struct {
	Host string `json:"host"`
	CN   string `json:"cn"`
	// Serial is decimal, the way pg_stat_ssl.client_serial shows it.
	Serial    string     `json:"serial"`
	SHA256    string     `json:"sha256"`
	NotBefore time.Time  `json:"not_before"`
	NotAfter  time.Time  `json:"not_after"`
	IssuedAt  time.Time  `json:"issued_at"`
	RevokedAt *time.Time `json:"revoked_at,omitempty"`
}

var storeTLSSerialRE = regexp.MustCompile(`^[1-9][0-9]{0,77}$`)

func storeTLSStatePath(paths storePaths) string {
	return filepath.Join(paths.CertsDir(), storeTLSStateName)
}

func loadStoreTLSState(paths storePaths) (storeTLSState, bool, error) {
	path := storeTLSStatePath(paths)
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return storeTLSState{Version: storeTLSStateVersion}, false, nil
	}
	if err != nil {
		return storeTLSState{}, false, err
	}
	var st storeTLSState
	if err := json.Unmarshal(raw, &st); err != nil {
		return storeTLSState{}, false, fmt.Errorf("parse %s: %w", path, err)
	}
	if st.Version != storeTLSStateVersion {
		return storeTLSState{}, false, fmt.Errorf("%s: version %d, want %d", path, st.Version, storeTLSStateVersion)
	}
	for _, c := range st.Certs {
		if !hostKeyRE.MatchString(c.Host) || c.Host == localHost || c.CN != storeHostCN(c.Host) || !storeTLSSerialRE.MatchString(c.Serial) {
			return storeTLSState{}, false, fmt.Errorf("%s: invalid certificate entry %+v", path, c)
		}
	}
	return st, true, nil
}

func saveStoreTLSState(paths storePaths, st storeTLSState) error {
	st.Version = storeTLSStateVersion
	raw, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	return writeStorePrivateFile(storeTLSStatePath(paths), append(raw, '\n'))
}

// mappedHosts are the hosts pg_ident.conf maps to qm_worker: those holding
// at least one certificate that has not been revoked.
func (st storeTLSState) mappedHosts() []string {
	var out []string
	for _, c := range st.Certs {
		if c.RevokedAt == nil && !slices.Contains(out, c.Host) {
			out = append(out, c.Host)
		}
	}
	slices.Sort(out)
	return out
}

func (st storeTLSState) revoked() []storeTLSIssued {
	var out []storeTLSIssued
	for _, c := range st.Certs {
		if c.RevokedAt != nil {
			out = append(out, c)
		}
	}
	return out
}

// ============================================================================
// Managed server config: postgresql.conf, pg_hba.conf, pg_ident.conf
// ============================================================================

type storeManagedConfig struct {
	Path    string
	Content string
}

// renderManagedStoreConfigs renders the store's server config files: the
// local-only files `store init` has always written, plus the Tailnet mTLS
// sections when remote worker hosts are enabled in st.
func renderManagedStoreConfigs(paths storePaths, zstd bool, osUser string, st storeTLSState, policy storeTLSNetPolicy) ([]storeManagedConfig, error) {
	conf := renderPostgreSQLConf(paths, zstd)
	hba := renderPGHBAConf(paths.Database, osUser)
	ident := renderPGIdentConf(osUser)
	if st.Remote != nil {
		listen, err := policy.parseListen(st.Remote.Listen)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", storeTLSStatePath(paths), err)
		}
		if conf, err = withStoreTLSServerConf(conf, paths, listen); err != nil {
			return nil, err
		}
		if hba, err = withStoreTLSHBA(hba, paths.Database, policy); err != nil {
			return nil, err
		}
		ident = withStoreTLSIdent(ident, st.mappedHosts())
	}
	return []storeManagedConfig{
		{Path: paths.PostgreSQLConf(), Content: conf},
		{Path: paths.PGHBAConf(), Content: hba},
		{Path: paths.PGIdentConf(), Content: ident},
	}, nil
}

func replaceOnce(s, old, repl, what string) (string, error) {
	if n := strings.Count(s, old); n != 1 {
		return "", fmt.Errorf("render %s: anchor %q found %d times, want 1", what, strings.TrimSpace(old), n)
	}
	return strings.Replace(s, old, repl, 1), nil
}

func withStoreTLSServerConf(conf string, paths storePaths, listen []netip.Addr) (string, error) {
	addrs := make([]string, len(listen))
	for i, a := range listen {
		addrs[i] = a.String()
	}
	conf, err := replaceOnce(conf, "listen_addresses = ''\n",
		fmt.Sprintf("listen_addresses = %s   # Tailnet only (quartermaster store tls); never a wildcard\n", pgConfQuote(strings.Join(addrs, ","))),
		"postgresql.conf")
	if err != nil {
		return "", err
	}
	certs := paths.CertsDir()
	var b strings.Builder
	b.WriteString("unix_socket_permissions = 0700\n\n")
	b.WriteString("# Remote worker hosts (quartermaster store tls): TLS 1.3 only, client\n")
	b.WriteString("# certificates from the worker CA, checked against its CRL (pg_hba.conf).\n")
	b.WriteString("ssl = on\n")
	b.WriteString("ssl_min_protocol_version = 'TLSv1.3'\n")
	fmt.Fprintf(&b, "ssl_cert_file = %s\n", pgConfQuote(filepath.Join(certs, storeTLSServerCertName)))
	fmt.Fprintf(&b, "ssl_key_file = %s\n", pgConfQuote(filepath.Join(certs, storeTLSServerKeyName)))
	fmt.Fprintf(&b, "ssl_ca_file = %s\n", pgConfQuote(filepath.Join(certs, storeTLSCACertName)))
	fmt.Fprintf(&b, "ssl_crl_file = %s\n", pgConfQuote(filepath.Join(certs, storeTLSCRLName)))
	return replaceOnce(conf, "unix_socket_permissions = 0700\n", b.String(), "postgresql.conf")
}

func withStoreTLSHBA(hba, database string, policy storeTLSNetPolicy) (string, error) {
	var b strings.Builder
	b.WriteString("# Remote worker hosts: Tailnet + TLS 1.3 + client certificate CN mapped to\n")
	b.WriteString("# qm_worker through pg_ident.conf's qm_hosts map (quartermaster store tls).\n")
	for _, pfx := range policy.Prefixes {
		fmt.Fprintf(&b, "hostssl %-16s %-17s %-20s cert clientcert=verify-full map=%s\n", pgAuthToken(database), postgres.RoleWorker, pfx.String(), storeTLSIdentMap)
	}
	const anchor = "# Explicitly reject all other local and TCP connections.\n"
	return replaceOnce(hba, anchor, b.String()+anchor, "pg_hba.conf")
}

func withStoreTLSIdent(ident string, hosts []string) string {
	var b strings.Builder
	b.WriteString(ident)
	b.WriteString("# Remote worker hosts: client certificate CN -> qm_worker (quartermaster store tls).\n")
	for _, h := range hosts {
		fmt.Fprintf(&b, "%-12s %-18s %s\n", storeTLSIdentMap, storeHostCN(h), postgres.RoleWorker)
	}
	return b.String()
}

func writeManagedStoreConfigs(cfgs []storeManagedConfig) ([]string, error) {
	var written []string
	for _, c := range cfgs {
		if err := writeStorePrivateFile(c.Path, []byte(c.Content)); err != nil {
			return written, fmt.Errorf("write %s: %w", c.Path, err)
		}
		written = append(written, c.Path)
	}
	return written, nil
}

// ============================================================================
// Worker CA, server and client certificates, CRL
// ============================================================================

type storeTLSCA struct {
	Cert *x509.Certificate
	Key  crypto.Signer
}

func storeTLSPEM(typ string, der []byte) []byte {
	return pem.EncodeToMemory(&pem.Block{Type: typ, Bytes: der})
}

func storeTLSKeyPEM(key crypto.Signer) ([]byte, error) {
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, err
	}
	return storeTLSPEM("PRIVATE KEY", der), nil
}

func newStoreTLSKey() (*ecdsa.PrivateKey, error) {
	return ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
}

// newStoreTLSSerial is a random positive 127-bit certificate serial.
func newStoreTLSSerial() (*big.Int, error) {
	limit := new(big.Int).Lsh(big.NewInt(1), 127)
	for {
		n, err := rand.Int(rand.Reader, limit)
		if err != nil {
			return nil, err
		}
		if n.Sign() > 0 {
			return n, nil
		}
	}
}

func parseStoreTLSCertPEM(raw []byte, what string) (*x509.Certificate, error) {
	block, _ := pem.Decode(raw)
	if block == nil || block.Type != "CERTIFICATE" {
		return nil, fmt.Errorf("%s: no PEM CERTIFICATE block", what)
	}
	return x509.ParseCertificate(block.Bytes)
}

func parseStoreTLSKeyPEM(raw []byte, what string) (crypto.Signer, error) {
	block, _ := pem.Decode(raw)
	if block == nil || block.Type != "PRIVATE KEY" {
		return nil, fmt.Errorf("%s: no PEM PRIVATE KEY block", what)
	}
	k, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", what, err)
	}
	s, ok := k.(crypto.Signer)
	if !ok {
		return nil, fmt.Errorf("%s: unsupported key type %T", what, k)
	}
	return s, nil
}

func samePublicKey(a, b crypto.PublicKey) bool {
	ea, ok := a.(interface{ Equal(crypto.PublicKey) bool })
	return ok && ea.Equal(b)
}

// loadStoreTLSCA reads the worker CA. It reports false when neither file
// exists, and fails closed when only one does or they do not match.
func loadStoreTLSCA(paths storePaths, uid int) (storeTLSCA, bool, error) {
	certPath := filepath.Join(paths.CertsDir(), storeTLSCACertName)
	keyPath := filepath.Join(paths.CertsDir(), storeTLSCAKeyName)
	certRaw, certErr := os.ReadFile(certPath)
	_, keyStat := os.Lstat(keyPath)
	if errors.Is(certErr, os.ErrNotExist) && errors.Is(keyStat, os.ErrNotExist) {
		return storeTLSCA{}, false, nil
	}
	if certErr != nil {
		return storeTLSCA{}, false, fmt.Errorf("worker CA certificate: %w", certErr)
	}
	if err := checkStorePrivateFile(keyPath, uid); err != nil {
		return storeTLSCA{}, false, fmt.Errorf("worker CA key: %w", err)
	}
	keyRaw, err := os.ReadFile(keyPath)
	if err != nil {
		return storeTLSCA{}, false, err
	}
	cert, err := parseStoreTLSCertPEM(certRaw, certPath)
	if err != nil {
		return storeTLSCA{}, false, err
	}
	key, err := parseStoreTLSKeyPEM(keyRaw, keyPath)
	if err != nil {
		return storeTLSCA{}, false, err
	}
	if !cert.IsCA || cert.KeyUsage&x509.KeyUsageCertSign == 0 || cert.KeyUsage&x509.KeyUsageCRLSign == 0 {
		return storeTLSCA{}, false, fmt.Errorf("%s is not a CA certificate that signs certificates and CRLs", certPath)
	}
	if !samePublicKey(key.Public(), cert.PublicKey) {
		return storeTLSCA{}, false, fmt.Errorf("%s does not match %s", keyPath, certPath)
	}
	return storeTLSCA{Cert: cert, Key: key}, true, nil
}

func createStoreTLSCA(installID string, now time.Time) (storeTLSCA, []byte, []byte, error) {
	key, err := newStoreTLSKey()
	if err != nil {
		return storeTLSCA{}, nil, nil, err
	}
	serial, err := newStoreTLSSerial()
	if err != nil {
		return storeTLSCA{}, nil, nil, err
	}
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject: pkix.Name{
			CommonName:         "quartermaster worker CA",
			Organization:       []string{toolName},
			OrganizationalUnit: []string{installID},
		},
		NotBefore:             now.Add(-storeTLSClockSkew),
		NotAfter:              now.Add(storeTLSCAValidity),
		IsCA:                  true,
		BasicConstraintsValid: true,
		MaxPathLenZero:        true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, key.Public(), key)
	if err != nil {
		return storeTLSCA{}, nil, nil, err
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		return storeTLSCA{}, nil, nil, err
	}
	keyPEM, err := storeTLSKeyPEM(key)
	if err != nil {
		return storeTLSCA{}, nil, nil, err
	}
	return storeTLSCA{Cert: cert, Key: key}, storeTLSPEM("CERTIFICATE", der), keyPEM, nil
}

func (ca storeTLSCA) notAfter(want time.Time) time.Time {
	if want.After(ca.Cert.NotAfter) {
		return ca.Cert.NotAfter
	}
	return want
}

// issueServer signs the store's server certificate for its listen addresses
// and optional DNS names (a MagicDNS name, say).
func (ca storeTLSCA) issueServer(listen []netip.Addr, names []string, now time.Time) ([]byte, []byte, error) {
	key, err := newStoreTLSKey()
	if err != nil {
		return nil, nil, err
	}
	serial, err := newStoreTLSSerial()
	if err != nil {
		return nil, nil, err
	}
	ips := make([]net.IP, len(listen))
	for i, a := range listen {
		ips[i] = net.IP(a.AsSlice())
	}
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: "quartermaster postgres", Organization: []string{toolName}},
		NotBefore:    now.Add(-storeTLSClockSkew),
		NotAfter:     ca.notAfter(now.Add(storeTLSServerValidity)),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  ips,
		DNSNames:     names,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.Cert, key.Public(), ca.Key)
	if err != nil {
		return nil, nil, err
	}
	keyPEM, err := storeTLSKeyPEM(key)
	if err != nil {
		return nil, nil, err
	}
	return storeTLSPEM("CERTIFICATE", der), keyPEM, nil
}

// issueClient signs host's client certificate (CN qm-host-<host>, client
// auth only) for pub.
func (ca storeTLSCA) issueClient(host string, pub crypto.PublicKey, now time.Time, days int) (*x509.Certificate, []byte, error) {
	serial, err := newStoreTLSSerial()
	if err != nil {
		return nil, nil, err
	}
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: storeHostCN(host), Organization: []string{toolName}},
		NotBefore:    now.Add(-storeTLSClockSkew),
		NotAfter:     ca.notAfter(now.Add(time.Duration(days) * 24 * time.Hour)),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.Cert, pub, ca.Key)
	if err != nil {
		return nil, nil, err
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, nil, err
	}
	return cert, storeTLSPEM("CERTIFICATE", der), nil
}

// signCRL is the worker CA's CRL listing every revoked certificate.
func (ca storeTLSCA) signCRL(number int64, revoked []storeTLSIssued, now time.Time) ([]byte, error) {
	var entries []x509.RevocationListEntry
	for _, c := range revoked {
		serial, ok := new(big.Int).SetString(c.Serial, 10)
		if !ok {
			return nil, fmt.Errorf("revoked certificate for %s has invalid serial %q", c.Host, c.Serial)
		}
		entries = append(entries, x509.RevocationListEntry{SerialNumber: serial, RevocationTime: c.RevokedAt.UTC()})
	}
	der, err := x509.CreateRevocationList(rand.Reader, &x509.RevocationList{
		Number:                    big.NewInt(number),
		ThisUpdate:                now.Add(-storeTLSClockSkew),
		NextUpdate:                now.Add(storeTLSCRLValidity),
		RevokedCertificateEntries: entries,
	}, ca.Cert, ca.Key)
	if err != nil {
		return nil, err
	}
	return storeTLSPEM("X509 CRL", der), nil
}

func storeTLSFingerprint(der []byte) string {
	sum := sha256.Sum256(der)
	return hex.EncodeToString(sum[:])
}

// publicKeyFromCSR checks a host's certificate signing request and returns
// its public key, so the host's private key never leaves the host.
func publicKeyFromCSR(raw []byte, host string) (crypto.PublicKey, error) {
	block, _ := pem.Decode(raw)
	if block == nil || (block.Type != "CERTIFICATE REQUEST" && block.Type != "NEW CERTIFICATE REQUEST") {
		return nil, errors.New("CSR: no PEM CERTIFICATE REQUEST block")
	}
	csr, err := x509.ParseCertificateRequest(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("CSR: %w", err)
	}
	if err := csr.CheckSignature(); err != nil {
		return nil, fmt.Errorf("CSR signature: %w", err)
	}
	if cn := csr.Subject.CommonName; cn != "" && cn != storeHostCN(host) {
		return nil, fmt.Errorf("CSR CN %q does not match %q", cn, storeHostCN(host))
	}
	switch k := csr.PublicKey.(type) {
	case *ecdsa.PublicKey:
		if k.Curve != elliptic.P256() && k.Curve != elliptic.P384() {
			return nil, errors.New("CSR: ECDSA keys must use P-256 or P-384")
		}
	case *rsa.PublicKey:
		if k.N.BitLen() < 2048 {
			return nil, errors.New("CSR: RSA keys must be at least 2048 bits")
		}
	case ed25519.PublicKey:
	default:
		return nil, fmt.Errorf("CSR: unsupported key type %T", csr.PublicKey)
	}
	return csr.PublicKey, nil
}

// ============================================================================
// Talking to the running store
// ============================================================================

// storePSQL runs sql against the store as the OS user (the cluster's
// superuser) over its Unix socket, never TCP or ambient PG* settings.
func storePSQL(ctx context.Context, bins storeBinaries, paths storePaths, sql string) (string, error) {
	stdout, stderr, err := runPGCmdSplit(ctx, nil, "", bins.PSQL,
		"-h", paths.SocketDir, "-p", strconv.Itoa(paths.Port), "-d", paths.Database,
		"-X", "-A", "-t", "-v", "ON_ERROR_STOP=1", "-c", sql)
	if err != nil {
		return "", fmt.Errorf("psql: %v: %s", err, strings.TrimSpace(stderr))
	}
	return strings.TrimSpace(stdout), nil
}

// errStoreConfigRejected means the running server's own parse of the new
// config files found errors, so they were not loaded.
var errStoreConfigRejected = errors.New("the server would reject the new config, so it was not reloaded")

type storeTLSReload struct {
	Running           bool     `json:"running"`
	Reloaded          bool     `json:"reloaded"`
	PendingRestart    []string `json:"pending_restart,omitempty"`
	SessionsEnded     int      `json:"sessions_ended,omitempty"`
	RestartHint       string   `json:"restart_hint,omitempty"`
	ReloadSkippedHint string   `json:"reload_skipped_hint,omitempty"`
}

// reloadStore makes the store's own running server re-read its config:
// it checks postmaster.pid names this PGDATA, refuses files the server
// would reject, signals a reload, and waits until the server has loaded
// them. A stopped store is left alone; it reads the files when it starts.
func reloadStore(ctx context.Context, bins storeBinaries, paths storePaths) (storeTLSReload, error) {
	var res storeTLSReload
	if _, err := verifyPostmasterPID(paths); err != nil {
		return res, nil
	}
	res.Running = true
	before, err := storePSQL(ctx, bins, paths, `SELECT extract(epoch FROM pg_conf_load_time())::text`)
	if err != nil {
		return res, err
	}
	// These views parse the files on disk as a reload would. Two reports are
	// expected rather than wrong: a hostssl rule "cannot match" while the
	// running server still has ssl off (the reload turns it on), and a
	// restart-only setting that "could not be applied" (reported below as
	// pending restart).
	bad, err := storePSQL(ctx, bins, paths, `
SELECT string_agg(e, '; ') FROM (
  SELECT 'pg_hba.conf line ' || line_number || ': ' || error AS e FROM pg_hba_file_rules
  WHERE error IS NOT NULL AND error NOT LIKE 'hostssl record cannot match because SSL is disabled%'
  UNION ALL
  SELECT 'pg_ident.conf line ' || line_number || ': ' || error FROM pg_ident_file_mappings WHERE error IS NOT NULL
  UNION ALL
  SELECT coalesce(sourcefile, '?') || ' line ' || coalesce(sourceline::text, '?') || ': ' || error FROM pg_file_settings
  WHERE error IS NOT NULL AND error <> 'setting could not be applied'
) x`)
	if err != nil {
		return res, err
	}
	if bad != "" {
		return res, fmt.Errorf("%w: %s", errStoreConfigRejected, bad)
	}
	if _, err := storePSQL(ctx, bins, paths, `SELECT pg_reload_conf()`); err != nil {
		return res, err
	}
	deadline := time.Now().Add(storeTLSReloadWait)
	for {
		after, err := storePSQL(ctx, bins, paths, `SELECT extract(epoch FROM pg_conf_load_time())::text`)
		if err != nil {
			return res, err
		}
		if after != before {
			break
		}
		if time.Now().After(deadline) {
			return res, errors.New("the server did not reload its config in time")
		}
		select {
		case <-ctx.Done():
			return res, ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
	res.Reloaded = true
	pending, err := storePSQL(ctx, bins, paths, `SELECT coalesce(string_agg(name, ',' ORDER BY name), '') FROM pg_settings WHERE pending_restart`)
	if err != nil {
		return res, err
	}
	if pending != "" {
		res.PendingRestart = strings.Split(pending, ",")
		res.RestartHint = "restart the store to apply " + strings.Join(res.PendingRestart, ", ") + " (systemctl --user restart " + storePostgresService + ")"
	}
	return res, nil
}

// endStoreSessions terminates the store's client sessions that match where
// (a condition over pg_stat_ssl s joined to pg_stat_activity a).
func endStoreSessions(ctx context.Context, bins storeBinaries, paths storePaths, where string) (int, error) {
	out, err := storePSQL(ctx, bins, paths, `
SELECT count(*) FILTER (WHERE pg_terminate_backend(a.pid))
FROM pg_stat_activity a JOIN pg_stat_ssl s USING (pid)
WHERE a.pid <> pg_backend_pid() AND a.backend_type = 'client backend' AND (`+where+`)`)
	if err != nil {
		return 0, err
	}
	n, err := strconv.Atoi(out)
	if err != nil {
		return 0, fmt.Errorf("parse terminated session count %q: %w", out, err)
	}
	return n, nil
}

// ============================================================================
// quartermaster store tls ...
// ============================================================================

const storeTLSUsage = `usage:
  quartermaster store tls enable [options] [--listen ADDR[,ADDR]]... [--server-name NAME]... [--no-reload] [--json]
  quartermaster store tls issue [options] --host NAME --out DIR [--csr FILE] [--days N] [--server ADDR|NAME] [--no-reload] [--json]
  quartermaster store tls revoke [options] --host NAME [--serial N] [--no-reload] [--json]
  quartermaster store tls refresh-crl [options] [--no-reload] [--json]
  quartermaster store tls disable [options] [--no-reload] [--json]
  quartermaster store tls status [options] [--json]
  quartermaster store tls check [--bundle DIR] [--json]

Optional remote worker hosts on the dedicated store: Tailnet listen
addresses, TLS 1.3, and one client certificate per host (CN qm-host-<name>)
that pg_ident.conf maps to qm_worker. Every other TCP connection is
rejected; remote hosts can never connect as qm_app, qm_owner or a
superuser. Off until enable.

  enable       create the worker CA and an empty CRL if missing, issue the
               server certificate for the Tailnet listen addresses (from
               --listen, else 'tailscale ip'), and render postgresql.conf,
               pg_hba.conf and pg_ident.conf; restart the store once to bind
  issue        issue a host's client certificate into a new bundle directory
               (ca.crt, client.crt, client.key, store.json) to mount read-only
               on the host at ` + storeTLSDefaultBundleDir + `; --csr signs the host's own
               request instead, so its key never leaves the host. The host
               must be an enabled [hosts.<name>] with store_access = "tailnet-mtls"
  revoke       add the host's certificates (or one --serial) to the CRL, drop
               its pg_ident.conf mapping, reload, and end its live sessions
  refresh-crl  re-sign the CRL (it is valid for a year; doctor warns 30 days out)
  disable      return to local-only (keeps the CA and the issued certificates)
  status       show the CA, server certificate, CRL and issued certificates
  check        on a worker host: connect with a bundle over TLS 1.3 as
               qm_worker and run the store's fail-closed preflight

enable, issue, revoke, refresh-crl and disable reload the running store
unless --no-reload. They rewrite the managed postgresql.conf, pg_hba.conf and
pg_ident.conf, as store init --force-config does.

Options are the store path options (quartermaster store help).
`

func storeTLSCmd(e storeOpsEnv, args []string) error {
	if len(args) == 0 || args[0] == "help" || args[0] == "-h" || args[0] == "--help" {
		_, err := fmt.Fprint(e.Stdout, storeTLSUsage)
		return err
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "enable":
		return storeTLSEnableCmd(e, rest)
	case "issue":
		return storeTLSIssueCmd(e, rest)
	case "revoke":
		return storeTLSRevokeCmd(e, rest)
	case "refresh-crl":
		return storeTLSRefreshCRLCmd(e, rest)
	case "disable":
		return storeTLSDisableCmd(e, rest)
	case "status":
		return storeTLSStatusCmd(e, rest)
	case "check":
		return storeTLSCheckCmd(e, rest)
	default:
		return fmt.Errorf("unknown store tls subcommand %q (enable, issue, revoke, refresh-crl, disable, status, check, help)", sub)
	}
}

// storeTLSFlags parses a store tls subcommand's flags; it prints usage and
// returns done on -h.
func storeTLSFlags(e storeOpsEnv, name string, args []string, bind func(*flag.FlagSet)) (done bool, err error) {
	fs := flag.NewFlagSet("store tls "+name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	bind(fs)
	pos, err := interspersed(fs, args)
	if errors.Is(err, flag.ErrHelp) {
		_, err := fmt.Fprint(e.Stdout, storeTLSUsage)
		return true, err
	}
	if err != nil {
		return false, fmt.Errorf("store tls %s: %w", name, err)
	}
	if len(pos) > 0 {
		return false, fmt.Errorf("store tls %s takes no positional arguments, got %q", name, pos)
	}
	return false, nil
}

// emitStoreTLS prints res as JSON or as text; a failure under --json still
// prints {"ok": false, ...} and exits 1.
func emitStoreTLS(e storeOpsEnv, asJSON bool, res any, err error, text func(io.Writer)) error {
	if asJSON {
		if err != nil {
			_ = emitStoreJSON(e.Stdout, map[string]any{"ok": false, "error": err.Error()})
			return &exitError{code: 1}
		}
		return emitStoreJSON(e.Stdout, res)
	}
	if err != nil {
		return err
	}
	text(e.Stdout)
	return nil
}

func printStoreTLSReload(w io.Writer, r storeTLSReload) {
	switch {
	case r.Reloaded:
		fmt.Fprintln(w, "  reloaded the running store")
	case r.ReloadSkippedHint != "":
		fmt.Fprintln(w, "  "+r.ReloadSkippedHint)
	case !r.Running:
		fmt.Fprintln(w, "  store not running; it reads the new files when it starts")
	}
	if r.SessionsEnded > 0 {
		fmt.Fprintf(w, "  ended %d live session(s)\n", r.SessionsEnded)
	}
	if r.RestartHint != "" {
		fmt.Fprintln(w, "  "+r.RestartHint)
	}
}

// storeTLSContext is what every server-side store tls subcommand starts
// from: binaries, paths, the initialized cluster's identity and the state.
type storeTLSContext struct {
	bins   storeBinaries
	paths  storePaths
	meta   storeClusterMeta
	uid    int
	osUser string
	state  storeTLSState
	unlock func()
}

func openStoreTLSContext(e storeOpsEnv, pf storePathFlags) (storeTLSContext, error) {
	var c storeTLSContext
	var err error
	if c.bins, err = resolveStoreBinaries(e.Ctx, e.Platform, ""); err != nil {
		return c, err
	}
	if c.paths, err = resolveStorePathsOn(e.Platform, pf, c.bins.Major); err != nil {
		return c, err
	}
	meta, ok, err := loadStoreClusterMeta(c.paths.ClusterMetaPath())
	if err != nil {
		return c, err
	}
	if !ok || strings.TrimSpace(meta.InstallationID) == "" {
		return c, fmt.Errorf("no store at %s (run `quartermaster store init` first)", c.paths.ConfigDir)
	}
	c.meta = meta
	c.uid = e.Platform.getuid()
	if err := checkStorePrivateDir(c.paths.ConfigDir, c.uid); err != nil {
		return c, err
	}
	if c.osUser, err = e.CurrentUser(); err != nil {
		return c, err
	}
	if err := ensureStorePrivateDir(c.paths.CertsDir(), c.uid); err != nil {
		return c, fmt.Errorf("prepare %s: %w", c.paths.CertsDir(), err)
	}
	// One store tls command at a time: each reads tls.json, changes it and
	// rebuilds the CRL and mappings from it, so two at once could lose an
	// issued certificate or a revocation.
	if c.unlock, err = lockStoreTLS(c.paths); err != nil {
		return c, err
	}
	if c.state, _, err = loadStoreTLSState(c.paths); err != nil {
		c.close()
		return c, err
	}
	return c, nil
}

// close releases the store tls lock.
func (c *storeTLSContext) close() {
	if c.unlock != nil {
		c.unlock()
		c.unlock = nil
	}
}

// lockStoreTLS takes an exclusive advisory lock on certs/tls.lock, waiting
// for another store tls command to finish.
func lockStoreTLS(paths storePaths) (func(), error) {
	f, err := os.OpenFile(filepath.Join(paths.CertsDir(), "tls.lock"), os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open store tls lock: %w", err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("lock store tls state: %w", err)
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	}, nil
}

// apply saves the state, renders and writes the managed config files, and
// reloads the running store unless noReload.
func (c *storeTLSContext) apply(e storeOpsEnv, policy storeTLSNetPolicy, noReload bool) (storeTLSReload, error) {
	cfgs, err := renderManagedStoreConfigs(c.paths, c.bins.Zstd, c.osUser, c.state, policy)
	if err != nil {
		return storeTLSReload{}, err
	}
	var previous []storeManagedConfig
	for _, cfg := range cfgs {
		if raw, err := os.ReadFile(cfg.Path); err == nil {
			previous = append(previous, storeManagedConfig{Path: cfg.Path, Content: string(raw)})
		}
	}
	if err := saveStoreTLSState(c.paths, c.state); err != nil {
		return storeTLSReload{}, err
	}
	if _, err := writeManagedStoreConfigs(cfgs); err != nil {
		return storeTLSReload{}, err
	}
	if noReload {
		return storeTLSReload{ReloadSkippedHint: "not reloaded (--no-reload): run `systemctl --user reload " + storePostgresService + "`"}, nil
	}
	res, err := reloadStore(e.Ctx, c.bins, c.paths)
	if errors.Is(err, errStoreConfigRejected) {
		// Put back the files the server is running on, so the next restart
		// does not trip over ones it would refuse. tls.json stays saved, so
		// rerunning the command converges once the config error is fixed.
		if _, rerr := writeManagedStoreConfigs(previous); rerr != nil {
			return res, fmt.Errorf("%w; tls.json stays saved, and restoring the previous files also failed: %v (fix the cause and rerun the command to converge)", err, rerr)
		}
		return res, fmt.Errorf("%w; restored the previous postgresql.conf, pg_hba.conf and pg_ident.conf (tls.json stays saved; fix the cause and rerun the command to converge)", err)
	}
	return res, err
}

// writeCRL signs a CRL with the next number, persists tls.json before writing
// the CRL file (so neither recorded revocations nor the incremented CRL number
// can be lost if writing the CRL or apply later fails), and writes worker-ca.crl.
func (c *storeTLSContext) writeCRL(ca storeTLSCA, now time.Time) error {
	next := c.state.CRLNumber + 1
	crl, err := ca.signCRL(next, c.state.revoked(), now)
	if err != nil {
		return err
	}
	nextState := c.state
	nextState.CRLNumber = next
	if err := saveStoreTLSState(c.paths, nextState); err != nil {
		return err
	}
	c.state.CRLNumber = next
	return writeStorePrivateFile(filepath.Join(c.paths.CertsDir(), storeTLSCRLName), crl)
}

// ---------------------------------------------------------------------------
// enable
// ---------------------------------------------------------------------------

type storeTLSEnableOptions struct {
	Listen      []string
	ServerNames []string
	NoReload    bool
}

type storeTLSEnableResult struct {
	OK          bool           `json:"ok"`
	Listen      []string       `json:"listen"`
	ServerNames []string       `json:"server_names,omitempty"`
	CACreated   bool           `json:"ca_created"`
	CertsDir    string         `json:"certs_dir"`
	Reload      storeTLSReload `json:"reload"`
}

func storeTLSEnableCmd(e storeOpsEnv, args []string) error {
	var pf storePathFlags
	var listen, names stringListFlag
	var noReload, asJSON bool
	done, err := storeTLSFlags(e, "enable", args, func(fs *flag.FlagSet) {
		bindStorePathFlags(fs, &pf, e.Cfg.Store)
		fs.Var(&listen, "listen", "Tailnet IP address to listen on (repeatable or comma-separated; default: tailscale ip)")
		fs.Var(&names, "server-name", "DNS name clients may dial, such as the MagicDNS name (repeatable)")
		fs.BoolVar(&noReload, "no-reload", false, "write files without reloading the running store")
		fs.BoolVar(&asJSON, "json", false, "emit JSON output")
	})
	if done || err != nil {
		return err
	}
	e = e.withDefaults()
	res, err := storeTLSEnable(e, pf, storeTLSEnableOptions{Listen: listen, ServerNames: names, NoReload: noReload}, tailnetStorePolicy)
	return emitStoreTLS(e, asJSON, res, err, func(w io.Writer) {
		fmt.Fprintf(w, "remote worker hosts enabled: listen %s (TLS 1.3, client certificates -> qm_worker)\n", strings.Join(res.Listen, ", "))
		if res.CACreated {
			fmt.Fprintf(w, "  created the worker CA in %s\n", res.CertsDir)
		}
		printStoreTLSReload(w, res.Reload)
		fmt.Fprintln(w, "  boot: start tailscaled before the user session (or on Linux set net.ipv4.ip_nonlocal_bind=1; net.ipv6.ip_nonlocal_bind=1 for IPv6), or PostgreSQL exits if Tailnet is down at startup")
		fmt.Fprintln(w, "  next: quartermaster store tls issue --host <name> --out <dir>")
	})
}

// discoverTailnetListen asks tailscale for this machine's Tailnet addresses.
func discoverTailnetListen(e storeOpsEnv) ([]string, error) {
	bin, err := e.Platform.lookPath("tailscale")
	if err != nil {
		return nil, errors.New("tailscale is not on PATH: pass --listen with this machine's Tailnet address")
	}
	out, err := e.Platform.runCmd(e.Ctx, bin, "ip")
	if err != nil {
		return nil, fmt.Errorf("tailscale ip: %v: %s (pass --listen)", err, strings.TrimSpace(string(out)))
	}
	return strings.Fields(string(out)), nil
}

func storeTLSEnable(e storeOpsEnv, pf storePathFlags, opts storeTLSEnableOptions, policy storeTLSNetPolicy) (storeTLSEnableResult, error) {
	e = e.withDefaults()
	raw := opts.Listen
	if len(raw) == 0 {
		var err error
		if raw, err = discoverTailnetListen(e); err != nil {
			return storeTLSEnableResult{}, err
		}
	}
	listen, err := policy.parseListen(raw)
	if err != nil {
		return storeTLSEnableResult{}, err
	}
	var names []string
	for _, n := range opts.ServerNames {
		n = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(n)), ".")
		if err := validStoreTLSServerName(n); err != nil {
			return storeTLSEnableResult{}, err
		}
		if !slices.Contains(names, n) {
			names = append(names, n)
		}
	}
	c, err := openStoreTLSContext(e, pf)
	if err != nil {
		return storeTLSEnableResult{}, err
	}
	defer c.close()
	now := e.Now().UTC()
	certs := c.paths.CertsDir()

	ca, haveCA, err := loadStoreTLSCA(c.paths, c.uid)
	if err != nil {
		return storeTLSEnableResult{}, err
	}
	if !haveCA {
		var certPEM, keyPEM []byte
		if ca, certPEM, keyPEM, err = createStoreTLSCA(c.meta.InstallationID, now); err != nil {
			return storeTLSEnableResult{}, err
		}
		if err := writeStorePrivateFile(filepath.Join(certs, storeTLSCAKeyName), keyPEM); err != nil {
			return storeTLSEnableResult{}, err
		}
		if err := writeStorePrivateFile(filepath.Join(certs, storeTLSCACertName), certPEM); err != nil {
			return storeTLSEnableResult{}, err
		}
	}
	serverPEM, serverKeyPEM, err := ca.issueServer(listen, names, now)
	if err != nil {
		return storeTLSEnableResult{}, err
	}
	if err := writeStorePrivateFile(filepath.Join(certs, storeTLSServerKeyName), serverKeyPEM); err != nil {
		return storeTLSEnableResult{}, err
	}
	if err := writeStorePrivateFile(filepath.Join(certs, storeTLSServerCertName), serverPEM); err != nil {
		return storeTLSEnableResult{}, err
	}
	// Re-sign the CRL from the recorded revocations on every enable, so a
	// CRL that aged while remote hosts were disabled never comes back stale.
	if err := c.writeCRL(ca, now); err != nil {
		return storeTLSEnableResult{}, err
	}

	addrs := make([]string, len(listen))
	for i, a := range listen {
		addrs[i] = a.String()
	}
	c.state.Remote = &storeTLSRemote{Listen: addrs, ServerNames: names, EnabledAt: now}
	reload, err := c.apply(e, policy, opts.NoReload)
	res := storeTLSEnableResult{OK: err == nil, Listen: addrs, ServerNames: names, CACreated: !haveCA, CertsDir: certs, Reload: reload}
	return res, err
}

// ---------------------------------------------------------------------------
// issue
// ---------------------------------------------------------------------------

type storeTLSIssueOptions struct {
	Host     string
	Out      string
	CSR      string
	Days     int
	Server   string
	NoReload bool
}

type storeTLSIssueResult struct {
	OK       bool           `json:"ok"`
	Host     string         `json:"host"`
	CN       string         `json:"cn"`
	Serial   string         `json:"serial"`
	NotAfter time.Time      `json:"not_after"`
	Bundle   string         `json:"bundle"`
	Files    []string       `json:"files"`
	Reload   storeTLSReload `json:"reload"`
}

// storeTLSBundle is store.json in a host's bundle: where and how the host
// reaches the store.
type storeTLSBundle struct {
	Version        int       `json:"version"`
	Host           string    `json:"host"`
	CN             string    `json:"cn"`
	Server         string    `json:"server"`
	Port           int       `json:"port"`
	Database       string    `json:"database"`
	Role           string    `json:"role"`
	InstallationID string    `json:"installation_id"`
	Serial         string    `json:"serial"`
	NotAfter       time.Time `json:"not_after"`

	// addr is the Tailnet address remoteWorkerStoreConfig resolved Server to.
	addr netip.Addr
}

func storeTLSIssueCmd(e storeOpsEnv, args []string) error {
	var pf storePathFlags
	var o storeTLSIssueOptions
	var asJSON bool
	done, err := storeTLSFlags(e, "issue", args, func(fs *flag.FlagSet) {
		bindStorePathFlags(fs, &pf, e.Cfg.Store)
		fs.StringVar(&o.Host, "host", "", "the [hosts.<name>] host the certificate is for")
		fs.StringVar(&o.Out, "out", "", "new or empty directory to write the host's bundle into")
		fs.StringVar(&o.CSR, "csr", "", "PEM certificate request made on the host (its key stays there)")
		fs.IntVar(&o.Days, "days", storeTLSHostDefaultDays, "certificate lifetime in days")
		fs.StringVar(&o.Server, "server", "", "listen address or server name the host dials (default: the first listen address)")
		fs.BoolVar(&o.NoReload, "no-reload", false, "write files without reloading the running store")
		fs.BoolVar(&asJSON, "json", false, "emit JSON output")
	})
	if done || err != nil {
		return err
	}
	e = e.withDefaults()
	res, err := storeTLSIssue(e, pf, o, tailnetStorePolicy)
	return emitStoreTLS(e, asJSON, res, err, func(w io.Writer) {
		fmt.Fprintf(w, "issued %s (serial %s, until %s) into %s\n", res.CN, res.Serial, res.NotAfter.Format(time.DateOnly), res.Bundle)
		for _, f := range res.Files {
			fmt.Fprintf(w, "  wrote: %s\n", f)
		}
		printStoreTLSReload(w, res.Reload)
		fmt.Fprintf(w, "  next: copy the bundle to the host's secrets directory (mounted at %s), then run `quartermaster store tls check` there\n", storeTLSDefaultBundleDir)
	})
}

// prepareStoreTLSBundleDir makes dir a fresh 0700 directory, refusing one
// that already holds files so an existing bundle is never overwritten.
func prepareStoreTLSBundleDir(dir string, uid int) error {
	entries, err := os.ReadDir(dir)
	if err == nil && len(entries) > 0 {
		return fmt.Errorf("%s is not empty; issue into a new directory", dir)
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return ensureStorePrivateDir(dir, uid)
}

func storeTLSIssue(e storeOpsEnv, pf storePathFlags, o storeTLSIssueOptions, policy storeTLSNetPolicy) (storeTLSIssueResult, error) {
	e = e.withDefaults()
	host := strings.TrimSpace(o.Host)
	switch {
	case host == "":
		return storeTLSIssueResult{}, errors.New("--host is required")
	case !hostKeyRE.MatchString(host) || host == localHost:
		return storeTLSIssueResult{}, fmt.Errorf("--host %q is not a remote host name", host)
	case strings.TrimSpace(o.Out) == "":
		return storeTLSIssueResult{}, errors.New("--out is required")
	case o.Days < 1 || o.Days > storeTLSHostMaxDays:
		return storeTLSIssueResult{}, fmt.Errorf("--days %d must be between 1 and %d", o.Days, storeTLSHostMaxDays)
	}
	hc, ok := e.Cfg.Hosts[host]
	if !ok {
		return storeTLSIssueResult{}, fmt.Errorf("no [hosts.%s] in config.toml; add it with store_access = %q", host, storeAccessTailnetMTLS)
	}
	if !hc.enabled() {
		return storeTLSIssueResult{}, fmt.Errorf("hosts.%s is disabled (enabled = false); enable it before issuing a store certificate", host)
	}
	if got := e.Cfg.storeAccess(host); got != storeAccessTailnetMTLS {
		return storeTLSIssueResult{}, fmt.Errorf("hosts.%s: store_access = %q; set it to %q to give the host direct store access", host, got, storeAccessTailnetMTLS)
	}
	out, err := absStorePath(o.Out)
	if err != nil {
		return storeTLSIssueResult{}, err
	}
	c, err := openStoreTLSContext(e, pf)
	if err != nil {
		return storeTLSIssueResult{}, err
	}
	defer c.close()
	if c.state.Remote == nil {
		return storeTLSIssueResult{}, errors.New("remote worker hosts are not enabled: run `quartermaster store tls enable` first")
	}
	server := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(o.Server)), ".")
	if server == "" {
		server = c.state.Remote.Listen[0]
	} else if a, perr := netip.ParseAddr(server); perr == nil {
		server = a.Unmap().String()
	}
	if !slices.Contains(c.state.Remote.Listen, server) && !slices.Contains(c.state.Remote.ServerNames, server) {
		return storeTLSIssueResult{}, fmt.Errorf("--server %q is not one of the enabled listen addresses or server names (%s)", o.Server,
			strings.Join(append(slices.Clone(c.state.Remote.Listen), c.state.Remote.ServerNames...), ", "))
	}
	ca, ok, err := loadStoreTLSCA(c.paths, c.uid)
	if err != nil {
		return storeTLSIssueResult{}, err
	}
	if !ok {
		return storeTLSIssueResult{}, errors.New("no worker CA: run `quartermaster store tls enable` first")
	}

	var pub crypto.PublicKey
	var keyPEM []byte
	if o.CSR != "" {
		raw, err := os.ReadFile(o.CSR)
		if err != nil {
			return storeTLSIssueResult{}, err
		}
		if pub, err = publicKeyFromCSR(raw, host); err != nil {
			return storeTLSIssueResult{}, err
		}
	} else {
		key, err := newStoreTLSKey()
		if err != nil {
			return storeTLSIssueResult{}, err
		}
		if keyPEM, err = storeTLSKeyPEM(key); err != nil {
			return storeTLSIssueResult{}, err
		}
		pub = key.Public()
	}
	if err := prepareStoreTLSBundleDir(out, c.uid); err != nil {
		return storeTLSIssueResult{}, err
	}

	now := e.Now().UTC()
	cert, certPEM, err := ca.issueClient(host, pub, now, o.Days)
	if err != nil {
		return storeTLSIssueResult{}, err
	}
	issued := storeTLSIssued{
		Host:      host,
		CN:        storeHostCN(host),
		Serial:    cert.SerialNumber.String(),
		SHA256:    storeTLSFingerprint(cert.Raw),
		NotBefore: cert.NotBefore.UTC(),
		NotAfter:  cert.NotAfter.UTC(),
		IssuedAt:  now,
	}
	// Record the certificate before it leaves this machine, so nothing valid
	// is ever handed out that revoke cannot find.
	c.state.Certs = append(c.state.Certs, issued)
	reload, err := c.apply(e, policy, o.NoReload)
	res := storeTLSIssueResult{Host: host, CN: issued.CN, Serial: issued.Serial, NotAfter: issued.NotAfter, Bundle: out, Reload: reload}
	if err != nil {
		return res, err
	}

	meta, err := json.MarshalIndent(storeTLSBundle{
		Version:        storeTLSBundleVersion,
		Host:           host,
		CN:             issued.CN,
		Server:         server,
		Port:           c.paths.Port,
		Database:       c.paths.Database,
		Role:           postgres.RoleWorker,
		InstallationID: c.meta.InstallationID,
		Serial:         issued.Serial,
		NotAfter:       issued.NotAfter,
	}, "", "  ")
	if err != nil {
		return res, err
	}
	files := []storeManagedConfig{
		{Path: filepath.Join(out, storeTLSBundleCAName), Content: string(storeTLSPEM("CERTIFICATE", ca.Cert.Raw))},
		{Path: filepath.Join(out, storeTLSBundleCertName), Content: string(certPEM)},
		{Path: filepath.Join(out, storeTLSBundleMetaName), Content: string(meta) + "\n"},
	}
	if keyPEM != nil {
		files = append(files, storeManagedConfig{Path: filepath.Join(out, storeTLSBundleKeyName), Content: string(keyPEM)})
	}
	written, err := writeManagedStoreConfigs(files)
	res.Files = written
	res.OK = err == nil
	return res, err
}

// ---------------------------------------------------------------------------
// revoke and refresh-crl
// ---------------------------------------------------------------------------

type storeTLSRevokeResult struct {
	OK        bool           `json:"ok"`
	Host      string         `json:"host"`
	Revoked   []string       `json:"revoked"`
	CRLNumber int64          `json:"crl_number"`
	Mapped    bool           `json:"still_mapped"`
	Reload    storeTLSReload `json:"reload"`
}

func storeTLSRevokeCmd(e storeOpsEnv, args []string) error {
	var pf storePathFlags
	var host, serial string
	var noReload, asJSON bool
	done, err := storeTLSFlags(e, "revoke", args, func(fs *flag.FlagSet) {
		bindStorePathFlags(fs, &pf, e.Cfg.Store)
		fs.StringVar(&host, "host", "", "the host whose certificates to revoke")
		fs.StringVar(&serial, "serial", "", "revoke only this certificate (decimal serial, from status)")
		fs.BoolVar(&noReload, "no-reload", false, "write files without reloading the running store")
		fs.BoolVar(&asJSON, "json", false, "emit JSON output")
	})
	if done || err != nil {
		return err
	}
	e = e.withDefaults()
	res, err := storeTLSRevoke(e, pf, host, serial, noReload, tailnetStorePolicy)
	return emitStoreTLS(e, asJSON, res, err, func(w io.Writer) {
		if len(res.Revoked) == 0 {
			fmt.Fprintf(w, "%s had nothing left to revoke; rewrote CRL %d and the mappings\n", res.Host, res.CRLNumber)
		} else {
			fmt.Fprintf(w, "revoked %s serial(s) %s (CRL %d)\n", storeHostCN(res.Host), strings.Join(res.Revoked, ", "), res.CRLNumber)
		}
		if !res.Mapped {
			fmt.Fprintf(w, "  removed %s from pg_ident.conf\n", storeHostCN(res.Host))
		}
		printStoreTLSReload(w, res.Reload)
	})
}

// storeTLSRevoke revokes host's certificates (or the one with serial). It
// is idempotent: run again, it re-signs the CRL and re-renders the mappings
// from the recorded state, converging after any partial failure.
func storeTLSRevoke(e storeOpsEnv, pf storePathFlags, host, serial string, noReload bool, policy storeTLSNetPolicy) (storeTLSRevokeResult, error) {
	e = e.withDefaults()
	host = strings.TrimSpace(host)
	serial = strings.TrimSpace(serial)
	if !hostKeyRE.MatchString(host) || host == localHost {
		return storeTLSRevokeResult{}, fmt.Errorf("--host %q is not a remote host name", host)
	}
	if serial != "" && !storeTLSSerialRE.MatchString(serial) {
		return storeTLSRevokeResult{}, fmt.Errorf("--serial %q is not a decimal certificate serial", serial)
	}
	c, err := openStoreTLSContext(e, pf)
	if err != nil {
		return storeTLSRevokeResult{}, err
	}
	defer c.close()
	ca, ok, err := loadStoreTLSCA(c.paths, c.uid)
	if err != nil {
		return storeTLSRevokeResult{}, err
	}
	if !ok {
		return storeTLSRevokeResult{}, errors.New("no worker CA: nothing was ever issued")
	}
	now := e.Now().UTC()
	res := storeTLSRevokeResult{Host: host}
	if res.Revoked, err = c.state.markRevoked(host, serial, now); err != nil {
		return res, err
	}
	// writeCRL persists both the recorded revocation and the incremented CRL
	// number to tls.json before writing the CRL file.
	if err := c.writeCRL(ca, now); err != nil {
		return res, err
	}
	res.CRLNumber = c.state.CRLNumber
	res.Mapped = slices.Contains(c.state.mappedHosts(), host)
	if res.Reload, err = c.apply(e, policy, noReload); err != nil {
		return res, err
	}
	if res.Reload.Reloaded {
		var revoked []string
		for _, cert := range c.state.Certs {
			if cert.Host == host && cert.RevokedAt != nil {
				revoked = append(revoked, cert.Serial)
			}
		}
		// Serials are validated decimal digits, safe to inline.
		if res.Reload.SessionsEnded, err = endStoreSessions(e.Ctx, c.bins, c.paths, "s.ssl AND s.client_serial IN ("+strings.Join(revoked, ",")+")"); err != nil {
			return res, err
		}
	}
	res.OK = true
	return res, nil
}

// markRevoked marks host's unrevoked certificates (or the one with serial)
// revoked at now and returns their serials. It fails when host never held a
// matching certificate.
func (st *storeTLSState) markRevoked(host, serial string, now time.Time) ([]string, error) {
	var revoked []string
	known := false
	for i := range st.Certs {
		cert := &st.Certs[i]
		if cert.Host != host || (serial != "" && cert.Serial != serial) {
			continue
		}
		known = true
		if cert.RevokedAt == nil {
			at := now
			cert.RevokedAt = &at
			revoked = append(revoked, cert.Serial)
		}
	}
	switch {
	case known:
		return revoked, nil
	case serial != "":
		return nil, fmt.Errorf("no certificate %s for host %s", serial, host)
	default:
		return nil, fmt.Errorf("no certificate was ever issued for host %s", host)
	}
}

type storeTLSRefreshResult struct {
	OK         bool           `json:"ok"`
	CRLNumber  int64          `json:"crl_number"`
	NextUpdate time.Time      `json:"next_update"`
	Reload     storeTLSReload `json:"reload"`
}

func storeTLSRefreshCRLCmd(e storeOpsEnv, args []string) error {
	var pf storePathFlags
	var noReload, asJSON bool
	done, err := storeTLSFlags(e, "refresh-crl", args, func(fs *flag.FlagSet) {
		bindStorePathFlags(fs, &pf, e.Cfg.Store)
		fs.BoolVar(&noReload, "no-reload", false, "write files without reloading the running store")
		fs.BoolVar(&asJSON, "json", false, "emit JSON output")
	})
	if done || err != nil {
		return err
	}
	e = e.withDefaults()
	res, err := storeTLSRefreshCRL(e, pf, noReload, tailnetStorePolicy)
	return emitStoreTLS(e, asJSON, res, err, func(w io.Writer) {
		fmt.Fprintf(w, "re-signed CRL %d, valid until %s\n", res.CRLNumber, res.NextUpdate.Format(time.DateOnly))
		printStoreTLSReload(w, res.Reload)
	})
}

func storeTLSRefreshCRL(e storeOpsEnv, pf storePathFlags, noReload bool, policy storeTLSNetPolicy) (storeTLSRefreshResult, error) {
	e = e.withDefaults()
	c, err := openStoreTLSContext(e, pf)
	if err != nil {
		return storeTLSRefreshResult{}, err
	}
	defer c.close()
	ca, ok, err := loadStoreTLSCA(c.paths, c.uid)
	if err != nil {
		return storeTLSRefreshResult{}, err
	}
	if !ok {
		return storeTLSRefreshResult{}, errors.New("no worker CA: run `quartermaster store tls enable` first")
	}
	now := e.Now().UTC()
	if err := c.writeCRL(ca, now); err != nil {
		return storeTLSRefreshResult{}, err
	}
	res := storeTLSRefreshResult{CRLNumber: c.state.CRLNumber, NextUpdate: now.Add(storeTLSCRLValidity)}
	res.Reload, err = c.apply(e, policy, noReload)
	res.OK = err == nil
	return res, err
}

// ---------------------------------------------------------------------------
// disable
// ---------------------------------------------------------------------------

type storeTLSDisableResult struct {
	OK     bool           `json:"ok"`
	Reload storeTLSReload `json:"reload"`
}

func storeTLSDisableCmd(e storeOpsEnv, args []string) error {
	var pf storePathFlags
	var noReload, asJSON bool
	done, err := storeTLSFlags(e, "disable", args, func(fs *flag.FlagSet) {
		bindStorePathFlags(fs, &pf, e.Cfg.Store)
		fs.BoolVar(&noReload, "no-reload", false, "write files without reloading the running store")
		fs.BoolVar(&asJSON, "json", false, "emit JSON output")
	})
	if done || err != nil {
		return err
	}
	e = e.withDefaults()
	res, err := storeTLSDisable(e, pf, noReload, tailnetStorePolicy)
	return emitStoreTLS(e, asJSON, res, err, func(w io.Writer) {
		fmt.Fprintln(w, "remote worker hosts disabled: local Unix socket only")
		printStoreTLSReload(w, res.Reload)
	})
}

// storeTLSDisable goes back to local-only: pg_hba.conf loses its hostssl
// rules at once, live TCP sessions end, and the listen addresses go at the
// next restart. The CA and issued certificates stay for a later enable.
func storeTLSDisable(e storeOpsEnv, pf storePathFlags, noReload bool, policy storeTLSNetPolicy) (storeTLSDisableResult, error) {
	e = e.withDefaults()
	c, err := openStoreTLSContext(e, pf)
	if err != nil {
		return storeTLSDisableResult{}, err
	}
	defer c.close()
	c.state.Remote = nil
	var res storeTLSDisableResult
	if res.Reload, err = c.apply(e, policy, noReload); err != nil {
		return res, err
	}
	if res.Reload.Reloaded {
		n, err := endStoreSessions(e.Ctx, c.bins, c.paths, "a.client_addr IS NOT NULL")
		if err != nil {
			return res, err
		}
		res.Reload.SessionsEnded = n
	}
	res.OK = true
	return res, nil
}

// ---------------------------------------------------------------------------
// status
// ---------------------------------------------------------------------------

type storeTLSCertView struct {
	Subject  string    `json:"subject"`
	NotAfter time.Time `json:"not_after"`
	IPs      []string  `json:"ips,omitempty"`
	DNSNames []string  `json:"dns_names,omitempty"`
}

type storeTLSStatusResult struct {
	OK            bool              `json:"ok"`
	Enabled       bool              `json:"enabled"`
	Remote        *storeTLSRemote   `json:"remote,omitempty"`
	CA            *storeTLSCertView `json:"ca,omitempty"`
	Server        *storeTLSCertView `json:"server,omitempty"`
	CRLNumber     int64             `json:"crl_number,omitempty"`
	CRLNextUpdate *time.Time        `json:"crl_next_update,omitempty"`
	Certs         []storeTLSIssued  `json:"certs,omitempty"`
	Warnings      []string          `json:"warnings,omitempty"`
}

func storeTLSStatusCmd(e storeOpsEnv, args []string) error {
	var pf storePathFlags
	var asJSON bool
	done, err := storeTLSFlags(e, "status", args, func(fs *flag.FlagSet) {
		bindStorePathFlags(fs, &pf, e.Cfg.Store)
		fs.BoolVar(&asJSON, "json", false, "emit JSON output")
	})
	if done || err != nil {
		return err
	}
	e = e.withDefaults()
	res, err := storeTLSStatus(e, pf)
	return emitStoreTLS(e, asJSON, res, err, func(w io.Writer) {
		if res.Enabled {
			fmt.Fprintf(w, "remote worker hosts: enabled, listen %s", strings.Join(res.Remote.Listen, ", "))
			if len(res.Remote.ServerNames) > 0 {
				fmt.Fprintf(w, " (%s)", strings.Join(res.Remote.ServerNames, ", "))
			}
			fmt.Fprintln(w)
		} else {
			fmt.Fprintln(w, "remote worker hosts: disabled (local Unix socket only)")
		}
		if res.CA != nil {
			fmt.Fprintf(w, "  worker CA:   until %s\n", res.CA.NotAfter.Format(time.DateOnly))
		}
		if res.Server != nil {
			fmt.Fprintf(w, "  server cert: until %s for %s\n", res.Server.NotAfter.Format(time.DateOnly), strings.Join(append(slices.Clone(res.Server.IPs), res.Server.DNSNames...), ", "))
		}
		if res.CRLNextUpdate != nil {
			fmt.Fprintf(w, "  CRL %d:      until %s\n", res.CRLNumber, res.CRLNextUpdate.Format(time.DateOnly))
		}
		for _, c := range res.Certs {
			state := "active until " + c.NotAfter.Format(time.DateOnly)
			if c.RevokedAt != nil {
				state = "revoked " + c.RevokedAt.Format(time.DateOnly)
			}
			fmt.Fprintf(w, "  %-20s serial %s %s\n", c.CN, c.Serial, state)
		}
		for _, warn := range res.Warnings {
			fmt.Fprintln(w, "  warning: "+warn)
		}
	})
}

func storeTLSCertViewOf(path string) (*storeTLSCertView, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	cert, err := parseStoreTLSCertPEM(raw, path)
	if err != nil {
		return nil, err
	}
	v := &storeTLSCertView{Subject: cert.Subject.String(), NotAfter: cert.NotAfter.UTC(), DNSNames: cert.DNSNames}
	for _, ip := range cert.IPAddresses {
		v.IPs = append(v.IPs, ip.String())
	}
	return v, nil
}

func storeTLSStatus(e storeOpsEnv, pf storePathFlags) (storeTLSStatusResult, error) {
	e = e.withDefaults()
	bins, err := resolveStoreBinaries(e.Ctx, e.Platform, "")
	if err != nil {
		return storeTLSStatusResult{}, err
	}
	paths, err := resolveStorePathsOn(e.Platform, pf, bins.Major)
	if err != nil {
		return storeTLSStatusResult{}, err
	}
	st, _, err := loadStoreTLSState(paths)
	if err != nil {
		return storeTLSStatusResult{}, err
	}
	now := e.Now().UTC()
	res := storeTLSStatusResult{OK: true, Enabled: st.Remote != nil, Remote: st.Remote, Certs: st.Certs}
	res.Warnings = storeTLSFileProblems(paths, e.Platform.getuid(), st, now)
	if v, err := storeTLSCertViewOf(filepath.Join(paths.CertsDir(), storeTLSCACertName)); err == nil {
		res.CA = v
	}
	if v, err := storeTLSCertViewOf(filepath.Join(paths.CertsDir(), storeTLSServerCertName)); err == nil {
		res.Server = v
	}
	if crl, err := readStoreTLSCRL(paths); err == nil {
		res.CRLNumber = crl.Number.Int64()
		next := crl.NextUpdate.UTC()
		res.CRLNextUpdate = &next
	}
	res.Warnings = append(res.Warnings, storeTLSHostProblems(e.Cfg, st, now)...)
	return res, nil
}

func readStoreTLSCRL(paths storePaths) (*x509.RevocationList, error) {
	path := filepath.Join(paths.CertsDir(), storeTLSCRLName)
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	block, _ := pem.Decode(raw)
	if block == nil || block.Type != "X509 CRL" {
		return nil, fmt.Errorf("%s: no PEM X509 CRL block", path)
	}
	return x509.ParseRevocationList(block.Bytes)
}

// storeTLSFileProblems checks the CA, server certificate and CRL on disk
// against each other and the clock. Nothing is wrong when remote hosts were
// never enabled.
func storeTLSFileProblems(paths storePaths, uid int, st storeTLSState, now time.Time) []string {
	ca, ok, err := loadStoreTLSCA(paths, uid)
	if err != nil {
		return []string{err.Error()}
	}
	if !ok {
		if st.Remote != nil {
			return []string{"remote worker hosts are enabled but there is no worker CA"}
		}
		return nil
	}
	if st.Remote == nil {
		// Disabled: nothing listens, so an aging CRL is not a problem; the
		// next enable re-signs it.
		return nil
	}
	var out []string
	if ca.Cert.NotAfter.Before(now.Add(storeTLSRenewWithin)) {
		out = append(out, fmt.Sprintf("worker CA expires %s", ca.Cert.NotAfter.Format(time.DateOnly)))
	}
	crl, err := readStoreTLSCRL(paths)
	switch {
	case err != nil:
		out = append(out, "CRL: "+err.Error())
	case crl.CheckSignatureFrom(ca.Cert) != nil:
		out = append(out, "CRL is not signed by the worker CA")
	case crl.NextUpdate.Before(now):
		out = append(out, fmt.Sprintf("CRL expired %s: the store refuses every client certificate until `quartermaster store tls refresh-crl`", crl.NextUpdate.Format(time.DateOnly)))
	case crl.NextUpdate.Before(now.Add(storeTLSRenewWithin)):
		out = append(out, fmt.Sprintf("CRL expires %s: run `quartermaster store tls refresh-crl`", crl.NextUpdate.Format(time.DateOnly)))
	default:
		listed := map[string]bool{}
		for _, r := range crl.RevokedCertificateEntries {
			listed[r.SerialNumber.String()] = true
		}
		for _, c := range st.revoked() {
			if !listed[c.Serial] {
				out = append(out, fmt.Sprintf("revoked certificate %s (%s) is missing from the CRL: run `quartermaster store tls refresh-crl`", c.Serial, c.CN))
			}
		}
	}
	raw, err := os.ReadFile(filepath.Join(paths.CertsDir(), storeTLSServerCertName))
	if err != nil {
		return append(out, "server certificate: "+err.Error())
	}
	server, err := parseStoreTLSCertPEM(raw, storeTLSServerCertName)
	if err != nil {
		return append(out, err.Error())
	}
	if _, err := server.Verify(x509.VerifyOptions{Roots: storeTLSPool(ca.Cert), CurrentTime: now, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}); err != nil {
		out = append(out, "server certificate: "+err.Error())
	} else if server.NotAfter.Before(now.Add(storeTLSRenewWithin)) {
		out = append(out, fmt.Sprintf("server certificate expires %s: run `quartermaster store tls enable` again", server.NotAfter.Format(time.DateOnly)))
	}
	for _, l := range st.Remote.Listen {
		if err := server.VerifyHostname(l); err != nil {
			out = append(out, fmt.Sprintf("server certificate does not cover listen address %s", l))
		}
	}
	if err := checkStorePrivateFile(filepath.Join(paths.CertsDir(), storeTLSServerKeyName), uid); err != nil {
		out = append(out, "server key: "+err.Error())
	}
	return out
}

// storeTLSHostProblems cross-checks issued certificates against the host
// registry: a host set to tailnet-mtls without a certificate, and, worse,
// a live certificate for a host that no longer should have one.
func storeTLSHostProblems(cfg Config, st storeTLSState, now time.Time) []string {
	var out []string
	for _, h := range st.mappedHosts() {
		hc, ok := cfg.Hosts[h]
		switch {
		case !ok:
			out = append(out, fmt.Sprintf("%s holds an unrevoked certificate but hosts.%s is not store_access = %q: `quartermaster store tls revoke --host %s`", storeHostCN(h), h, storeAccessTailnetMTLS, h))
		case !hc.enabled():
			out = append(out, fmt.Sprintf("%s holds an unrevoked certificate but hosts.%s is disabled: `quartermaster store tls revoke --host %s`", storeHostCN(h), h, h))
		case cfg.storeAccess(h) != storeAccessTailnetMTLS:
			out = append(out, fmt.Sprintf("%s holds an unrevoked certificate but hosts.%s is not store_access = %q: `quartermaster store tls revoke --host %s`", storeHostCN(h), h, storeAccessTailnetMTLS, h))
		}
	}
	for _, h := range cfg.tailnetStoreHosts() {
		active := false
		for _, c := range st.Certs {
			if c.Host == h && c.RevokedAt == nil && now.Before(c.NotAfter) {
				active = true
				if c.NotAfter.Before(now.Add(storeTLSRenewWithin)) {
					out = append(out, fmt.Sprintf("%s certificate %s expires %s", c.CN, c.Serial, c.NotAfter.Format(time.DateOnly)))
				}
			}
		}
		if !active {
			out = append(out, fmt.Sprintf("hosts.%s is store_access = %q but holds no valid certificate: `quartermaster store tls issue --host %s --out <dir>`", h, storeAccessTailnetMTLS, h))
		}
	}
	return out
}

// checkStoreRemoteTLSFiles adds doctor's remote_tls check when remote worker
// hosts were ever set up (tls.json exists) and returns the recorded state
// for evaluateStoreRemoteListen. A store without tls.json gets no check.
func checkStoreRemoteTLSFiles(report *storeDoctorReport, paths storePaths, uid int, now time.Time) (storeTLSState, error) {
	add := func(ok bool, detail string) {
		report.Checks = append(report.Checks, storeCheckResult{Name: "remote_tls", OK: ok, Detail: detail})
	}
	st, ok, err := loadStoreTLSState(paths)
	if err != nil {
		add(false, err.Error())
		return st, err
	}
	if !ok {
		return st, nil
	}
	if err := checkStorePrivateFile(storeTLSStatePath(paths), uid); err != nil {
		add(false, err.Error())
		return st, nil
	}
	if problems := storeTLSFileProblems(paths, uid, st, now); len(problems) > 0 {
		add(false, strings.Join(problems, "; "))
		return st, nil
	}
	if st.Remote == nil {
		add(true, "remote worker hosts disabled (local Unix socket only)")
	} else {
		add(true, fmt.Sprintf("worker CA, server certificate and CRL valid for %s; %d host(s) mapped to %s", strings.Join(st.Remote.Listen, ", "), len(st.mappedHosts()), postgres.RoleWorker))
	}
	return st, nil
}

// evaluateStoreRemoteListen checks the live server against RFC §2.4: with
// remote hosts disabled it listens on no TCP address; enabled, only on the
// recorded Tailnet addresses, with TLS on and TLS 1.3 the minimum.
func evaluateStoreRemoteListen(snap storeDurabilitySnapshot, st storeTLSState, policy storeTLSNetPolicy) []storeCheckResult {
	check := func(ok bool, detail string) []storeCheckResult {
		return []storeCheckResult{{Name: "remote_listen", OK: ok, Detail: detail}}
	}
	var live []string
	for tok := range strings.SplitSeq(snap.ListenAddresses, ",") {
		if tok = strings.TrimSpace(tok); tok != "" {
			live = append(live, tok)
		}
	}
	if len(live) == 0 {
		if st.Remote != nil {
			return check(true, "remote worker hosts enabled but the store has not been restarted to listen on "+strings.Join(st.Remote.Listen, ", "))
		}
		return nil
	}
	if st.Remote == nil {
		return check(false, fmt.Sprintf("listen_addresses=%q but remote worker hosts are not enabled (quartermaster store tls enable, or restart after disable)", snap.ListenAddresses))
	}
	for _, l := range live {
		a, err := netip.ParseAddr(l)
		if err != nil || !policy.contains(a) {
			return check(false, fmt.Sprintf("listen address %q is not a %s address", l, policy.describe()))
		}
		if !slices.Contains(st.Remote.Listen, a.Unmap().String()) {
			return check(false, fmt.Sprintf("listen address %s is not one store tls enabled (%s); restart the store", a, strings.Join(st.Remote.Listen, ", ")))
		}
	}
	if snap.SSL != "on" || (snap.SSLMinProtocol != "" && snap.SSLMinProtocol != "TLSv1.3") {
		return check(false, fmt.Sprintf("listening on %s with ssl=%q ssl_min_protocol_version=%q (require on, TLSv1.3)", snap.ListenAddresses, snap.SSL, snap.SSLMinProtocol))
	}
	if snap.SSLMinProtocol == "" {
		// Like data_directory, only superusers and pg_read_all_settings see it.
		return check(true, fmt.Sprintf("Tailnet only (%s), ssl on; role %q cannot see ssl_min_protocol_version", snap.ListenAddresses, snap.CurrentUser))
	}
	return check(true, fmt.Sprintf("Tailnet only (%s), TLS 1.3 with client certificates", snap.ListenAddresses))
}

func storeTLSPool(certs ...*x509.Certificate) *x509.CertPool {
	pool := x509.NewCertPool()
	for _, c := range certs {
		pool.AddCert(c)
	}
	return pool
}

// ---------------------------------------------------------------------------
// check: the worker host's side
// ---------------------------------------------------------------------------

type storeTLSCheckResult struct {
	OK             bool   `json:"ok"`
	Host           string `json:"host"`
	Server         string `json:"server"`
	Address        string `json:"address"`
	Role           string `json:"role"`
	TLSVersion     string `json:"tls_version"`
	ClientDN       string `json:"client_dn"`
	InstallationID string `json:"installation_id"`
}

func storeTLSCheckCmd(e storeOpsEnv, args []string) error {
	var dir string
	var asJSON bool
	done, err := storeTLSFlags(e, "check", args, func(fs *flag.FlagSet) {
		fs.StringVar(&dir, "bundle", storeTLSDefaultBundleDir, "the host's bundle directory from store tls issue")
		fs.BoolVar(&asJSON, "json", false, "emit JSON output")
	})
	if done || err != nil {
		return err
	}
	e = e.withDefaults()
	res, err := storeTLSCheck(e, dir, tailnetStorePolicy, nil)
	return emitStoreTLS(e, asJSON, res, err, func(w io.Writer) {
		fmt.Fprintf(w, "connected to %s (%s) as %s over %s with %s; store %s\n", res.Server, res.Address, res.Role, res.TLSVersion, res.ClientDN, res.InstallationID)
	})
}

// storeTLSResolver looks up a server name; nil means the system resolver.
type storeTLSResolver func(ctx context.Context, host string) ([]netip.Addr, error)

// remoteWorkerStoreConfig turns a host's bundle into the postgres.Config a
// remote worker connects with: qm_worker over TLS 1.3 only, presenting the
// host's certificate, trusting only the worker CA, and verifying the
// server's name. It dials only addresses inside policy, resolving a server
// name itself so a name that points elsewhere is refused before any packet
// is sent.
func remoteWorkerStoreConfig(ctx context.Context, dir string, uid int, policy storeTLSNetPolicy, resolve storeTLSResolver) (postgres.Config, storeTLSBundle, error) {
	var b storeTLSBundle
	raw, err := os.ReadFile(filepath.Join(dir, storeTLSBundleMetaName))
	if err != nil {
		return postgres.Config{}, b, err
	}
	if err := json.Unmarshal(raw, &b); err != nil {
		return postgres.Config{}, b, fmt.Errorf("parse %s: %w", storeTLSBundleMetaName, err)
	}
	switch {
	case b.Version != storeTLSBundleVersion:
		return postgres.Config{}, b, fmt.Errorf("bundle version %d, want %d", b.Version, storeTLSBundleVersion)
	case !hostKeyRE.MatchString(b.Host) || b.Host == localHost || b.CN != storeHostCN(b.Host):
		return postgres.Config{}, b, fmt.Errorf("bundle host %q / cn %q is invalid", b.Host, b.CN)
	case b.Role != postgres.RoleWorker:
		return postgres.Config{}, b, fmt.Errorf("bundle role %q: remote hosts connect only as %s", b.Role, postgres.RoleWorker)
	case b.Port < 1 || b.Port > 65535:
		return postgres.Config{}, b, fmt.Errorf("bundle port %d is invalid", b.Port)
	case !storeDBNameRE.MatchString(b.Database):
		return postgres.Config{}, b, fmt.Errorf("bundle database %q is invalid", b.Database)
	case strings.TrimSpace(b.InstallationID) == "":
		return postgres.Config{}, b, errors.New("bundle has no installation_id")
	}

	keyPath := filepath.Join(dir, storeTLSBundleKeyName)
	if err := checkStorePrivateFile(keyPath, uid); err != nil {
		return postgres.Config{}, b, fmt.Errorf("client key: %w", err)
	}
	pair, err := tls.LoadX509KeyPair(filepath.Join(dir, storeTLSBundleCertName), keyPath)
	if err != nil {
		return postgres.Config{}, b, fmt.Errorf("client certificate: %w", err)
	}
	leaf := pair.Leaf
	if leaf.Subject.CommonName != b.CN {
		return postgres.Config{}, b, fmt.Errorf("client certificate CN %q != bundle cn %q", leaf.Subject.CommonName, b.CN)
	}
	caRaw, err := os.ReadFile(filepath.Join(dir, storeTLSBundleCAName))
	if err != nil {
		return postgres.Config{}, b, err
	}
	caCert, err := parseStoreTLSCertPEM(caRaw, storeTLSBundleCAName)
	if err != nil {
		return postgres.Config{}, b, err
	}
	if !caCert.IsCA {
		return postgres.Config{}, b, errors.New("ca.crt is not a CA certificate")
	}
	roots := storeTLSPool(caCert)
	if _, err := leaf.Verify(x509.VerifyOptions{Roots: roots, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}); err != nil {
		return postgres.Config{}, b, fmt.Errorf("client certificate: %w", err)
	}

	addr, err := resolveStoreTLSServer(ctx, b.Server, policy, resolve)
	if err != nil {
		return postgres.Config{}, b, err
	}
	b.addr = addr
	return postgres.Config{
		ConnString: remoteWorkerConnString(addr, b.Port, b.Database, postgres.RoleWorker, "quartermaster-remote-"+b.Host),
		TLSConfig: &tls.Config{
			MinVersion:   tls.VersionTLS13,
			MaxVersion:   tls.VersionTLS13,
			Certificates: []tls.Certificate{pair},
			RootCAs:      roots,
			ServerName:   b.Server,
		},
		ExpectedInstallationID: b.InstallationID,
		MaxConns:               4,
	}, b, nil
}

// remoteWorkerConnString pins every libpq setting a remote worker's
// connection uses, so no ambient PG* variable, service or password file can
// redirect or weaken it. TLS itself comes from postgres.Config.TLSConfig
// (sslmode=disable only stops pgx deriving its own from PGSSL* settings);
// sslcertmode=require sends the host certificate and fails unless the
// server asked for it, and require_auth=none refuses any password exchange.
func remoteWorkerConnString(addr netip.Addr, port int, database, role, appName string) string {
	return strings.Join([]string{
		"host=" + pgConnQuote(addr.String()),
		"port=" + strconv.Itoa(port),
		"dbname=" + pgConnQuote(database),
		"user=" + pgConnQuote(role),
		"password=''",
		"passfile=''",
		"sslmode=disable",
		"sslcertmode=require",
		"sslrootcert=''",
		"sslcert=''",
		"sslkey=''",
		"sslpassword=''",
		"sslnegotiation=postgres",
		"require_auth=none",
		"options=''",
		"timezone='UTC'",
		"target_session_attrs=any",
		"min_protocol_version=3.0",
		"max_protocol_version=3.0",
		"connect_timeout=5",
		"application_name=" + pgConnQuote(appName),
	}, " ")
}

// pgConnQuote formats v as a libpq single-quoted keyword value.
func pgConnQuote(v string) string {
	return "'" + strings.NewReplacer(`\`, `\\`, `'`, `\'`).Replace(v) + "'"
}

func resolveStoreTLSServer(ctx context.Context, server string, policy storeTLSNetPolicy, resolve storeTLSResolver) (netip.Addr, error) {
	if a, err := netip.ParseAddr(server); err == nil {
		a = a.Unmap()
		if !policy.contains(a) {
			return netip.Addr{}, fmt.Errorf("store address %s is outside %s", a, policy.describe())
		}
		return a, nil
	}
	if err := validStoreTLSServerName(server); err != nil {
		return netip.Addr{}, err
	}
	if resolve == nil {
		resolve = func(ctx context.Context, host string) ([]netip.Addr, error) {
			return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		}
	}
	addrs, err := resolve(ctx, server)
	if err != nil {
		return netip.Addr{}, fmt.Errorf("resolve %s: %w", server, err)
	}
	if len(addrs) == 0 {
		return netip.Addr{}, fmt.Errorf("resolve %s: no addresses", server)
	}
	for _, a := range addrs {
		if !policy.contains(a.Unmap()) {
			return netip.Addr{}, fmt.Errorf("%s resolves to %s, outside %s", server, a, policy.describe())
		}
	}
	return addrs[0].Unmap(), nil
}

func storeTLSCheck(e storeOpsEnv, dir string, policy storeTLSNetPolicy, resolve storeTLSResolver) (storeTLSCheckResult, error) {
	e = e.withDefaults()
	ctx, cancel := context.WithTimeout(e.Ctx, 20*time.Second)
	defer cancel()
	cfg, b, err := remoteWorkerStoreConfig(ctx, dir, e.Platform.getuid(), policy, resolve)
	if err != nil {
		return storeTLSCheckResult{}, err
	}
	db, err := postgres.Open(ctx, cfg)
	if err != nil {
		return storeTLSCheckResult{}, err
	}
	defer db.Close()
	res := storeTLSCheckResult{Host: b.Host, Server: b.Server, Address: net.JoinHostPort(b.addr.String(), strconv.Itoa(b.Port))}
	var ssl bool
	if err := db.Pool().QueryRow(ctx, `
SELECT current_user::text, s.ssl, coalesce(s.version, ''), coalesce(s.client_dn, '')
FROM pg_stat_ssl s WHERE s.pid = pg_backend_pid()`).Scan(&res.Role, &ssl, &res.TLSVersion, &res.ClientDN); err != nil {
		return res, err
	}
	switch {
	case res.Role != postgres.RoleWorker:
		return res, fmt.Errorf("connected as %q, want %s", res.Role, postgres.RoleWorker)
	case !ssl || res.TLSVersion != "TLSv1.3":
		return res, fmt.Errorf("connection is not TLS 1.3 (ssl=%v version=%q)", ssl, res.TLSVersion)
	}
	res.InstallationID = db.Durability().InstallationID
	if res.InstallationID == "" {
		res.InstallationID = b.InstallationID
	}
	res.OK = true
	return res, nil
}
