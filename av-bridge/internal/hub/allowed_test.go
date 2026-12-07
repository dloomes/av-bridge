package hub

import (
	"context"
	"testing"
	"time"

	"github.com/dloomes/av-bridge/internal/config"
	"github.com/dloomes/av-bridge/internal/device"
)

func fakeDevice(id string) config.DeviceConfig {
	return config.DeviceConfig{ID: id, Name: "Display", Protocol: "fake", PollRate: time.Hour}
}

func pollNow(t *testing.T, h *Hub, id string) *device.Telemetry {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	tel, err := h.PollNow(ctx, id)
	if err != nil {
		t.Fatalf("PollNow(%s): %v", id, err)
	}
	return tel
}

// No list from the cloud (an older cloud, or YAML only): every protocol runs.
func TestAllowedProtocolsAbsentAllowsAll(t *testing.T) {
	h := newTestHub(t)
	h.SetAllowedProtocols(nil)
	h.Reconcile([]config.DeviceConfig{fakeDevice("d1")})
	if tel := pollNow(t, h, "d1"); tel.Status != device.StatusOnline {
		t.Fatalf("status %s (error %q), want online", tel.Status, tel.Error)
	}
	if _, restricted := h.AllowedProtocols(); restricted {
		t.Error("no list should mean unrestricted")
	}
}

// An empty list allows nothing: the device is reported offline with the
// adapter-library message, and commands are refused.
func TestAllowedProtocolsEmptyAllowsNone(t *testing.T) {
	h := newTestHub(t)
	h.SetAllowedProtocols(&[]string{})
	h.Reconcile([]config.DeviceConfig{fakeDevice("d1")})
	tel := pollNow(t, h, "d1")
	if tel.Status != device.StatusOffline || tel.Error != NotEnabledMsg {
		t.Fatalf("status %s error %q, want offline %q", tel.Status, tel.Error, NotEnabledMsg)
	}
	if tel.DeviceID != "d1" || tel.Protocol != "fake" {
		t.Errorf("offline report should identify the device: %+v", tel)
	}
	if _, err := h.GetDevice("d1").SendCommand(context.Background(), device.CommandRequest{Name: "power_on"}); err == nil {
		t.Error("a blocked device must refuse commands")
	}
}

// A list that names the protocol lets it run; one that doesn't blocks it.
func TestAllowedProtocolsList(t *testing.T) {
	h := newTestHub(t)
	h.SetAllowedProtocols(&[]string{"fake"})
	h.Reconcile([]config.DeviceConfig{fakeDevice("d1"), {ID: "d2", Protocol: "sony_bravia", Address: "192.0.2.1"}})
	if tel := pollNow(t, h, "d1"); tel.Status != device.StatusOnline {
		t.Fatalf("allowed device: status %s", tel.Status)
	}
	if tel := pollNow(t, h, "d2"); tel.Status != device.StatusOffline || tel.Error != NotEnabledMsg {
		t.Fatalf("disallowed device: status %s error %q", tel.Status, tel.Error)
	}
}

// A change to the list alone (same device config) restarts the device the
// right way round, in both directions.
func TestAllowedProtocolsChangeReevaluates(t *testing.T) {
	h := newTestHub(t)
	want := []config.DeviceConfig{fakeDevice("d1")}
	h.SetAllowedProtocols(&[]string{})
	h.Reconcile(want)
	if tel := pollNow(t, h, "d1"); tel.Error != NotEnabledMsg {
		t.Fatalf("blocked first: error %q", tel.Error)
	}

	h.SetAllowedProtocols(&[]string{"fake"})
	h.Reconcile(want)
	if tel := pollNow(t, h, "d1"); tel.Status != device.StatusOnline {
		t.Fatalf("after enabling: status %s error %q", tel.Status, tel.Error)
	}

	before := h.GetDevice("d1")
	h.Reconcile(want) // nothing changed: device left running
	if h.GetDevice("d1") != before {
		t.Error("an unchanged list must not restart the device")
	}

	h.SetAllowedProtocols(&[]string{"ping"})
	h.Reconcile(want)
	if tel := pollNow(t, h, "d1"); tel.Status != device.StatusOffline || tel.Error != NotEnabledMsg {
		t.Fatalf("after disabling: status %s error %q", tel.Status, tel.Error)
	}

	h.SetAllowedProtocols(nil) // cloud stops sending a list: allow all again
	h.Reconcile(want)
	if tel := pollNow(t, h, "d1"); tel.Status != device.StatusOnline {
		t.Fatalf("after list removed: status %s", tel.Status)
	}
}

// A device with no protocol or one this Collector doesn't know behaves as
// before the adapter library: adapters.New fails, nothing runs and nothing
// is reported, even when a list is in force.
func TestAllowedProtocolsIgnoresEmptyAndUnknown(t *testing.T) {
	h := newTestHub(t)
	h.SetAllowedProtocols(&[]string{})
	h.Reconcile([]config.DeviceConfig{{ID: "none"}, {ID: "odd", Protocol: "no_such_protocol"}})
	for _, id := range []string{"none", "odd"} {
		if h.GetDevice(id) != nil {
			t.Errorf("%s: a blocked stand-in was started; want no device, as without a list", id)
		}
	}
}
