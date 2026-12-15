package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"strings"
	"time"
)

// Tailnet-authenticated HTTP and SSE desk chat routes mounted under /desk/*
// (with backwards-compatible /inbox/desk/* aliases) on Quartermaster's
// existing Tailscale-bound tapServer.
//
// Security invariants:
//   - Every route enforces the exact existing Tailnet peer identity boundary
//     via s.authenticate(r) (tailnet IP, non-self-host exclusion, tailscale
//     whois, [tap] devices allowlist), plus live policy/secret revocation and
//     defense-in-depth runtime worker-host refusal.
//   - Every route runs under tapDenyFraming + tapDeskSecurityHeaders so every
//     response (including errors and SSE streams) carries framing denial and
//     tight script/connect CSP headers.
//   - Every state-changing POST (/desk/messages, /desk/rotate, /desk/ack,
//     /desk/reconcile, and their /inbox/desk/* aliases) calls
//     s.requireSameOriginPost after authentication and before reading request
//     bodies or mutating state.
//   - Hard authority wall: desk chat routes ONLY project or submit to the
//     supervised desk daemon (desk-daemon.sock). They never grant, answer,
//     sign, mint, spend nonces for, or substitute for per-card human decision
//     confirmations (/tap/<token>, /desk/plan/<digest>, /desk/distill/*, and
//     legacy /inbox/plan/*, /inbox/distill/*).

const (
	tapDeskAPICSP     = "default-src 'none'; script-src 'none'; style-src 'none'; connect-src 'self'; img-src 'self' data:; font-src 'none'; object-src 'none'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'"
	tapReferrerPolicy = "same-origin"
)

// tapDeskSecurityHeaders sets strict framing-denial, tight script/connect CSP,
// nosniff, and referrer headers on every /desk/* API, /inbox/desk/*, and PWA
// asset response.
func tapDeskSecurityHeaders(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Security-Policy", tapDeskAPICSP)
		w.Header().Set("X-Frame-Options", tapXFrameOptions)
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", tapReferrerPolicy)
		h(w, r)
	}
}

func (s *tapServer) deskWorkerHost(ident tapIdentity) (string, bool) {
	for _, candidate := range []string{ident.Device, ident.NodeName} {
		if strings.TrimSpace(candidate) == "" {
			continue
		}
		if host, ok := s.fullCfg.workerHostOnNode(candidate); ok {
			return host, true
		}
		if host, ok := s.env.cfg.workerHostOnNode(candidate); ok {
			return host, true
		}
	}
	return "", false
}

func (s *tapServer) checkDeskPolicy(ident tapIdentity) (string, bool) {
	tapCfg, err := s.currentTapConfig()
	if err != nil {
		s.logf("tap: load [tap] policy: %v", err)
		return "approval taps policy unavailable", false
	}
	if !tapCfg.Enabled {
		return "approval taps are disabled", false
	}
	if err := s.checkTapSecret(); err != nil {
		s.logf("tap: secret check failed: %v", err)
		return "tap secret is unavailable or revoked", false
	}
	if ident.SelfHost {
		if !tapCfg.SelfHostWebAuthn || !tapCfg.TLS || !s.tlsEnabled {
			return "self-host WebAuthn passkey mode is disabled", false
		}
		if !s.isSelfHostSessionActive(ident.SessionID, ident.PasskeyID, s.now()) {
			return "passkey session has expired, been locked, or been revoked", false
		}
		return "", true
	}
	if len(tapCfg.Devices) == 0 {
		return "approval taps are disabled", false
	}
	if !tapDeviceAllowed(tapCfg.Devices, ident.Device) {
		return fmt.Sprintf("device %s is not allowed to tap", sanitizeDesktopLine(ident.Device, 64)), false
	}
	if host, isWorker := s.deskWorkerHost(ident); isWorker {
		return fmt.Sprintf("device %s is worker host %q's tailnet node and is not allowed", sanitizeDesktopLine(ident.Device, 64), host), false
	}
	return "", true
}

func (s *tapServer) recheckLiveTapIdentity(ident tapIdentity) (string, bool) {
	if ident.SelfHost {
		return s.checkDeskPolicy(ident)
	}
	return s.recheckLiveTapDevice(ident.Device)
}

func (s *tapServer) authenticateDeskSelfHost(r *http.Request, peerIP net.IP, tapCfg TapConfig) (ident tapIdentity, reason string, authRequired bool, selfDevice string, handled bool) {
	if !tapCfg.SelfHostWebAuthn || !tapCfg.TLS || !s.tlsEnabled || r.TLS == nil {
		return tapIdentity{}, "", false, "", false
	}
	self, isSelf, selfReason, err := s.isPeerSelfHost(peerIP)
	if err != nil {
		return tapIdentity{}, selfReason, false, "", true
	}
	if !isSelf {
		return tapIdentity{}, "", false, "", false
	}
	activePasskeys, _, perr := loadActiveTapPasskeys()
	if perr != nil {
		s.logf("tap: load passkeys failed: %v", perr)
		return tapIdentity{}, "requests from the host machine itself are not allowed", false, "", true
	}
	if len(activePasskeys) == 0 {
		return tapIdentity{}, "requests from the host machine itself are not allowed", false, "", true
	}
	sess, pk, valid := s.validateSelfHostSession(r, activePasskeys, s.now())
	if !valid {
		return tapIdentity{}, errSelfHostWebAuthnRequired.Error(), true, self.Device, true
	}
	return tapIdentity{
		Device:       self.Device,
		NodeID:       self.NodeID,
		NodeName:     self.NodeName,
		NodeKey:      self.NodeKey,
		SelfHost:     true,
		SessionID:    sess.ID,
		PasskeyID:    pk.ID,
		PasskeyLabel: pk.Label,
	}, "", false, self.Device, true
}

func (s *tapServer) authenticateDeskWithStatus(r *http.Request) (ident tapIdentity, reason string, authRequired bool, selfDevice string, ok bool) {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	peerIP := net.ParseIP(host)
	if err != nil || !isTailnetIP(peerIP) {
		return tapIdentity{}, "the tap did not come over the tailnet", false, "", false
	}
	tapCfg, gateReason, gateOK := s.liveTapGate()
	if !gateOK {
		return tapIdentity{}, gateReason, false, "", false
	}
	if selfIdent, selfReason, needAuth, selfDev, handled := s.authenticateDeskSelfHost(r, peerIP, tapCfg); handled {
		if selfReason != "" {
			return tapIdentity{}, selfReason, needAuth, selfDev, false
		}
		return selfIdent, "", false, selfDev, true
	}
	if len(tapCfg.Devices) == 0 {
		// Fail closed with exact self-host error when peer is self-host.
		if _, selfReason, okSelf := s.checkSelfHostIP(peerIP); !okSelf {
			return tapIdentity{}, selfReason, false, "", false
		}
		return tapIdentity{}, "approval taps are disabled", false, "", false
	}
	ident, peerReason, peerOK := s.authenticatePeer(r, tapCfg.Devices, true, false)
	if !peerOK {
		return tapIdentity{}, peerReason, false, "", false
	}
	if policyReason, policyOK := s.checkDeskPolicy(ident); !policyOK {
		return tapIdentity{}, policyReason, false, "", false
	}
	return ident, "", false, "", true
}

// authenticateDesk layers live policy/secret revocation, defense-in-depth
// runtime worker-host refusal, and opt-in self-host WebAuthn passkey session
// verification on top of the Tailnet identity boundary.
func (s *tapServer) authenticateDesk(r *http.Request) (tapIdentity, string, bool) {
	ident, reason, _, _, ok := s.authenticateDeskWithStatus(r)
	return ident, reason, ok
}

func (s *tapServer) requireDeskAuth(w http.ResponseWriter, r *http.Request, jsonResp bool) (tapIdentity, bool) {
	ident, reason, authRequired, selfDevice, ok := s.authenticateDeskWithStatus(r)
	if !ok {
		if authRequired {
			if jsonResp {
				w.Header().Set("Content-Type", "application/json; charset=utf-8")
				w.Header().Set("Cache-Control", "no-store")
				w.WriteHeader(http.StatusUnauthorized)
				_ = json.NewEncoder(w).Encode(struct {
					Error        string `json:"error"`
					AuthRequired bool   `json:"auth_required"`
				}{Error: reason, AuthRequired: true})
				return tapIdentity{}, false
			}
			if r.Method == http.MethodGet || r.Method == http.MethodHead {
				s.renderWebAuthnUnlockPage(w, r, selfDevice)
				return tapIdentity{}, false
			}
			s.refuse(w, http.StatusUnauthorized, "", reason+" (nothing was spent)")
			return tapIdentity{}, false
		}
		if jsonResp {
			s.refuseJSON(w, http.StatusForbidden, "", reason)
		} else {
			s.refuse(w, http.StatusForbidden, "", reason)
		}
		return tapIdentity{}, false
	}
	return ident, true
}

func (s *tapServer) deskDialFn() func() (*DeskDaemonClient, bool) {
	if s.deskDial != nil {
		return s.deskDial
	}
	return DialDeskDaemon
}

func (s *tapServer) deskProjection(expectedIdent tapIdentity) *DeskDaemonHTTPProjection {
	interval := s.v1SSEInterval()
	lastFullCheck := time.Now()
	return &DeskDaemonHTTPProjection{
		Dial: s.deskDialFn(),
		AuthorizeTick: func(r *http.Request) bool {
			// Always enforce live policy, secret, and worker-host checks on every
			// SSE frame/heartbeat while throttling repeated tailscale whois/self
			// probes during high-frequency token streaming.
			if expectedIdent.Device != "" {
				if reason, ok := s.checkDeskPolicy(expectedIdent); !ok {
					s.journalRefusal("", reason)
					return false
				}
				if time.Since(lastFullCheck) < interval {
					return true
				}
			}
			ident, reason, ok := s.authenticateDesk(r)
			if !ok {
				s.journalRefusal("", reason)
				return false
			}
			if expectedIdent.Device != "" && !strings.EqualFold(nodeShortName(ident.Device), nodeShortName(expectedIdent.Device)) {
				s.journalRefusal("", "tapping device identity changed mid-stream")
				return false
			}
			lastFullCheck = time.Now()
			return true
		},
	}
}

func inboxDeskSummaryFromStatus(st DeskDaemonStatus) inboxDeskSummary {
	phase := st.Phase
	if phase == "" {
		phase = deskDaemonPhaseNone
	}
	return inboxDeskSummary{
		Alive:           st.Alive,
		Phase:           phase,
		Busy:            st.Busy,
		StreamID:        st.StreamID,
		SessionID:       st.SessionID,
		PendingInputs:   st.PendingInputs,
		UncertainInputs: st.UncertainInputs,
	}
}

// deskStatusNow inspects live desk daemon status (or read-only offline disk
// state) without creating or modifying any files.
func (s *tapServer) deskStatusNow(ctx context.Context) inboxDeskSummary {
	if ctx == nil {
		ctx = context.Background()
	}
	if c, ok := s.deskDialFn()(); ok {
		callCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		st, err := c.Status(callCtx)
		cancel()
		if err == nil {
			return inboxDeskSummaryFromStatus(st)
		}
	}
	st, err := loadDeskDaemonStatusOffline()
	if err != nil {
		return inboxDeskSummary{Alive: false, Phase: deskDaemonPhaseNone}
	}
	return inboxDeskSummaryFromStatus(st)
}

func (s *tapServer) handleDeskSubpath(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/desk/" {
		s.redirectToDesk(w, r)
		return
	}
	if _, ok := s.requireDeskAuth(w, r, true); !ok {
		return
	}
	s.refuseJSON(w, http.StatusNotFound, "", "unknown desk endpoint")
}

func (s *tapServer) handleInboxDeskNotFound(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireDeskAuth(w, r, true); !ok {
		return
	}
	s.refuseJSON(w, http.StatusNotFound, "", "unknown desk endpoint")
}

func (s *tapServer) handleInboxDeskStatus(w http.ResponseWriter, r *http.Request) {
	ident, ok := s.requireDeskAuth(w, r, true)
	if !ok {
		return
	}
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		s.refuseJSON(w, http.StatusMethodNotAllowed, "", "desk status is read-only (GET only)")
		return
	}
	s.deskProjection(ident).ServeStatus(w, r)
}

func (s *tapServer) handleInboxDeskSnapshot(w http.ResponseWriter, r *http.Request) {
	ident, ok := s.requireDeskAuth(w, r, true)
	if !ok {
		return
	}
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		s.refuseJSON(w, http.StatusMethodNotAllowed, "", "desk snapshot is read-only (GET only)")
		return
	}
	s.deskProjection(ident).ServeSnapshot(w, r)
}

func (s *tapServer) handleInboxDeskEvents(w http.ResponseWriter, r *http.Request) {
	ident, ok := s.requireDeskAuth(w, r, true)
	if !ok {
		return
	}
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		s.refuseJSON(w, http.StatusMethodNotAllowed, "", "desk events stream is read-only (GET only)")
		return
	}
	s.deskProjection(ident).ServeEventsSSE(w, r)
}

func (s *tapServer) handleInboxDeskInputs(w http.ResponseWriter, r *http.Request) {
	ident, ok := s.requireDeskAuth(w, r, true)
	if !ok {
		return
	}
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		s.refuseJSON(w, http.StatusMethodNotAllowed, "", "desk inputs inspection is read-only (GET only)")
		return
	}
	s.deskProjection(ident).ServeInputs(w, r)
}

func (s *tapServer) handleInboxDeskMessages(w http.ResponseWriter, r *http.Request) {
	ident, ok := s.requireDeskAuth(w, r, true)
	if !ok {
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		s.refuseJSON(w, http.StatusMethodNotAllowed, "", "desk message submission requires POST")
		return
	}
	// Enforce same-origin browser guard after auth and before reading body or admitting input.
	if !s.requireSameOriginPost(w, r, "") {
		return
	}
	iw := s.newInvalidatingWriter(w)
	defer s.invalidateInboxCache()
	s.deskProjection(ident).ServeSubmit(iw, r)
}

func (s *tapServer) handleInboxDeskRotate(w http.ResponseWriter, r *http.Request) {
	ident, ok := s.requireDeskAuth(w, r, true)
	if !ok {
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		s.refuseJSON(w, http.StatusMethodNotAllowed, "", "desk context rotation requires POST")
		return
	}
	// Enforce same-origin browser guard after auth and before reading body or rotating session.
	if !s.requireSameOriginPost(w, r, "") {
		return
	}
	iw := s.newInvalidatingWriter(w)
	defer s.invalidateInboxCache()
	s.deskProjection(ident).ServeRotate(iw, r)
}

func (s *tapServer) handleInboxDeskAck(w http.ResponseWriter, r *http.Request) {
	ident, ok := s.requireDeskAuth(w, r, true)
	if !ok {
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		s.refuseJSON(w, http.StatusMethodNotAllowed, "", "desk acknowledgement requires POST")
		return
	}
	// Enforce same-origin browser guard after auth and before reading body or recording acks.
	if !s.requireSameOriginPost(w, r, "") {
		return
	}
	iw := s.newInvalidatingWriter(w)
	defer s.invalidateInboxCache()
	s.deskProjection(ident).ServeAck(iw, r)
}

func (s *tapServer) handleInboxDeskReconcile(w http.ResponseWriter, r *http.Request) {
	ident, ok := s.requireDeskAuth(w, r, true)
	if !ok {
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		s.refuseJSON(w, http.StatusMethodNotAllowed, "", "desk input reconciliation requires POST")
		return
	}
	// Enforce same-origin browser guard after auth and before reading body or reconciling inputs.
	if !s.requireSameOriginPost(w, r, "") {
		return
	}
	iw := s.newInvalidatingWriter(w)
	defer s.invalidateInboxCache()
	s.deskProjection(ident).ServeReconcile(iw, r)
}
