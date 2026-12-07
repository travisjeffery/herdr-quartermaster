package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"time"
)

// Minimal pure-Go MySQL protocol 41 wire client for querying and executing
// transactions against a Dolt SQL server (dolt sql-server) without adding
// external dependencies to go.mod. Supports TCP and Unix sockets, optional TLS,
// mysql_native_password and caching_sha2_password authentication, COM_QUERY
// text resultsets, OK/ERR exec responses, and BEGIN/COMMIT/ROLLBACK transactions.

const (
	mysqlMaxPacketLen = 0xffffff
	mysqlCharsetUTF84 = 45 // utf8mb4_general_ci

	mysqlClientLongPassword     uint32 = 1 << 0
	mysqlClientProtocol41       uint32 = 1 << 9
	mysqlClientConnectWithDB    uint32 = 1 << 3
	mysqlClientSSL              uint32 = 1 << 11
	mysqlClientTransactions     uint32 = 1 << 13
	mysqlClientSecureConnection uint32 = 1 << 15
	mysqlClientPluginAuth       uint32 = 1 << 19
	mysqlClientPluginAuthLenenc uint32 = 1 << 21
	mysqlClientDeprecateEOF     uint32 = 1 << 24

	mysqlComQuit  byte = 0x01
	mysqlComQuery byte = 0x03
)

type mysqlConnConfig struct {
	Host     string
	Port     int
	Socket   string
	User     string
	Password string
	Database string
	TLS      bool
}

type mysqlField struct {
	valid bool
	val   string
}

type mysqlConn struct {
	conn            net.Conn
	br              *bufio.Reader
	seq             byte
	caps            uint32
	secureTransport bool
}

func dialMySQL(ctx context.Context, cfg mysqlConnConfig) (*mysqlConn, error) {
	dialer := &net.Dialer{Timeout: 3 * time.Second}
	var (
		rawConn net.Conn
		err     error
		secure  bool
	)
	if cfg.Socket != "" {
		rawConn, err = dialer.DialContext(ctx, "unix", cfg.Socket)
		secure = true
	} else {
		host := cfg.Host
		if host == "" {
			host = "127.0.0.1"
		}
		port := cfg.Port
		if port <= 0 {
			port = 3307
		}
		rawConn, err = dialer.DialContext(ctx, "tcp", net.JoinHostPort(host, fmt.Sprintf("%d", port)))
	}
	if err != nil {
		return nil, err
	}
	if deadline, ok := ctx.Deadline(); ok {
		_ = rawConn.SetDeadline(deadline)
	} else {
		_ = rawConn.SetDeadline(time.Now().Add(5 * time.Second))
	}

	c := &mysqlConn{
		conn:            rawConn,
		br:              bufio.NewReaderSize(rawConn, 32*1024),
		secureTransport: secure,
	}
	if err := c.handshake(ctx, cfg); err != nil {
		_ = c.conn.Close()
		return nil, err
	}
	return c, nil
}

func (c *mysqlConn) Close() error {
	if c == nil || c.conn == nil {
		return nil
	}
	c.seq = 0
	_ = c.writePacket([]byte{mysqlComQuit})
	return c.conn.Close()
}

func (c *mysqlConn) readPacket() ([]byte, error) {
	var out []byte
	for {
		var hdr [4]byte
		if _, err := io.ReadFull(c.br, hdr[:]); err != nil {
			return nil, err
		}
		n := int(hdr[0]) | int(hdr[1])<<8 | int(hdr[2])<<16
		if hdr[3] != c.seq {
			return nil, fmt.Errorf("mysql packet sequence mismatch: got %d, want %d", hdr[3], c.seq)
		}
		c.seq++
		if n == 0 {
			if out == nil {
				return []byte{}, nil
			}
			return out, nil
		}
		if out == nil && n < mysqlMaxPacketLen {
			buf := make([]byte, n)
			if _, err := io.ReadFull(c.br, buf); err != nil {
				return nil, err
			}
			return buf, nil
		}
		chunk := make([]byte, n)
		if _, err := io.ReadFull(c.br, chunk); err != nil {
			return nil, err
		}
		out = append(out, chunk...)
		if n < mysqlMaxPacketLen {
			return out, nil
		}
	}
}

func (c *mysqlConn) writePacket(payload []byte) error {
	for {
		chunk := payload
		if len(chunk) > mysqlMaxPacketLen {
			chunk = payload[:mysqlMaxPacketLen]
		}
		var hdr [4]byte
		n := len(chunk)
		hdr[0] = byte(n)
		hdr[1] = byte(n >> 8)
		hdr[2] = byte(n >> 16)
		hdr[3] = c.seq
		c.seq++
		buf := make([]byte, 4+len(chunk))
		copy(buf[:4], hdr[:])
		copy(buf[4:], chunk)
		if _, err := c.conn.Write(buf); err != nil {
			return err
		}
		if len(chunk) < mysqlMaxPacketLen {
			return nil
		}
		payload = payload[mysqlMaxPacketLen:]
	}
}

func parseMySQLErr(p []byte) error {
	if len(p) < 3 {
		return errors.New("mysql error packet truncated")
	}
	code := binary.LittleEndian.Uint16(p[1:3])
	msg := p[3:]
	if len(msg) >= 6 && msg[0] == '#' {
		msg = msg[6:]
	}
	return fmt.Errorf("mysql error %d: %s", code, string(msg))
}

func readLenEncInt(b []byte) (uint64, int, error) {
	if len(b) == 0 {
		return 0, 0, io.ErrUnexpectedEOF
	}
	switch b[0] {
	case 0xfc:
		if len(b) < 3 {
			return 0, 0, io.ErrUnexpectedEOF
		}
		return uint64(binary.LittleEndian.Uint16(b[1:3])), 3, nil
	case 0xfd:
		if len(b) < 4 {
			return 0, 0, io.ErrUnexpectedEOF
		}
		return uint64(b[1]) | uint64(b[2])<<8 | uint64(b[3])<<16, 4, nil
	case 0xfe:
		if len(b) < 9 {
			return 0, 0, io.ErrUnexpectedEOF
		}
		return binary.LittleEndian.Uint64(b[1:9]), 9, nil
	default:
		return uint64(b[0]), 1, nil
	}
}

func appendLenEncInt(dst []byte, v uint64) []byte {
	switch {
	case v < 0xfb:
		return append(dst, byte(v))
	case v < 1<<16:
		return append(dst, 0xfc, byte(v), byte(v>>8))
	case v < 1<<24:
		return append(dst, 0xfd, byte(v), byte(v>>8), byte(v>>16))
	default:
		var b [9]byte
		b[0] = 0xfe
		binary.LittleEndian.PutUint64(b[1:], v)
		return append(dst, b[:]...)
	}
}

func (c *mysqlConn) handshake(ctx context.Context, cfg mysqlConnConfig) error {
	p, err := c.readPacket()
	if err != nil {
		return err
	}
	if len(p) < 1 {
		return errors.New("mysql empty handshake")
	}
	if p[0] == 0xff {
		return parseMySQLErr(p)
	}
	if p[0] != 10 {
		return fmt.Errorf("mysql unsupported protocol version %d", p[0])
	}
	nul := bytes.IndexByte(p[1:], 0)
	if nul < 0 {
		return errors.New("mysql malformed handshake version")
	}
	pos := 1 + nul + 1
	// connection_id(4) + auth_part_1(8) + filler(1) + cap_lo(2)
	if pos+15 > len(p) {
		return errors.New("mysql truncated handshake")
	}
	pos += 4 // connection id
	authPart1 := p[pos : pos+8]
	pos += 9 // 8 bytes auth_part_1 + 1 filler byte
	serverCaps := uint32(binary.LittleEndian.Uint16(p[pos : pos+2]))
	pos += 2

	var scramble []byte
	plugin := "mysql_native_password"
	scramble = append(scramble, authPart1...)

	if pos < len(p) {
		// charset(1) + status(2) + cap_hi(2) + auth_len(1) + reserved(10)
		if pos+16 > len(p) {
			return errors.New("mysql truncated handshake capabilities")
		}
		pos += 3 // charset + status
		serverCaps |= uint32(binary.LittleEndian.Uint16(p[pos:pos+2])) << 16
		pos += 2
		authLen := int(p[pos])
		pos += 11 // auth_len(1) + reserved(10)
		if serverCaps&mysqlClientSecureConnection != 0 && pos < len(p) {
			part2Len := max(13, authLen-8)
			if pos+part2Len > len(p) {
				part2Len = len(p) - pos
			}
			scramble = append(scramble, bytes.TrimRight(p[pos:pos+part2Len], "\x00")...)
			pos += part2Len
		}
		if serverCaps&mysqlClientPluginAuth != 0 && pos < len(p) {
			rest := p[pos:]
			if end := bytes.IndexByte(rest, 0); end >= 0 {
				rest = rest[:end]
			}
			if len(rest) > 0 {
				plugin = string(rest)
			}
		}
	}

	clientCaps := mysqlClientLongPassword | mysqlClientProtocol41 | mysqlClientTransactions | mysqlClientSecureConnection
	if cfg.Database != "" {
		clientCaps |= mysqlClientConnectWithDB
	}
	if serverCaps&mysqlClientPluginAuth != 0 {
		clientCaps |= mysqlClientPluginAuth
	}
	if serverCaps&mysqlClientPluginAuthLenenc != 0 {
		clientCaps |= mysqlClientPluginAuthLenenc
	}
	if serverCaps&mysqlClientDeprecateEOF != 0 {
		clientCaps |= mysqlClientDeprecateEOF
	}
	if cfg.TLS {
		if serverCaps&mysqlClientSSL == 0 {
			return errors.New("mysql server does not support TLS")
		}
		clientCaps |= mysqlClientSSL
		var sslReq [32]byte
		binary.LittleEndian.PutUint32(sslReq[0:4], clientCaps)
		binary.LittleEndian.PutUint32(sslReq[4:8], 16*1024*1024)
		sslReq[8] = mysqlCharsetUTF84
		if err := c.writePacket(sslReq[:]); err != nil {
			return err
		}
		serverName := cfg.Host
		if serverName == "" {
			serverName = "127.0.0.1"
		}
		tlsConn := tls.Client(c.conn, &tls.Config{
			ServerName: serverName,
			MinVersion: tls.VersionTLS12,
		})
		if err := tlsConn.HandshakeContext(ctx); err != nil {
			return err
		}
		c.conn = tlsConn
		c.br = bufio.NewReaderSize(tlsConn, 32*1024)
		c.secureTransport = true
	}
	c.caps = clientCaps

	authResp, err := mysqlAuthResponse(plugin, cfg.Password, scramble)
	if err != nil {
		return err
	}

	user := cfg.User
	if user == "" {
		user = "root"
	}

	var resp []byte
	var hdr [32]byte
	binary.LittleEndian.PutUint32(hdr[0:4], clientCaps)
	binary.LittleEndian.PutUint32(hdr[4:8], 16*1024*1024)
	hdr[8] = mysqlCharsetUTF84
	resp = append(resp, hdr[:]...)
	resp = append(resp, user...)
	resp = append(resp, 0)
	if clientCaps&mysqlClientPluginAuthLenenc != 0 {
		resp = appendLenEncInt(resp, uint64(len(authResp)))
		resp = append(resp, authResp...)
	} else {
		resp = append(resp, byte(len(authResp)))
		resp = append(resp, authResp...)
	}
	if cfg.Database != "" {
		resp = append(resp, cfg.Database...)
		resp = append(resp, 0)
	}
	if clientCaps&mysqlClientPluginAuth != 0 {
		resp = append(resp, plugin...)
		resp = append(resp, 0)
	}
	if err := c.writePacket(resp); err != nil {
		return err
	}

	return c.finishAuth(plugin, cfg.Password, scramble)
}

func (c *mysqlConn) finishAuth(plugin, password string, scramble []byte) error {
	for range 8 {
		p, err := c.readPacket()
		if err != nil {
			return err
		}
		if len(p) == 0 {
			return errors.New("mysql empty auth response")
		}
		switch p[0] {
		case 0x00:
			return nil
		case 0xff:
			return parseMySQLErr(p)
		case 0xfe:
			// AuthSwitchRequest
			rest := p[1:]
			nul := bytes.IndexByte(rest, 0)
			if nul < 0 {
				return errors.New("mysql malformed auth switch")
			}
			plugin = string(rest[:nul])
			scramble = bytes.TrimRight(rest[nul+1:], "\x00")
			authResp, err := mysqlAuthResponse(plugin, password, scramble)
			if err != nil {
				return err
			}
			if err := c.writePacket(authResp); err != nil {
				return err
			}
		case 0x01:
			// AuthMoreData (caching_sha2_password)
			if len(p) == 2 && p[1] == 0x03 {
				// Fast authentication succeeded; read final OK packet next.
				continue
			}
			if len(p) == 2 && p[1] == 0x04 {
				if err := c.cachingSHA2FullAuth(password, scramble); err != nil {
					return err
				}
				continue
			}
			return fmt.Errorf("mysql unexpected auth continuation (plugin %s)", plugin)
		default:
			return fmt.Errorf("mysql unexpected auth packet 0x%02x", p[0])
		}
	}
	return errors.New("mysql authentication exceeded round limit")
}

func (c *mysqlConn) cachingSHA2FullAuth(password string, scramble []byte) error {
	plain := append([]byte(password), 0)
	if c.secureTransport {
		return c.writePacket(plain)
	}
	if err := c.writePacket([]byte{0x02}); err != nil {
		return err
	}
	p, err := c.readPacket()
	if err != nil {
		return err
	}
	if len(p) < 2 || p[0] != 0x01 {
		if len(p) > 0 && p[0] == 0xff {
			return parseMySQLErr(p)
		}
		return errors.New("mysql invalid RSA public key response")
	}
	block, _ := pem.Decode(p[1:])
	if block == nil {
		return errors.New("mysql invalid PEM public key")
	}
	pubAny, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		return err
	}
	pub, ok := pubAny.(*rsa.PublicKey)
	if !ok {
		return errors.New("mysql server public key is not RSA")
	}
	xored := make([]byte, len(plain))
	for i := range plain {
		if len(scramble) > 0 {
			xored[i] = plain[i] ^ scramble[i%len(scramble)]
		} else {
			xored[i] = plain[i]
		}
	}
	enc, err := rsa.EncryptOAEP(sha1.New(), rand.Reader, pub, xored, nil)
	if err != nil {
		return err
	}
	return c.writePacket(enc)
}

func mysqlAuthResponse(plugin, password string, scramble []byte) ([]byte, error) {
	if password == "" {
		return nil, nil
	}
	switch plugin {
	case "", "mysql_native_password":
		return mysqlNativePassword(password, scramble), nil
	case "caching_sha2_password":
		return mysqlCachingSHA2Password(password, scramble), nil
	case "mysql_clear_password":
		return append([]byte(password), 0), nil
	default:
		return nil, fmt.Errorf("mysql unsupported auth plugin %q", plugin)
	}
}

func mysqlNativePassword(password string, scramble []byte) []byte {
	stage1 := sha1.Sum([]byte(password))
	stage2 := sha1.Sum(stage1[:])
	h := sha1.New()
	h.Write(scramble)
	h.Write(stage2[:])
	out := h.Sum(nil)
	for i := range out {
		out[i] ^= stage1[i]
	}
	return out
}

func mysqlCachingSHA2Password(password string, scramble []byte) []byte {
	stage1 := sha256.Sum256([]byte(password))
	stage2 := sha256.Sum256(stage1[:])
	h := sha256.New()
	h.Write(stage2[:])
	h.Write(scramble)
	out := h.Sum(nil)
	for i := range out {
		out[i] ^= stage1[i]
	}
	return out
}

func (c *mysqlConn) query(sql string) ([][]mysqlField, error) {
	c.seq = 0
	req := make([]byte, 1+len(sql))
	req[0] = mysqlComQuery
	copy(req[1:], sql)
	if err := c.writePacket(req); err != nil {
		return nil, err
	}

	p, err := c.readPacket()
	if err != nil {
		return nil, err
	}
	if len(p) == 0 {
		return nil, errors.New("mysql empty query response")
	}
	if p[0] == 0xff {
		return nil, parseMySQLErr(p)
	}
	if p[0] == 0x00 {
		return nil, nil
	}
	colCount64, _, err := readLenEncInt(p)
	if err != nil {
		return nil, err
	}
	colCount := int(colCount64)
	if colCount <= 0 || colCount > 256 {
		return nil, fmt.Errorf("mysql invalid column count %d", colCount)
	}

	// Read column definition packets.
	for range colCount {
		colPkt, err := c.readPacket()
		if err != nil {
			return nil, err
		}
		if len(colPkt) > 0 && colPkt[0] == 0xff {
			return nil, parseMySQLErr(colPkt)
		}
	}
	if c.caps&mysqlClientDeprecateEOF == 0 {
		eof, err := c.readPacket()
		if err != nil {
			return nil, err
		}
		if len(eof) == 0 || eof[0] != 0xfe {
			if len(eof) > 0 && eof[0] == 0xff {
				return nil, parseMySQLErr(eof)
			}
			return nil, errors.New("mysql expected EOF after column definitions")
		}
	}

	var rows [][]mysqlField
	for {
		rp, err := c.readPacket()
		if err != nil {
			return nil, err
		}
		if len(rp) == 0 {
			return nil, errors.New("mysql empty result row")
		}
		if rp[0] == 0xff {
			return nil, parseMySQLErr(rp)
		}
		// In text resultsets, a column starting with 0xfe encodes a string of
		// length >= 2^24 (16 MiB), so any packet shorter than 16 MiB starting
		// with 0xfe is unambiguously the EOF / terminating OK packet.
		if rp[0] == 0xfe && len(rp) < mysqlMaxPacketLen {
			break
		}
		row := make([]mysqlField, colCount)
		pos := 0
		for i := range colCount {
			if pos >= len(rp) {
				return nil, io.ErrUnexpectedEOF
			}
			if rp[pos] == 0xfb {
				pos++
				continue
			}
			n, consumed, err := readLenEncInt(rp[pos:])
			if err != nil {
				return nil, err
			}
			pos += consumed
			if n > uint64(len(rp)-pos) {
				return nil, io.ErrUnexpectedEOF
			}
			row[i] = mysqlField{valid: true, val: string(rp[pos : pos+int(n)])}
			pos += int(n)
		}
		rows = append(rows, row)
	}
	return rows, nil
}

// mysqlExecResult holds the affected-row count and last insert ID returned by
// a MySQL OK packet.
type mysqlExecResult struct {
	AffectedRows uint64
	LastInsertID uint64
}

// exec sends a non-resultset COM_QUERY statement (DDL, DML, BEGIN, COMMIT,
// ROLLBACK) and verifies an OK packet response.
func (c *mysqlConn) exec(sql string) (mysqlExecResult, error) {
	c.seq = 0
	req := make([]byte, 1+len(sql))
	req[0] = mysqlComQuery
	copy(req[1:], sql)
	if err := c.writePacket(req); err != nil {
		return mysqlExecResult{}, err
	}
	p, err := c.readPacket()
	if err != nil {
		return mysqlExecResult{}, err
	}
	if len(p) == 0 {
		return mysqlExecResult{}, errors.New("mysql empty exec response")
	}
	if p[0] == 0xff {
		return mysqlExecResult{}, parseMySQLErr(p)
	}
	if p[0] != 0x00 {
		return mysqlExecResult{}, fmt.Errorf("mysql expected OK packet for exec, got 0x%02x", p[0])
	}
	var res mysqlExecResult
	if len(p) > 1 {
		aff, n1, err := readLenEncInt(p[1:])
		if err == nil {
			res.AffectedRows = aff
			if 1+n1 < len(p) {
				if ins, _, err2 := readLenEncInt(p[1+n1:]); err2 == nil {
					res.LastInsertID = ins
				}
			}
		}
	}
	return res, nil
}

func (c *mysqlConn) begin() error {
	_, err := c.exec("BEGIN")
	return err
}

func (c *mysqlConn) commit() error {
	_, err := c.exec("COMMIT")
	return err
}

func (c *mysqlConn) rollback() error {
	_, err := c.exec("ROLLBACK")
	return err
}

func (c *mysqlConn) withTx(fn func() error) error {
	if err := c.begin(); err != nil {
		return err
	}
	if err := fn(); err != nil {
		_ = c.rollback()
		return err
	}
	if err := c.commit(); err != nil {
		_ = c.rollback()
		return err
	}
	return nil
}

// sqlQuote quotes s as a single-quoted MySQL string literal.
func sqlQuote(s string) string {
	var b strings.Builder
	b.Grow(len(s) + 2)
	b.WriteByte('\'')
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\\':
			b.WriteString(`\\`)
		case '\'':
			b.WriteString(`\'`)
		case 0:
			b.WriteString(`\0`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case 0x1a:
			b.WriteString(`\Z`)
		default:
			b.WriteByte(s[i])
		}
	}
	b.WriteByte('\'')
	return b.String()
}
