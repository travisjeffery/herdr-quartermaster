package main

import (
	"crypto"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"math/big"
	"slices"
	"strconv"
	"unicode/utf8"
)

// Minimal, strict RFC 8949 CBOR decoder and RFC 8152 COSE_Key / W3C WebAuthn
// authenticatorData / attestationObject parser using Go's standard library
// cryptography only (zero external dependencies).

const (
	cborMaxInputBytes = 64 * 1024
	cborMaxDepth      = 16
	cborMaxItems      = 256

	coseKtyOKP int64 = 1
	coseKtyEC2 int64 = 2
	coseKtyRSA int64 = 3

	coseAlgES256 int64 = -7
	coseAlgEdDSA int64 = -8
	coseAlgRS256 int64 = -257

	coseCrvP256    int64 = 1
	coseCrvEd25519 int64 = 6

	webAuthnFlagUP byte = 0x01 // User Present
	webAuthnFlagUV byte = 0x04 // User Verified
	webAuthnFlagBE byte = 0x08 // Backup Eligibility
	webAuthnFlagBS byte = 0x10 // Backup State
	webAuthnFlagAT byte = 0x40 // Attested credential data included
	webAuthnFlagED byte = 0x80 // Extension data included

	webAuthnMinAuthDataLen = 37
	webAuthnMaxCredIDLen   = 1023
)

type cborMapEntry struct {
	Key   any
	Value any
}

type cborMap []cborMapEntry

func (m cborMap) getString(key string) (any, bool) {
	for _, e := range m {
		if s, ok := e.Key.(string); ok && s == key {
			return e.Value, true
		}
	}
	return nil, false
}

func (m cborMap) getInt(key int64) (any, bool) {
	for _, e := range m {
		if k, ok := cborAsInt64(e.Key); ok && k == key {
			return e.Value, true
		}
	}
	return nil, false
}

func cborAsInt64(v any) (int64, bool) {
	switch x := v.(type) {
	case int64:
		return x, true
	case uint64:
		if x <= math.MaxInt64 {
			return int64(x), true
		}
	}
	return 0, false
}

type cborDecoder struct {
	data []byte
	pos  int
}

func cborDecodeOne(data []byte) (any, int, error) {
	if len(data) == 0 {
		return nil, 0, errors.New("cbor: empty input")
	}
	if len(data) > cborMaxInputBytes {
		return nil, 0, fmt.Errorf("cbor: input exceeds %d bytes", cborMaxInputBytes)
	}
	d := &cborDecoder{data: data}
	val, err := d.decodeValue(0)
	if err != nil {
		return nil, 0, err
	}
	return val, d.pos, nil
}

func cborDecodeExact(data []byte) (any, error) {
	val, consumed, err := cborDecodeOne(data)
	if err != nil {
		return nil, err
	}
	if consumed != len(data) {
		return nil, fmt.Errorf("cbor: %d trailing byte(s)", len(data)-consumed)
	}
	return val, nil
}

func (d *cborDecoder) readUint(ai byte) (uint64, error) {
	switch {
	case ai < 24:
		return uint64(ai), nil
	case ai == 24:
		if d.pos+1 > len(d.data) {
			return 0, errors.New("cbor: truncated 1-byte argument")
		}
		v := uint64(d.data[d.pos])
		d.pos++
		return v, nil
	case ai == 25:
		if d.pos+2 > len(d.data) {
			return 0, errors.New("cbor: truncated 2-byte argument")
		}
		v := uint64(binary.BigEndian.Uint16(d.data[d.pos : d.pos+2]))
		d.pos += 2
		return v, nil
	case ai == 26:
		if d.pos+4 > len(d.data) {
			return 0, errors.New("cbor: truncated 4-byte argument")
		}
		v := uint64(binary.BigEndian.Uint32(d.data[d.pos : d.pos+4]))
		d.pos += 4
		return v, nil
	case ai == 27:
		if d.pos+8 > len(d.data) {
			return 0, errors.New("cbor: truncated 8-byte argument")
		}
		v := binary.BigEndian.Uint64(d.data[d.pos : d.pos+8])
		d.pos += 8
		return v, nil
	case ai == 31:
		return 0, errors.New("cbor: indefinite length encoding is not allowed")
	default:
		return 0, fmt.Errorf("cbor: invalid additional info %d", ai)
	}
}

func (d *cborDecoder) decodeBytes(ai byte) ([]byte, error) {
	n, err := d.readUint(ai)
	if err != nil {
		return nil, err
	}
	if n > uint64(len(d.data)-d.pos) {
		return nil, errors.New("cbor: byte string exceeds remaining input")
	}
	out := slices.Clone(d.data[d.pos : d.pos+int(n)])
	d.pos += int(n)
	return out, nil
}

func (d *cborDecoder) decodeArray(ai byte, depth int) ([]any, error) {
	n, err := d.readUint(ai)
	if err != nil {
		return nil, err
	}
	if n > cborMaxItems {
		return nil, fmt.Errorf("cbor: array length %d exceeds limit %d", n, cborMaxItems)
	}
	out := make([]any, 0, int(n))
	for i := uint64(0); i < n; i++ {
		item, err := d.decodeValue(depth + 1)
		if err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, nil
}

func cborMapKeyFingerprint(v any) (string, bool) {
	switch k := v.(type) {
	case uint64:
		return "u:" + strconv.FormatUint(k, 10), true
	case int64:
		if k >= 0 {
			return "u:" + strconv.FormatInt(k, 10), true
		}
		return "i:" + strconv.FormatInt(k, 10), true
	case string:
		return "s:" + k, true
	case []byte:
		return "b:" + string(k), true
	case bool:
		if k {
			return "bool:true", true
		}
		return "bool:false", true
	default:
		return "", false
	}
}

func (d *cborDecoder) decodeMap(ai byte, depth int) (cborMap, error) {
	n, err := d.readUint(ai)
	if err != nil {
		return nil, err
	}
	if n > cborMaxItems {
		return nil, fmt.Errorf("cbor: map length %d exceeds limit %d", n, cborMaxItems)
	}
	out := make(cborMap, 0, int(n))
	seen := make(map[string]bool, int(n))
	for i := uint64(0); i < n; i++ {
		key, err := d.decodeValue(depth + 1)
		if err != nil {
			return nil, err
		}
		if fp, ok := cborMapKeyFingerprint(key); ok {
			if seen[fp] {
				return nil, errors.New("cbor: duplicate map key")
			}
			seen[fp] = true
		}
		val, err := d.decodeValue(depth + 1)
		if err != nil {
			return nil, err
		}
		out = append(out, cborMapEntry{Key: key, Value: val})
	}
	return out, nil
}

func (d *cborDecoder) decodeSimpleOrFloat(ai byte) (any, error) {
	switch {
	case ai < 20:
		return ai, nil
	case ai == 20:
		return false, nil
	case ai == 21:
		return true, nil
	case ai == 22, ai == 23:
		return nil, nil
	case ai == 24:
		if d.pos+1 > len(d.data) {
			return nil, errors.New("cbor: truncated simple value")
		}
		v := d.data[d.pos]
		if v < 32 {
			return nil, errors.New("cbor: non-canonical simple value")
		}
		d.pos++
		return v, nil
	case ai == 25:
		if d.pos+2 > len(d.data) {
			return nil, errors.New("cbor: truncated float16")
		}
		v := binary.BigEndian.Uint16(d.data[d.pos : d.pos+2])
		d.pos += 2
		return v, nil
	case ai == 26:
		if d.pos+4 > len(d.data) {
			return nil, errors.New("cbor: truncated float32")
		}
		v := math.Float32frombits(binary.BigEndian.Uint32(d.data[d.pos : d.pos+4]))
		d.pos += 4
		return v, nil
	case ai == 27:
		if d.pos+8 > len(d.data) {
			return nil, errors.New("cbor: truncated float64")
		}
		v := math.Float64frombits(binary.BigEndian.Uint64(d.data[d.pos : d.pos+8]))
		d.pos += 8
		return v, nil
	default:
		return nil, fmt.Errorf("cbor: invalid simple/float additional info %d", ai)
	}
}

func (d *cborDecoder) decodeValue(depth int) (any, error) {
	if depth > cborMaxDepth {
		return nil, fmt.Errorf("cbor: nesting depth exceeds %d", cborMaxDepth)
	}
	if d.pos >= len(d.data) {
		return nil, errors.New("cbor: unexpected end of input")
	}
	head := d.data[d.pos]
	d.pos++
	major := head >> 5
	ai := head & 0x1f

	switch major {
	case 0: // unsigned integer
		return d.readUint(ai)
	case 1: // negative integer
		n, err := d.readUint(ai)
		if err != nil {
			return nil, err
		}
		if n > math.MaxInt64 {
			return nil, errors.New("cbor: negative integer overflows int64")
		}
		return -1 - int64(n), nil
	case 2: // byte string
		return d.decodeBytes(ai)
	case 3: // text string
		raw, err := d.decodeBytes(ai)
		if err != nil {
			return nil, err
		}
		if !utf8.Valid(raw) {
			return nil, errors.New("cbor: text string is not valid UTF-8")
		}
		return string(raw), nil
	case 4: // array
		return d.decodeArray(ai, depth)
	case 5: // map
		return d.decodeMap(ai, depth)
	case 6: // semantic tag: consume tag number and decode tagged value
		if _, err := d.readUint(ai); err != nil {
			return nil, err
		}
		return d.decodeValue(depth + 1)
	case 7: // simple value / float
		return d.decodeSimpleOrFloat(ai)
	default:
		return nil, fmt.Errorf("cbor: unsupported major type %d", major)
	}
}

// parsedCOSEKey holds a verified public key parsed from a COSE_Key CBOR map.
type parsedCOSEKey struct {
	Alg       int64
	AlgName   string
	RawCBOR   []byte
	PublicKey crypto.PublicKey
}

func coseAlgName(alg int64) string {
	switch alg {
	case coseAlgES256:
		return "ES256"
	case coseAlgEdDSA:
		return "EdDSA"
	case coseAlgRS256:
		return "RS256"
	default:
		return fmt.Sprintf("alg(%d)", alg)
	}
}

func coseRejectPrivateParams(m cborMap, kty int64) error {
	// Refuse any COSE private-key or unrecognized negative key-type parameter
	// so private key material is never accepted or persisted in RawCBOR:
	//   - EC2 (kty=2): public params -1 (crv), -2 (x), -3 (y) only (-4 d etc. refused).
	//   - OKP (kty=1): public params -1 (crv), -2 (x) only (-3, -4 d etc. refused).
	//   - RSA (kty=3): public params -1 (n), -2 (e) only (RFC 8230 -3 d and -4..-12 CRT refused).
	for _, e := range m {
		label, ok := cborAsInt64(e.Key)
		if !ok || label >= 0 {
			continue
		}
		switch kty {
		case coseKtyEC2:
			if label == -1 || label == -2 || label == -3 {
				continue
			}
		case coseKtyOKP, coseKtyRSA:
			if label == -1 || label == -2 {
				continue
			}
		}
		return fmt.Errorf("cose: refusing key containing private or disallowed parameter %d", label)
	}
	return nil
}

func parseCOSEEC2ES256(m cborMap) (*ecdsa.PublicKey, error) {
	crvVal, ok := m.getInt(-1)
	crv, okInt := cborAsInt64(crvVal)
	if !ok || !okInt || crv != coseCrvP256 {
		return nil, errors.New("cose: ES256 key must use curve P-256 (crv=1)")
	}
	xVal, okX := m.getInt(-2)
	yVal, okY := m.getInt(-3)
	xBytes, okXB := xVal.([]byte)
	yBytes, okYB := yVal.([]byte)
	if !okX || !okY || !okXB || !okYB || len(xBytes) != 32 || len(yBytes) != 32 {
		return nil, errors.New("cose: ES256 key requires 32-byte x and y coordinates")
	}
	var uncompressed [65]byte
	uncompressed[0] = 0x04
	copy(uncompressed[1:33], xBytes)
	copy(uncompressed[33:65], yBytes)
	if _, err := ecdh.P256().NewPublicKey(uncompressed[:]); err != nil {
		return nil, fmt.Errorf("cose: invalid P-256 public key point: %w", err)
	}
	return &ecdsa.PublicKey{
		Curve: elliptic.P256(),
		X:     new(big.Int).SetBytes(xBytes),
		Y:     new(big.Int).SetBytes(yBytes),
	}, nil
}

func parseCOSEOKPEdDSA(m cborMap) (ed25519.PublicKey, error) {
	crvVal, ok := m.getInt(-1)
	crv, okInt := cborAsInt64(crvVal)
	if !ok || !okInt || crv != coseCrvEd25519 {
		return nil, errors.New("cose: EdDSA key must use curve Ed25519 (crv=6)")
	}
	xVal, okX := m.getInt(-2)
	xBytes, okXB := xVal.([]byte)
	if !okX || !okXB || len(xBytes) != ed25519.PublicKeySize {
		return nil, errors.New("cose: Ed25519 key requires a 32-byte x coordinate")
	}
	return ed25519.PublicKey(slices.Clone(xBytes)), nil
}

func parseCOSERS256(m cborMap) (*rsa.PublicKey, error) {
	nVal, okN := m.getInt(-1)
	eVal, okE := m.getInt(-2)
	nBytes, okNB := nVal.([]byte)
	eBytes, okEB := eVal.([]byte)
	if !okN || !okE || !okNB || !okEB || len(nBytes) == 0 || len(eBytes) == 0 || len(eBytes) > 4 {
		return nil, errors.New("cose: RS256 key requires valid modulus n and exponent e")
	}
	mod := new(big.Int).SetBytes(nBytes)
	if bits := mod.BitLen(); bits < 2048 || bits > 8192 {
		return nil, fmt.Errorf("cose: RS256 modulus size %d bits is out of allowed range [2048, 8192]", bits)
	}
	expBig := new(big.Int).SetBytes(eBytes)
	if !expBig.IsInt64() {
		return nil, errors.New("cose: RS256 exponent overflows int64")
	}
	exp := expBig.Int64()
	if exp < 3 || exp > (1<<31)-1 || exp%2 == 0 {
		return nil, fmt.Errorf("cose: RS256 exponent %d is invalid", exp)
	}
	return &rsa.PublicKey{N: mod, E: int(exp)}, nil
}

// parseCOSEPublicKey decodes one COSE_Key CBOR map from raw and returns the
// parsed public key and exact byte length consumed.
func parseCOSEPublicKey(raw []byte) (parsedCOSEKey, int, error) {
	val, consumed, err := cborDecodeOne(raw)
	if err != nil {
		return parsedCOSEKey{}, 0, fmt.Errorf("cose: %w", err)
	}
	m, ok := val.(cborMap)
	if !ok {
		return parsedCOSEKey{}, 0, errors.New("cose: public key must be a CBOR map")
	}
	ktyVal, okKty := m.getInt(1)
	kty, okKtyInt := cborAsInt64(ktyVal)
	algVal, okAlg := m.getInt(3)
	alg, okAlgInt := cborAsInt64(algVal)
	if !okKty || !okKtyInt || !okAlg || !okAlgInt {
		return parsedCOSEKey{}, 0, errors.New("cose: key missing kty (1) or alg (3)")
	}
	if err := coseRejectPrivateParams(m, kty); err != nil {
		return parsedCOSEKey{}, 0, err
	}
	var pub crypto.PublicKey
	switch alg {
	case coseAlgES256:
		if kty != coseKtyEC2 {
			return parsedCOSEKey{}, 0, errors.New("cose: ES256 requires kty=2 (EC2)")
		}
		pub, err = parseCOSEEC2ES256(m)
	case coseAlgEdDSA:
		if kty != coseKtyOKP {
			return parsedCOSEKey{}, 0, errors.New("cose: EdDSA requires kty=1 (OKP)")
		}
		pub, err = parseCOSEOKPEdDSA(m)
	case coseAlgRS256:
		if kty != coseKtyRSA {
			return parsedCOSEKey{}, 0, errors.New("cose: RS256 requires kty=3 (RSA)")
		}
		pub, err = parseCOSERS256(m)
	default:
		return parsedCOSEKey{}, 0, fmt.Errorf("cose: unsupported algorithm %d (supported: ES256, EdDSA, RS256)", alg)
	}
	if err != nil {
		return parsedCOSEKey{}, 0, err
	}
	return parsedCOSEKey{
		Alg:       alg,
		AlgName:   coseAlgName(alg),
		RawCBOR:   slices.Clone(raw[:consumed]),
		PublicKey: pub,
	}, consumed, nil
}

func verifyCOSESignature(key parsedCOSEKey, authData, clientDataJSON, signature []byte) error {
	if len(signature) == 0 {
		return errors.New("webauthn: signature is empty")
	}
	clientHash := sha256.Sum256(clientDataJSON)
	signed := make([]byte, len(authData)+len(clientHash))
	copy(signed, authData)
	copy(signed[len(authData):], clientHash[:])

	switch key.Alg {
	case coseAlgES256:
		pub, ok := key.PublicKey.(*ecdsa.PublicKey)
		if !ok {
			return errors.New("webauthn: invalid ES256 public key")
		}
		digest := sha256.Sum256(signed)
		if !ecdsa.VerifyASN1(pub, digest[:], signature) {
			return errors.New("webauthn: ES256 signature verification failed")
		}
		return nil
	case coseAlgEdDSA:
		pub, ok := key.PublicKey.(ed25519.PublicKey)
		if !ok {
			return errors.New("webauthn: invalid Ed25519 public key")
		}
		if !ed25519.Verify(pub, signed, signature) {
			return errors.New("webauthn: Ed25519 signature verification failed")
		}
		return nil
	case coseAlgRS256:
		pub, ok := key.PublicKey.(*rsa.PublicKey)
		if !ok {
			return errors.New("webauthn: invalid RS256 public key")
		}
		digest := sha256.Sum256(signed)
		if err := rsa.VerifyPKCS1v15(pub, crypto.SHA256, digest[:], signature); err != nil {
			return errors.New("webauthn: RS256 signature verification failed")
		}
		return nil
	default:
		return fmt.Errorf("webauthn: unsupported algorithm %d", key.Alg)
	}
}

type webAuthnAuthData struct {
	RPIDHash     [32]byte
	Flags        byte
	SignCount    uint32
	AAGUID       [16]byte
	CredentialID []byte
	PublicKey    parsedCOSEKey
}

func parseWebAuthnAuthData(raw []byte, expectAttested bool) (webAuthnAuthData, error) {
	if len(raw) < webAuthnMinAuthDataLen {
		return webAuthnAuthData{}, fmt.Errorf("webauthn: authenticatorData too short (%d bytes)", len(raw))
	}
	var out webAuthnAuthData
	copy(out.RPIDHash[:], raw[0:32])
	out.Flags = raw[32]
	out.SignCount = binary.BigEndian.Uint32(raw[33:37])

	offset := 37
	hasAT := out.Flags&webAuthnFlagAT != 0
	hasED := out.Flags&webAuthnFlagED != 0

	if expectAttested && !hasAT {
		return webAuthnAuthData{}, errors.New("webauthn: registration authenticatorData missing AT flag")
	}
	if !expectAttested && hasAT {
		return webAuthnAuthData{}, errors.New("webauthn: assertion authenticatorData must not carry attested credential data")
	}
	if hasAT {
		if len(raw) < offset+18 {
			return webAuthnAuthData{}, errors.New("webauthn: truncated attested credential header")
		}
		copy(out.AAGUID[:], raw[offset:offset+16])
		credLen := int(binary.BigEndian.Uint16(raw[offset+16 : offset+18]))
		offset += 18
		if credLen < 1 || credLen > webAuthnMaxCredIDLen {
			return webAuthnAuthData{}, fmt.Errorf("webauthn: invalid credential ID length %d", credLen)
		}
		if len(raw) < offset+credLen {
			return webAuthnAuthData{}, errors.New("webauthn: truncated credential ID")
		}
		out.CredentialID = slices.Clone(raw[offset : offset+credLen])
		offset += credLen

		pub, consumed, err := parseCOSEPublicKey(raw[offset:])
		if err != nil {
			return webAuthnAuthData{}, err
		}
		out.PublicKey = pub
		offset += consumed
	}
	if hasED {
		extVal, consumed, err := cborDecodeOne(raw[offset:])
		if err != nil {
			return webAuthnAuthData{}, fmt.Errorf("webauthn: invalid authenticatorData extensions: %w", err)
		}
		if _, ok := extVal.(cborMap); !ok {
			return webAuthnAuthData{}, errors.New("webauthn: authenticatorData extensions must be a CBOR map")
		}
		offset += consumed
	}
	if offset != len(raw) {
		return webAuthnAuthData{}, fmt.Errorf("webauthn: authenticatorData has %d trailing byte(s)", len(raw)-offset)
	}
	return out, nil
}

func parseWebAuthnAttestationObject(raw []byte) (fmtName string, authDataRaw []byte, err error) {
	val, err := cborDecodeExact(raw)
	if err != nil {
		return "", nil, fmt.Errorf("webauthn: invalid attestationObject: %w", err)
	}
	m, ok := val.(cborMap)
	if !ok {
		return "", nil, errors.New("webauthn: attestationObject must be a CBOR map")
	}
	fVal, okF := m.getString("fmt")
	fmtStr, okFS := fVal.(string)
	if !okF || !okFS || fmtStr == "" {
		return "", nil, errors.New("webauthn: attestationObject missing fmt")
	}
	adVal, okAD := m.getString("authData")
	adBytes, okADB := adVal.([]byte)
	if !okAD || !okADB || len(adBytes) < webAuthnMinAuthDataLen {
		return "", nil, errors.New("webauthn: attestationObject missing authData")
	}
	attVal, okAtt := m.getString("attStmt")
	if !okAtt {
		return "", nil, errors.New("webauthn: attestationObject missing attStmt")
	}
	if _, okAttM := attVal.(cborMap); !okAttM {
		return "", nil, errors.New("webauthn: attestationObject attStmt must be a CBOR map")
	}
	return fmtStr, adBytes, nil
}
