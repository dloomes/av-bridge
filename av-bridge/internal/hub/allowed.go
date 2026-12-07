package hub

import (
	"context"
	"errors"
	"sort"

	"github.com/dloomes/av-bridge/internal/config"
	"github.com/dloomes/av-bridge/internal/device"
	"github.com/dloomes/av-bridge/internal/device/adapters"
)

// The adapter library check here is advisory: the Collector runs on
// customer hardware, so the cloud also refuses to create devices with a
// protocol outside the library (config seed and telemetry ingest).

// NotEnabledMsg is what a device reports when its protocol isn't in the
// customer's adapter library. The cloud holds the same text
// (adapterlib.CollectorBlockedMsg).
const NotEnabledMsg = "Adapter not enabled for this customer — ask Involve to enable it"

// errNotEnabled carries NotEnabledMsg as is: it is shown to people as the
// device's error, so it reads as a sentence.
var errNotEnabled = errors.New(NotEnabledMsg) //lint:ignore ST1005 shown to people as the device's error

// SetAllowedProtocols records the customer's adapter library: the device
// protocols this Collector may run. nil means no list was given (an older
// cloud, or local YAML only) and every protocol is allowed; a non-nil empty
// list allows none. Takes effect at the next Reconcile, which restarts any
// device whose allowed state changed.
func (h *Hub) SetAllowedProtocols(allowed *[]string) {
	var set map[string]bool
	if allowed != nil {
		set = make(map[string]bool, len(*allowed))
		for _, p := range *allowed {
			set[p] = true
		}
	}
	h.mu.Lock()
	h.allowed = set
	h.mu.Unlock()
}

// AllowedProtocols returns the current list, sorted, and false when every
// protocol is allowed (no list).
func (h *Hub) AllowedProtocols() ([]string, bool) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	if h.allowed == nil {
		return nil, false
	}
	out := make([]string, 0, len(h.allowed))
	for p := range h.allowed {
		out = append(out, p)
	}
	sort.Strings(out)
	return out, true
}

// blockedLocked reports whether protocol may not run. Caller holds h.mu.
// Only a protocol this Collector has an adapter for is blocked: an empty or
// unknown one behaves as before (adapters.New fails and nothing is sent).
func (h *Hub) blockedLocked(protocol string) bool {
	return h.allowed != nil && protocol != "" && adapters.KnownProtocol(protocol) && !h.allowed[protocol]
}

// blockedDevice stands in for a device whose protocol isn't enabled: it
// never connects, so the hub's connect loop reports it offline with
// NotEnabledMsg (and answers on-demand polls the same way), and it refuses
// commands. No adapter is created, so nothing talks to the device.
type blockedDevice struct {
	device.Base
}

func newBlockedDevice(cfg config.DeviceConfig) *blockedDevice {
	d := &blockedDevice{Base: device.NewBase(cfg)}
	d.SetStatus(device.StatusOffline)
	return d
}

func (d *blockedDevice) Connect(context.Context) error { return errNotEnabled }
func (d *blockedDevice) Disconnect() error             { return nil }
func (d *blockedDevice) Poll(context.Context) (*device.Telemetry, error) {
	return nil, errNotEnabled
}
func (d *blockedDevice) SendCommand(context.Context, device.CommandRequest) (*device.CommandResponse, error) {
	return nil, errNotEnabled
}
