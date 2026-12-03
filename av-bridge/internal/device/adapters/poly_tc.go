package adapters

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/cookiejar"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/dloomes/av-bridge/internal/config"
	"github.com/dloomes/av-bridge/internal/device"
)

// PolyTCAdapter monitors Poly TC8 / TC10 touch panels through the panel's
// local REST API (HTTPS + JSON, the same session login as Poly VideoOS).
// Read-only: no commands, and it never calls the panel's reboot, reset,
// password or configuration-write endpoints.
//
// Endpoints used (confirmed on a TC10, software 7.1.0):
//   - POST   /rest/session        — sign in ({"user","password"}); session cookie
//   - DELETE /rest/session        — sign out
//   - GET    /rest/system         — identity, systemState, rebootNeeded
//   - GET    /rest/system/status  — [{name, stateList}] (provisioning)
//   - POST   /rest/config         — {"names":[...]} → {"vars":[{name,value}]}:
//     a READ of settings, nothing is changed. Unset keys come back null.
//
// No XSRF token is sent by this firmware; one is echoed back if a later
// firmware sends it, as for VideoOS. A 401 or 403 on a read means the
// session has expired: the adapter signs in again, at most once per poll,
// and an endpoint still refused after that is skipped until the next poll.
//
// A rejected password stops sign-in attempts until the adapter restarts
// (a password or tag edit in the portal restarts it), so a wrong password
// costs the panel's admin account one failed attempt, not one per poll.
//
// HTTPS only: an http:// address is refused, as the password would be sent
// unencrypted. The panel presents a self-signed certificate: set
// tags.tls_skip_verify: "true" to accept it. The device TLS profile
// (tls_compat.go) is used.
//
// tags.panel_role ("controller" or "booking") overrides the detection of
// whether the panel is an in-room controller (pairing readings shown) or a
// standalone booking panel (no pairing readings).
type PolyTCAdapter struct {
	device.Base

	client    *http.Client
	baseURL   string
	configErr error // the address can't be used (http://); nothing is sent

	sessionMu sync.Mutex
	loggedIn  bool
	xsrfToken string

	// authRejected: the panel refused the password. No further sign-in is
	// attempted until the adapter restarts (a settings edit restarts it).
	holdMu       sync.Mutex
	authRejected bool
}

const polyTCHTTPTimeout = 15 * time.Second

// polyTCError is an error whose text is shown as the reading error in the
// portal, so it is written as a sentence and never carries an address.
type polyTCError string

func (e polyTCError) Error() string { return string(e) }

// errPolyTCAuth is the error for a sign-in the panel refused.
const errPolyTCAuth = polyTCError("Poly sign-in rejected — check the panel's admin password (sign-in paused until the device's settings are changed)")

// errPolyTCHTTP: the address asks for plain HTTP.
const errPolyTCHTTP = polyTCError("Poly panel address must use HTTPS — over http:// the admin password would be sent unencrypted")

// polyTCConfigKeys are read with one POST /rest/config per poll. Keys the
// panel doesn't know, or hasn't set, come back null and are left out.
var polyTCConfigKeys = []string{
	"system.info.humanreadablemodel",
	"system.info.humanreadableversion",
	"system.info.hardwareversion",
	"system.ecomode.activeapp",
	"system.modularroom.mode",
	"system.modularroom.secondary.pairing.state",
	"room.pairing.hostmodel",
	"room.pairing.pairstate",
	"room.pairing.connectstate",
	"room.device.connected",
	"management.persona.defaultpersona",
	"ecosystem.app.teams.sharedaccount",
	"softupdate.automaticsoftupdate.enabled",
	"management.provisioning.enabled",
	"system.poly_lens.registration.state",
	"system.network.wired.ethernet.portspeed",
	"system.network.wired.ethernet.duplexmode",
	"system.network.wired.dot1x.status",
	"system.network.wired.ethernet.macaddress",
}

func NewPolyTCAdapter(cfg config.DeviceConfig) *PolyTCAdapter {
	base := strings.TrimSpace(cfg.Address)
	var configErr error
	switch lower := strings.ToLower(base); {
	case strings.HasPrefix(lower, "http://"):
		configErr = errPolyTCHTTP
	case !strings.HasPrefix(lower, "https://"):
		base = "https://" + base
	}
	base = strings.TrimRight(base, "/")
	jar, _ := cookiejar.New(nil)
	return &PolyTCAdapter{
		Base:      device.NewBase(cfg),
		baseURL:   base,
		configErr: configErr,
		client: &http.Client{
			Timeout: polyTCHTTPTimeout,
			Jar:     jar,
			Transport: &http.Transport{
				TLSClientConfig: deviceTLSConfig(cfg.Tags["tls_skip_verify"] == "true"),
			},
		},
	}
}

// ── Session ──────────────────────────────────────────────────────────────

func (a *PolyTCAdapter) Connect(ctx context.Context) error {
	if err := a.login(ctx); err != nil {
		a.SetStatus(device.StatusOffline)
		return err
	}
	a.SetStatus(device.StatusOnline)
	slog.Info("poly_tc connected", "device", a.Cfg.ID)
	return nil
}

func (a *PolyTCAdapter) Disconnect() error {
	a.SetStatus(device.StatusOffline)
	a.sessionMu.Lock()
	in := a.loggedIn
	a.loggedIn = false
	a.sessionMu.Unlock()
	if in {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = a.do(ctx, http.MethodDelete, "/rest/session", nil)
	}
	return nil
}

// Heartbeat keeps the session warm between polls.
func (a *PolyTCAdapter) Heartbeat(ctx context.Context) error {
	logins := 1
	_, err := a.doWithReauth(ctx, &logins, http.MethodGet, "/rest/system", nil)
	return err
}

// authHeld reports whether sign-in attempts are stopped after a rejection.
func (a *PolyTCAdapter) authHeld() bool {
	a.holdMu.Lock()
	defer a.holdMu.Unlock()
	return a.authRejected
}

// login signs in, unless the address is unusable or a rejected password
// has stopped sign-in attempts.
func (a *PolyTCAdapter) login(ctx context.Context) error {
	if a.configErr != nil {
		return a.configErr
	}
	if a.authHeld() {
		return errPolyTCAuth
	}

	a.sessionMu.Lock()
	defer a.sessionMu.Unlock()
	// Another caller may have been refused while this one waited.
	if a.authHeld() {
		return errPolyTCAuth
	}
	a.loggedIn = false

	username := a.Cfg.Username
	if username == "" {
		username = "admin"
	}
	b, _ := json.Marshal(map[string]string{"user": username, "password": a.Cfg.Password})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.baseURL+"/rest/session", bytes.NewReader(b))
	if err != nil {
		return polyTCError("Poly panel address is not valid")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	resp, err := a.client.Do(req)
	if err != nil {
		return polyTCNetError(err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))

	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		a.holdMu.Lock()
		a.authRejected = true
		a.holdMu.Unlock()
		slog.Warn("poly_tc sign-in rejected; no further sign-in until the device's settings are changed",
			"device", a.Cfg.ID)
		return errPolyTCAuth
	}
	if resp.StatusCode >= 400 {
		return polyTCError(fmt.Sprintf("Poly sign-in failed (HTTP %d)", resp.StatusCode))
	}

	a.xsrfToken = resp.Header.Get("X-XSRF-Token")
	if a.xsrfToken == "" {
		for _, c := range resp.Cookies() {
			if strings.EqualFold(c.Name, "XSRF-TOKEN") || strings.EqualFold(c.Name, "XSRF_TOKEN") {
				a.xsrfToken = c.Value
				break
			}
		}
	}
	a.loggedIn = true
	return nil
}

// polyTCNetError turns a transport error into reading text that carries no
// address: an unreachable panel, a timeout or a refused certificate.
func polyTCNetError(err error) error {
	var ne net.Error
	if (errors.As(err, &ne) && ne.Timeout()) || errors.Is(err, context.DeadlineExceeded) {
		return polyTCError("Poly panel timed out")
	}
	var certErr *tls.CertificateVerificationError
	var unknownAuth x509.UnknownAuthorityError
	var hostErr x509.HostnameError
	if errors.As(err, &certErr) || errors.As(err, &unknownAuth) || errors.As(err, &hostErr) {
		return polyTCError("Poly panel's certificate was not trusted — set tls_skip_verify to accept its self-signed certificate")
	}
	msg := err.Error()
	for _, reason := range []string{"connection refused", "no route to host", "network is unreachable", "connection reset", "no such host", "handshake failure", "EOF"} {
		if strings.Contains(msg, reason) {
			return polyTCError("Poly panel unreachable: " + reason)
		}
	}
	return polyTCError("Poly panel unreachable")
}

// doWithReauth signs in if there is no session, or if the panel says the
// session has expired, while *logins allows it (one sign-in per poll). With
// none left, a refused request returns errSessionExpired: the caller skips
// that endpoint until the next poll.
func (a *PolyTCAdapter) doWithReauth(ctx context.Context, logins *int, method, path string, body any) ([]byte, error) {
	signIn := func() error {
		if *logins <= 0 {
			return errSessionExpired
		}
		*logins--
		return a.login(ctx)
	}
	a.sessionMu.Lock()
	in := a.loggedIn
	a.sessionMu.Unlock()
	if !in {
		if err := signIn(); err != nil {
			return nil, err
		}
	}
	resp, err := a.do(ctx, method, path, body)
	if err == nil || !errors.Is(err, errSessionExpired) {
		return resp, err
	}
	if err := signIn(); err != nil {
		return nil, err
	}
	return a.do(ctx, method, path, body)
}

func (a *PolyTCAdapter) do(ctx context.Context, method, path string, body any) ([]byte, error) {
	var bodyReader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, fmt.Errorf("marshal body: %w", err)
		}
		bodyReader = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, a.baseURL+path, bodyReader)
	if err != nil {
		return nil, polyTCError("Poly panel address is not valid")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	a.sessionMu.Lock()
	if a.xsrfToken != "" {
		req.Header.Set("X-XSRF-Token", a.xsrfToken)
	}
	a.sessionMu.Unlock()

	resp, err := a.client.Do(req)
	if err != nil {
		return nil, polyTCNetError(err)
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))

	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		a.sessionMu.Lock()
		a.loggedIn = false
		a.sessionMu.Unlock()
		return nil, errSessionExpired
	}
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("HTTP %d from %s %s", resp.StatusCode, method, path)
	}
	if token := resp.Header.Get("X-XSRF-Token"); token != "" {
		a.sessionMu.Lock()
		a.xsrfToken = token
		a.sessionMu.Unlock()
	}
	return respBody, nil
}

// ── Poll ─────────────────────────────────────────────────────────────────

// polyTCSystem is GET /rest/system.
type polyTCSystem struct {
	SerialNumber    string   `json:"serialNumber"`
	Model           string   `json:"model"`
	HardwareVersion string   `json:"hardwareVersion"`
	SoftwareVersion string   `json:"softwareVersion"`
	Build           string   `json:"build"`
	Uptime          *float64 `json:"uptime"`
	SystemState     string   `json:"systemState"`
	RebootNeeded    *bool    `json:"rebootNeeded"`
}

// Poll reads /rest/system (the online test), /rest/system/status and one
// batch of settings. Only /rest/system must succeed; the others add
// readings when they answer.
func (a *PolyTCAdapter) Poll(ctx context.Context) (*device.Telemetry, error) {
	t := a.BaseTelemetry()
	start := time.Now()
	logins := 1 // at most one sign-in per poll

	body, err := a.doWithReauth(ctx, &logins, http.MethodGet, "/rest/system", nil)
	if err != nil {
		if errors.Is(err, errSessionExpired) {
			err = polyTCError("Poly panel refused the session")
		}
		a.SetStatus(device.StatusOffline)
		t.Status = device.StatusOffline
		t.Error = err.Error()
		return t, nil
	}
	var sys polyTCSystem
	if jErr := json.Unmarshal(body, &sys); jErr != nil {
		slog.Debug("poly_tc /rest/system unreadable", "device", a.Cfg.ID, "error", jErr)
	}

	var status []polyTCStatus
	if b, sErr := a.doWithReauth(ctx, &logins, http.MethodGet, "/rest/system/status", nil); sErr == nil {
		if jErr := json.Unmarshal(b, &status); jErr != nil {
			slog.Debug("poly_tc /rest/system/status unreadable", "device", a.Cfg.ID, "error", jErr)
		}
	} else {
		slog.Debug("poly_tc poll endpoint failed", "device", a.Cfg.ID, "endpoint", "/rest/system/status", "error", sErr)
	}

	vars := map[string]any{}
	if b, cErr := a.doWithReauth(ctx, &logins, http.MethodPost, "/rest/config", map[string]any{"names": polyTCConfigKeys}); cErr == nil {
		vars = polyTCConfigVars(b)
	} else {
		slog.Debug("poly_tc poll endpoint failed", "device", a.Cfg.ID, "endpoint", "/rest/config", "error", cErr)
	}

	metrics := polyTCReadings(sys, status, vars, a.Cfg.Tags["panel_role"])
	metrics["response_ms"] = time.Since(start).Milliseconds()

	a.SetStatus(device.StatusOnline)
	t.Status = device.StatusOnline
	t.Metrics = metrics
	return t, nil
}

// polyTCStatus is one entry of GET /rest/system/status.
type polyTCStatus struct {
	Name      string `json:"name"`
	StateList []any  `json:"stateList"`
}

// polyTCConfigVars reads a POST /rest/config reply into name → value.
func polyTCConfigVars(body []byte) map[string]any {
	var reply struct {
		Vars []struct {
			Name  string `json:"name"`
			Value any    `json:"value"`
		} `json:"vars"`
	}
	out := map[string]any{}
	if err := json.Unmarshal(body, &reply); err != nil {
		return out
	}
	for _, v := range reply.Vars {
		out[v.Name] = v.Value
	}
	return out
}

// polyTCString is a setting's value as text; "" for null or empty.
func polyTCString(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return strings.TrimSpace(x)
	case bool:
		return strconv.FormatBool(x)
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	default:
		return ""
	}
}

// polyTCReadings maps the panel's replies to readings. Empty or null
// values are left out. No addresses, hostnames or ids are read into it
// apart from the identity MAC address.
//
// role is the panel_role tag: "controller" or "booking" overrides the
// controller detection; anything else leaves it to the panel's settings.
func polyTCReadings(sys polyTCSystem, status []polyTCStatus, vars map[string]any, role string) map[string]any {
	m := map[string]any{"make": "Poly"}
	setStr := func(key string, vals ...string) {
		for _, v := range vals {
			if v = strings.TrimSpace(v); v != "" {
				m[key] = v
				return
			}
		}
	}
	cfg := func(name string) string { return polyTCString(vars[name]) }

	// Identity.
	setStr("model", cfg("system.info.humanreadablemodel"), sys.Model)
	setStr("serial_number", sys.SerialNumber)
	setStr("firmware_version", sys.SoftwareVersion, cfg("system.info.humanreadableversion"), sys.Build)
	setStr("software_version", cfg("system.info.humanreadableversion"), sys.SoftwareVersion)
	setStr("hardware_version", cfg("system.info.hardwareversion"), sys.HardwareVersion)
	setStr("mac_address", strings.ToUpper(cfg("system.network.wired.ethernet.macaddress")))

	// State.
	setStr("system_state", sys.SystemState)
	if sys.RebootNeeded != nil {
		m["reboot_needed"] = *sys.RebootNeeded
	}
	// uptime was 0.0 on the TC10 probed: only a positive value is reported.
	// unverified: confirm on a panel — the unit is assumed to be seconds.
	if sys.Uptime != nil && *sys.Uptime > 0 {
		m["uptime_s"] = int64(*sys.Uptime)
	}

	// Mode and app. Seen on a standalone booking panel: Teams, Secondary.
	setStr("panel_mode", cfg("system.ecomode.activeapp"))       // unverified: confirm on a paired panel (Zoom and other app names)
	setStr("room_role", cfg("system.modularroom.mode"))         // unverified: confirm on a paired panel (values other than "Secondary")
	setStr("persona", cfg("management.persona.defaultpersona")) // unverified: confirm on a panel (values other than "Teams")
	setBool := func(key, name string) {
		if b, ok := polyTCBool(vars[name]); ok {
			m[key] = b
		}
	}
	setBool("teams_shared_account", "ecosystem.app.teams.sharedaccount") // unverified: confirm on a panel
	setBool("auto_update", "softupdate.automaticsoftupdate.enabled")
	setBool("provisioning_enabled", "management.provisioning.enabled")

	// Pairing — only for a panel used as an in-room controller. A
	// standalone panel (a booking panel outside the room) is "Secondary"
	// and "UnPaired" by design, so its pairing state is left out rather
	// than shown as if something were wrong. Nothing alerts on pairing.
	controller := polyTCIsController(vars)
	switch strings.ToLower(strings.TrimSpace(role)) {
	case "controller":
		controller = true
	case "booking":
		controller = false
	}
	if controller {
		// unverified: confirm on a paired panel — only "UnPaired" has been seen.
		setStr("pairing_state", cfg("system.modularroom.secondary.pairing.state"))
		// unverified: confirm on a paired panel — null on a standalone panel.
		setStr("paired_device_model", cfg("room.pairing.hostmodel"))
		// unverified: confirm on a paired panel — null on a standalone panel.
		setBool("paired_connected", "room.device.connected")
	}

	// Cloud and network.
	setStr("lens_registration", cfg("system.poly_lens.registration.state"))
	if speed := cfg("system.network.wired.ethernet.portspeed"); speed != "" {
		link := speed
		if duplex := cfg("system.network.wired.ethernet.duplexmode"); duplex != "" {
			link += " " + duplex
		}
		m["network_link"] = link
	}
	setStr("dot1x_status", cfg("system.network.wired.dot1x.status"))

	// Provisioning and any other status entries: name → first state.
	prov := map[string]any{}
	for _, s := range status {
		name := strings.TrimPrefix(strings.TrimSpace(s.Name), "system.status.")
		if name == "" || len(s.StateList) == 0 {
			continue
		}
		if st := polyTCString(s.StateList[0]); st != "" {
			prov[name] = st
		}
	}
	if len(prov) > 0 {
		m["provisioning"] = prov
	}
	return m
}

// polyTCBool reads a setting that holds a boolean: the panel sends
// "true" / "True" / "False" strings, or a JSON bool.
func polyTCBool(v any) (bool, bool) {
	switch x := v.(type) {
	case bool:
		return x, true
	case string:
		switch strings.ToLower(strings.TrimSpace(x)) {
		case "true", "1", "yes", "on":
			return true, true
		case "false", "0", "no", "off":
			return false, true
		}
	}
	return false, false
}

// polyTCIsController: the panel is used as an in-room controller (paired
// to a Poly bar) rather than standalone — its room role isn't "Secondary",
// its pairing state isn't "UnPaired", or the room.pairing / room.device
// keys carry values (false and "false" don't count).
// unverified: confirm on a paired panel.
func polyTCIsController(vars map[string]any) bool {
	if mode := polyTCString(vars["system.modularroom.mode"]); mode != "" && !strings.EqualFold(mode, "Secondary") {
		return true
	}
	if st := polyTCString(vars["system.modularroom.secondary.pairing.state"]); st != "" && !strings.EqualFold(st, "UnPaired") {
		return true
	}
	for _, k := range []string{"room.pairing.hostmodel", "room.pairing.pairstate", "room.pairing.connectstate", "room.device.connected"} {
		if b, ok := polyTCBool(vars[k]); ok {
			if b {
				return true
			}
			continue
		}
		if polyTCString(vars[k]) != "" {
			return true
		}
	}
	return false
}

// ── Commands and capabilities ────────────────────────────────────────────

// SendCommand: the adapter is read-only.
func (a *PolyTCAdapter) SendCommand(_ context.Context, req device.CommandRequest) (*device.CommandResponse, error) {
	return nil, fmt.Errorf("poly_tc: unsupported command %q (this adapter is read-only)", req.Name)
}

var polyTCCapabilities = device.Capabilities{
	Metrics: []string{
		"make", "model", "serial_number", "firmware_version", "software_version", "hardware_version", "mac_address",
		"system_state", "reboot_needed", "uptime_s",
		"panel_mode", "room_role", "persona", "teams_shared_account", "auto_update", "provisioning_enabled",
		"pairing_state", "paired_device_model", "paired_connected",
		"lens_registration", "network_link", "dot1x_status", "provisioning",
		"response_ms",
	},
}

func (a *PolyTCAdapter) Capabilities() device.Capabilities { return polyTCCapabilities }
