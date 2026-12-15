package main

import (
	"errors"
	"io"
	"mime"
	"net/http"
	"strconv"
	"strings"
)

// Authenticated Tailnet HTTP upload and serving endpoints for Desk image
// attachments:
//
//   - POST /desk/attachments (and /inbox/desk/attachments)
//   - GET|HEAD /desk/attachments/<id> (and /inbox/desk/attachments/<id>)
//
// Security invariants:
//   - Every route enforces requireDeskAuth (Tailnet IP, non-self-host or
//     active WebAuthn passkey session, allowlist, live policy/secret revocation,
//     and worker-host refusal) BEFORE reading request bodies or touching disk.
//   - POST enforces requireSameOriginPost BEFORE reading request bodies and
//     bounds request size strictly via http.MaxBytesReader.
//   - Image type is determined exclusively by magic-byte + structural header
//     validation (PNG, JPEG, WebP, GIF only; never SVG/HTML/JS/polyglots).
//   - GET/HEAD validates opaque path-traversal-proof IDs (^[a-zA-Z0-9_-]{16,64}$),
//     re-verifies blob magic bytes, and responds with strict headers:
//     X-Content-Type-Options: nosniff, Cache-Control: private, no-store,
//     Content-Disposition: inline, plus framing denial & strict CSP from
//     tapDenyFraming + tapDeskSecurityHeaders.

const (
	tapDeskAttachmentMultipartMaxBytes = deskAttachmentMaxBytes + (64 << 10)
	tapDeskAttachmentMaxMultipartParts = 16
)

func parseDeskAttachmentRoute(r *http.Request) (isItem bool, id string, validRaw bool) {
	path := r.URL.Path
	rawPath := r.URL.RawPath
	prefixes := []string{"/desk/attachments", "/inbox/desk/attachments"}
	for _, pfx := range prefixes {
		if path == pfx {
			return false, "", true
		}
		if strings.HasPrefix(path, pfx+"/") {
			suffix := strings.TrimPrefix(path, pfx+"/")
			if rawPath != "" {
				rawSuffix := strings.TrimPrefix(rawPath, pfx+"/")
				if strings.ContainsAny(rawSuffix, `/\%`) || strings.Contains(rawSuffix, "..") {
					return true, suffix, false
				}
			}
			if suffix == "" || strings.ContainsAny(suffix, `/\`) || strings.Contains(suffix, "..") {
				return true, suffix, false
			}
			return true, suffix, true
		}
	}
	return true, "", false
}

func (s *tapServer) handleDeskAttachments(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireDeskAuth(w, r, true); !ok {
		return
	}
	isItem, id, validRaw := parseDeskAttachmentRoute(r)
	if !isItem {
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			s.refuseJSON(w, http.StatusMethodNotAllowed, "", "desk attachment upload requires POST")
			return
		}
		if !s.requireSameOriginPost(w, r, "") {
			return
		}
		s.handleDeskAttachmentUpload(w, r)
		return
	}

	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		s.refuseJSON(w, http.StatusMethodNotAllowed, "", "desk attachment fetch is read-only (GET/HEAD only)")
		return
	}
	if !validRaw || validDeskAttachmentID(id) != nil {
		writeDeskHTTPError(w, &DeskDaemonError{Code: DeskDaemonCodeBadRequest, Message: "invalid attachment id"})
		return
	}
	s.handleDeskAttachmentGet(w, r, id)
}

func (s *tapServer) handleDeskAttachmentUpload(w http.ResponseWriter, r *http.Request) {
	data, name, err := readDeskAttachmentUploadBody(w, r)
	if err != nil {
		writeDeskHTTPError(w, err)
		return
	}
	ref, err := StoreDeskAttachment(data, name)
	if err != nil {
		writeDeskHTTPError(w, err)
		return
	}
	writeDeskHTTPJSON(w, http.StatusCreated, DeskDaemonReply{
		OK:         true,
		Attachment: &ref,
	})
}

func readDeskAttachmentUploadBody(w http.ResponseWriter, r *http.Request) ([]byte, string, error) {
	ct := strings.TrimSpace(r.Header.Get("Content-Type"))
	mediaType := ""
	if ct != "" {
		var err error
		mediaType, _, err = mime.ParseMediaType(ct)
		if err != nil {
			return nil, "", &DeskDaemonError{Code: DeskDaemonCodeBadRequest, Message: "invalid Content-Type header"}
		}
		mediaType = strings.ToLower(strings.TrimSpace(mediaType))
	}

	if mediaType == "multipart/form-data" {
		return readDeskAttachmentMultipart(w, r)
	}
	if mediaType == "" || mediaType == "application/octet-stream" || strings.HasPrefix(mediaType, "image/") {
		r.Body = http.MaxBytesReader(w, r.Body, deskAttachmentMaxBytes+1)
		data, err := io.ReadAll(r.Body)
		if err != nil {
			var maxErr *http.MaxBytesError
			if errors.As(err, &maxErr) {
				return nil, "", &DeskDaemonError{
					Code:    DeskDaemonCodePayloadTooLarge,
					Message: "image attachment exceeds 5 MiB limit",
				}
			}
			return nil, "", &DeskDaemonError{Code: DeskDaemonCodeBadRequest, Message: "failed reading upload body"}
		}
		if len(data) > deskAttachmentMaxBytes {
			return nil, "", &DeskDaemonError{
				Code:    DeskDaemonCodePayloadTooLarge,
				Message: "image attachment exceeds 5 MiB limit",
			}
		}
		return data, r.Header.Get("X-Attachment-Name"), nil
	}
	return nil, "", &DeskDaemonError{
		Code:    DeskDaemonCodeBadRequest,
		Message: "unsupported Content-Type for image upload (use multipart/form-data or raw image bytes)",
	}
}

func readDeskAttachmentMultipart(w http.ResponseWriter, r *http.Request) ([]byte, string, error) {
	r.Body = http.MaxBytesReader(w, r.Body, tapDeskAttachmentMultipartMaxBytes)
	mr, err := r.MultipartReader()
	if err != nil {
		return nil, "", &DeskDaemonError{Code: DeskDaemonCodeBadRequest, Message: "invalid multipart upload"}
	}
	var (
		fileData []byte
		fileName string
		sawFile  bool
	)
	for parts := 0; parts < tapDeskAttachmentMaxMultipartParts; parts++ {
		part, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			var maxErr *http.MaxBytesError
			if errors.As(err, &maxErr) {
				return nil, "", &DeskDaemonError{
					Code:    DeskDaemonCodePayloadTooLarge,
					Message: "image attachment exceeds 5 MiB limit",
				}
			}
			return nil, "", &DeskDaemonError{Code: DeskDaemonCodeBadRequest, Message: "malformed multipart upload"}
		}
		formName := part.FormName()
		if formName != "file" {
			_, _ = io.Copy(io.Discard, io.LimitReader(part, 8<<10))
			_ = part.Close()
			continue
		}
		if sawFile {
			_ = part.Close()
			return nil, "", &DeskDaemonError{Code: DeskDaemonCodeBadRequest, Message: "upload one image file per request"}
		}
		sawFile = true
		fileName = part.FileName()
		data, rerr := io.ReadAll(io.LimitReader(part, deskAttachmentMaxBytes+1))
		_ = part.Close()
		if rerr != nil {
			var maxErr *http.MaxBytesError
			if errors.As(rerr, &maxErr) {
				return nil, "", &DeskDaemonError{
					Code:    DeskDaemonCodePayloadTooLarge,
					Message: "image attachment exceeds 5 MiB limit",
				}
			}
			return nil, "", &DeskDaemonError{Code: DeskDaemonCodeBadRequest, Message: "failed reading uploaded file"}
		}
		if len(data) > deskAttachmentMaxBytes {
			return nil, "", &DeskDaemonError{
				Code:    DeskDaemonCodePayloadTooLarge,
				Message: "image attachment exceeds 5 MiB limit",
			}
		}
		fileData = data
	}
	if !sawFile {
		return nil, "", &DeskDaemonError{Code: DeskDaemonCodeBadRequest, Message: "missing multipart field \"file\""}
	}
	return fileData, fileName, nil
}

func (s *tapServer) handleDeskAttachmentGet(w http.ResponseWriter, r *http.Request, id string) {
	meta, blob, err := LoadDeskAttachmentBlob(id)
	if err != nil {
		writeDeskHTTPError(w, err)
		return
	}
	if !isAllowedDeskAttachmentMIME(meta.MIMEType) {
		writeDeskHTTPError(w, &DeskDaemonError{Code: DeskDaemonCodeNotFound, Message: "attachment not found"})
		return
	}
	w.Header().Set("Content-Type", meta.MIMEType)
	w.Header().Set("Content-Length", strconv.Itoa(len(blob)))
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("Content-Disposition", "inline")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodGet {
		_, _ = w.Write(blob)
	}
}
