package hub

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"sync"
	"time"

	"ccfleet/internal/proto"

	webpush "github.com/SherClockHolmes/webpush-go"
)

// validatePushEndpoint rejects a push endpoint that could be used for SSRF: it
// must be https to a host that resolves only to public, routable addresses.
func validatePushEndpoint(endpoint string) error {
	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return fmt.Errorf("must be an https URL")
	}
	host := u.Hostname()
	if host == "" {
		return fmt.Errorf("no host")
	}
	ips, err := net.LookupIP(host)
	if err != nil || len(ips) == 0 {
		return fmt.Errorf("cannot resolve host")
	}
	for _, ip := range ips {
		if !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.IsLoopback() ||
			ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() {
			return fmt.Errorf("endpoint resolves to a non-public address")
		}
	}
	return nil
}

const (
	// pushThrottle merges notifications of the same kind for the same session
	// that arrive within this window, so a burst becomes a single push.
	pushThrottle = 10 * time.Second
	// pushTTL is how long a push service keeps an undelivered message.
	pushTTL = 120
	// pushBodyMax bounds the notification body length.
	pushBodyMax = 300
	// pushSubscriber is the VAPID "sub" contact. A generic value on purpose:
	// never a real user's email address.
	pushSubscriber = "mailto:admin@localhost"
)

// pushPayload is the JSON the service worker receives (title + body + deep link
// + a tag so notifications of one session collapse).
type pushPayload struct {
	Title string `json:"title"`
	Body  string `json:"body"`
	URL   string `json:"url"`
	Tag   string `json:"tag"`
	// Respond marks an approval notification the service worker can answer with
	// "approve"/"reject" action buttons, which POST to /api/machines/<Machine>/respond
	// (Owner set only for an admin acting on another user's machine).
	Respond bool   `json:"respond,omitempty"`
	Owner   string `json:"owner,omitempty"`
	Machine string `json:"machine,omitempty"`
	Session string `json:"session,omitempty"`
	// User is the account the notification is for; the hub refuses an answer
	// sent while the browser is logged in as somebody else.
	User string `json:"user,omitempty"`
}

// throttleKey identifies a (session, notification kind) for throttling.
type throttleKey struct{ owner, machine, session, kind string }

// pushManager holds the VAPID key pair and sends Web Push notifications for
// permission_prompt / idle_prompt / session_end events to the session owner's
// browser subscriptions. Zero sends when disabled or unconfigured.
type pushManager struct {
	hub     *Hub
	db      *db
	enabled bool
	pubKey  string
	privKey string
	client  *http.Client

	mu   sync.Mutex
	last map[throttleKey]time.Time
}

// newPushManager loads the VAPID key pair from meta, generating and persisting
// one on first run. When disabled it still answers /api/push/* (vapid empty).
func newPushManager(h *Hub, d *db, enabled bool) (*pushManager, error) {
	pm := &pushManager{
		hub: h, db: d, enabled: enabled,
		client: &http.Client{Timeout: 10 * time.Second},
		last:   map[throttleKey]time.Time{},
	}
	if !enabled {
		return pm, nil
	}
	pub, okPub, err := d.metaGet("vapid_public")
	if err != nil {
		return nil, err
	}
	priv, okPriv, err := d.metaGet("vapid_private")
	if err != nil {
		return nil, err
	}
	if okPub && okPriv && pub != "" && priv != "" {
		pm.pubKey, pm.privKey = pub, priv
		return pm, nil
	}
	// Generate a fresh pair (also covers a partially written pair) and persist.
	newPriv, newPub, err := webpush.GenerateVAPIDKeys()
	if err != nil {
		return nil, err
	}
	if err := d.metaSet("vapid_private", newPriv); err != nil {
		return nil, err
	}
	if err := d.metaSet("vapid_public", newPub); err != nil {
		return nil, err
	}
	pm.pubKey, pm.privKey = newPub, newPriv
	h.log.Printf("hub: generated a new VAPID key pair for Web Push")
	return pm, nil
}

// gc drops throttle entries older than the window (called from the hub gc loop).
func (pm *pushManager) gc() {
	if pm == nil {
		return
	}
	cutoff := time.Now().Add(-pushThrottle)
	pm.mu.Lock()
	defer pm.mu.Unlock()
	for k, t := range pm.last {
		if t.Before(cutoff) {
			delete(pm.last, k)
		}
	}
}

// allow reports whether a notification of kind for this session may be sent now
// (false when one was sent within pushThrottle), recording the send time.
func (pm *pushManager) allow(k throttleKey) bool {
	now := time.Now()
	pm.mu.Lock()
	defer pm.mu.Unlock()
	if last, ok := pm.last[k]; ok && now.Sub(last) < pushThrottle {
		return false
	}
	pm.last[k] = now
	return true
}

// notify fires a push for a triggering event (if any), throttled per session.
// It returns immediately; the actual sends run in a background goroutine so
// event ingestion is never blocked.
func (pm *pushManager) notify(owner, machine string, ev *proto.SessionEvent, name string) {
	if pm == nil || !pm.enabled || pm.pubKey == "" {
		return
	}
	kind, body := pushTrigger(ev)
	if kind == "" {
		return
	}
	if !pm.allow(throttleKey{owner: owner, machine: machine, session: ev.Session, kind: kind}) {
		return
	}
	payload := pushPayload{
		Title: machine + " · " + name,
		Body:  truncate(body, pushBodyMax),
		// Escape path segments so a machine/session with '/' (or other special
		// chars) still matches the SPA route; the router decodeURIComponents it.
		URL: "/#/m/" + url.PathEscape(machine) + "/s/" + url.PathEscape(ev.Session),
		Tag: ev.Session,
	}
	// An approval push can be answered straight from the notification; the push
	// recipient is the machine's owner, so no owner override is needed.
	if kind == "approval" {
		payload.Respond = true
		payload.User = owner
		payload.Machine = machine
		payload.Session = ev.Session
	}
	go pm.send(owner, machine, ev.Session, kind, payload)
}

// pushTrigger returns the push kind and body for a triggering event, or "" for
// an event that must not push (e.g. a plain Stop). Approval requests, idle
// prompts and session ends push (PROTOCOL.md §9).
//
// A pending approval surfaces as two events: PermissionRequest fires at once
// with the structured tool/command, and Notification(permission_prompt) fires
// ~6s later with only generic text (and is the only signal for sandbox network
// requests). Both map to the "approval" kind so the 10s throttle collapses
// them into one push, keeping the earlier, better-formed PermissionRequest body.
func pushTrigger(ev *proto.SessionEvent) (kind, body string) {
	switch {
	case ev.Type == proto.EventPermission,
		ev.Type == proto.EventNotification && ev.Notif == "permission_prompt":
		b := ev.Command
		if b == "" {
			b = ev.Message
		}
		if b == "" && ev.Tool != "" {
			b = ev.Tool
		}
		if b == "" {
			b = "waiting for approval"
		}
		return "approval", b
	case ev.Type == proto.EventNotification && ev.Notif == "idle_prompt":
		b := ev.Message
		if b == "" {
			b = "waiting for your input"
		}
		return "idle_prompt", b
	case ev.Type == proto.EventSessionEnd:
		return "session_end", "session ended"
	}
	return "", ""
}

// send delivers one payload to every subscription of owner, pruning any
// endpoint the push service reports gone (404/410).
func (pm *pushManager) send(owner, machine, session, kind string, payload pushPayload) {
	subs, err := pm.db.listPushSubs(owner)
	if err != nil {
		pm.hub.log.Printf("hub: push list subs for %s: %v", owner, err)
		return
	}
	if len(subs) == 0 {
		return
	}
	body, _ := json.Marshal(payload)
	urgency := webpush.UrgencyHigh
	if kind == "session_end" {
		urgency = webpush.UrgencyNormal
	}
	for _, s := range subs {
		sub := &webpush.Subscription{
			Endpoint: s.endpoint,
			Keys:     webpush.Keys{P256dh: s.p256dh, Auth: s.auth},
		}
		resp, err := webpush.SendNotification(body, sub, &webpush.Options{
			HTTPClient:      pm.client,
			Subscriber:      pushSubscriber,
			VAPIDPublicKey:  pm.pubKey,
			VAPIDPrivateKey: pm.privKey,
			Topic:           "", // Tag in the payload collapses on the client instead
			TTL:             pushTTL,
			Urgency:         urgency,
		})
		if err != nil {
			pm.hub.log.Printf("hub: push send to %s: %v", owner, err)
			continue
		}
		code := resp.StatusCode
		resp.Body.Close()
		if code == http.StatusNotFound || code == http.StatusGone {
			if derr := pm.db.deletePushSub(owner, s.endpoint); derr != nil {
				pm.hub.log.Printf("hub: push prune dead endpoint: %v", derr)
			}
		}
	}
}

// ---- HTTP handlers ----

func (h *Hub) handlePushVapid(w http.ResponseWriter, r *http.Request) {
	pub := ""
	if h.push != nil {
		pub = h.push.pubKey
	}
	writeJSON(w, http.StatusOK, proto.VapidResp{PublicKey: pub})
}

func (h *Hub) handlePushSubscribe(w http.ResponseWriter, r *http.Request) {
	login := authOf(r)
	user := login.user
	var sub proto.PushSubscription
	if !decodeJSON(w, r, &sub) {
		return
	}
	p256dh, auth := sub.Keys["p256dh"], sub.Keys["auth"]
	if sub.Endpoint == "" || p256dh == "" || auth == "" {
		writeError(w, http.StatusBadRequest, "endpoint and keys (p256dh, auth) are required")
		return
	}
	// The hub later POSTs to this endpoint, so a bad one is an SSRF vector:
	// require https to a public host, never an internal/loopback address.
	if !h.opts.PushAllowPrivateEndpoints {
		if err := validatePushEndpoint(sub.Endpoint); err != nil {
			writeError(w, http.StatusBadRequest, "invalid push endpoint")
			return
		}
	}
	if err := h.db.upsertPushSub(user, loginID(login.key), sub.Endpoint, p256dh, auth); err != nil {
		h.log.Printf("hub: push subscribe: %v", err)
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}
	// The login may have ended while this was being stored.
	if _, ok := h.sessions.validateKey(login.key); !ok {
		_ = h.db.deletePushSubsOfLogin(user, loginID(login.key))
		writeError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	h.audit.write(AuditEvent{Event: "push_subscribe", User: user, IP: h.clientIP(r), OK: boolp(true)})
	w.WriteHeader(http.StatusNoContent)
}

func (h *Hub) handlePushUnsubscribe(w http.ResponseWriter, r *http.Request) {
	user := authOf(r).user
	var req struct {
		Endpoint string `json:"endpoint"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	if req.Endpoint == "" {
		writeError(w, http.StatusBadRequest, "endpoint is required")
		return
	}
	if err := h.db.deletePushSub(user, req.Endpoint); err != nil {
		h.log.Printf("hub: push unsubscribe: %v", err)
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}
	h.audit.write(AuditEvent{Event: "push_unsubscribe", User: user, IP: h.clientIP(r), OK: boolp(true)})
	w.WriteHeader(http.StatusNoContent)
}
