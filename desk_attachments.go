package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"image/gif"
	"image/jpeg"
	"image/png"
	"io"
	"io/fs"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

// Image attachment validation, private on-disk storage, pi-rpc encoding,
// clipboard image reading, and local image path detection for both the
// supervised background desk daemon, `quartermaster desk attach`, and `/desk`.
//
// Security invariants:
//   - Only raster image formats PNG, JPEG, WebP, and GIF are permitted.
//     SVG, HTML, XML, JavaScript, and polyglot files are strictly rejected.
//   - Validation always inspects actual magic bytes and container structure;
//     client Content-Type headers and filename extensions are never trusted.
//   - Per-image size is capped at 5 MiB, max 4 images per message, with
//     bounded dimensions to guard against decompression bombs.
//   - Attachment blobs and metadata live under <state>/desk/daemon/attachments/
//     with 0700 directory and 0600 file permissions, addressed strictly by
//     opaque path-traversal-proof IDs (^[a-zA-Z0-9_-]{16,64}$).

const (
	deskAttachmentMaxBytes      = 5 << 20 // 5 MiB per image
	deskAttachmentMaxPerMessage = 4
	deskAttachmentMaxDim        = 16384
	deskAttachmentMaxPixels     = 64 * 1000 * 1000
	deskAttachmentNameMaxRunes  = 120
	deskAttachmentClipboardWait = 4 * time.Second

	// deskDaemonRPCMaxRecord accommodates 4 x 5 MiB base64 images (~26.7 MiB)
	// plus text and JSON envelope on the supervised desk daemon's pi-rpc pipe.
	deskDaemonRPCMaxRecord = 32 << 20

	DeskDaemonCodePayloadTooLarge = "payload_too_large"
)

var (
	deskAttachmentIDRE = regexp.MustCompile(`^[a-zA-Z0-9_-]{16,64}$`)

	deskAttachmentAllowedMIMEs = map[string]string{
		"image/png":  ".png",
		"image/jpeg": ".jpg",
		"image/webp": ".webp",
		"image/gif":  ".gif",
	}

	deskAttachmentClipboardMIMEs = []string{
		"image/png",
		"image/jpeg",
		"image/webp",
		"image/gif",
	}
)

// DeskAttachmentRef is the compact metadata reference persisted in
// DeskInputRecord, ui-events.jsonl, snapshots, and SSE frames. Raw image bytes
// are never stored in JSONL/SSE payloads.
type DeskAttachmentRef struct {
	ID       string `json:"id"`
	MIMEType string `json:"mime_type"`
	Bytes    int64  `json:"bytes"`
	Width    int    `json:"width,omitempty"`
	Height   int    `json:"height,omitempty"`
	Name     string `json:"name,omitempty"`
	SHA256   string `json:"sha256,omitempty"`
}

// deskStagedAttachment holds a validated image staged client-side in the Desk
// TUI composer prior to submission.
type deskStagedAttachment struct {
	Data []byte
	Ref  DeskAttachmentRef
}

// deskRPCImageContent matches pi --mode rpc's ImageContent wire schema for
// `prompt`, `steer`, and `follow_up` commands.
type deskRPCImageContent struct {
	Type     string `json:"type"`
	Data     string `json:"data"`
	MIMEType string `json:"mimeType"`
}

func deskDaemonAttachmentsDir() string {
	return filepath.Join(deskDaemonDir(), "attachments")
}

func isAllowedDeskAttachmentMIME(mimeType string) bool {
	_, ok := deskAttachmentAllowedMIMEs[mimeType]
	return ok
}

func deskAttachmentExtForMIME(mimeType string) string {
	if ext, ok := deskAttachmentAllowedMIMEs[mimeType]; ok {
		return ext
	}
	return ".bin"
}

// validDeskAttachmentID validates that id is a safe, opaque, path-traversal-proof
// attachment identifier matching ^[a-zA-Z0-9_-]{16,64}$.
func validDeskAttachmentID(id string) error {
	if !deskAttachmentIDRE.MatchString(id) || filepath.Base(id) != id || strings.Contains(id, "..") {
		return &DeskDaemonError{
			Code:    DeskDaemonCodeBadRequest,
			Message: "invalid attachment id",
		}
	}
	return nil
}

func newDeskAttachmentID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return "att_" + hex.EncodeToString(b[:]), nil
}

func deskAttachmentSafePath(dir, id, suffix string) (string, error) {
	if err := validDeskAttachmentID(id); err != nil {
		return "", err
	}
	if dir == "" {
		return "", &DeskDaemonError{Code: DeskDaemonCodeUnavailable, Message: "attachments directory unavailable"}
	}
	cleanDir := filepath.Clean(dir)
	name := id + suffix
	if filepath.Base(name) != name || strings.ContainsAny(name, `/\`) {
		return "", &DeskDaemonError{Code: DeskDaemonCodeBadRequest, Message: "invalid attachment path"}
	}
	target := filepath.Join(cleanDir, name)
	rel, err := filepath.Rel(cleanDir, target)
	if err != nil || rel != name || strings.HasPrefix(rel, "..") || filepath.IsAbs(rel) {
		return "", &DeskDaemonError{Code: DeskDaemonCodeBadRequest, Message: "attachment path escapes directory"}
	}
	return target, nil
}

// sanitizeDeskAttachmentName strips directory components, control chars, ANSI
// escapes, and unsafe punctuation from an optional user-provided filename.
func sanitizeDeskAttachmentName(raw, mimeType string) string {
	s := strings.TrimSpace(raw)
	if s != "" {
		s = strings.ReplaceAll(s, `\`, "/")
		s = filepath.Base(s)
		s = rpcViewOneLine(s)
		var b strings.Builder
		for _, r := range s {
			if r < 0x20 || r == 0x7f || r == '"' || r == '\'' || r == '<' || r == '>' || r == '`' || r == '/' || r == '\\' {
				continue
			}
			b.WriteRune(r)
		}
		s = strings.TrimSpace(strings.TrimLeft(b.String(), "."))
		if utf8.RuneCountInString(s) > deskAttachmentNameMaxRunes {
			runes := []rune(s)
			s = string(runes[:deskAttachmentNameMaxRunes])
		}
	}
	if s == "" || s == "." || s == ".." {
		return "image" + deskAttachmentExtForMIME(mimeType)
	}
	return s
}

func checkDeskImageDimensions(w, h int) error {
	if w <= 0 || h <= 0 {
		return &DeskDaemonError{Code: DeskDaemonCodeBadRequest, Message: "image has invalid dimensions"}
	}
	if w > deskAttachmentMaxDim || h > deskAttachmentMaxDim || int64(w)*int64(h) > deskAttachmentMaxPixels {
		return &DeskDaemonError{
			Code:    DeskDaemonCodeBadRequest,
			Message: fmt.Sprintf("image dimensions %dx%d exceed maximum allowed bounds", w, h),
		}
	}
	return nil
}

// ValidateDeskAttachment inspects raw image bytes strictly by magic bytes and
// container/header integrity, returning canonical metadata without persisting.
func ValidateDeskAttachment(data []byte, name string) (DeskAttachmentRef, error) {
	mimeType, w, h, err := validateDeskAttachmentBytes(data)
	if err != nil {
		return DeskAttachmentRef{}, err
	}
	return DeskAttachmentRef{
		MIMEType: mimeType,
		Bytes:    int64(len(data)),
		Width:    w,
		Height:   h,
		Name:     sanitizeDeskAttachmentName(name, mimeType),
		SHA256:   sha256Hex(data),
	}, nil
}

func validateDeskAttachmentBytes(data []byte) (mimeType string, width, height int, err error) {
	if len(data) == 0 {
		return "", 0, 0, &DeskDaemonError{Code: DeskDaemonCodeBadRequest, Message: "image attachment must not be empty"}
	}
	if len(data) > deskAttachmentMaxBytes {
		return "", 0, 0, &DeskDaemonError{
			Code:    DeskDaemonCodePayloadTooLarge,
			Message: fmt.Sprintf("image attachment exceeds %d byte limit (5 MiB)", deskAttachmentMaxBytes),
		}
	}

	switch {
	case len(data) >= 8 && bytes.Equal(data[:8], []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}):
		w, h, err := validatePNG(data)
		if err != nil {
			return "", 0, 0, err
		}
		return "image/png", w, h, nil

	case len(data) >= 3 && data[0] == 0xff && data[1] == 0xd8 && data[2] == 0xff:
		w, h, err := validateJPEG(data)
		if err != nil {
			return "", 0, 0, err
		}
		return "image/jpeg", w, h, nil

	case len(data) >= 6 && (bytes.Equal(data[:6], []byte("GIF87a")) || bytes.Equal(data[:6], []byte("GIF89a"))):
		w, h, err := validateGIF(data)
		if err != nil {
			return "", 0, 0, err
		}
		return "image/gif", w, h, nil

	case len(data) >= 12 && bytes.Equal(data[:4], []byte("RIFF")) && bytes.Equal(data[8:12], []byte("WEBP")):
		w, h, err := validateWebP(data)
		if err != nil {
			return "", 0, 0, err
		}
		return "image/webp", w, h, nil
	}

	if looksLikeSVGOrHTML(data) {
		return "", 0, 0, &DeskDaemonError{
			Code:    DeskDaemonCodeBadRequest,
			Message: "unsupported image format: SVG/HTML payloads are not allowed (only PNG, JPEG, WebP, and GIF)",
		}
	}
	return "", 0, 0, &DeskDaemonError{
		Code:    DeskDaemonCodeBadRequest,
		Message: "unsupported image format (only PNG, JPEG, WebP, and GIF are allowed)",
	}
}

func looksLikeSVGOrHTML(data []byte) bool {
	head := data
	if len(head) > 512 {
		head = head[:512]
	}
	s := strings.ToLower(strings.TrimSpace(string(bytes.TrimPrefix(head, []byte{0xef, 0xbb, 0xbf}))))
	for _, marker := range []string{"<svg", "<?xml", "<!doctype", "<html", "<script", "<iframe", "<head", "<body"} {
		if strings.Contains(s, marker) {
			return true
		}
	}
	return false
}

// validatePNG checks PNG header decoding, chunk framing, CRC32 integrity,
// exact IEND termination (rejecting trailing polyglot data), and dimension bounds.
func validatePNG(data []byte) (int, int, error) {
	cfg, err := png.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return 0, 0, &DeskDaemonError{Code: DeskDaemonCodeBadRequest, Message: "invalid PNG image"}
	}
	if err := checkDeskImageDimensions(cfg.Width, cfg.Height); err != nil {
		return 0, 0, err
	}
	off := 8
	sawIHDR := false
	sawIDAT := false
	sawIEND := false
	for off < len(data) {
		if len(data)-off < 12 {
			return 0, 0, &DeskDaemonError{Code: DeskDaemonCodeBadRequest, Message: "truncated PNG chunk"}
		}
		chunkLen := int(binary.BigEndian.Uint32(data[off : off+4]))
		if chunkLen < 0 || chunkLen > len(data)-off-12 {
			return 0, 0, &DeskDaemonError{Code: DeskDaemonCodeBadRequest, Message: "invalid PNG chunk length"}
		}
		chunkType := data[off+4 : off+8]
		for _, c := range chunkType {
			if (c < 'A' || c > 'Z') && (c < 'a' || c > 'z') {
				return 0, 0, &DeskDaemonError{Code: DeskDaemonCodeBadRequest, Message: "invalid PNG chunk type"}
			}
		}
		chunkBody := data[off+8 : off+8+chunkLen]
		wantCRC := binary.BigEndian.Uint32(data[off+8+chunkLen : off+12+chunkLen])
		if crc32.ChecksumIEEE(data[off+4:off+8+chunkLen]) != wantCRC {
			return 0, 0, &DeskDaemonError{Code: DeskDaemonCodeBadRequest, Message: "corrupt PNG chunk CRC"}
		}
		off += 12 + chunkLen
		switch string(chunkType) {
		case "IHDR":
			if sawIHDR || chunkLen != 13 {
				return 0, 0, &DeskDaemonError{Code: DeskDaemonCodeBadRequest, Message: "invalid PNG IHDR chunk"}
			}
			_ = chunkBody
			sawIHDR = true
		case "IDAT":
			sawIDAT = true
		case "IEND":
			if chunkLen != 0 || off != len(data) {
				return 0, 0, &DeskDaemonError{Code: DeskDaemonCodeBadRequest, Message: "invalid trailing data after PNG IEND"}
			}
			sawIEND = true
		}
	}
	if !sawIHDR || !sawIDAT || !sawIEND {
		return 0, 0, &DeskDaemonError{Code: DeskDaemonCodeBadRequest, Message: "incomplete PNG image"}
	}
	return cfg.Width, cfg.Height, nil
}

// Bound concurrent full JPEG decodes as well as individual image dimensions.
// Progressive images can use substantially more scratch space than the file.
var deskJPEGDecodeMu sync.Mutex

func validateJPEG(data []byte) (int, int, error) {
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return 0, 0, &DeskDaemonError{Code: DeskDaemonCodeBadRequest, Message: "invalid JPEG image"}
	}
	if err := checkDeskImageDimensions(cfg.Width, cfg.Height); err != nil {
		return 0, 0, err
	}
	if !deskJPEGEndsCleanly(data) {
		return 0, 0, &DeskDaemonError{Code: DeskDaemonCodeBadRequest, Message: "invalid JPEG frame boundary"}
	}
	deskJPEGDecodeMu.Lock()
	defer deskJPEGDecodeMu.Unlock()
	if _, err := jpeg.Decode(bytes.NewReader(data)); err != nil {
		return 0, 0, &DeskDaemonError{Code: DeskDaemonCodeBadRequest, Message: "invalid JPEG scan data"}
	}
	return cfg.Width, cfg.Height, nil
}

// image/jpeg validates the scans but does not report the logical end offset
// (and its buffered reader can read ahead). Walk segment lengths outside
// scans and marker escapes inside them to require one image ending at EOF.
func deskJPEGEndsCleanly(data []byte) bool {
	if !bytes.HasPrefix(data, []byte{0xff, 0xd8}) {
		return false
	}
	data = data[2:]
	inScan, sawScan := false, false
	for len(data) > 0 {
		if inScan {
			i := bytes.IndexByte(data, 0xff)
			if i < 0 {
				return false
			}
			data = data[i:]
		}
		if data[0] != 0xff {
			return false
		}
		for len(data) > 0 && data[0] == 0xff { // marker prefix and optional fill
			data = data[1:]
		}
		if len(data) == 0 {
			return false
		}
		marker := data[0]
		data = data[1:]
		switch {
		case marker == 0xd9: // end of image
			return sawScan && len(data) == 0
		case marker == 0x00 || (marker >= 0xd0 && marker <= 0xd7): // stuffed byte or restart
			if !inScan {
				return false
			}
			continue
		case marker == 0xd8 || marker == 0x01: // unexpected standalone marker
			return false
		}
		if len(data) < 2 {
			return false
		}
		n := int(binary.BigEndian.Uint16(data)) // includes the two length bytes
		if n < 2 || n > len(data) {
			return false
		}
		data = data[n:]
		inScan = marker == 0xda // Start of Scan; progressive images have several
		sawScan = sawScan || inScan
	}
	return false
}

// validateGIF validates GIF dimensions, full frame structure via gif.Decode
// (defeating header-only GIF89a<script> polyglots), and clean 0x3B trailer.
func validateGIF(data []byte) (int, int, error) {
	cfg, err := gif.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return 0, 0, &DeskDaemonError{Code: DeskDaemonCodeBadRequest, Message: "invalid GIF image"}
	}
	if err := checkDeskImageDimensions(cfg.Width, cfg.Height); err != nil {
		return 0, 0, err
	}
	if _, err := gif.Decode(bytes.NewReader(data)); err != nil {
		return 0, 0, &DeskDaemonError{Code: DeskDaemonCodeBadRequest, Message: "invalid GIF frame data"}
	}
	// Walk top-level GIF blocks to ensure exact 0x3B trailer at EOF (no trailing polyglot).
	if !gifEndsCleanly(data) {
		return 0, 0, &DeskDaemonError{Code: DeskDaemonCodeBadRequest, Message: "invalid trailing data in GIF image"}
	}
	return cfg.Width, cfg.Height, nil
}

func gifEndsCleanly(data []byte) bool {
	if len(data) < 14 {
		return false
	}
	off := 13
	packed := data[10]
	if packed&0x80 != 0 {
		gctSize := 3 * (1 << ((packed & 0x07) + 1))
		if off+gctSize > len(data) {
			return false
		}
		off += gctSize
	}
	skipSubBlocks := func() bool {
		for {
			if off >= len(data) {
				return false
			}
			sz := int(data[off])
			off++
			if sz == 0 {
				return true
			}
			if off+sz > len(data) {
				return false
			}
			off += sz
		}
	}
	for off < len(data) {
		b := data[off]
		off++
		switch b {
		case 0x3b: // Trailer
			return off == len(data)
		case 0x21: // Extension
			if off >= len(data) {
				return false
			}
			off++ // label
			if !skipSubBlocks() {
				return false
			}
		case 0x2c: // Image Descriptor
			if off+9 > len(data) {
				return false
			}
			lctPacked := data[off+8]
			off += 9
			if lctPacked&0x80 != 0 {
				lctSize := 3 * (1 << ((lctPacked & 0x07) + 1))
				if off+lctSize > len(data) {
					return false
				}
				off += lctSize
			}
			if off >= len(data) {
				return false
			}
			off++ // LZW minimum code size
			if !skipSubBlocks() {
				return false
			}
		default:
			return false
		}
	}
	return false
}

// validateWebP verifies RIFF/WEBP container bounds, chunk framing (zero
// trailing data), and VP8 / VP8L / VP8X bitstream header + dimensions.
func validateWebP(data []byte) (int, int, error) {
	if len(data) < 20 {
		return 0, 0, &DeskDaemonError{Code: DeskDaemonCodeBadRequest, Message: "truncated WebP image"}
	}
	riffSize := int64(binary.LittleEndian.Uint32(data[4:8]))
	if riffSize < 12 || riffSize+8 != int64(len(data)) {
		return 0, 0, &DeskDaemonError{Code: DeskDaemonCodeBadRequest, Message: "invalid WebP RIFF container size"}
	}
	off := 12
	width, height := 0, 0
	hasVP8X := false
	hasBitstream := false
	for off < len(data) {
		if len(data)-off < 8 {
			return 0, 0, &DeskDaemonError{Code: DeskDaemonCodeBadRequest, Message: "truncated WebP chunk header"}
		}
		fourCC := string(data[off : off+4])
		for i := 0; i < 4; i++ {
			c := fourCC[i]
			if c < 0x20 || c > 0x7e {
				return 0, 0, &DeskDaemonError{Code: DeskDaemonCodeBadRequest, Message: "invalid WebP chunk FourCC"}
			}
		}
		chunkSize := int(binary.LittleEndian.Uint32(data[off+4 : off+8]))
		if chunkSize < 0 || chunkSize > len(data)-off-8 {
			return 0, 0, &DeskDaemonError{Code: DeskDaemonCodeBadRequest, Message: "invalid WebP chunk size"}
		}
		payload := data[off+8 : off+8+chunkSize]
		off += 8 + chunkSize
		if chunkSize%2 == 1 {
			if off >= len(data) || data[off] != 0x00 {
				return 0, 0, &DeskDaemonError{Code: DeskDaemonCodeBadRequest, Message: "invalid WebP chunk padding"}
			}
			off++
		}
		switch fourCC {
		case "VP8 ":
			if len(payload) < 10 {
				return 0, 0, &DeskDaemonError{Code: DeskDaemonCodeBadRequest, Message: "truncated WebP VP8 header"}
			}
			// Keyframe bit (bit 0 of frame tag) must be 0, followed by 0x9d 0x01 0x2a sync code.
			if payload[0]&0x01 != 0 || payload[3] != 0x9d || payload[4] != 0x01 || payload[5] != 0x2a {
				return 0, 0, &DeskDaemonError{Code: DeskDaemonCodeBadRequest, Message: "invalid WebP VP8 bitstream signature"}
			}
			if !hasVP8X && !hasBitstream {
				width = int(binary.LittleEndian.Uint16(payload[6:8]) & 0x3fff)
				height = int(binary.LittleEndian.Uint16(payload[8:10]) & 0x3fff)
			}
			hasBitstream = true
		case "VP8L":
			if len(payload) < 5 || payload[0] != 0x2f {
				return 0, 0, &DeskDaemonError{Code: DeskDaemonCodeBadRequest, Message: "invalid WebP VP8L bitstream signature"}
			}
			if !hasVP8X && !hasBitstream {
				bits := binary.LittleEndian.Uint32(payload[1:5])
				width = int(bits&0x3fff) + 1
				height = int((bits>>14)&0x3fff) + 1
			}
			hasBitstream = true
		case "VP8X":
			if hasVP8X || hasBitstream {
				return 0, 0, &DeskDaemonError{Code: DeskDaemonCodeBadRequest, Message: "unexpected WebP VP8X chunk"}
			}
			if len(payload) < 10 {
				return 0, 0, &DeskDaemonError{Code: DeskDaemonCodeBadRequest, Message: "truncated WebP VP8X header"}
			}
			// Reserved bits in VP8X flags byte must be 0.
			if payload[0]&0xc1 != 0 || payload[1] != 0 || payload[2] != 0 || payload[3] != 0 {
				return 0, 0, &DeskDaemonError{Code: DeskDaemonCodeBadRequest, Message: "invalid WebP VP8X flags"}
			}
			if payload[0]&0x02 != 0 { // VP8X animation feature flag
				return 0, 0, deskAnimatedWebPError()
			}
			wMinus1 := int(payload[4]) | int(payload[5])<<8 | int(payload[6])<<16
			hMinus1 := int(payload[7]) | int(payload[8])<<8 | int(payload[9])<<16
			width = wMinus1 + 1
			height = hMinus1 + 1
			hasVP8X = true
		case "ANIM", "ANMF":
			return 0, 0, deskAnimatedWebPError()
		}
	}
	if !hasBitstream {
		return 0, 0, &DeskDaemonError{Code: DeskDaemonCodeBadRequest, Message: "WebP container missing image chunk"}
	}
	if err := checkDeskImageDimensions(width, height); err != nil {
		return 0, 0, err
	}
	return width, height, nil
}

// The supported codecs do not include a WebP animation decoder. An outer
// frame header is not a validated image, so decline animation altogether.
func deskAnimatedWebPError() error {
	return &DeskDaemonError{Code: DeskDaemonCodeBadRequest, Message: "animated WebP is not supported; use a still image"}
}

// StoreDeskAttachment validates image bytes and persists them atomically into
// <state>/desk/daemon/attachments/ (0700 dir, 0600 files).
func StoreDeskAttachment(data []byte, name string) (DeskAttachmentRef, error) {
	ref, err := ValidateDeskAttachment(data, name)
	if err != nil {
		return DeskAttachmentRef{}, err
	}
	id, err := newDeskAttachmentID()
	if err != nil {
		return DeskAttachmentRef{}, err
	}
	ref.ID = id
	if err := rpcPrivateDir(deskStateDir()); err != nil {
		return DeskAttachmentRef{}, err
	}
	if err := rpcPrivateDir(deskDaemonDir()); err != nil {
		return DeskAttachmentRef{}, err
	}
	dir := deskDaemonAttachmentsDir()
	if err := rpcPrivateDir(dir); err != nil {
		return DeskAttachmentRef{}, err
	}
	blobPath, err := deskAttachmentSafePath(dir, id, ".blob")
	if err != nil {
		return DeskAttachmentRef{}, err
	}
	metaPath, err := deskAttachmentSafePath(dir, id, ".json")
	if err != nil {
		return DeskAttachmentRef{}, err
	}
	if err := writeAtomicMode(blobPath, data, 0o600); err != nil {
		return DeskAttachmentRef{}, err
	}
	if err := rpcSave(metaPath, ref); err != nil {
		_ = os.Remove(blobPath)
		return DeskAttachmentRef{}, err
	}
	return ref, nil
}

func readBoundedRegularFile(path string, maxBytes int64) ([]byte, error) {
	fi, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
		return nil, &DeskDaemonError{Code: DeskDaemonCodeBadRequest, Message: "attachment file is not a regular file"}
	}
	if fi.Size() > maxBytes {
		return nil, &DeskDaemonError{
			Code:    DeskDaemonCodePayloadTooLarge,
			Message: fmt.Sprintf("image attachment exceeds %d byte limit (5 MiB)", maxBytes),
		}
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, &DeskDaemonError{
			Code:    DeskDaemonCodePayloadTooLarge,
			Message: fmt.Sprintf("image attachment exceeds %d byte limit (5 MiB)", maxBytes),
		}
	}
	return data, nil
}

// LoadDeskAttachmentBlob loads and re-verifies a stored attachment's metadata
// and raw image bytes from <state>/desk/daemon/attachments/.
func LoadDeskAttachmentBlob(id string) (DeskAttachmentRef, []byte, error) {
	dir := deskDaemonAttachmentsDir()
	metaPath, err := deskAttachmentSafePath(dir, id, ".json")
	if err != nil {
		return DeskAttachmentRef{}, nil, err
	}
	blobPath, err := deskAttachmentSafePath(dir, id, ".blob")
	if err != nil {
		return DeskAttachmentRef{}, nil, err
	}
	fi, err := os.Lstat(metaPath)
	if errors.Is(err, fs.ErrNotExist) {
		return DeskAttachmentRef{}, nil, &DeskDaemonError{Code: DeskDaemonCodeNotFound, Message: "attachment not found"}
	}
	if err != nil {
		return DeskAttachmentRef{}, nil, err
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
		return DeskAttachmentRef{}, nil, &DeskDaemonError{Code: DeskDaemonCodeNotFound, Message: "attachment not found"}
	}
	var meta DeskAttachmentRef
	if err := rpcLoad(metaPath, &meta); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return DeskAttachmentRef{}, nil, &DeskDaemonError{Code: DeskDaemonCodeNotFound, Message: "attachment not found"}
		}
		return DeskAttachmentRef{}, nil, err
	}
	if meta.ID != id || !isAllowedDeskAttachmentMIME(meta.MIMEType) {
		return DeskAttachmentRef{}, nil, &DeskDaemonError{Code: DeskDaemonCodeNotFound, Message: "attachment metadata invalid"}
	}
	blob, err := readBoundedRegularFile(blobPath, deskAttachmentMaxBytes)
	if errors.Is(err, fs.ErrNotExist) {
		return DeskAttachmentRef{}, nil, &DeskDaemonError{Code: DeskDaemonCodeNotFound, Message: "attachment not found"}
	}
	if err != nil {
		return DeskAttachmentRef{}, nil, err
	}
	sniffedMIME, w, h, err := validateDeskAttachmentBytes(blob)
	if err != nil || sniffedMIME != meta.MIMEType {
		return DeskAttachmentRef{}, nil, &DeskDaemonError{Code: DeskDaemonCodeBadRequest, Message: "stored attachment failed integrity verification"}
	}
	if meta.SHA256 != "" && sha256Hex(blob) != meta.SHA256 {
		return DeskAttachmentRef{}, nil, &DeskDaemonError{Code: DeskDaemonCodeBadRequest, Message: "stored attachment digest mismatch"}
	}
	meta.Bytes = int64(len(blob))
	if meta.Width == 0 {
		meta.Width = w
	}
	if meta.Height == 0 {
		meta.Height = h
	}
	meta.Name = sanitizeDeskAttachmentName(meta.Name, meta.MIMEType)
	return meta, blob, nil
}

// ResolveDeskAttachments validates a list of attachment IDs for a desk message,
// verifying count bounds, format, existence, and integrity.
func ResolveDeskAttachments(ids []string) ([]DeskAttachmentRef, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	if len(ids) > deskAttachmentMaxPerMessage {
		return nil, &DeskDaemonError{
			Code:    DeskDaemonCodeBadRequest,
			Message: fmt.Sprintf("too many image attachments (%d; max %d per message)", len(ids), deskAttachmentMaxPerMessage),
		}
	}
	refs := make([]DeskAttachmentRef, 0, len(ids))
	for _, rawID := range ids {
		id := strings.TrimSpace(rawID)
		meta, _, err := LoadDeskAttachmentBlob(id)
		if err != nil {
			var de *DeskDaemonError
			if errors.As(err, &de) && de.Code == DeskDaemonCodeNotFound {
				return nil, &DeskDaemonError{
					Code:    DeskDaemonCodeBadRequest,
					Message: fmt.Sprintf("unknown or missing attachment %q", id),
				}
			}
			return nil, err
		}
		refs = append(refs, meta)
	}
	return refs, nil
}

// loadDeskAttachmentsForRPC loads persisted attachment blobs and encodes them
// into pi --mode rpc ImageContent objects ({type:"image", data:<b64>, mimeType:<mime>}).
func loadDeskAttachmentsForRPC(refs []DeskAttachmentRef) ([]deskRPCImageContent, error) {
	if len(refs) == 0 {
		return nil, nil
	}
	if len(refs) > deskAttachmentMaxPerMessage {
		return nil, &DeskDaemonError{
			Code:    DeskDaemonCodeBadRequest,
			Message: fmt.Sprintf("too many image attachments (%d; max %d per message)", len(refs), deskAttachmentMaxPerMessage),
		}
	}
	out := make([]deskRPCImageContent, 0, len(refs))
	for _, ref := range refs {
		meta, blob, err := LoadDeskAttachmentBlob(ref.ID)
		if err != nil {
			return nil, fmt.Errorf("attachment %s: %w", ref.ID, err)
		}
		out = append(out, deskRPCImageContent{
			Type:     "image",
			Data:     base64.StdEncoding.EncodeToString(blob),
			MIMEType: meta.MIMEType,
		})
	}
	return out, nil
}

// scrubRPCTranscriptImages strips inline image payloads of any size from raw
// pi-rpc stdout records before persisting them to the daemon's events.jsonl
// audit log so image blobs are not duplicated in JSONL transcripts.
func scrubRPCTranscriptImages(raw []byte) []byte {
	// Pi normally emits literal type strings. An escaped type value must
	// still pass through the JSON decoder before deciding to keep the record.
	if !bytes.Contains(raw, []byte(`"image"`)) && !bytes.Contains(raw, []byte(`\u`)) {
		return raw
	}
	var obj map[string]any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber() // keep other audit fields exact when rewriting the record
	if err := dec.Decode(&obj); err != nil {
		return []byte(`{"type":"transcript_error","error":"invalid RPC record"}`)
	}
	if !scrubImageDataInValue(obj) {
		return raw
	}
	b, err := json.Marshal(obj)
	if err != nil {
		return []byte(`{"type":"transcript_error","error":"could not redact RPC record"}`)
	}
	return b
}

func scrubImageDataInValue(v any) bool {
	changed := false
	switch x := v.(type) {
	case map[string]any:
		if t, ok := x["type"].(string); ok && t == "image" {
			if data, ok := x["data"].(string); ok {
				x["data"] = fmt.Sprintf("[omitted %d bytes base64 image data]", len(data))
				changed = true
			}
		}
		for _, val := range x {
			if scrubImageDataInValue(val) {
				changed = true
			}
		}
	case []any:
		for _, item := range x {
			if scrubImageDataInValue(item) {
				changed = true
			}
		}
	}
	return changed
}

// formatDeskAttachmentSize formats byte sizes concisely for TUI chips & labels.
func formatDeskAttachmentSize(n int64) string {
	switch {
	case n < 1024:
		return fmt.Sprintf("%d B", n)
	case n < 1024*1024:
		return fmt.Sprintf("%.1f KB", float64(n)/1024)
	default:
		return fmt.Sprintf("%.1f MB", float64(n)/(1024*1024))
	}
}

func shortDeskAttachmentMIME(mimeType string) string {
	switch mimeType {
	case "image/png":
		return "PNG"
	case "image/jpeg":
		return "JPEG"
	case "image/webp":
		return "WebP"
	case "image/gif":
		return "GIF"
	default:
		return "IMG"
	}
}

func formatDeskAttachmentSummary(ref DeskAttachmentRef) string {
	name := sanitizeDeskAttachmentName(ref.Name, ref.MIMEType)
	parts := []string{name, shortDeskAttachmentMIME(ref.MIMEType)}
	if ref.Width > 0 && ref.Height > 0 {
		parts = append(parts, fmt.Sprintf("%dx%d", ref.Width, ref.Height))
	}
	if ref.Bytes > 0 {
		parts = append(parts, formatDeskAttachmentSize(ref.Bytes))
	}
	return strings.Join(parts, " · ")
}

// ---------------------------------------------------------------------------
// Local image file path detection & loading (Desk TUI)
// ---------------------------------------------------------------------------

func hasRecognizedImageExt(p string) bool {
	switch strings.ToLower(filepath.Ext(p)) {
	case ".png", ".jpg", ".jpeg", ".webp", ".gif", ".svg":
		return true
	default:
		return false
	}
}

// parseDeskPastedImagePaths inspects a bracketed-paste string and returns
// local file paths when the entire paste consists solely of one or more local
// image file paths (plain paths, shell-quoted paths, backslash-escaped spaces,
// `~/...`, or `file://...` URIs). Normal prose is never mistaken for paths.
func parseDeskPastedImagePaths(raw string) ([]string, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || len(trimmed) > 8192 {
		return nil, false
	}
	tokens := splitDeskPastedTokens(trimmed)
	if len(tokens) == 0 || len(tokens) > deskAttachmentMaxPerMessage+4 {
		return nil, false
	}
	home, _ := os.UserHomeDir()
	out := make([]string, 0, len(tokens))
	for _, tok := range tokens {
		p, ok := normalizeDeskLocalImagePath(tok, home)
		if !ok {
			return nil, false
		}
		out = append(out, p)
	}
	return out, true
}

func splitDeskPastedTokens(s string) []string {
	var tokens []string
	var cur strings.Builder
	inSingle := false
	inDouble := false
	escaped := false
	hasToken := false

	flush := func() {
		if hasToken {
			tokens = append(tokens, cur.String())
			cur.Reset()
			hasToken = false
		}
	}
	for _, r := range s {
		if escaped {
			cur.WriteRune(r)
			hasToken = true
			escaped = false
			continue
		}
		if inSingle {
			if r == '\'' {
				inSingle = false
			} else {
				cur.WriteRune(r)
			}
			hasToken = true
			continue
		}
		if inDouble {
			if r == '"' {
				inDouble = false
			} else if r == '\\' {
				escaped = true
			} else {
				cur.WriteRune(r)
			}
			hasToken = true
			continue
		}
		switch {
		case r == '\\':
			escaped = true
			hasToken = true
		case r == '\'':
			inSingle = true
			hasToken = true
		case r == '"':
			inDouble = true
			hasToken = true
		case unicode.IsSpace(r):
			flush()
		default:
			cur.WriteRune(r)
			hasToken = true
		}
	}
	if inSingle || inDouble || escaped {
		return nil
	}
	flush()
	return tokens
}

func normalizeDeskLocalImagePath(tok, home string) (string, bool) {
	tok = strings.TrimSpace(tok)
	if tok == "" {
		return "", false
	}
	var p string
	if strings.HasPrefix(strings.ToLower(tok), "file://") {
		u, err := url.Parse(tok)
		if err != nil || !strings.EqualFold(u.Scheme, "file") {
			return "", false
		}
		if u.Host != "" && !strings.EqualFold(u.Host, "localhost") {
			return "", false
		}
		// url.Parse already decoded Path. A remaining "%20" is part of the filename.
		p = u.Path
	} else {
		switch {
		case strings.HasPrefix(tok, "/"), strings.HasPrefix(tok, "./"), strings.HasPrefix(tok, "../"):
			p = tok
		case strings.HasPrefix(tok, "~/"):
			if home == "" {
				return "", false
			}
			p = filepath.Join(home, strings.TrimPrefix(tok, "~/"))
		default:
			return "", false
		}
	}
	if !hasRecognizedImageExt(p) {
		return "", false
	}
	return filepath.Clean(p), true
}

// loadDeskLocalImageFile reads and validates a local image file for staging in
// the Desk TUI composer.
func loadDeskLocalImageFile(path string) (deskStagedAttachment, error) {
	path = strings.TrimSpace(path)
	if strings.HasPrefix(strings.ToLower(path), "file://") {
		home, _ := os.UserHomeDir()
		if norm, ok := normalizeDeskLocalImagePath(path, home); ok {
			path = norm
		}
	} else if strings.HasPrefix(path, "~/") {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			path = filepath.Join(home, strings.TrimPrefix(path, "~/"))
		}
	}
	fi, err := os.Stat(path)
	if err != nil {
		return deskStagedAttachment{}, err
	}
	if !fi.Mode().IsRegular() {
		return deskStagedAttachment{}, fmt.Errorf("%s is not a regular file", filepath.Base(path))
	}
	if fi.Size() > deskAttachmentMaxBytes {
		return deskStagedAttachment{}, &DeskDaemonError{
			Code:    DeskDaemonCodePayloadTooLarge,
			Message: fmt.Sprintf("%s exceeds 5 MiB limit", filepath.Base(path)),
		}
	}
	f, err := os.Open(path)
	if err != nil {
		return deskStagedAttachment{}, err
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, deskAttachmentMaxBytes+1))
	if err != nil {
		return deskStagedAttachment{}, err
	}
	ref, err := ValidateDeskAttachment(data, filepath.Base(path))
	if err != nil {
		return deskStagedAttachment{}, err
	}
	return deskStagedAttachment{Data: data, Ref: ref}, nil
}

// ---------------------------------------------------------------------------
// Cross-platform clipboard image reader (Desk TUI)
// ---------------------------------------------------------------------------

type deskClipboardEnv struct {
	goos     string
	getenv   func(string) string
	lookPath func(string) (string, error)
	run      func(ctx context.Context, name string, args ...string) ([]byte, error)
}

func defaultDeskClipboardEnv() deskClipboardEnv {
	return deskClipboardEnv{
		goos:     runtime.GOOS,
		getenv:   os.Getenv,
		lookPath: exec.LookPath,
		run:      runDeskClipboardCommand,
	}
}

func runDeskClipboardCommand(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	var out bytes.Buffer
	var errBuf bytes.Buffer
	cmd.Stdout = &limitedBytesWriter{w: &out, limit: deskAttachmentMaxBytes + 1}
	cmd.Stderr = &limitedBytesWriter{w: &errBuf, limit: 4096}
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(errBuf.String())
		if msg != "" {
			return nil, fmt.Errorf("%s: %s", name, msg)
		}
		return nil, err
	}
	return out.Bytes(), nil
}

type limitedBytesWriter struct {
	w     *bytes.Buffer
	limit int
}

func (l *limitedBytesWriter) Write(p []byte) (int, error) {
	rem := l.limit - l.w.Len()
	if rem > 0 {
		if len(p) > rem {
			l.w.Write(p[:rem])
		} else {
			l.w.Write(p)
		}
	}
	return len(p), nil
}

func pickClipboardImageMIME(targetsOutput []byte) (string, bool) {
	avail := map[string]bool{}
	for _, line := range strings.Split(string(targetsOutput), "\n") {
		t := strings.ToLower(strings.TrimSpace(line))
		if semi := strings.IndexByte(t, ';'); semi >= 0 {
			t = strings.TrimSpace(t[:semi])
		}
		if t != "" {
			avail[t] = true
		}
	}
	for _, want := range deskAttachmentClipboardMIMEs {
		if avail[want] {
			return want, true
		}
	}
	return "", false
}

func readClipboardImage(ctx context.Context) (deskStagedAttachment, error) {
	return readClipboardImageWithEnv(ctx, defaultDeskClipboardEnv())
}

func readClipboardImageWithEnv(ctx context.Context, env deskClipboardEnv) (deskStagedAttachment, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithTimeout(ctx, deskAttachmentClipboardWait)
	defer cancel()

	if env.goos == "" {
		env.goos = runtime.GOOS
	}
	if env.getenv == nil {
		env.getenv = os.Getenv
	}
	if env.lookPath == nil {
		env.lookPath = exec.LookPath
	}
	if env.run == nil {
		env.run = runDeskClipboardCommand
	}

	if env.goos == "darwin" {
		return readClipboardImageDarwin(ctx, env)
	}
	return readClipboardImageUnix(ctx, env)
}

func readClipboardImageUnix(ctx context.Context, env deskClipboardEnv) (deskStagedAttachment, error) {
	hasWayland := strings.TrimSpace(env.getenv("WAYLAND_DISPLAY")) != ""
	hasX11 := strings.TrimSpace(env.getenv("DISPLAY")) != ""

	tryWayland := func() (deskStagedAttachment, bool, error) {
		if _, err := env.lookPath("wl-paste"); err != nil {
			return deskStagedAttachment{}, false, nil
		}
		typesOut, err := env.run(ctx, "wl-paste", "--list-types")
		if err != nil {
			return deskStagedAttachment{}, true, errors.New("clipboard is empty or has no image (wl-paste)")
		}
		if mimeType, ok := pickClipboardImageMIME(typesOut); ok {
			data, err := env.run(ctx, "wl-paste", "--no-newline", "--type", mimeType)
			if err != nil {
				return deskStagedAttachment{}, true, fmt.Errorf("failed reading clipboard image via wl-paste: %w", err)
			}
			ref, err := ValidateDeskAttachment(data, "clipboard"+deskAttachmentExtForMIME(mimeType))
			if err != nil {
				return deskStagedAttachment{}, true, err
			}
			return deskStagedAttachment{Data: data, Ref: ref}, true, nil
		}
		// Fallback: check if clipboard carries a copied local image file path (text/uri-list or text/plain).
		if txt, err := env.run(ctx, "wl-paste", "--no-newline"); err == nil {
			if att, ok, ferr := tryClipboardTextAsLocalImage(string(txt)); ok {
				return att, true, ferr
			}
		}
		return deskStagedAttachment{}, true, errors.New("clipboard does not contain an image (PNG, JPEG, WebP, or GIF)")
	}

	tryXclip := func() (deskStagedAttachment, bool, error) {
		if _, err := env.lookPath("xclip"); err != nil {
			return deskStagedAttachment{}, false, nil
		}
		targets, err := env.run(ctx, "xclip", "-selection", "clipboard", "-t", "TARGETS", "-o")
		if err != nil {
			return deskStagedAttachment{}, true, errors.New("clipboard is empty or has no image (xclip)")
		}
		if mimeType, ok := pickClipboardImageMIME(targets); ok {
			data, err := env.run(ctx, "xclip", "-selection", "clipboard", "-t", mimeType, "-o")
			if err != nil {
				return deskStagedAttachment{}, true, fmt.Errorf("failed reading clipboard image via xclip: %w", err)
			}
			ref, err := ValidateDeskAttachment(data, "clipboard"+deskAttachmentExtForMIME(mimeType))
			if err != nil {
				return deskStagedAttachment{}, true, err
			}
			return deskStagedAttachment{Data: data, Ref: ref}, true, nil
		}
		if txt, err := env.run(ctx, "xclip", "-selection", "clipboard", "-o"); err == nil {
			if att, ok, ferr := tryClipboardTextAsLocalImage(string(txt)); ok {
				return att, true, ferr
			}
		}
		return deskStagedAttachment{}, true, errors.New("clipboard does not contain an image (PNG, JPEG, WebP, or GIF)")
	}

	tryXsel := func() (deskStagedAttachment, bool, error) {
		if _, err := env.lookPath("xsel"); err != nil {
			return deskStagedAttachment{}, false, nil
		}
		if txt, err := env.run(ctx, "xsel", "--clipboard", "--output"); err == nil {
			if att, ok, ferr := tryClipboardTextAsLocalImage(string(txt)); ok {
				return att, true, ferr
			}
		}
		return deskStagedAttachment{}, true, errors.New("xsel only supports text clipboards; install xclip (X11) or wl-paste (Wayland) for clipboard images, or paste an image file path")
	}

	if hasWayland {
		if att, used, err := tryWayland(); used {
			// XWayland may expose a different selection. Once wl-paste is
			// used, even an empty, unreadable or invalid selection is final.
			return att, err
		}
	}
	if hasX11 {
		if att, used, err := tryXclip(); used {
			return att, err
		}
		if att, used, err := tryXsel(); used {
			return att, err
		}
	}
	// If neither WAYLAND_DISPLAY nor DISPLAY was set, still probe installed tools gracefully.
	if !hasWayland {
		if att, used, err := tryWayland(); used {
			return att, err
		}
	}
	if !hasX11 {
		if att, used, err := tryXclip(); used {
			return att, err
		}
		if att, used, err := tryXsel(); used {
			return att, err
		}
	}
	return deskStagedAttachment{}, errors.New("no clipboard image tool found (install wl-paste on Wayland, xclip on X11, or paste a local image path)")
}

func readClipboardImageDarwin(ctx context.Context, env deskClipboardEnv) (deskStagedAttachment, error) {
	if _, err := env.lookPath("pngpaste"); err == nil {
		data, err := env.run(ctx, "pngpaste", "-")
		if err == nil && len(data) > 0 {
			ref, verr := ValidateDeskAttachment(data, "clipboard.png")
			if verr != nil {
				return deskStagedAttachment{}, verr
			}
			return deskStagedAttachment{Data: data, Ref: ref}, nil
		}
		if _, perr := env.lookPath("pbpaste"); perr == nil {
			if txt, terr := env.run(ctx, "pbpaste"); terr == nil {
				if att, ok, ferr := tryClipboardTextAsLocalImage(string(txt)); ok {
					return att, ferr
				}
			}
		}
		return deskStagedAttachment{}, errors.New("clipboard does not contain an image (PNG, JPEG, WebP, or GIF)")
	}
	if _, err := env.lookPath("osascript"); err == nil {
		tmp, terr := os.CreateTemp("", "qm-clip-*.img")
		if terr != nil {
			return deskStagedAttachment{}, terr
		}
		tmpPath := tmp.Name()
		_ = tmp.Close()
		_ = os.Chmod(tmpPath, 0o600)
		defer func() { _ = os.Remove(tmpPath) }()

		script := `on run argv
set outPath to item 1 of argv
try
  set imgData to the clipboard as «class PNGf»
on error
  set imgData to the clipboard as JPEG picture
end try
set f to open for access POSIX file outPath with write permission
set eof of f to 0
write imgData to f
close access f
end run`
		if _, err := env.run(ctx, "osascript", "-e", script, tmpPath); err == nil {
			data, rerr := readBoundedRegularFile(tmpPath, deskAttachmentMaxBytes)
			if rerr == nil && len(data) > 0 {
				ref, verr := ValidateDeskAttachment(data, "clipboard.png")
				if verr != nil {
					return deskStagedAttachment{}, verr
				}
				ref.Name = sanitizeDeskAttachmentName("clipboard"+deskAttachmentExtForMIME(ref.MIMEType), ref.MIMEType)
				return deskStagedAttachment{Data: data, Ref: ref}, nil
			}
		}
		if _, perr := env.lookPath("pbpaste"); perr == nil {
			if txt, terr := env.run(ctx, "pbpaste"); terr == nil {
				if att, ok, ferr := tryClipboardTextAsLocalImage(string(txt)); ok {
					return att, ferr
				}
			}
		}
		return deskStagedAttachment{}, errors.New("clipboard does not contain an image (PNG, JPEG, WebP, or GIF)")
	}
	return deskStagedAttachment{}, errors.New("no macOS clipboard image tool found (install pngpaste or use osascript, or paste a local image path)")
}

func tryClipboardTextAsLocalImage(txt string) (deskStagedAttachment, bool, error) {
	paths, ok := parseDeskPastedImagePaths(txt)
	if !ok || len(paths) == 0 {
		return deskStagedAttachment{}, false, nil
	}
	if _, err := os.Stat(paths[0]); err != nil {
		return deskStagedAttachment{}, false, nil
	}
	att, err := loadDeskLocalImageFile(paths[0])
	return att, true, err
}
