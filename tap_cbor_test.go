package main

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/binary"
	"math/big"
	"strings"
	"testing"
)

// Minimal CBOR encoder for constructing canonical test vectors.
func testCBORHead(buf *bytes.Buffer, major byte, n uint64) {
	hi := major << 5
	switch {
	case n < 24:
		buf.WriteByte(hi | byte(n))
	case n <= 0xff:
		buf.WriteByte(hi | 24)
		buf.WriteByte(byte(n))
	case n <= 0xffff:
		buf.WriteByte(hi | 25)
		var b [2]byte
		binary.BigEndian.PutUint16(b[:], uint16(n))
		buf.Write(b[:])
	case n <= 0xffffffff:
		buf.WriteByte(hi | 26)
		var b [4]byte
		binary.BigEndian.PutUint32(b[:], uint32(n))
		buf.Write(b[:])
	default:
		buf.WriteByte(hi | 27)
		var b [8]byte
		binary.BigEndian.PutUint64(b[:], n)
		buf.Write(b[:])
	}
}

func testCBOREncode(t *testing.T, v any) []byte {
	t.Helper()
	var buf bytes.Buffer
	var enc func(any)
	enc = func(x any) {
		switch val := x.(type) {
		case uint64:
			testCBORHead(&buf, 0, val)
		case int:
			if val >= 0 {
				testCBORHead(&buf, 0, uint64(val))
			} else {
				testCBORHead(&buf, 1, uint64(-1-val))
			}
		case int64:
			if val >= 0 {
				testCBORHead(&buf, 0, uint64(val))
			} else {
				testCBORHead(&buf, 1, uint64(-1-val))
			}
		case []byte:
			testCBORHead(&buf, 2, uint64(len(val)))
			buf.Write(val)
		case string:
			testCBORHead(&buf, 3, uint64(len(val)))
			buf.WriteString(val)
		case []any:
			testCBORHead(&buf, 4, uint64(len(val)))
			for _, it := range val {
				enc(it)
			}
		case cborMap:
			testCBORHead(&buf, 5, uint64(len(val)))
			for _, e := range val {
				enc(e.Key)
				enc(e.Value)
			}
		case bool:
			if val {
				buf.WriteByte(0xf5)
			} else {
				buf.WriteByte(0xf4)
			}
		case nil:
			buf.WriteByte(0xf6)
		default:
			t.Fatalf("unsupported test CBOR type %T", x)
		}
	}
	enc(v)
	return buf.Bytes()
}

func testCOSEKeyES256(t *testing.T, pub *ecdsa.PublicKey) []byte {
	t.Helper()
	x := make([]byte, 32)
	y := make([]byte, 32)
	pub.X.FillBytes(x)
	pub.Y.FillBytes(y)
	return testCBOREncode(t, cborMap{
		{Key: 1, Value: int(coseKtyEC2)},
		{Key: 3, Value: int(coseAlgES256)},
		{Key: -1, Value: int(coseCrvP256)},
		{Key: -2, Value: x},
		{Key: -3, Value: y},
	})
}

func testCOSEKeyEd25519(t *testing.T, pub ed25519.PublicKey) []byte {
	t.Helper()
	return testCBOREncode(t, cborMap{
		{Key: 1, Value: int(coseKtyOKP)},
		{Key: 3, Value: int(coseAlgEdDSA)},
		{Key: -1, Value: int(coseCrvEd25519)},
		{Key: -2, Value: []byte(pub)},
	})
}

func testCOSEKeyRS256(t *testing.T, pub *rsa.PublicKey) []byte {
	t.Helper()
	eBytes := big.NewInt(int64(pub.E)).Bytes()
	return testCBOREncode(t, cborMap{
		{Key: 1, Value: int(coseKtyRSA)},
		{Key: 3, Value: int(coseAlgRS256)},
		{Key: -1, Value: pub.N.Bytes()},
		{Key: -2, Value: eBytes},
	})
}

func TestCBORDecoderTypesAndSecurityBounds(t *testing.T) {
	sample := cborMap{
		{Key: "u", Value: uint64(70000)},
		{Key: "n", Value: int64(-257)},
		{Key: "b", Value: []byte{1, 2, 3}},
		{Key: "arr", Value: []any{true, false, nil, "ok"}},
	}
	raw := testCBOREncode(t, sample)
	val, err := cborDecodeExact(raw)
	if err != nil {
		t.Fatalf("cborDecodeExact: %v", err)
	}
	m, ok := val.(cborMap)
	if !ok || len(m) != 4 {
		t.Fatalf("decoded map = %#v", val)
	}
	if v, _ := m.getString("n"); v != int64(-257) {
		t.Fatalf("n = %#v, want -257", v)
	}

	// Trailing bytes reported accurately by cborDecodeOne, refused by cborDecodeExact.
	withTail := append(append([]byte{}, raw...), 0xaa, 0xbb)
	_, consumed, err := cborDecodeOne(withTail)
	if err != nil || consumed != len(raw) {
		t.Fatalf("cborDecodeOne consumed=%d err=%v, want %d", consumed, err, len(raw))
	}
	if _, err := cborDecodeExact(withTail); err == nil {
		t.Fatal("expected cborDecodeExact to reject trailing bytes")
	}

	// Duplicate map key refused.
	dupMap := testCBOREncode(t, cborMap{{Key: 1, Value: 2}, {Key: 1, Value: 3}})
	if _, err := cborDecodeExact(dupMap); err == nil || !strings.Contains(err.Error(), "duplicate") {
		t.Fatalf("expected duplicate map key error, got %v", err)
	}

	// Indefinite-length map refused.
	if _, err := cborDecodeExact([]byte{0xbf, 0xff}); err == nil {
		t.Fatal("expected indefinite-length map refusal")
	}

	// Invalid UTF-8 text string refused.
	if _, err := cborDecodeExact([]byte{0x62, 0xff, 0xfe}); err == nil {
		t.Fatal("expected invalid UTF-8 text string refusal")
	}

	// Deep nesting refused without panicking.
	deep := make([]byte, cborMaxDepth+5)
	for i := range deep {
		deep[i] = 0x81 // 1-element array
	}
	if _, err := cborDecodeExact(deep); err == nil || !strings.Contains(err.Error(), "depth") {
		t.Fatalf("expected depth limit error, got %v", err)
	}

	// Unhashable map key ([]byte) must not panic.
	byteKeyMap := testCBOREncode(t, cborMap{{Key: []byte{0x01}, Value: "v1"}, {Key: []byte{0x02}, Value: "v2"}})
	if _, err := cborDecodeExact(byteKeyMap); err != nil {
		t.Fatalf("unhashable map key failed: %v", err)
	}
}

func TestCOSEPublicKeysAndSignatureVerification(t *testing.T) {
	authData := make([]byte, 37)
	authData[32] = webAuthnFlagUP
	clientData := []byte(`{"type":"webauthn.get","challenge":"abc","origin":"https://host.example-tailnet.ts.net:8642"}`)
	clientHash := sha256.Sum256(clientData)
	signed := append(append([]byte{}, authData...), clientHash[:]...)

	t.Run("ES256", func(t *testing.T) {
		priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		raw := testCOSEKeyES256(t, &priv.PublicKey)
		parsed, n, err := parseCOSEPublicKey(raw)
		if err != nil || n != len(raw) || parsed.AlgName != "ES256" {
			t.Fatalf("parseCOSEPublicKey(ES256) = %+v, n=%d, err=%v", parsed, n, err)
		}
		digest := sha256.Sum256(signed)
		sig, err := ecdsa.SignASN1(rand.Reader, priv, digest[:])
		if err != nil {
			t.Fatal(err)
		}
		if err := verifyCOSESignature(parsed, authData, clientData, sig); err != nil {
			t.Fatalf("valid ES256 sig failed: %v", err)
		}
		badSig := append([]byte{}, sig...)
		badSig[len(badSig)-1] ^= 0xff
		if err := verifyCOSESignature(parsed, authData, clientData, badSig); err == nil {
			t.Fatal("tampered ES256 sig succeeded")
		}

		// Off-curve point rejected.
		offCurve := testCBOREncode(t, cborMap{
			{Key: 1, Value: int(coseKtyEC2)},
			{Key: 3, Value: int(coseAlgES256)},
			{Key: -1, Value: int(coseCrvP256)},
			{Key: -2, Value: make([]byte, 32)},
			{Key: -3, Value: make([]byte, 32)},
		})
		if _, _, err := parseCOSEPublicKey(offCurve); err == nil {
			t.Fatal("off-curve P-256 point was accepted")
		}
	})

	t.Run("EdDSA", func(t *testing.T) {
		pub, priv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		raw := testCOSEKeyEd25519(t, pub)
		parsed, n, err := parseCOSEPublicKey(raw)
		if err != nil || n != len(raw) || parsed.AlgName != "EdDSA" {
			t.Fatalf("parseCOSEPublicKey(EdDSA) = %+v, n=%d, err=%v", parsed, n, err)
		}
		sig := ed25519.Sign(priv, signed)
		if err := verifyCOSESignature(parsed, authData, clientData, sig); err != nil {
			t.Fatalf("valid Ed25519 sig failed: %v", err)
		}
		badSig := append([]byte{}, sig...)
		badSig[0] ^= 0x01
		if err := verifyCOSESignature(parsed, authData, clientData, badSig); err == nil {
			t.Fatal("tampered Ed25519 sig succeeded")
		}
	})

	t.Run("RS256", func(t *testing.T) {
		priv, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			t.Fatal(err)
		}
		raw := testCOSEKeyRS256(t, &priv.PublicKey)
		parsed, n, err := parseCOSEPublicKey(raw)
		if err != nil || n != len(raw) || parsed.AlgName != "RS256" {
			t.Fatalf("parseCOSEPublicKey(RS256) = %+v, n=%d, err=%v", parsed, n, err)
		}
		digest := sha256.Sum256(signed)
		sig, err := rsa.SignPKCS1v15(rand.Reader, priv, crypto.SHA256, digest[:])
		if err != nil {
			t.Fatal(err)
		}
		if err := verifyCOSESignature(parsed, authData, clientData, sig); err != nil {
			t.Fatalf("valid RS256 sig failed: %v", err)
		}
		badSig := append([]byte{}, sig...)
		badSig[10] ^= 0x80
		if err := verifyCOSESignature(parsed, authData, clientData, badSig); err == nil {
			t.Fatal("tampered RS256 sig succeeded")
		}

		// Weak 1024-bit RSA key rejected.
		weakPriv, err := rsa.GenerateKey(rand.Reader, 1024)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := parseCOSEPublicKey(testCOSEKeyRS256(t, &weakPriv.PublicKey)); err == nil {
			t.Fatal("1024-bit RSA key should be rejected")
		}
	})

	t.Run("RefusesPrivateKeyParameters", func(t *testing.T) {
		pub, _, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		ecPriv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		ecX := make([]byte, 32)
		ecY := make([]byte, 32)
		ecPriv.X.FillBytes(ecX)
		ecPriv.Y.FillBytes(ecY)

		rsaPriv, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			t.Fatal(err)
		}
		rsaE := big.NewInt(int64(rsaPriv.PublicKey.E)).Bytes()

		cases := []struct {
			name string
			m    cborMap
		}{
			{
				name: "OKP-d(-4)",
				m: cborMap{
					{Key: 1, Value: int(coseKtyOKP)},
					{Key: 3, Value: int(coseAlgEdDSA)},
					{Key: -1, Value: int(coseCrvEd25519)},
					{Key: -2, Value: []byte(pub)},
					{Key: -4, Value: make([]byte, 32)},
				},
			},
			{
				name: "OKP-disallowed(-3)",
				m: cborMap{
					{Key: 1, Value: int(coseKtyOKP)},
					{Key: 3, Value: int(coseAlgEdDSA)},
					{Key: -1, Value: int(coseCrvEd25519)},
					{Key: -2, Value: []byte(pub)},
					{Key: -3, Value: make([]byte, 32)},
				},
			},
			{
				name: "EC2-d(-4)",
				m: cborMap{
					{Key: 1, Value: int(coseKtyEC2)},
					{Key: 3, Value: int(coseAlgES256)},
					{Key: -1, Value: int(coseCrvP256)},
					{Key: -2, Value: ecX},
					{Key: -3, Value: ecY},
					{Key: -4, Value: make([]byte, 32)},
				},
			},
			{
				name: "RSA-private-exponent-d(-3)",
				m: cborMap{
					{Key: 1, Value: int(coseKtyRSA)},
					{Key: 3, Value: int(coseAlgRS256)},
					{Key: -1, Value: rsaPriv.PublicKey.N.Bytes()},
					{Key: -2, Value: rsaE},
					{Key: -3, Value: rsaPriv.D.Bytes()},
				},
			},
			{
				name: "RSA-CRT-prime-p(-4)",
				m: cborMap{
					{Key: 1, Value: int(coseKtyRSA)},
					{Key: 3, Value: int(coseAlgRS256)},
					{Key: -1, Value: rsaPriv.PublicKey.N.Bytes()},
					{Key: -2, Value: rsaE},
					{Key: -4, Value: rsaPriv.Primes[0].Bytes()},
				},
			},
			{
				name: "RSA-multiprime-r_i(-10)",
				m: cborMap{
					{Key: 1, Value: int(coseKtyRSA)},
					{Key: 3, Value: int(coseAlgRS256)},
					{Key: -1, Value: rsaPriv.PublicKey.N.Bytes()},
					{Key: -2, Value: rsaE},
					{Key: -10, Value: []byte{1, 2, 3}},
				},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				raw := testCBOREncode(t, tc.m)
				if _, _, err := parseCOSEPublicKey(raw); err == nil || !strings.Contains(err.Error(), "private or disallowed parameter") {
					t.Fatalf("%s: expected private/disallowed parameter refusal, got %v", tc.name, err)
				}
			})
		}
	})
}

func TestWebAuthnAuthDataAndAttestationParsing(t *testing.T) {
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	coseBytes := testCOSEKeyEd25519(t, pub)
	credID := []byte("cred-test-012345")

	buildRegAuthData := func(flags byte, ext []byte) []byte {
		rpHash := sha256.Sum256([]byte(tapTestDNSName))
		var buf bytes.Buffer
		buf.Write(rpHash[:])
		buf.WriteByte(flags)
		_ = binary.Write(&buf, binary.BigEndian, uint32(7))
		buf.Write(make([]byte, 16)) // AAGUID
		_ = binary.Write(&buf, binary.BigEndian, uint16(len(credID)))
		buf.Write(credID)
		buf.Write(coseBytes)
		buf.Write(ext)
		return buf.Bytes()
	}

	// Valid registration with extensions map.
	extCBOR := testCBOREncode(t, cborMap{{Key: "credProps", Value: cborMap{{Key: "rk", Value: true}}}})
	adRaw := buildRegAuthData(webAuthnFlagUP|webAuthnFlagUV|webAuthnFlagAT|webAuthnFlagED, extCBOR)
	attObj := testCBOREncode(t, cborMap{
		{Key: "fmt", Value: "none"},
		{Key: "authData", Value: adRaw},
		{Key: "attStmt", Value: cborMap{}},
	})
	fmtName, parsedADRaw, err := parseWebAuthnAttestationObject(attObj)
	if err != nil || fmtName != "none" || !bytes.Equal(parsedADRaw, adRaw) {
		t.Fatalf("parseWebAuthnAttestationObject = %q, err=%v", fmtName, err)
	}
	ad, err := parseWebAuthnAuthData(parsedADRaw, true)
	if err != nil {
		t.Fatalf("parseWebAuthnAuthData: %v", err)
	}
	if ad.SignCount != 7 || !bytes.Equal(ad.CredentialID, credID) || ad.PublicKey.AlgName != "EdDSA" {
		t.Fatalf("parsed authData mismatch: %+v", ad)
	}

	// Trailing garbage rejected when ED flag is unset.
	badTrail := buildRegAuthData(webAuthnFlagUP|webAuthnFlagAT, []byte{0x01})
	if _, err := parseWebAuthnAuthData(badTrail, true); err == nil {
		t.Fatal("expected trailing byte rejection")
	}
	// Unexpected AT flag on assertion rejected.
	if _, err := parseWebAuthnAuthData(adRaw, false); err == nil {
		t.Fatal("expected AT flag on assertion to be rejected")
	}
	// Missing AT flag on registration rejected.
	if _, err := parseWebAuthnAuthData(make([]byte, 37), true); err == nil {
		t.Fatal("expected missing AT flag on registration to be rejected")
	}
}
