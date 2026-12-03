package adapters

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/dloomes/av-bridge/internal/config"
	"github.com/dloomes/av-bridge/internal/device"
)

// Values from a TC10 (software 7.1.0-7003006) probed read-only, standalone
// in Teams mode. Identity values are made up.
const polyTCSystemJSON = `{"systemName":"Room-Panel","serialNumber":"FAKE00ABC123","model":"PolyTC10",
"hardwareVersion":"2","softwareVersion":"7.1.0-7003006","buildType":null,"build":"7003006",
"systemTime":1764763200000,"timeOffset":0,"uptime":0.0,"systemState":"IDLE","rebootNeeded":false}`

const polyTCStatusJSON = `[{"langtag":"x","name":"system.status.provisioning","stateList":["up"]}]`

var polyTCStandaloneConfig = map[string]any{
	"system.info.humanreadablemodel":             "Poly TC10",
	"system.info.humanreadableversion":           "7.1.0-7003006",
	"system.info.hardwareversion":                "2",
	"system.ecomode.activeapp":                   "Teams",
	"system.modularroom.mode":                    "Secondary",
	"system.modularroom.secondary.pairing.state": "UnPaired",
	"room.pairing.hostmodel":                     nil,
	"room.pairing.pairstate":                     nil,
	"room.pairing.connectstate":                  nil,
	"room.device.connected":                      nil,
	"management.persona.defaultpersona":          "Teams",
	"ecosystem.app.teams.sharedaccount":          "True",
	"softupdate.automaticsoftupdate.enabled":     "False",
	"management.provisioning.enabled":            "true",
	"system.poly_lens.registration.state":        "CONNECTED",
	"system.network.wired.ethernet.portspeed":    "1000Mbps",
	"system.network.wired.ethernet.duplexmode":   "full",
	"system.network.wired.dot1x.status":          "Disabled",
	"system.network.wired.ethernet.macaddress":   "00:00:5e:00:53:01",
}

type fakeTCPanel struct {
	mu       sync.Mutex
	password string
	config   map[string]any
	sessions map[string]bool
	logins   int
	configs  int
	writes   []string        // any request that isn't one of the reads we expect
	deny     map[string]bool // paths that always answer 403, even signed in
	next     int
}

func newFakeTCPanel() *fakeTCPanel {
	return &fakeTCPanel{password: "ABC123", config: polyTCStandaloneConfig, sessions: map[string]bool{}}
}

func (f *fakeTCPanel) expire() {
	f.mu.Lock()
	f.sessions = map[string]bool{}
	f.mu.Unlock()
}

func (f *fakeTCPanel) handler(t *testing.T) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if r.URL.Path == "/rest/session" && r.Method == http.MethodPost {
			f.logins++
			var creds struct{ User, Password string }
			_ = json.NewDecoder(r.Body).Decode(&creds)
			if creds.User != "admin" || creds.Password != f.password {
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"success":false,"reason":"SessionInvalidUserNamePassword"}`))
				return
			}
			f.next++
			id := "s" + string(rune('0'+f.next))
			f.sessions[id] = true
			http.SetCookie(w, &http.Cookie{Name: "session", Value: id, Path: "/"})
			_, _ = w.Write([]byte(`{"success":true}`))
			return
		}
		c, err := r.Cookie("session")
		if err != nil || !f.sessions[c.Value] || f.deny[r.URL.Path] {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"success":false,"reason":"SessionNotFound"}`))
			return
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/rest/system":
			_, _ = w.Write([]byte(polyTCSystemJSON))
		case r.Method == http.MethodGet && r.URL.Path == "/rest/system/status":
			_, _ = w.Write([]byte(polyTCStatusJSON))
		case r.Method == http.MethodPost && r.URL.Path == "/rest/config":
			f.configs++
			var req struct {
				Names []string `json:"names"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			type v struct {
				Name  string `json:"name"`
				Value any    `json:"value"`
			}
			out := struct {
				Vars []v `json:"vars"`
			}{}
			for _, n := range req.Names {
				out.Vars = append(out.Vars, v{n, f.config[n]})
			}
			_ = json.NewEncoder(w).Encode(out)
		case r.Method == http.MethodDelete && r.URL.Path == "/rest/session":
			delete(f.sessions, c.Value)
		default:
			f.writes = append(f.writes, r.Method+" "+r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	})
}

func newTestPolyTC(t *testing.T, f *fakeTCPanel, password string) (*PolyTCAdapter, *httptest.Server) {
	t.Helper()
	srv := httptest.NewTLSServer(f.handler(t)) // self-signed, like the panel
	t.Cleanup(srv.Close)
	return newTestPolyTCAt(t, srv.URL, password), srv
}

func newTestPolyTCAt(t *testing.T, url, password string) *PolyTCAdapter {
	t.Helper()
	return NewPolyTCAdapter(config.DeviceConfig{
		ID: "tc10", Type: "touch_panel", Protocol: "poly_tc",
		Address: url, Username: "admin", Password: password,
		Tags: map[string]string{"tls_skip_verify": "true"},
	})
}

func TestPolyTC_ConnectAndPoll(t *testing.T) {
	f := newFakeTCPanel()
	a, _ := newTestPolyTC(t, f, "ABC123")
	if err := a.Connect(context.Background()); err != nil {
		t.Fatalf("connect: %v", err)
	}
	tel, err := a.Poll(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if tel.Status != device.StatusOnline || tel.Error != "" {
		t.Fatalf("status %s error %q", tel.Status, tel.Error)
	}
	want := map[string]any{
		"make": "Poly", "model": "Poly TC10", "serial_number": "FAKE00ABC123",
		"firmware_version": "7.1.0-7003006", "software_version": "7.1.0-7003006",
		"hardware_version": "2", "mac_address": "00:00:5E:00:53:01",
		"system_state": "IDLE", "reboot_needed": false,
		"panel_mode": "Teams", "room_role": "Secondary", "persona": "Teams",
		"teams_shared_account": true, "auto_update": false, "provisioning_enabled": true,
		"lens_registration": "CONNECTED", "network_link": "1000Mbps full", "dot1x_status": "Disabled",
	}
	for k, v := range want {
		if tel.Metrics[k] != v {
			t.Errorf("%s = %v (%T), want %v", k, tel.Metrics[k], tel.Metrics[k], v)
		}
	}
	prov, _ := tel.Metrics["provisioning"].(map[string]any)
	if prov["provisioning"] != "up" {
		t.Errorf("provisioning = %v", tel.Metrics["provisioning"])
	}
	// Standalone panel: no pairing readings; null keys and zero uptime left out.
	for _, k := range []string{"pairing_state", "paired_device_model", "paired_connected", "uptime_s"} {
		if _, ok := tel.Metrics[k]; ok {
			t.Errorf("%s should be omitted, got %v", k, tel.Metrics[k])
		}
	}
	// Nothing address-like beyond the identity MAC.
	for k, v := range tel.Metrics {
		s, _ := v.(string)
		if strings.Contains(s, "127.0.0.1") || k == "ip_address" || k == "hostname" {
			t.Errorf("unexpected address-like reading %s=%v", k, v)
		}
	}
	if f.logins != 1 || f.configs != 1 {
		t.Errorf("logins %d configs %d, want 1 and 1", f.logins, f.configs)
	}
	if len(f.writes) > 0 {
		t.Errorf("unexpected requests: %v", f.writes)
	}
	if _, err := a.SendCommand(context.Background(), device.CommandRequest{Name: "reboot"}); err == nil {
		t.Error("read-only adapter accepted a command")
	}
}

func TestPolyTC_PairedController(t *testing.T) {
	vars := map[string]any{}
	for k, v := range polyTCStandaloneConfig {
		vars[k] = v
	}
	vars["room.pairing.hostmodel"] = "Poly Studio X50"
	vars["room.device.connected"] = "true"
	vars["system.modularroom.secondary.pairing.state"] = "Paired"
	m := polyTCReadings(polyTCSystem{}, nil, vars, "")
	if m["pairing_state"] != "Paired" || m["paired_device_model"] != "Poly Studio X50" || m["paired_connected"] != true {
		t.Errorf("pairing readings: %v %v %v", m["pairing_state"], m["paired_device_model"], m["paired_connected"])
	}

	// The paired model comes only from room.pairing.hostmodel.
	vars["room.pairing.hostmodel"] = nil
	if m := polyTCReadings(polyTCSystem{}, nil, vars, ""); m["paired_device_model"] != nil {
		t.Errorf("paired model without hostmodel: %v", m["paired_device_model"])
	}

	up := 3600.5
	if m := polyTCReadings(polyTCSystem{Uptime: &up}, nil, nil, ""); m["uptime_s"] != int64(3600) {
		t.Errorf("uptime_s = %v", m["uptime_s"])
	}
}

func TestPolyTC_ControllerDetection(t *testing.T) {
	standalone := func() map[string]any {
		vars := map[string]any{}
		for k, v := range polyTCStandaloneConfig {
			vars[k] = v
		}
		return vars
	}
	paired := func(m map[string]any) bool { _, ok := m["pairing_state"]; return ok }

	// false / "false" values don't make a panel a controller.
	vars := standalone()
	vars["room.device.connected"] = false
	vars["room.pairing.pairstate"] = "false"
	if paired(polyTCReadings(polyTCSystem{}, nil, vars, "")) {
		t.Error("false values counted as a controller")
	}
	// A pairing state other than UnPaired does.
	vars = standalone()
	vars["system.modularroom.secondary.pairing.state"] = "Paired"
	if !paired(polyTCReadings(polyTCSystem{}, nil, vars, "")) {
		t.Error("pairing state Paired not counted as a controller")
	}
	// A room role other than Secondary does.
	vars = standalone()
	vars["system.modularroom.mode"] = "Primary"
	if !paired(polyTCReadings(polyTCSystem{}, nil, vars, "")) {
		t.Error("room role Primary not counted as a controller")
	}
	// The panel_role tag overrides either way.
	if !paired(polyTCReadings(polyTCSystem{}, nil, standalone(), "controller")) {
		t.Error("panel_role=controller ignored")
	}
	vars = standalone()
	vars["system.modularroom.secondary.pairing.state"] = "Paired"
	if paired(polyTCReadings(polyTCSystem{}, nil, vars, "Booking")) {
		t.Error("panel_role=booking ignored")
	}
}

func TestPolyTC_WrongPasswordStopsSignIn(t *testing.T) {
	f := newFakeTCPanel()
	a, _ := newTestPolyTC(t, f, "wrong")
	const want = "Poly sign-in rejected — check the panel's admin password (sign-in paused until the device's settings are changed)"

	err := a.Connect(context.Background())
	if err == nil || err.Error() != want {
		t.Fatalf("connect error = %v", err)
	}
	for i := 0; i < 5; i++ {
		tel, _ := a.Poll(context.Background())
		if tel.Status != device.StatusOffline || tel.Error != want {
			t.Fatalf("poll: %s %q", tel.Status, tel.Error)
		}
		_ = a.Connect(context.Background())
		_ = a.Heartbeat(context.Background())
	}
	if f.logins != 1 {
		t.Fatalf("sign-in attempts after a rejection = %d, want 1", f.logins)
	}

	// A settings edit restarts the adapter: a new one signs in again.
	f.mu.Lock()
	f.password = "wrong"
	f.mu.Unlock()
	b := newTestPolyTCAt(t, a.baseURL, "wrong")
	if tel, _ := b.Poll(context.Background()); tel.Status != device.StatusOnline || f.logins != 2 {
		t.Fatalf("after restart: %s %q logins %d", tel.Status, tel.Error, f.logins)
	}
}

func TestPolyTC_OneSignInPerPoll(t *testing.T) {
	f := newFakeTCPanel()
	f.deny = map[string]bool{"/rest/system/status": true, "/rest/config": true}
	a, _ := newTestPolyTC(t, f, "ABC123")
	if err := a.Connect(context.Background()); err != nil {
		t.Fatal(err)
	}
	tel, _ := a.Poll(context.Background())
	if tel.Status != device.StatusOnline {
		t.Fatalf("poll: %s %q", tel.Status, tel.Error)
	}
	// Connect, then one re-login in the poll; the second refused endpoint is skipped.
	if f.logins != 2 {
		t.Errorf("logins = %d, want 2", f.logins)
	}
	if _, ok := tel.Metrics["panel_mode"]; ok {
		t.Error("readings from a refused endpoint")
	}
}

func TestPolyTC_RefusesHTTP(t *testing.T) {
	f := newFakeTCPanel()
	srv := httptest.NewServer(f.handler(t))
	defer srv.Close()
	a := NewPolyTCAdapter(config.DeviceConfig{ID: "tc", Address: srv.URL, Password: "ABC123"})
	if err := a.Connect(context.Background()); err == nil || !strings.Contains(err.Error(), "HTTPS") {
		t.Fatalf("connect over http: %v", err)
	}
	tel, _ := a.Poll(context.Background())
	if tel.Status != device.StatusOffline || !strings.Contains(tel.Error, "HTTPS") {
		t.Errorf("poll over http: %s %q", tel.Status, tel.Error)
	}
	if f.logins != 0 {
		t.Errorf("password sent over http (%d sign-ins)", f.logins)
	}
}

func TestPolyTC_SessionExpiryReLogsIn(t *testing.T) {
	f := newFakeTCPanel()
	a, _ := newTestPolyTC(t, f, "ABC123")
	if err := a.Connect(context.Background()); err != nil {
		t.Fatal(err)
	}
	f.expire()
	tel, _ := a.Poll(context.Background())
	if tel.Status != device.StatusOnline || tel.Metrics["model"] != "Poly TC10" {
		t.Fatalf("poll after expiry: %s %q", tel.Status, tel.Error)
	}
	if f.logins != 2 {
		t.Errorf("logins = %d, want 2", f.logins)
	}
}

func TestPolyTC_Unreachable(t *testing.T) {
	a := NewPolyTCAdapter(config.DeviceConfig{ID: "gone", Address: "127.0.0.1:1", Password: "x"})
	if err := a.Connect(context.Background()); err == nil {
		t.Fatal("connect to a closed port succeeded")
	} else if strings.Contains(err.Error(), "127.0.0.1") {
		t.Errorf("error carries the address: %v", err)
	}
	tel, _ := a.Poll(context.Background())
	if tel.Status != device.StatusOffline || !strings.HasPrefix(tel.Error, "Poly panel unreachable") {
		t.Errorf("poll: %s %q", tel.Status, tel.Error)
	}
	if strings.Contains(tel.Error, "127.0.0.1") {
		t.Errorf("error carries the address: %q", tel.Error)
	}
}

func TestPolyTC_SelfSignedNeedsSkipVerify(t *testing.T) {
	f := newFakeTCPanel()
	srv := httptest.NewTLSServer(f.handler(t))
	defer srv.Close()
	a := NewPolyTCAdapter(config.DeviceConfig{ID: "tc", Address: srv.URL, Password: "ABC123"})
	err := a.Connect(context.Background())
	if err == nil || !strings.Contains(err.Error(), "tls_skip_verify") {
		t.Errorf("connect without tls_skip_verify: %v", err)
	}
}

func TestPolyTC_Factory(t *testing.T) {
	dev, err := New(config.DeviceConfig{ID: "tc", Type: "touch_panel", Protocol: "poly_tc", Address: "192.0.2.10"}, Deps{})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := dev.(*PolyTCAdapter); !ok {
		t.Fatalf("got %T", dev)
	}
}
