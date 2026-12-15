package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func makeTestPNG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetNRGBA(x, y, color.NRGBA{R: uint8(x * 17), G: uint8(y * 31), B: 180, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func makeTestJPEG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	img.SetRGBA(0, 0, color.RGBA{R: 200, G: 100, B: 50, A: 255})
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 85}); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func makeTestGIF(t *testing.T, w, h int) []byte {
	t.Helper()
	pal := color.Palette{color.Black, color.White}
	img := image.NewPaletted(image.Rect(0, 0, w, h), pal)
	img.SetColorIndex(0, 0, 1)
	var buf bytes.Buffer
	if err := gif.Encode(&buf, img, nil); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// makeTestWebPVP8L builds a valid RIFF/WEBP VP8L lossless bitstream header.
func makeTestWebPVP8L(w, h int) []byte {
	bits := uint32((w-1)&0x3fff) | (uint32((h-1)&0x3fff) << 14)
	payload := make([]byte, 6)
	payload[0] = 0x2f
	binary.LittleEndian.PutUint32(payload[1:5], bits)
	payload[5] = 0x00
	var buf bytes.Buffer
	buf.WriteString("RIFF")
	_ = binary.Write(&buf, binary.LittleEndian, uint32(4+8+len(payload)))
	buf.WriteString("WEBP")
	buf.WriteString("VP8L")
	_ = binary.Write(&buf, binary.LittleEndian, uint32(len(payload)))
	buf.Write(payload)
	return buf.Bytes()
}

// makeTestWebPVP8 builds a valid RIFF/WEBP VP8 lossy keyframe header.
func makeTestWebPVP8(w, h int) []byte {
	payload := make([]byte, 10)
	payload[0] = 0x10 // keyframe bit 0 == 0
	payload[3] = 0x9d
	payload[4] = 0x01
	payload[5] = 0x2a
	binary.LittleEndian.PutUint16(payload[6:8], uint16(w))
	binary.LittleEndian.PutUint16(payload[8:10], uint16(h))
	var buf bytes.Buffer
	buf.WriteString("RIFF")
	_ = binary.Write(&buf, binary.LittleEndian, uint32(4+8+len(payload)))
	buf.WriteString("WEBP")
	buf.WriteString("VP8 ")
	_ = binary.Write(&buf, binary.LittleEndian, uint32(len(payload)))
	buf.Write(payload)
	return buf.Bytes()
}

// makeTestWebPVP8X builds a valid RIFF/WEBP VP8X extended header followed by a VP8L bitstream chunk.
func makeTestWebPVP8X(w, h int) []byte {
	vp8x := make([]byte, 10)
	wM1 := w - 1
	hM1 := h - 1
	vp8x[4] = byte(wM1)
	vp8x[5] = byte(wM1 >> 8)
	vp8x[6] = byte(wM1 >> 16)
	vp8x[7] = byte(hM1)
	vp8x[8] = byte(hM1 >> 8)
	vp8x[9] = byte(hM1 >> 16)

	bits := uint32((min(w, 16384)-1)&0x3fff) | (uint32((min(h, 16384)-1)&0x3fff) << 14)
	vp8l := make([]byte, 6)
	vp8l[0] = 0x2f
	binary.LittleEndian.PutUint32(vp8l[1:5], bits)

	var buf bytes.Buffer
	buf.WriteString("RIFF")
	_ = binary.Write(&buf, binary.LittleEndian, uint32(4+8+len(vp8x)+8+len(vp8l)))
	buf.WriteString("WEBP")
	buf.WriteString("VP8X")
	_ = binary.Write(&buf, binary.LittleEndian, uint32(len(vp8x)))
	buf.Write(vp8x)
	buf.WriteString("VP8L")
	_ = binary.Write(&buf, binary.LittleEndian, uint32(len(vp8l)))
	buf.Write(vp8l)
	return buf.Bytes()
}

// makeTestBareWebPVP8X builds an incomplete RIFF/WEBP container with only a VP8X header and no bitstream chunk.
func makeTestBareWebPVP8X(w, h int) []byte {
	payload := make([]byte, 10)
	wM1 := w - 1
	hM1 := h - 1
	payload[4] = byte(wM1)
	payload[5] = byte(wM1 >> 8)
	payload[6] = byte(wM1 >> 16)
	payload[7] = byte(hM1)
	payload[8] = byte(hM1 >> 8)
	payload[9] = byte(hM1 >> 16)
	var buf bytes.Buffer
	buf.WriteString("RIFF")
	_ = binary.Write(&buf, binary.LittleEndian, uint32(4+8+len(payload)))
	buf.WriteString("WEBP")
	buf.WriteString("VP8X")
	_ = binary.Write(&buf, binary.LittleEndian, uint32(len(payload)))
	buf.Write(payload)
	return buf.Bytes()
}

func TestDeskAttachmentValidation(t *testing.T) {
	pngBytes := makeTestPNG(t, 16, 12)
	jpgBytes := makeTestJPEG(t, 24, 18)
	gifBytes := makeTestGIF(t, 8, 6)
	webpL := makeTestWebPVP8L(32, 20)
	webpLossy := makeTestWebPVP8(40, 30)
	webpX := makeTestWebPVP8X(64, 48)

	for _, tc := range []struct {
		name     string
		data     []byte
		rawName  string
		wantMIME string
		wantW    int
		wantH    int
	}{
		{"png", pngBytes, "shot.png", "image/png", 16, 12},
		{"jpeg", jpgBytes, "photo.jpg", "image/jpeg", 24, 18},
		{"gif", gifBytes, "anim.gif", "image/gif", 8, 6},
		{"webp-vp8l", webpL, "diagram.webp", "image/webp", 32, 20},
		{"webp-vp8", webpLossy, "lossy.webp", "image/webp", 40, 30},
		{"webp-vp8x", webpX, "ext.webp", "image/webp", 64, 48},
		// Mismatched extension does not fool magic-byte sniffing.
		{"png-with-svg-ext", pngBytes, "fake.svg", "image/png", 16, 12},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ref, err := ValidateDeskAttachment(tc.data, tc.rawName)
			if err != nil {
				t.Fatalf("ValidateDeskAttachment(%s): %v", tc.name, err)
			}
			if ref.MIMEType != tc.wantMIME || ref.Width != tc.wantW || ref.Height != tc.wantH || ref.Bytes != int64(len(tc.data)) {
				t.Fatalf("got %+v, want mime=%s %dx%d bytes=%d", ref, tc.wantMIME, tc.wantW, tc.wantH, len(tc.data))
			}
			if ref.SHA256 != sha256Hex(tc.data) {
				t.Fatalf("sha256 mismatch")
			}
		})
	}

	// Corrupt CRC in PNG.
	corruptPNG := append([]byte(nil), pngBytes...)
	corruptPNG[len(corruptPNG)-1] ^= 0xff

	// Oversized (5 MiB + 1).
	oversized := make([]byte, deskAttachmentMaxBytes+1)
	copy(oversized, pngBytes)

	for _, tc := range []struct {
		name     string
		data     []byte
		wantCode string
	}{
		{"empty", nil, DeskDaemonCodeBadRequest},
		{"svg-raw", []byte(`<svg xmlns="http://www.w3.org/2000/svg" onload="alert(1)"></svg>`), DeskDaemonCodeBadRequest},
		{"svg-xml", []byte(`<?xml version="1.0"?><svg><script>alert(1)</script></svg>`), DeskDaemonCodeBadRequest},
		{"html", []byte(`<!DOCTYPE html><html><body><script>alert(1)</script></body></html>`), DeskDaemonCodeBadRequest},
		{"javascript", []byte(`window.alert("xss")`), DeskDaemonCodeBadRequest},
		{"gif-script-polyglot", []byte(`GIF89a<script>alert(1)</script>`), DeskDaemonCodeBadRequest},
		{"png-trailing-html-polyglot", append(append([]byte(nil), pngBytes...), []byte(`<script>alert(1)</script>`)...), DeskDaemonCodeBadRequest},
		{"jpeg-trailing-html-polyglot", append(append([]byte(nil), jpgBytes...), []byte(`<script>alert(1)</script>`)...), DeskDaemonCodeBadRequest},
		{"gif-trailing-html-polyglot", append(append([]byte(nil), gifBytes...), []byte(`<script>alert(1)</script>`)...), DeskDaemonCodeBadRequest},
		{"webp-trailing-polyglot", append(append([]byte(nil), webpL...), []byte(`<script>alert(1)</script>`)...), DeskDaemonCodeBadRequest},
		{"png-corrupt-crc", corruptPNG, DeskDaemonCodeBadRequest},
		{"webp-bomb-dims", makeTestWebPVP8X(deskAttachmentMaxDim+10, 100), DeskDaemonCodeBadRequest},
		{"webp-vp8x-without-bitstream", makeTestBareWebPVP8X(64, 48), DeskDaemonCodeBadRequest},
		{"oversized-5mib-plus-1", oversized, DeskDaemonCodePayloadTooLarge},
	} {
		t.Run("reject_"+tc.name, func(t *testing.T) {
			_, err := ValidateDeskAttachment(tc.data, "test.png")
			if err == nil {
				t.Fatalf("expected rejection for %s", tc.name)
			}
			var de *DeskDaemonError
			if !errors.As(err, &de) || de.Code != tc.wantCode {
				t.Fatalf("err = %v (code=%v), want code %s", err, de, tc.wantCode)
			}
		})
	}

	// Filename sanitization strips traversal, control chars, ANSI escapes, and HTML quotes.
	ref, err := ValidateDeskAttachment(pngBytes, "../../evil\x1b[31m\"<script>\nshot.png")
	if err != nil {
		t.Fatal(err)
	}
	if strings.ContainsAny(ref.Name, `/\"'<>`+"\x1b\n") || strings.Contains(ref.Name, "..") {
		t.Fatalf("unsanitized filename: %q", ref.Name)
	}
}

func TestDeskAttachmentStorageAndTraversal(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	pngBytes := makeTestPNG(t, 10, 10)

	ref, err := StoreDeskAttachment(pngBytes, "screen.png")
	if err != nil {
		t.Fatalf("StoreDeskAttachment: %v", err)
	}
	if !deskAttachmentIDRE.MatchString(ref.ID) {
		t.Fatalf("unexpected opaque ID format: %q", ref.ID)
	}

	// Verify 0700 directory and 0600 file permissions.
	dirInfo, err := os.Stat(deskDaemonAttachmentsDir())
	if err != nil {
		t.Fatal(err)
	}
	if dirInfo.Mode().Perm() != 0o700 {
		t.Fatalf("attachments dir perm = %o, want 0700", dirInfo.Mode().Perm())
	}
	for _, ext := range []string{".blob", ".json"} {
		fi, err := os.Stat(filepath.Join(deskDaemonAttachmentsDir(), ref.ID+ext))
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != 0o600 {
			t.Fatalf("%s perm = %o, want 0600", ext, fi.Mode().Perm())
		}
	}

	// Round-trip load succeeds and matches exact bytes.
	gotMeta, gotBlob, err := LoadDeskAttachmentBlob(ref.ID)
	if err != nil {
		t.Fatalf("LoadDeskAttachmentBlob: %v", err)
	}
	if gotMeta.ID != ref.ID || gotMeta.MIMEType != "image/png" || !bytes.Equal(gotBlob, pngBytes) {
		t.Fatalf("round-trip mismatch: meta=%+v len=%d", gotMeta, len(gotBlob))
	}

	// Path traversal and malformed IDs are strictly refused.
	for _, badID := range []string{
		"",
		"short",
		"../daemon",
		"../../etc/passwd",
		"att_1234567890123456/../../secret",
		"att_1234567890123456.json",
		"att_1234567890123456%2fbad",
		strings.Repeat("a", 65),
	} {
		if _, _, err := LoadDeskAttachmentBlob(badID); err == nil {
			t.Fatalf("expected error for bad ID %q", badID)
		}
	}

	// Symlink refusal.
	secretPath := filepath.Join(t.TempDir(), "secret.png")
	if err := os.WriteFile(secretPath, pngBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	symID := "att_symlink0123456789abcdef"
	symMeta := ref
	symMeta.ID = symID
	if err := rpcSave(filepath.Join(deskDaemonAttachmentsDir(), symID+".json"), symMeta); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secretPath, filepath.Join(deskDaemonAttachmentsDir(), symID+".blob")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := LoadDeskAttachmentBlob(symID); err == nil {
		t.Fatal("expected symlinked attachment blob to be refused")
	}

	// Tampered blob fails integrity verification.
	if err := os.WriteFile(filepath.Join(deskDaemonAttachmentsDir(), ref.ID+".blob"), []byte("<svg></svg>"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := LoadDeskAttachmentBlob(ref.ID); err == nil {
		t.Fatal("expected tampered blob to fail verification")
	}
}

func TestDeskDaemonAttachmentRoundTrip(t *testing.T) {
	env := newFakeDeskDaemonEnv(t)
	client, _ := startTestDeskDaemon(t, env.options())

	pngBytes := makeTestPNG(t, 12, 8)
	webpBytes := makeTestWebPVP8L(20, 14)
	gifBytes := makeTestGIF(t, 6, 6)

	att1, err := StoreDeskAttachment(pngBytes, "shot.png")
	if err != nil {
		t.Fatal(err)
	}
	att2, err := StoreDeskAttachment(webpBytes, "diagram.webp")
	if err != nil {
		t.Fatal(err)
	}
	att3, err := StoreDeskAttachment(gifBytes, "clip.gif")
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()

	// 1. Submit text + 2 images -> pi --mode rpc receives exact images array.
	rec1, deduped, err := client.Submit(ctx, DeskSubmitInput{
		InputID:       "img-msg-1",
		ClientID:      "web-test",
		Text:          "Check these screenshots",
		AttachmentIDs: []string{att1.ID, att2.ID},
	})
	if err != nil || deduped {
		t.Fatalf("Submit text+images: rec=%+v deduped=%v err=%v", rec1, deduped, err)
	}
	if len(rec1.Attachments) != 2 || rec1.Attachments[0].ID != att1.ID || rec1.Attachments[1].ID != att2.ID {
		t.Fatalf("admitted attachments = %+v", rec1.Attachments)
	}

	// Idempotent retry with identical text + attachment IDs dedupes without resending.
	rec1Retry, deduped2, err := client.Submit(ctx, DeskSubmitInput{
		InputID:       "img-msg-1",
		ClientID:      "web-test",
		Text:          "Check these screenshots",
		AttachmentIDs: []string{att1.ID, att2.ID},
	})
	if err != nil || !deduped2 || rec1Retry.PayloadSHA256 != rec1.PayloadSHA256 {
		t.Fatalf("idempotent retry: deduped=%v err=%v", deduped2, err)
	}

	// Conflicting attachment list under the same input_id returns 409 conflict.
	if _, _, err := client.Submit(ctx, DeskSubmitInput{
		InputID:       "img-msg-1",
		ClientID:      "web-test",
		Text:          "Check these screenshots",
		AttachmentIDs: []string{att1.ID},
	}); err == nil {
		t.Fatal("expected 409 conflict for changed attachments on same input_id")
	}

	// Wait for first turn to settle.
	waitDeskCondition(t, "img-msg-1 completed", func() bool {
		ins, err := client.Inputs(ctx, "img-msg-1")
		return err == nil && len(ins) == 1 && ins[0].State == DeskInputCompleted
	})

	// 2. Submit image-only message (empty text, 1 GIF).
	rec2, _, err := client.Submit(ctx, DeskSubmitInput{
		InputID:       "img-only-2",
		ClientID:      "tty-test",
		Text:          "",
		AttachmentIDs: []string{att3.ID},
	})
	if err != nil {
		t.Fatalf("Submit image-only: %v", err)
	}
	if len(rec2.Attachments) != 1 || rec2.Attachments[0].MIMEType != "image/gif" {
		t.Fatalf("image-only attachments = %+v", rec2.Attachments)
	}
	waitDeskCondition(t, "img-only-2 completed", func() bool {
		ins, err := client.Inputs(ctx, "img-only-2")
		return err == nil && len(ins) == 1 && ins[0].State == DeskInputCompleted
	})

	// 3. Reject > 4 attachments and unknown attachment IDs.
	if _, _, err := client.Submit(ctx, DeskSubmitInput{
		InputID:       "img-too-many",
		Text:          "five",
		AttachmentIDs: []string{att1.ID, att1.ID, att1.ID, att1.ID, att1.ID},
	}); err == nil {
		t.Fatal("expected rejection for > 4 attachments")
	}
	if _, _, err := client.Submit(ctx, DeskSubmitInput{
		InputID:       "img-missing",
		Text:          "missing",
		AttachmentIDs: []string{"att_00000000000000000000000000000000"},
	}); err == nil {
		t.Fatal("expected rejection for unknown attachment id")
	}

	// 4. Inspect fake Pi log to verify exact pi --mode rpc `prompt` `images` wire schema!
	rawLog, err := os.ReadFile(env.logPath)
	if err != nil {
		t.Fatal(err)
	}
	var prompts []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(string(rawLog)), "\n") {
		var rec map[string]any
		if json.Unmarshal([]byte(line), &rec) == nil && rec["type"] == "prompt" {
			prompts = append(prompts, rec)
		}
	}
	if len(prompts) != 2 {
		t.Fatalf("expected 2 prompts sent to pi-rpc, got %d", len(prompts))
	}

	wantB64PNG := base64.StdEncoding.EncodeToString(pngBytes)
	wantB64WebP := base64.StdEncoding.EncodeToString(webpBytes)
	wantB64GIF := base64.StdEncoding.EncodeToString(gifBytes)

	imgs1, ok := prompts[0]["images"].([]any)
	if !ok || len(imgs1) != 2 {
		t.Fatalf("prompt[0] images = %#v", prompts[0]["images"])
	}
	im0 := imgs1[0].(map[string]any)
	im1 := imgs1[1].(map[string]any)
	if im0["type"] != "image" || im0["mimeType"] != "image/png" || im0["data"] != wantB64PNG {
		t.Fatalf("prompt[0].images[0] mismatch: %#v", im0)
	}
	if im1["type"] != "image" || im1["mimeType"] != "image/webp" || im1["data"] != wantB64WebP {
		t.Fatalf("prompt[0].images[1] mismatch: %#v", im1)
	}

	imgs2, ok := prompts[1]["images"].([]any)
	if !ok || len(imgs2) != 1 {
		t.Fatalf("prompt[1] images = %#v", prompts[1]["images"])
	}
	im2 := imgs2[0].(map[string]any)
	if im2["type"] != "image" || im2["mimeType"] != "image/gif" || im2["data"] != wantB64GIF {
		t.Fatalf("prompt[1].images[0] mismatch: %#v", im2)
	}

	// 5. Verify ui-events.jsonl, snapshot, and input JSON files NEVER contain base64 image payloads!
	uiBytes, err := os.ReadFile(deskDaemonUIEventsPath())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(uiBytes), wantB64PNG) || strings.Contains(string(uiBytes), wantB64WebP) {
		t.Fatal("ui-events.jsonl leaked raw base64 image payload")
	}
	if !strings.Contains(string(uiBytes), att1.ID) || !strings.Contains(string(uiBytes), att3.ID) {
		t.Fatal("ui-events.jsonl missing attachment metadata references")
	}

	snap, err := client.Snapshot(ctx, 200)
	if err != nil {
		t.Fatal(err)
	}
	snapJSON, _ := json.Marshal(snap)
	if strings.Contains(string(snapJSON), wantB64PNG) {
		t.Fatal("snapshot leaked raw base64 image payload")
	}
	foundAdmitted := false
	for _, ev := range snap.Events {
		if ev.Kind == DeskUIEventInputAdmitted && ev.InputID == "img-msg-1" && len(ev.Attachments) == 2 {
			foundAdmitted = true
		}
	}
	if !foundAdmitted {
		t.Fatal("snapshot missing input_admitted event with 2 attachment refs")
	}

	// 6. Verify transcript base64 scrubbing helper strips large inline base64 payloads cleanly.
	bigImg := strings.Repeat("A", 5000)
	rawEvent := []byte(`{"type":"message_end","message":{"role":"user","content":[{"type":"text","text":"hi"},{"type":"image","data":"` + bigImg + `","mimeType":"image/png"}]}}`)
	scrubbed := scrubRPCTranscriptImages(rawEvent)
	if strings.Contains(string(scrubbed), bigImg) || !strings.Contains(string(scrubbed), "omitted") {
		t.Fatalf("scrubRPCTranscriptImages did not scrub large base64 payload: %s", string(scrubbed))
	}
}

func TestDeskTranscriptOmitsSmallImage(t *testing.T) {
	data := base64.StdEncoding.EncodeToString(makeTestPNG(t, 1, 1))
	raw := []byte(`{"type":"message_end","seq":9007199254740993,"message":{"role":"user","content":[{"type":"text","text":"caption"},{"type":"image","mimeType":"image/png","data":"` + data + `"}]}}`)
	if len(data) > 256 || len(raw) >= 4096 {
		t.Fatal("fixture no longer covers a small image in a short record")
	}
	path := filepath.Join(t.TempDir(), "events.jsonl")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	s := &deskDaemon{transcript: f}
	if err := s.writeTranscriptLocked(raw, time.Now()); err != nil {
		t.Fatal(err)
	}
	line, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(line, []byte(data)) {
		t.Fatal("events.jsonl retained the small PNG payload")
	}
	var event struct {
		Seq     int64
		Message struct {
			Content []struct{ Text, Type, Data, MIMEType string }
		}
	}
	if err := json.Unmarshal(line, &event); err != nil {
		t.Fatal(err)
	}
	blocks := event.Message.Content
	if event.Seq != 9007199254740993 || len(blocks) != 2 || blocks[0].Text != "caption" || blocks[1].Type != "image" || blocks[1].MIMEType != "image/png" || !strings.Contains(blocks[1].Data, "omitted") {
		t.Fatal("expected the transcript to preserve metadata and caption, replacing only image data")
	}
}

func TestAttachSubmitWaitsForImageReads(t *testing.T) {
	data := makeTestPNG(t, 1, 1)
	clip, releaseClip := context.WithCancel(t.Context())
	path, releasePath := context.WithCancel(t.Context())
	sess := newDeskAttachSession(t.Context(), deskAttachOpts{
		ReadClipboardImage: func(ctx context.Context) (deskStagedAttachment, error) {
			<-clip.Done()
			ref, err := ValidateDeskAttachment(data, "clip.png")
			return deskStagedAttachment{Data: data, Ref: ref}, err
		},
		LoadLocalImage: func(name string) (deskStagedAttachment, error) {
			<-path.Done()
			ref, err := ValidateDeskAttachment(data, name)
			return deskStagedAttachment{Data: data, Ref: ref}, err
		},
	}, nil)
	defer sess.Close()
	defer releaseClip()
	defer releasePath()
	m := sess.model
	attachTypeKeys(m, "caption")
	sess.Dispatch(m.HandleKey("\x16"))
	assertBlocked := func() {
		t.Helper()
		if act := m.HandleKey("\r"); act.Kind != deskAttachActionNone || m.draft.Sending || m.draft.Text != "caption" {
			t.Fatalf("Enter while staging: action=%q sending=%v text=%q", act.Kind, m.draft.Sending, m.draft.Text)
		}
	}
	assertBlocked()
	pastePath := func() deskAttachAction {
		m.HandleKey("\x1b[200~")
		attachTypeKeys(m, "/tmp/shot.png")
		return m.HandleKey("\x1b[201~")
	}
	sess.Dispatch(pastePath())
	releaseClip()
	waitDeskCondition(t, "clipboard read applied", func() bool { return sess.Drain() > 0 })
	assertBlocked() // the path read is still outstanding
	releasePath()
	waitDeskCondition(t, "path read applied", func() bool { return sess.Drain() > 0 })
	act := m.HandleKey("\r")
	if act.Kind != deskAttachActionSubmit || act.Text != "caption" || len(act.Attachments) != 2 || act.Attachments[0].Ref.Name != "clip.png" || act.Attachments[1].Ref.Name != "shot.png" {
		t.Fatalf("expected explicit Enter to submit the caption and both images: %v, %q, %d images", act.Kind, act.Text, len(act.Attachments))
	}
	if act := pastePath(); act.Kind != deskAttachActionNone {
		t.Fatalf("path paste started during send: %q", act.Kind)
	}
}

func TestAttachSelectedClipboardError(t *testing.T) {
	other := makeTestPNG(t, 1, 1)
	readErr := errors.New("selection no longer available")
	for _, tc := range []struct {
		name string
		data []byte
		err  error
	}{
		{"read_failure", nil, readErr},
		{"oversize", make([]byte, deskAttachmentMaxBytes+1), nil},
		{"invalid", []byte("not a PNG"), nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			xReads := 0
			att, err := readClipboardImageWithEnv(t.Context(), deskClipboardEnv{
				goos: "linux", getenv: func(string) string { return "active" },
				lookPath: func(bin string) (string, error) { return bin, nil },
				run: func(_ context.Context, bin string, args ...string) ([]byte, error) {
					if bin == "wl-paste" {
						if args[0] == "--list-types" {
							return []byte("image/png"), nil
						}
						return tc.data, tc.err
					}
					xReads++
					if strings.Contains(strings.Join(args, " "), "TARGETS") {
						return []byte("image/png"), nil
					}
					return other, nil
				},
			})
			if err == nil || len(att.Data) != 0 || xReads != 0 {
				t.Fatalf("expected Wayland failure without consulting X11: err=%v bytes=%d xReads=%d", err, len(att.Data), xReads)
			}
			if tc.err != nil && !errors.Is(err, tc.err) {
				t.Fatalf("lost selected clipboard error: %v", err)
			}
			if tc.name == "oversize" {
				var de *DeskDaemonError
				if !errors.As(err, &de) || de.Code != DeskDaemonCodePayloadTooLarge {
					t.Fatalf("lost size refusal: %v", err)
				}
			}
		})
	}
}

func TestAttachUncertainCopyWithImages(t *testing.T) {
	m := newDeskAttachModel("tty-copy", false)
	m.uncertain = []DeskInputRecord{{InputID: "uncertain", Text: "old caption", Attachments: []DeskAttachmentRef{{Name: "original.png"}}}}
	staged := deskStagedAttachment{Ref: DeskAttachmentRef{Name: "different.png"}}
	if err := m.draft.AddAttachment(staged, m.newID); err != nil {
		t.Fatal(err)
	}
	attachTypeKeys(m, "/reconcile")
	if act := m.HandleKey("\r"); act.Kind != deskAttachActionListUncertain || len(m.draft.Attachments) != 1 || m.draft.Attachments[0].Ref.Name != staged.Ref.Name {
		t.Fatalf("inspecting uncertain inputs discarded the staged image: action=%s draft=%+v", act.Kind, m.draft)
	}
	for _, cmd := range []string{"/reconcile copy uncertain", "/reconcile copy-text uncertain"} {
		m.draft.ClearTextOnly(m.newID)
		attachTypeKeys(m, cmd)
		if act := m.HandleKey("\r"); act.Kind != deskAttachActionNone || m.draft.Text == "old caption" || len(m.draft.Attachments) != 1 || m.draft.Attachments[0].Ref.Name != staged.Ref.Name {
			t.Fatalf("copy mixed drafts or discarded the staged image: action=%s draft=%+v", act.Kind, m.draft)
		}
	}
	m.clearDraft()
	attachTypeKeys(m, "/reconcile copy uncertain")
	if act := m.HandleKey("\r"); act.Kind != deskAttachActionNone || m.draft.Text == "old caption" || !strings.Contains(m.statusMsg, "copy-text") {
		t.Fatalf("ambiguous copy of an image-bearing prompt: action=%s status=%q", act.Kind, m.statusMsg)
	}
	m.draft.ClearTextOnly(m.newID)
	attachTypeKeys(m, "/reconcile copy-text uncertain")
	if act := m.HandleKey("\r"); act.Kind != deskAttachActionNone || m.draft.Text != "old caption" || m.draft.InputID == "uncertain" || !strings.Contains(m.statusMsg, "reattach") {
		t.Fatalf("explicit text-only copy: action=%s draft=%+v status=%q", act.Kind, m.draft, m.statusMsg)
	}
}

func TestAttachImagePasteAndChips(t *testing.T) {
	pngBytes := makeTestPNG(t, 24, 16)
	jpgBytes := makeTestJPEG(t, 12, 12)

	t.Run("clipboard_wayland_x11_macos_and_fallbacks", func(t *testing.T) {
		// Wayland wl-paste happy path.
		att, err := readClipboardImageWithEnv(context.Background(), deskClipboardEnv{
			goos: "linux",
			getenv: func(k string) string {
				if k == "WAYLAND_DISPLAY" {
					return "wayland-1"
				}
				return ""
			},
			lookPath: func(bin string) (string, error) {
				if bin == "wl-paste" {
					return "/usr/bin/wl-paste", nil
				}
				return "", errors.New("missing")
			},
			run: func(_ context.Context, name string, args ...string) ([]byte, error) {
				if name == "wl-paste" && len(args) == 1 && args[0] == "--list-types" {
					return []byte("text/plain\nimage/png\n"), nil
				}
				return pngBytes, nil
			},
		})
		if err != nil || att.Ref.MIMEType != "image/png" || att.Ref.Width != 24 {
			t.Fatalf("wayland clipboard: att=%+v err=%v", att.Ref, err)
		}

		// Wayland SVG disguised as image/png MUST be rejected by magic bytes.
		if _, err := readClipboardImageWithEnv(context.Background(), deskClipboardEnv{
			goos: "linux",
			getenv: func(k string) string {
				if k == "WAYLAND_DISPLAY" {
					return "wayland-1"
				}
				return ""
			},
			lookPath: func(bin string) (string, error) {
				if bin == "wl-paste" {
					return "/usr/bin/wl-paste", nil
				}
				return "", errors.New("missing")
			},
			run: func(_ context.Context, name string, args ...string) ([]byte, error) {
				if len(args) == 1 && args[0] == "--list-types" {
					return []byte("image/png\n"), nil
				}
				return []byte(`<svg onload="alert(1)"></svg>`), nil
			},
		}); err == nil {
			t.Fatal("expected SVG clipboard bytes to be rejected")
		}

		// X11 xclip happy path.
		att, err = readClipboardImageWithEnv(context.Background(), deskClipboardEnv{
			goos: "linux",
			getenv: func(k string) string {
				if k == "DISPLAY" {
					return ":0"
				}
				return ""
			},
			lookPath: func(bin string) (string, error) {
				if bin == "xclip" {
					return "/usr/bin/xclip", nil
				}
				return "", errors.New("missing")
			},
			run: func(_ context.Context, name string, args ...string) ([]byte, error) {
				if strings.Contains(strings.Join(args, " "), "TARGETS") {
					return []byte("UTF8_STRING\nimage/jpeg\n"), nil
				}
				return jpgBytes, nil
			},
		})
		if err != nil || att.Ref.MIMEType != "image/jpeg" {
			t.Fatalf("x11 xclip: att=%+v err=%v", att.Ref, err)
		}

		// X11 xsel fallback when text clipboard contains a real local PNG file path.
		tmpPNG := filepath.Join(t.TempDir(), "copied.png")
		if err := os.WriteFile(tmpPNG, pngBytes, 0o600); err != nil {
			t.Fatal(err)
		}
		att, err = readClipboardImageWithEnv(context.Background(), deskClipboardEnv{
			goos: "linux",
			getenv: func(k string) string {
				if k == "DISPLAY" {
					return ":0"
				}
				return ""
			},
			lookPath: func(bin string) (string, error) {
				if bin == "xsel" {
					return "/usr/bin/xsel", nil
				}
				return "", errors.New("missing")
			},
			run: func(_ context.Context, name string, args ...string) ([]byte, error) { return []byte(tmpPNG), nil },
		})
		if err != nil || att.Ref.MIMEType != "image/png" {
			t.Fatalf("xsel path fallback: att=%+v err=%v", att.Ref, err)
		}

		// X11 xsel with plain non-path text returns clear helpful error.
		if _, err := readClipboardImageWithEnv(context.Background(), deskClipboardEnv{
			goos: "linux",
			getenv: func(k string) string {
				if k == "DISPLAY" {
					return ":0"
				}
				return ""
			},
			lookPath: func(bin string) (string, error) {
				if bin == "xsel" {
					return "/usr/bin/xsel", nil
				}
				return "", errors.New("missing")
			},
			run: func(_ context.Context, name string, args ...string) ([]byte, error) {
				return []byte("hello world"), nil
			},
		}); err == nil || !strings.Contains(err.Error(), "xclip") {
			t.Fatalf("xsel text-only error = %v, want actionable xclip hint", err)
		}

		// macOS pngpaste happy path.
		att, err = readClipboardImageWithEnv(context.Background(), deskClipboardEnv{
			goos:   "darwin",
			getenv: func(string) string { return "" },
			lookPath: func(bin string) (string, error) {
				if bin == "pngpaste" {
					return "/opt/homebrew/bin/pngpaste", nil
				}
				return "", errors.New("missing")
			},
			run: func(_ context.Context, name string, args ...string) ([]byte, error) { return pngBytes, nil },
		})
		if err != nil || att.Ref.MIMEType != "image/png" {
			t.Fatalf("macos pngpaste: att=%+v err=%v", att.Ref, err)
		}

		// macOS osascript happy path (writes validated PNG to temp path arg).
		att, err = readClipboardImageWithEnv(context.Background(), deskClipboardEnv{
			goos:   "darwin",
			getenv: func(string) string { return "" },
			lookPath: func(bin string) (string, error) {
				if bin == "osascript" {
					return "/usr/bin/osascript", nil
				}
				return "", errors.New("missing")
			},
			run: func(_ context.Context, name string, args ...string) ([]byte, error) {
				outPath := args[len(args)-1]
				return nil, os.WriteFile(outPath, pngBytes, 0o600)
			},
		})
		if err != nil || att.Ref.MIMEType != "image/png" {
			t.Fatalf("macos osascript: att=%+v err=%v", att.Ref, err)
		}

		// No clipboard tools available -> graceful clear error.
		if _, err := readClipboardImageWithEnv(context.Background(), deskClipboardEnv{
			goos:     "linux",
			getenv:   func(string) string { return "" },
			lookPath: func(string) (string, error) { return "", errors.New("not found") },
		}); err == nil || !strings.Contains(err.Error(), "no clipboard image tool found") {
			t.Fatalf("no-tool error = %v", err)
		}
	})

	t.Run("pasted_image_path_detection", func(t *testing.T) {
		paths, ok := parseDeskPastedImagePaths(`'/tmp/my shot.png' file:///tmp/a%20b.webp /tmp/c\ d.jpg`)
		if !ok || len(paths) != 3 || paths[0] != "/tmp/my shot.png" || paths[1] != "/tmp/a b.webp" || paths[2] != "/tmp/c d.jpg" {
			t.Fatalf("parseDeskPastedImagePaths = %q ok=%v", paths, ok)
		}
		// Both filenames exist: the URI selects the one with a literal "%20".
		dir := t.TempDir()
		selected := filepath.Join(dir, "a%20b.png")
		if err := os.WriteFile(selected, pngBytes, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "a b.png"), makeTestPNG(t, 1, 1), 0o600); err != nil {
			t.Fatal(err)
		}
		uri := "file://" + filepath.Join(dir, "a%2520b.png")
		paths, ok = parseDeskPastedImagePaths(uri)
		if !ok || len(paths) != 1 || paths[0] != selected {
			t.Fatalf("pasted %q selected %q, want %q", uri, paths, selected)
		}
		for _, input := range []string{paths[0], uri} {
			att, err := loadDeskLocalImageFile(input)
			if err != nil || !bytes.Equal(att.Data, pngBytes) {
				t.Fatalf("did not stage selected image for %q: %v", input, err)
			}
		}
		// Ordinary prose mentioning an image filename is NOT intercepted.
		if _, ok := parseDeskPastedImagePaths("please check shot.png in the logs"); ok {
			t.Fatal("prose should not match pasted image paths")
		}
		if _, ok := parseDeskPastedImagePaths("file://remote.example/share/a.png"); ok {
			t.Fatal("remote file:// host must be rejected")
		}
	})

	t.Run("tui_chips_keybinds_and_session_roundtrip", func(t *testing.T) {
		t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
		dir := t.TempDir()
		imgPath := filepath.Join(dir, "screen shot.png")
		if err := os.WriteFile(imgPath, pngBytes, 0o600); err != nil {
			t.Fatal(err)
		}
		svgPath := filepath.Join(dir, "bad.svg")
		if err := os.WriteFile(svgPath, []byte(`<svg></svg>`), 0o600); err != nil {
			t.Fatal(err)
		}

		// 1. Keybind safety: Alt-V & Ctrl-V trigger paste_image across modes without breaking Vim fast Esc+x.
		mVim := newDeskAttachModelWithKeybinds("tty-vim-img", false, deskAttachKeybindVim)
		attachTypeKeys(mVim, "abc")
		mVim.HandleKey("\x1bx") // fast Esc+x in Vim INSERT enters NORMAL and deletes char under cursor
		if mVim.VimSubmode() != deskAttachVimNormal || mVim.draft.Text != "ab" {
			t.Fatalf("Vim fast Esc+x broken: submode=%s draft=%q", mVim.VimSubmode(), mVim.draft.Text)
		}
		if act := mVim.HandleKey("\x16"); act.Kind != deskAttachActionPasteImage {
			t.Fatalf("Ctrl-V in Vim = %+v, want paste_image", act)
		}
		if act := mVim.HandleKey("\x1bv"); act.Kind != deskAttachActionPasteImage {
			t.Fatalf("Alt-V = %+v, want paste_image", act)
		}

		// 2. Full session round-trip: clipboard paste, pasted local image path, fallback text paste, chips, remove, image-only send.
		var submitted []DeskSubmitInput
		fake := &fakeDeskAttachSubmitClient{
			fakeDeskAttachClient: fakeDeskAttachClient{
				snapshots: []DeskDaemonSnapshot{{Status: DeskDaemonStatus{Alive: true, Phase: deskDaemonPhaseIdle}}},
				streamFn: func(ctx context.Context, _ int, _ string, _ int64, _ func(DeskDaemonStreamFrame) error) error {
					<-ctx.Done()
					return ctx.Err()
				},
			},
			submitFn: func(_ context.Context, in DeskSubmitInput) (DeskInputRecord, bool, error) {
				submitted = append(submitted, in)
				refs, err := ResolveDeskAttachments(in.AttachmentIDs)
				if err != nil {
					return DeskInputRecord{}, false, err
				}
				return DeskInputRecord{
					InputID:     in.InputID,
					ClientID:    in.ClientID,
					Text:        in.Text,
					Attachments: refs,
					State:       DeskInputAdmitted,
					AdmittedAt:  time.Now().UTC(),
				}, false, nil
			},
		}

		sess := newDeskAttachSession(context.Background(), deskAttachOpts{
			ClientID: "tty-img",
			Dial:     func() (deskAttachClient, bool) { return fake, true },
			ReadClipboardImage: func(context.Context) (deskStagedAttachment, error) {
				ref, err := ValidateDeskAttachment(pngBytes, "clipboard.png")
				return deskStagedAttachment{Data: pngBytes, Ref: ref}, err
			},
		}, nil)
		defer sess.Close()

		dispatchAndDrain := func(act deskAttachAction) {
			sess.Dispatch(act)
			waitDeskCondition(t, "action message delivered", func() bool {
				return sess.Drain() > 0
			})
		}

		// Alt+V pastes clipboard image -> chip appears in Render().
		dispatchAndDrain(sess.model.HandleKey("\x1bv"))
		if len(sess.model.draft.Attachments) != 1 {
			t.Fatalf("expected 1 staged attachment, got %d", len(sess.model.draft.Attachments))
		}
		frame := sess.model.Render(120, 30, time.Now())
		if !strings.Contains(frame, "attachments: [1: clipboard.png") {
			t.Fatalf("missing attachment chip in rendered TUI frame:\n%s", frame)
		}

		// Bracketed paste of existing local PNG file stages chip instead of dumping path text.
		sess.model.HandleKey("\x1b[200~")
		for _, r := range "'" + imgPath + "'" {
			sess.model.HandleKey(string(r))
		}
		act := sess.model.HandleKey("\x1b[201~")
		if act.Kind != deskAttachActionAttachPaths {
			t.Fatalf("pasted image path action = %+v", act)
		}
		dispatchAndDrain(act)
		if len(sess.model.draft.Attachments) != 2 || sess.model.draft.Text != "" {
			t.Fatalf("after path paste: atts=%d text=%q", len(sess.model.draft.Attachments), sess.model.draft.Text)
		}

		// Bracketed paste of existing SVG file is rejected cleanly without inserting text.
		sess.model.HandleKey("\x1b[200~")
		for _, r := range svgPath {
			sess.model.HandleKey(string(r))
		}
		dispatchAndDrain(sess.model.HandleKey("\x1b[201~"))
		if len(sess.model.draft.Attachments) != 2 || !strings.Contains(sess.model.statusMsg, "SVG") {
			t.Fatalf("expected SVG rejection status, got atts=%d status=%q", len(sess.model.draft.Attachments), sess.model.statusMsg)
		}

		// Bracketed paste of non-existent .png path falls back to inserting text cleanly!
		missingPath := filepath.Join(dir, "does-not-exist.png")
		sess.model.HandleKey("\x1b[200~")
		for _, r := range missingPath {
			sess.model.HandleKey(string(r))
		}
		dispatchAndDrain(sess.model.HandleKey("\x1b[201~"))
		if sess.model.draft.Text != missingPath {
			t.Fatalf("non-existent path fallback text = %q, want %q", sess.model.draft.Text, missingPath)
		}
		sess.model.draft.ClearTextOnly(sess.model.newID)

		// Ctrl-X removes last staged attachment; Backspace on empty composer removes remaining chip.
		sess.model.HandleKey("\x18")
		if len(sess.model.draft.Attachments) != 1 {
			t.Fatalf("after Ctrl-X: atts=%d, want 1", len(sess.model.draft.Attachments))
		}
		sess.model.HandleKey("\x7f")
		if len(sess.model.draft.Attachments) != 0 {
			t.Fatalf("after Backspace on empty input: atts=%d, want 0", len(sess.model.draft.Attachments))
		}

		// Stage 1 image via Ctrl-V and submit image-only (empty text!).
		dispatchAndDrain(sess.model.HandleKey("\x16"))
		if len(sess.model.draft.Attachments) != 1 {
			t.Fatalf("expected 1 staged attachment after Ctrl-V")
		}
		submitAct := sess.model.HandleKey("\r")
		if submitAct.Kind != deskAttachActionSubmit || len(submitAct.Attachments) != 1 {
			t.Fatalf("image-only submit action = %+v", submitAct)
		}
		dispatchAndDrain(submitAct)

		if len(submitted) != 1 || submitted[0].Text != "" || len(submitted[0].AttachmentIDs) != 1 {
			t.Fatalf("submitted = %+v", submitted)
		}
		if sess.model.draft.HasContent() {
			t.Fatalf("draft should be cleared after successful submit")
		}

		// Rendered timeline shows clean [image #1] indicator for the submitted message!
		frameAfter := sess.model.Render(120, 30, time.Now())
		if !strings.Contains(frameAfter, "[image #1] clipboard.png") {
			t.Fatalf("timeline missing attachment indicator:\n%s", frameAfter)
		}
	})
}

type fakeDeskAttachSubmitClient struct {
	fakeDeskAttachClient
	submitFn func(context.Context, DeskSubmitInput) (DeskInputRecord, bool, error)
}

func (f *fakeDeskAttachSubmitClient) Submit(ctx context.Context, in DeskSubmitInput) (DeskInputRecord, bool, error) {
	if f.submitFn != nil {
		return f.submitFn(ctx, in)
	}
	return f.fakeDeskAttachClient.Submit(ctx, in)
}
