package adapters

import (
	"fmt"

	"github.com/dloomes/av-bridge/internal/cloud/lens"
	"github.com/dloomes/av-bridge/internal/config"
	"github.com/dloomes/av-bridge/internal/device"
)

// Deps holds optional collaborators that some adapters use to enrich their
// data. Pass nil values for any that aren't configured.
type Deps struct {
	Lens *lens.Client
}

// New creates the appropriate Device adapter for the given config.
// Base transport adapters (rest, websocket, telnet, serial) handle generic
// devices. Vendor-specific adapters extend these for devices with non-standard
// authentication or control models.
//
// When adding a new adapter here, also add its metadata to the cloud
// catalogue at av-bridge-cloud/internal/adapters/catalogue.go — that file
// is the single source of truth for what the portal shows on /adapters,
// what protocol strings the /devices API accepts, and how operators are
// told to configure it. An adapter that lives here but not in the cloud
// catalogue cannot be selected in the portal.
func New(cfg config.DeviceConfig, deps Deps) (device.Device, error) {
	// A device wired to an RXT or VPX serial port: its adapter dials the
	// gateway's serial-over-IP port instead of the device (see
	// serial_gateway.go, serial_gateway_vpx.go).
	gw, dataAddr, err := gatewayFromConfig(cfg)
	if err != nil {
		return nil, err
	}
	if gw != nil {
		orig := cfg
		cfg.Address = dataAddr
		dev, err := newAdapter(cfg, deps)
		if err != nil {
			return nil, err
		}
		return &gatewayDevice{Device: dev, orig: orig, gw: gw}, nil
	}
	return newAdapter(cfg, deps)
}

func newAdapter(cfg config.DeviceConfig, deps Deps) (device.Device, error) {
	switch cfg.Protocol {
	// ── Base transport adapters ──────────────────────────────────────────────
	case "rest":
		return NewRESTAdapter(cfg), nil
	case "websocket":
		return NewWebSocketAdapter(cfg), nil
	case "telnet":
		return NewTelnetAdapter(cfg), nil
	case "serial":
		return NewSerialAdapter(cfg), nil

	case "visca_over_ip":
		// Sony VISCA-over-IP — UDP:52381. Works with Sony BRC/SRG,
		// Panasonic AW-UE, PTZOptics, HuddleCam, Marshall CV, Lumens
		// VC-A61P and any other camera that speaks the Sony standard.
		return NewViscaOverIPAdapter(cfg), nil

	// ── Vendor-specific adapters ─────────────────────────────────────────────
	case "tesira":
		// Biamp Tesira DSPs — TTP over Telnet with subscription support
		return NewTesiraAdapter(cfg), nil
	case "sony_bravia":
		// Sony Bravia Professional Displays — JSON-RPC REST with PSK auth
		return NewSonyBraviaAdapter(cfg), nil
	case "poly_videoos":
		// Poly VideoOS — G7500, Studio X70/X52/X50/X30; REST with session/XSRF lifecycle
		return NewPolyVideoOSAdapter(cfg, deps.Lens), nil
	case "poly_tc":
		// Poly TC8 / TC10 touch panels — read-only monitoring over the
		// panel's REST API (same session login as VideoOS)
		return NewPolyTCAdapter(cfg), nil
	case "philips_sicp":
		// Philips professional displays (PPDS signage and meeting-room ranges) —
		// SICP binary protocol on TCP 5000, Wake-on-LAN for power-on
		return NewPhilipsSICPAdapter(cfg), nil
	case "nec_projector":
		// NEC / Sharp NEC projectors (PA-series and others) — NEC projector
		// control protocol, binary with checksum, on TCP 7142
		return NewNECProjectorAdapter(cfg), nil
	case "cisco_roomos":
		// Cisco RoomOS — Room Kit / Room Bar / Board / Desk / Codec series;
		// xAPI over HTTP(S) (getxml / putxml) with Basic auth
		return NewCiscoRoomOSAdapter(cfg), nil
	case "cisco_tc":
		// Cisco codecs on TC software (TC7.x: SX, MX, EX, C, Profile) —
		// the same xAPI with older paths and TLS
		return NewCiscoTCAdapter(cfg), nil
	case "aurora_rxt":
		// Aurora Multimedia RXT-x WM touch panels — JSON-RPC over Telnet (port 6975)
		return NewAuroraAdapter(cfg), nil
	case "aurora_vpx":
		// Aurora Multimedia VPX Series AV-over-IP encoders/decoders —
		// JSON over Telnet (port 6970); mode auto-detected at connect
		return NewAuroraVPXAdapter(cfg), nil
	case "aurora_dido":
		// Aurora Multimedia DIDO 4x4 HDMI matrix / video wall processors —
		// JSON over TCP (port 6970), the guide's TCP command set
		return NewAuroraDIDOAdapter(cfg), nil
	case "crestron":
		// Crestron 3-Series / 4-Series control processors — the text
		// console over SSH (or CTP 41795): health, program, IP table
		return NewCrestronAdapter(cfg), nil
	case "aten_pdu":
		// ATEN eco PDU range (PE6108G and siblings) — Telnet CLI on port 23
		// with per-outlet switching and per-outlet power metering
		return NewATENPDUAdapter(cfg), nil
	case "netgear_m4250":
		// NETGEAR M4250 / M4350 (AV Line) managed switches — Telnet CLI on
		// port 23; PoE budget and per-port PoE/link state, PoE power-cycle
		return NewNetgearM4250Adapter(cfg), nil
	case "mtr_windows":
		// Microsoft Teams Rooms on Windows — read-only monitoring over WinRM
		// (HTTPS 5986, NTLM): one embedded PowerShell script per poll
		return NewMTRWindowsAdapter(cfg), nil
	case "ping":
		// ICMP reachability probe for devices with no vendor API
		return NewPingAdapter(cfg), nil
	case "fake":
		// Synthetic device for load testing / capacity benchmarking.
		// Does no I/O — see fake.go for the tunable behaviour.
		return NewFakeAdapter(cfg), nil

	default:
		return nil, fmt.Errorf("unsupported protocol: %q (supported: rest, websocket, telnet, serial, visca_over_ip, tesira, sony_bravia, philips_sicp, nec_projector, poly_videoos, poly_tc, cisco_roomos, cisco_tc, aurora_rxt, aurora_vpx, aurora_dido, crestron, aten_pdu, netgear_m4250, mtr_windows, ping, fake)", cfg.Protocol)
	}
}
