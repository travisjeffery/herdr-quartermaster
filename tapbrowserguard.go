package main

import (
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
)

// Browser request guards for the tap endpoint's legacy routes (/tap/<token>,
// /tap-links, /inbox, /inbox.json, /inbox/plan/<digest>,
// /inbox/distill/<id>/<action>, /events and /). They sit on top of the
// tailnet identity checks, which they never replace or reorder: a request
// still has to come over the tailnet, from a node other than this host, that
// `tailscale whois` names and [tap] devices lists. What those checks cannot
// tell is whether an allowed phone's browser sent a request because the
// operator pressed a button on a page this endpoint served, or because some
// other page that browser had open sent or framed it. Two guards close that:
//
// Framing denial. Every response on these routes carries
// Content-Security-Policy: frame-ancestors 'none' and X-Frame-Options: DENY,
// so no page can embed a confirm page or the inbox and steer a tap on it.
//
// Same-origin state-changing POSTs. A POST to /tap/<token>,
// /inbox/plan/<digest> or /inbox/distill/<id>/<action> must provably come
// from a page of this endpoint. It is checked after the identity checks and
// before the form is read, a nonce is spent or anything is written, so a
// refusal spends nothing and the same link still works from the real page.
// The policy, header by header:
//
//   - Origin is required. Every current browser sends it on a POST; a
//     request without it (or with more than one, or "null") has no
//     verifiable provenance and is refused. Its scheme, host and port must
//     equal one of this endpoint's own origins, which come from the
//     listener itself when it binds: the base that links and the inbox
//     carry (the MagicDNS name or the tailnet address) and the bound tailnet
//     address, each with the listening port. They are never taken from the
//     request's Host or forwarded headers. A server that never bound has no
//     origin of its own and refuses every such POST. A MagicDNS name that
//     appears only after the listener bound is picked up on restart. The
//     MagicDNS short name, which no link carries, is not one of them: a
//     page opened by hand on it can review but not answer.
//   - Sec-Fetch-Site is optional: browsers send fetch metadata only to
//     potentially trustworthy (HTTPS or loopback) URLs, and this endpoint is
//     plain HTTP on the tailnet. When present it must be exactly
//     same-origin; cross-site, same-site, none or anything else is refused.
//   - Sec-Fetch-Dest is optional for the same reason. When present it must
//     be document (a form submit) or empty (a script's fetch); a framed
//     destination (iframe, frame, embed, object, fencedframe) or anything
//     else is refused.
//   - Referer is optional. When present and not empty, its origin must also
//     be one of this endpoint's own; a Referer that contradicts the Origin
//     is refused.
//   - Any of these headers repeated is contradictory and refused.
//
// GETs are untouched: a tap link opened from a chat message is a cross-site
// navigation by nature, and a GET never answers or spends anything anyway.
// /v1/* is the documented non-browser qmp/1 JSON protocol with its own
// authentication and ordering, and is not wrapped here.

const (
	tapFrameAncestorsCSP = "frame-ancestors 'none'"
	tapXFrameOptions     = "DENY"
)

// tapDenyFraming wraps a legacy tap route so its responses, whatever the
// handler writes and whichever status, deny every framing ancestor.
func tapDenyFraming(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Security-Policy", tapFrameAncestorsCSP)
		w.Header().Set("X-Frame-Options", tapXFrameOptions)
		h(w, r)
	}
}

// tapBrowserOrigins is this endpoint's own origins, as the listener bound
// them: the base links carry and the bound tailnet address on the same
// port. Nothing here comes from a request.
func (s *tapServer) tapBrowserOrigins() []string {
	var out []string
	add := func(raw string) {
		if o, ok := canonicalTapOrigin(raw); ok && !slices.Contains(out, o) {
			out = append(out, o)
		}
	}
	port := 0
	if o, ok := canonicalTapOrigin(s.base); ok {
		// The listening port is the base's, explicit or the scheme default;
		// a canonical origin always ends in it.
		if p, err := strconv.Atoi(o[strings.LastIndexByte(o, ':')+1:]); err == nil {
			port = p
		}
		add(o)
	}
	if s.boundIP != nil {
		if port == 0 {
			s.policyMu.RLock()
			port = s.cfg.port()
			s.policyMu.RUnlock()
		}
		scheme := "http"
		if s.tlsEnabled {
			scheme = "https"
		} else if o, ok := canonicalTapOrigin(s.base); ok && strings.HasPrefix(o, "https://") {
			scheme = "https"
		}
		add(scheme + "://" + net.JoinHostPort(s.boundIP.String(), strconv.Itoa(port)))
	}
	return out
}

// canonicalTapOrigin is raw's origin as "scheme://host:port": scheme and
// host lowercased and the default port made explicit. It is false for
// anything that is not a bare http or https origin ("null", a path, a query,
// userinfo, a fragment, an opaque or relative URL, or a bad port).
func canonicalTapOrigin(raw string) (string, bool) {
	u, err := url.Parse(raw)
	if err != nil || u.User != nil || u.Opaque != "" || u.RawQuery != "" || u.ForceQuery || strings.Contains(raw, "#") || (u.Path != "" && u.Path != "/") {
		return "", false
	}
	return tapURLOrigin(u)
}

// tapRefererOrigin is the origin of a Referer URL; unlike an Origin it may
// carry a path and query. Browsers strip userinfo and fragments from it, so
// either is refused.
func tapRefererOrigin(raw string) (string, bool) {
	u, err := url.Parse(raw)
	if err != nil || u.User != nil || u.Opaque != "" || strings.Contains(raw, "#") {
		return "", false
	}
	return tapURLOrigin(u)
}

func tapURLOrigin(u *url.URL) (string, bool) {
	scheme := strings.ToLower(u.Scheme)
	host := strings.ToLower(u.Hostname())
	if (scheme != "http" && scheme != "https") || host == "" {
		return "", false
	}
	port := u.Port()
	if port == "" {
		if strings.HasSuffix(u.Host, ":") {
			return "", false
		}
		port = "80"
		if scheme == "https" {
			port = "443"
		}
	}
	n, err := strconv.Atoi(port)
	if err != nil || n < 1 || n > 65535 || strconv.Itoa(n) != port {
		return "", false
	}
	return scheme + "://" + net.JoinHostPort(host, port), true
}

// checkTapBrowserPost applies the same-origin POST policy above to h. It
// returns why a request is refused, or ok. The reasons are fixed text: no
// header value is echoed into a page or the journal.
func checkTapBrowserPost(h http.Header, expected []string) (string, bool) {
	if len(expected) == 0 {
		return "this tap endpoint has no origin of its own to check the request against", false
	}
	origins := h.Values("Origin")
	switch len(origins) {
	case 0:
		return "the request has no Origin header, so it cannot be shown to come from this endpoint's own page", false
	case 1:
	default:
		return "the request has more than one Origin header", false
	}
	if o, ok := canonicalTapOrigin(strings.TrimSpace(origins[0])); !ok || !slices.Contains(expected, o) {
		return "cross-origin request: its Origin is not this tap endpoint", false
	}
	if site := h.Values("Sec-Fetch-Site"); len(site) > 0 {
		if len(site) != 1 || strings.TrimSpace(site[0]) != "same-origin" {
			return "cross-site request: Sec-Fetch-Site is not same-origin", false
		}
	}
	if dest := h.Values("Sec-Fetch-Dest"); len(dest) > 0 {
		if len(dest) != 1 {
			return "the request has more than one Sec-Fetch-Dest header", false
		}
		switch strings.TrimSpace(dest[0]) {
		case "document", "empty":
		case "iframe", "frame", "embed", "object", "fencedframe":
			return "framed request: answers cannot be submitted from inside a frame", false
		default:
			return "the request's Sec-Fetch-Dest is not a page or a fetch", false
		}
	}
	if refs := h.Values("Referer"); len(refs) > 0 {
		if len(refs) != 1 {
			return "the request has more than one Referer header", false
		}
		if ref := strings.TrimSpace(refs[0]); ref != "" {
			if o, ok := tapRefererOrigin(ref); !ok || !slices.Contains(expected, o) {
				return "cross-origin request: its Referer is not this tap endpoint", false
			}
		}
	}
	return "", true
}

// requireSameOriginPost refuses, with 403 and a journalled TAP REFUSED, a
// state-changing POST that fails checkTapBrowserPost. Callers run it after
// authentication and before reading the form, spending a nonce or writing
// anything, so a refusal changes nothing.
func (s *tapServer) requireSameOriginPost(w http.ResponseWriter, r *http.Request, bead string) bool {
	reason, ok := checkTapBrowserPost(r.Header, s.tapBrowserOrigins())
	if !ok {
		s.refuse(w, http.StatusForbidden, bead, reason+" (nothing was spent)")
	}
	return ok
}
