// Package adapters is the cloud-side single-source-of-truth for the set of
// device adapters the platform supports. The bridge factory (in a separate
// Go module) still switches on protocol strings to wire each adapter to a
// constructor — that's genuine code, not config — but every other place
// that needs to know "which protocols exist / what does each do" reads
// from this catalogue.
//
// When you add a new adapter to the bridge (av-bridge/internal/device/
// adapters/factory.go), add its entry here in the same commit. The cloud's
// protocol allowlist reads from Catalogue(), so an adapter missing from
// this file cannot be selected in the portal even if the bridge supports it.
package adapters

// Kind distinguishes vendor-specific integrations from generic transport
// primitives and standalone probes. Purely a UI/documentation signal.
type Kind string

const (
	KindVendor    Kind = "vendor"    // Biamp Tesira, Sony Bravia, Poly VideoOS, Aurora…
	KindTransport Kind = "transport" // rest, websocket, telnet, serial — generic building blocks
	KindProbe     Kind = "probe"     // ping — network reachability, no vendor semantics
)

// PowerCapability mirrors device.PowerCapability from the bridge. Duplicated
// here to keep the cloud module free of a dependency on the bridge module.
type PowerCapability struct {
	On  bool `json:"on"`
	Off bool `json:"off"`
}

// ConfigField describes one YAML config key an operator needs to set when
// adding a device that uses this adapter. Used by the /adapters page to
// render a schema table + copyable example config.
type ConfigField struct {
	Name        string `json:"name"`
	Required    bool   `json:"required"`
	Description string `json:"description"`
	Example     string `json:"example,omitempty"`
}

// Info is the public shape returned by GET /api/v1/adapters. DeviceCount
// is populated per-request by joining against the devices table; the
// static definition below leaves it zero.
type Info struct {
	ID              string          `json:"id"`
	Name            string          `json:"name"`
	Vendor          string          `json:"vendor,omitempty"`
	Kind            Kind            `json:"kind"`
	Description     string          `json:"description"`
	DeviceTypes     []string        `json:"device_types"`
	Power           PowerCapability `json:"power"`
	Commands        []string        `json:"commands,omitempty"`
	Metrics         []string        `json:"metrics,omitempty"`
	DynamicCommands bool            `json:"dynamic_commands,omitempty"`
	ConfigSchema    []ConfigField   `json:"config_schema"`
	ExampleConfig   string          `json:"example_config"`
	DocsURL         string          `json:"docs_url,omitempty"`
	DeviceCount     int             `json:"device_count"`
	// Enabled says whether the adapter is in the customer's adapter
	// library (per request). Customers only ever see enabled adapters.
	Enabled bool `json:"enabled"`
}

// Catalogue returns a copy of the static adapter registry. Callers may
// mutate the returned slice (e.g. to attach device counts) without
// affecting other requests.
func Catalogue() []Info {
	out := make([]Info, len(catalogue))
	copy(out, catalogue)
	return out
}

// IsSupportedProtocol reports whether id is a known adapter protocol.
// Cloud handlers use this in place of the historic hard-coded allowlist
// so adding an adapter to the catalogue automatically permits it in
// device-create/update payloads.
func IsSupportedProtocol(id string) bool {
	for _, a := range catalogue {
		if a.ID == id {
			return true
		}
	}
	return false
}

// SupportedProtocols returns just the ID strings — convenient for tests
// and error messages that want to list the valid options.
func SupportedProtocols() []string {
	out := make([]string, len(catalogue))
	for i, a := range catalogue {
		out[i] = a.ID
	}
	return out
}

// The catalogue itself. Order here is the display order in the portal —
// vendor integrations first (most interesting to users), then transports,
// then the ping probe. Keep alphabetical inside each group.
var catalogue = []Info{
	// ── Vendor-specific ──────────────────────────────────────────────

	{
		ID:          "aten_pdu",
		Name:        "ATEN eco PDU",
		Vendor:      "ATEN",
		Kind:        KindVendor,
		Description: "ATEN eco PDU range (PE6108G and siblings) over the Telnet CLI on port 23. Per-outlet on/off/reboot control and per-outlet power metering; device-level voltage and total power draw. Polled every 5 minutes by default.",
		DeviceTypes: []string{"power"},
		Power:       PowerCapability{On: false, Off: false},
		Commands:    []string{"outlet_on", "outlet_off", "outlet_reboot"},
		Metrics: []string{
			"voltage_v", "total_power_w", "outlet_count", "response_ms",
			"outlet_1_state", "outlet_1_current_a", "outlet_1_power_w", "outlet_1_name",
			"outlet_2_state", "outlet_2_current_a", "outlet_2_power_w", "outlet_2_name",
			"outlet_3_state", "outlet_3_current_a", "outlet_3_power_w", "outlet_3_name",
			"outlet_4_state", "outlet_4_current_a", "outlet_4_power_w", "outlet_4_name",
			"outlet_5_state", "outlet_5_current_a", "outlet_5_power_w", "outlet_5_name",
			"outlet_6_state", "outlet_6_current_a", "outlet_6_power_w", "outlet_6_name",
			"outlet_7_state", "outlet_7_current_a", "outlet_7_power_w", "outlet_7_name",
			"outlet_8_state", "outlet_8_current_a", "outlet_8_power_w", "outlet_8_name",
		},
		ConfigSchema: []ConfigField{
			{Name: "address", Required: true, Description: "PDU IP or host. Port 23 is the ATEN Telnet default; append :port to override.", Example: "192.168.90.10"},
			{Name: "username", Required: true, Description: "The PDU's Telnet username. This is a separate account from the web interface login; PE-series PDUs typically ship with teladmin.", Example: "teladmin"},
			{Name: "password", Required: true, Description: "That Telnet user's password (typically telpwd until changed). Wrong credentials show the PDU offline with \"login rejected\".", Example: "${ATEN_PASSWORD}"},
			{Name: "poll_rate", Required: false, Description: "How often to read outlet state and power. Leave blank for every 5 minutes. Each reading is its own Telnet login, so faster polling adds load on the PDU; outlet names are re-read hourly.", Example: "300s"},
			{Name: "tags.outlet_count", Required: false, Description: "Override the outlet count for non-PE6108G models. Defaults to 8.", Example: "16"},
			{Name: "tags.outlet_N_name", Required: false, Description: "Optional per-outlet label override (e.g. tags.outlet_1_name: 'Codec'). Wins over the name configured on the PDU itself.", Example: "Codec"},
		},
		ExampleConfig: `- id: rack-a-pdu
  name: Rack A PDU
  type: power
  protocol: aten_pdu
  address: 192.168.90.10
  username: teladmin
  password: ${ATEN_PASSWORD}
  poll_rate: 300s`,
	},

	{
		ID:          "mtr_windows",
		Name:        "Microsoft Teams Rooms on Windows (WinRM)",
		Vendor:      "Microsoft",
		Kind:        KindVendor,
		Description: "Microsoft Teams Rooms on Windows, read directly by the Collector over Windows Remote Management (WinRM, HTTPS on port 5986). Read-only: Teams sign-in and health, app version, call state (microphone/camera in use and Teams media ports), peripherals, Windows version and uptime. Polled every 60 seconds. Run the setup script from the \"Windows Teams Rooms setup\" docs page on the room PC first.",
		DeviceTypes: []string{"teams_room"},
		Power:       PowerCapability{On: false, Off: false},
		Metrics: []string{
			"teams_signed_in", "teams_health", "teams_app_version",
			"call_state", "active_calls", "call_signal_mic", "call_signal_udp", "udp_media_sockets",
			"peripherals", "peripherals_missing", "peripherals_linked",
			"software_version", "uptime_s", "last_heartbeat", "last_error",
		},
		ConfigSchema: []ConfigField{
			{Name: "address", Required: true, Description: "The Teams Room PC's IP or hostname. WinRM over HTTPS on port 5986 is assumed; see the Windows Teams Rooms setup page for enabling the HTTPS listener.", Example: "192.168.20.60"},
			{Name: "username", Required: true, Description: "A local account on the Teams Room PC that can sign in over WinRM (for example the MTR Admin account, or a dedicated monitoring account added by the setup script).", Example: "Admin"},
			{Name: "password", Required: true, Description: "That account's password. Stored encrypted."},
			{Name: "tags.port", Required: false, Description: "WinRM port, if not the default 5986 (HTTPS) or 5985 (HTTP).", Example: "5986"},
			{Name: "tags.winrm_https", Required: false, Description: "Defaults to \"true\" (HTTPS on 5986). Set to \"false\" only to use plain HTTP on port 5985, which is not recommended.", Example: "true"},
			{Name: "tags.tls_skip_verify", Required: false, Description: "Set to \"true\" to accept the room PC's self-signed WinRM certificate (what the setup script creates). The connection is still encrypted; only the certificate check is skipped, as for other devices with self-signed certificates.", Example: "true"},
		},
		ExampleConfig: `- id: boardroom-mtr
  name: Boardroom Teams Room
  type: teams_room
  protocol: mtr_windows
  address: 192.168.20.60
  username: Admin
  password: ${MTR_PASSWORD}
  poll_rate: 60s
  tags:
    winrm_https: "true"
    tls_skip_verify: "true"`,
	},

	{
		ID:          "netgear_m4250",
		Name:        "NETGEAR M4250 / M4350",
		Vendor:      "NETGEAR",
		Kind:        KindVendor,
		Description: "NETGEAR AV Line fully managed switches over the CLI on Telnet port 23. Identity, uptime, temperature, fans and power supplies; PoE budget; per-port link, speed and PoE draw; PoE power-cycle and port control.",
		DeviceTypes: []string{"control"},
		Power:       PowerCapability{On: false, Off: false},
		Commands: []string{
			"reboot",
			"poe_reset", "poe_on", "poe_off",
			"port_enable", "port_disable",
		},
		Metrics: []string{
			"model", "system_description", "serial_number", "mac_address",
			"software_version", "boot_version",
			"system_name", "system_location", "uptime_s",
			"temperature_c", "fan_count", "psu_count",
			"poe_status", "poe_budget_w", "poe_consumed_w", "poe_threshold_w", "poe_ports_delivering",
			"ports_total", "ports_up",
			"port_N_link", "port_N_admin", "port_N_speed",
			"port_N_poe_status", "port_N_poe_power_w", "port_N_poe_class",
			"fault_count", "faults",
			"response_ms",
		},
		ConfigSchema: []ConfigField{
			{Name: "address", Required: true, Description: "Switch management IP or hostname. Port 23 is the Telnet default; append :port to override.", Example: "192.168.1.2"},
			{Name: "username", Required: true, Description: "Switch user with Privileged EXEC (admin) access.", Example: "admin"},
			{Name: "password", Required: true, Description: "That user's password.", Example: "${NETGEAR_PASSWORD}"},
			{Name: "poll_rate", Required: false, Description: "How often to poll. Each poll logs in and runs six show commands; 60s suits most sites.", Example: "60s"},
			{Name: "tags.enable_password", Required: false, Description: "Enable password, if one is set on the switch. Blank by default."},
			{Name: "tags.port_prefix", Required: false, Description: "Prefix added to a bare port number in port commands. Defaults to 0/ (M4250); use 1/0/ for an M4350 or stack unit 1.", Example: "1/0/"},
		},
		ExampleConfig: `- id: av-rack-switch
  name: AV Rack Switch
  type: control
  protocol: netgear_m4250
  address: 192.168.1.2
  username: admin
  password: ${NETGEAR_PASSWORD}
  poll_rate: 60s`,
		DocsURL: "https://www.netgear.com/business/wired/switches/fully-managed/",
	},

	{
		ID:          "aurora_rxt",
		Name:        "Aurora RXT-x Touch Panels",
		Vendor:      "Aurora Multimedia",
		Kind:        KindVendor,
		Description: "Wall-mount control touch panels. JSON-RPC over Telnet on port 6975, with proximity, lux, relay control and RS-232 port settings. A projector or other device wired to an RXT serial port can be monitored through it (set via_rxt_serial on that device).",
		DeviceTypes: []string{"control"},
		Power:       PowerCapability{On: false, Off: false},
		Commands: []string{
			"reboot", "factory_default", "test_audio",
			"mute", "unmute",
			"auto_brightness_on", "auto_brightness_off",
			"relay_1_on", "relay_1_off", "relay_1_toggle",
			"relay_2_on", "relay_2_off", "relay_2_toggle",
		},
		Metrics: []string{
			"volume", "mute",
			"lcd_brightness", "lcd_timeout",
			"lux", "proximity",
			"auto_brightness",
			"relay_1", "relay_2",
			"rs232_1_baud", "rs232_1_format", "rs232_1_handshaking", "rs232_1_signal_level",
			"rs232_2_baud", "rs232_2_format", "rs232_2_handshaking", "rs232_2_signal_level",
			"event_manager",
			"response_ms",
		},
		ConfigSchema: []ConfigField{
			{Name: "address", Required: true, Description: "Panel IP or hostname (port 6975 is implied).", Example: "192.168.1.50"},
			{Name: "username", Required: false, Description: "Login username if the panel is secured.", Example: "admin"},
			{Name: "password", Required: false, Description: "Login password if the panel is secured."},
		},
		ExampleConfig: `- id: reception-panel
  name: Reception Touch Panel
  type: control
  protocol: aurora_rxt
  address: 192.168.1.50
  poll_rate: 30s`,
	},

	{
		ID:          "aurora_vpx",
		Name:        "Aurora VPX Series",
		Vendor:      "Aurora Multimedia",
		Kind:        KindVendor,
		Description: "AV-over-IP encoders and decoders. JSON over Telnet on port 6970; encoder vs decoder mode is auto-detected at connect. Shows the RS-232 port's serial-over-IP state; a projector wired to that port can be monitored through it (set via_vpx_serial on that device).",
		DeviceTypes: []string{"avoip"},
		Power:       PowerCapability{On: false, Off: false},
		Commands: []string{
			"reboot", "identify", "stop_identify",
			"mute", "unmute",
			"join", "leave",
			"start_stream", "stop_stream",
		},
		Metrics: []string{
			"state", "mode", "fw_version",
			"mac", "hostname", "ip_address", "ip_mode",
			"display_mode",
			"hdmi_hdcp", "hdmi_hpd_in1", "hdmi_hpd_in2",
			"local_display_source", "stream_source", "stream_status",
			"video_h_size", "video_v_size", "video_fps",
			"rs232_soip", "rs232_mode", "rs232_baud", "rs232_format", "rs232_connected",
		},
		ConfigSchema: []ConfigField{
			{Name: "address", Required: true, Description: "Encoder or decoder IP (port 6970 is implied).", Example: "192.168.10.20"},
			{Name: "poll_rate", Required: false, Description: "How often to poll. Defaults to 60s.", Example: "30s"},
		},
		ExampleConfig: `- id: boardroom-vpx
  name: Boardroom VPX Decoder
  type: avoip
  protocol: aurora_vpx
  address: 192.168.10.20
  poll_rate: 30s`,
	},

	{
		ID:          "aurora_dido",
		Name:        "Aurora DIDO",
		Vendor:      "Aurora Multimedia",
		Kind:        KindVendor,
		Description: "4x4 HDMI matrix switchers and video wall processors. JSON over TCP on port 6970: video and audio routing, output resolutions, volumes and presets.",
		DeviceTypes: []string{"control"},
		Power:       PowerCapability{On: false, Off: false},
		Commands: []string{
			"route_out1", "route_out2", "route_out3", "route_out4", "route_all",
			"set_volume", "mute_linein", "unmute_linein",
			"recall_preset",
			"lock_buttons", "unlock_buttons",
			"reboot",
		},
		Metrics: []string{
			"fw_version", "api_version", "serial_number", "mac", "ip_address", "ip_mode",
			"out1_source", "out2_source", "out3_source", "out4_source",
			"resolution_mode",
			"out1_resolution", "out2_resolution", "out3_resolution", "out4_resolution",
			"lineout_audio", "dante_audio", "out1_audio", "out2_audio", "out3_audio", "out4_audio",
			"lineout_volume", "linein_volume", "linein_mute",
			"buttons_locked",
			"presets", "preset_count",
			"response_ms",
		},
		ConfigSchema: []ConfigField{
			{Name: "address", Required: true, Description: "DIDO IP (port 6970 is implied).", Example: "192.168.10.30"},
			{Name: "poll_rate", Required: false, Description: "How often to poll. Defaults to 60s.", Example: "60s"},
		},
		ExampleConfig: `- id: court3-dido
  name: Court 3 DIDO
  type: control
  protocol: aurora_dido
  address: 192.168.10.30
  poll_rate: 60s`,
	},

	{
		ID:          "crestron",
		Name:        "Crestron control processors",
		Vendor:      "Crestron",
		Kind:        KindVendor,
		Description: "3-Series and 4-Series control processors through their console, over SSH (or CTP). Model, firmware, uptime and load, the program loaded, and every IP-ID device the program registers, with online or offline for each. No change to the room's program.",
		DeviceTypes: []string{"control"},
		Power:       PowerCapability{On: false, Off: false},
		Commands:    []string{"restart_program", "reboot"},
		Metrics: []string{
			"model", "firmware", "firmware_date", "tsid", "mac", "hostname", "ssh_host_key",
			"uptime_s", "cpu_load_pct", "ram_free_mb", "ram_total_mb", "ram_used_pct",
			"program_file", "program_name", "program_compiled", "program_tool",
			"ip_devices", "ip_devices_online", "ip_devices_offline", "offline_ip_devices",
			"response_ms",
		},
		ConfigSchema: []ConfigField{
			{Name: "address", Required: true, Description: "Processor IP (SSH port 22 is implied; 41795 with the console tag set to ctp).", Example: "192.168.10.40"},
			{Name: "username", Required: true, Description: "A processor user that can log in to the console.", Example: "admin"},
			{Name: "password", Required: true, Description: "That user's password."},
			{Name: "poll_rate", Required: false, Description: "How often to poll. Defaults to 60s.", Example: "60s"},
		},
		ExampleConfig: `- id: court3-cp4
  name: Court 3 processor
  type: control
  protocol: crestron
  address: 192.168.10.40
  username: admin
  password: ${CRESTRON_PASSWORD}
  tags:
    program_slot: "1"`,
	},

	{
		ID:          "poly_videoos",
		Name:        "Poly VideoOS",
		Vendor:      "HP / Poly",
		Kind:        KindVendor,
		Description: "Studio X and G7500 conferencing codecs. REST with session/XSRF login lifecycle; reads work in appliance (Teams / Zoom Rooms) mode, writes lock.",
		DeviceTypes: []string{"conferencing"},
		Power:       PowerCapability{On: false, Off: false},
		Commands: []string{
			"dial", "hangup",
			"mute", "unmute",
			"vol_up", "vol_dn",
			"reboot",
		},
		Metrics: []string{
			"call_state", "active_calls",
			"mic_mute", "volume",
			"device_mode_active",
			"response_ms",
		},
		ConfigSchema: []ConfigField{
			{Name: "address", Required: true, Description: "Codec base URL including scheme.", Example: "https://192.168.20.30"},
			{Name: "username", Required: true, Description: "Local admin username.", Example: "admin"},
			{Name: "password", Required: true, Description: "Local admin password."},
		},
		ExampleConfig: `- id: studio-x70
  name: Boardroom Studio X70
  type: conferencing
  protocol: poly_videoos
  address: https://192.168.20.30
  username: admin
  password: ${POLY_PASSWORD}
  tags:
    lens_managed: "true"`,
		DocsURL: "https://docs.poly.com/",
	},

	{
		ID:          "poly_tc",
		Name:        "Poly TC8 / TC10 touch panel",
		Vendor:      "HP / Poly",
		Kind:        KindVendor,
		Description: "Poly TC8 and TC10 touch panels, as room-booking panels or in-room controllers, over the panel's REST API on HTTPS port 443. Read-only monitoring: model, software and hardware version, system state, reboot needed, panel mode and persona, Teams shared account, automatic updates, Poly Lens registration, network link, 802.1X and provisioning; pairing details when the panel is an in-room controller. Booking and sign-in health (signed in, calendar) aren't available from the panel itself: they come from Teams or Poly Lens, not this adapter.",
		DeviceTypes: []string{"touch_panel"},
		Power:       PowerCapability{On: false, Off: false},
		Metrics: []string{
			"make", "model", "serial_number", "firmware_version", "software_version", "hardware_version", "mac_address",
			"system_state", "reboot_needed", "uptime_s",
			"panel_mode", "room_role", "persona", "teams_shared_account", "auto_update", "provisioning_enabled",
			"pairing_state", "paired_device_model", "paired_connected",
			"lens_registration", "network_link", "dot1x_status", "provisioning",
			"response_ms",
		},
		ConfigSchema: []ConfigField{
			{Name: "address", Required: true, Description: "Panel IP or hostname. HTTPS on port 443 is assumed; append :port to override. http:// addresses are refused, as the password would be sent unencrypted.", Example: "192.168.20.70"},
			{Name: "username", Required: false, Description: "The panel's admin user. Defaults to admin.", Example: "admin"},
			{Name: "password", Required: true, Description: "The panel's admin password. Until it's changed, the factory default is the last 6 characters of the panel's serial number, in uppercase. A rejected password shows the panel offline and stops sign-in attempts until the device's settings are changed, so a wrong password costs the panel one failed attempt rather than one per poll."},
			{Name: "tags.tls_skip_verify", Required: false, Description: "Set to \"true\" to accept the panel's self-signed certificate, which it uses unless you've installed your own.", Example: "true"},
			{Name: "tags.panel_role", Required: false, Description: "Set to \"booking\" (a standalone room-booking panel) or \"controller\" (an in-room controller paired to a Poly bar) if the panel's role is detected wrongly. Pairing readings are shown only for a controller.", Example: "booking"},
			{Name: "tags.touch_panel_path", Required: false, Description: "Page the Touch Panel button opens on the panel's web interface. Defaults to / (the settings page).", Example: "/"},
		},
		ExampleConfig: `- id: boardroom-booking-panel
  name: Boardroom booking panel
  type: touch_panel
  protocol: poly_tc
  address: 192.168.20.70
  username: admin
  password: ${POLY_TC_PASSWORD}
  tags:
    tls_skip_verify: "true"`,
		DocsURL: "https://docs.poly.com/",
	},

	{
		ID:          "cisco_roomos",
		Name:        "Cisco RoomOS",
		Vendor:      "Cisco",
		Kind:        KindVendor,
		Description: "Cisco collaboration devices running RoomOS: Room Kit, Room Bar, Board, Desk and Codec series. xAPI over HTTPS with a local Admin user; call control, standby power, audio and the device's own diagnostics.",
		DeviceTypes: []string{"conferencing"},
		Power:       PowerCapability{On: true, Off: true},
		Commands: []string{
			"dial", "hangup",
			"mute", "unmute",
			"vol_up", "vol_dn",
			"power_on", "power_off",
			"reboot",
		},
		Metrics: []string{
			"call_state", "active_calls", "remote_number",
			"mic_mute", "volume",
			"power_status", "standby_state",
			"product_id", "software_version", "serial_number",
			"ip_address", "mac_address", "uptime_s",
			"fault_count", "faults",
			"people_count",
			"response_ms",
		},
		ConfigSchema: []ConfigField{
			{Name: "address", Required: true, Description: "Device address. HTTPS is assumed; include http:// only if HTTP has been enabled on the device.", Example: "192.168.20.40"},
			{Name: "username", Required: true, Description: "Local user with the Admin role."},
			{Name: "password", Required: true, Description: "That user's password."},
			{Name: "tags.tls_skip_verify", Required: false, Description: "Set to \"true\" to accept the device's self-signed certificate, which RoomOS uses unless you've installed your own.", Example: "true"},
		},
		ExampleConfig: `- id: boardroom-roomkit
  name: Boardroom Room Kit
  type: conferencing
  protocol: cisco_roomos
  address: 192.168.20.40
  username: marcus
  password: ${CISCO_PASSWORD}
  tags:
    tls_skip_verify: "true"`,
		DocsURL: "https://roomos.cisco.com/doc/TechDocs/xAPI",
	},

	{
		ID:          "cisco_tc",
		Name:        "Cisco TC (TC7)",
		Vendor:      "Cisco",
		Kind:        KindVendor,
		Description: "Cisco TelePresence codecs on TC software (TC7.x): SX, MX, EX, C and Profile series. The same xAPI as RoomOS, with TC's standby and reboot commands and support for its older HTTPS.",
		DeviceTypes: []string{"conferencing"},
		Power:       PowerCapability{On: true, Off: true},
		Commands: []string{
			"dial", "hangup",
			"mute", "unmute",
			"vol_up", "vol_dn",
			"power_on", "power_off",
			"reboot",
		},
		Metrics: []string{
			"call_state", "active_calls", "remote_number",
			"mic_mute", "volume",
			"power_status", "standby_state",
			"product_id", "software_version", "serial_number",
			"ip_address", "mac_address", "uptime_s",
			"fault_count", "faults",
			"response_ms",
		},
		ConfigSchema: []ConfigField{
			{Name: "address", Required: true, Description: "Codec address. HTTPS is assumed; TC also enables HTTP by default, so http:// works if HTTPS gives trouble.", Example: "192.168.1.19"},
			{Name: "username", Required: true, Description: "Local user with the Admin role (admin by default on TC)."},
			{Name: "password", Required: true, Description: "That user's password."},
			{Name: "tags.tls_skip_verify", Required: false, Description: "Set to \"true\" to accept the codec's self-signed certificate.", Example: "true"},
		},
		ExampleConfig: `- id: meeting-room-sx20
  name: Meeting Room SX20
  type: conferencing
  protocol: cisco_tc
  address: 192.168.1.19
  username: admin
  password: ${CISCO_PASSWORD}
  tags:
    tls_skip_verify: "true"`,
		DocsURL: "https://www.cisco.com/c/en/us/support/collaboration-endpoints/telepresence-sx20-quick-set/products-command-reference-list.html",
	},

	{
		ID:          "philips_sicp",
		Name:        "Philips Professional Displays",
		Vendor:      "Philips (PPDS)",
		Kind:        KindVendor,
		Description: "Philips professional and signage displays over SICP on TCP port 5000. Power, inputs, volume, mute and backlight; temperature, signal presence, operating hours and identity. Wake-on-LAN for power-on from deep standby.",
		DeviceTypes: []string{"display"},
		Power:       PowerCapability{On: true, Off: true},
		Commands: []string{
			"power_on", "power_off",
			"input_hdmi1", "input_hdmi2", "input_hdmi3", "input_hdmi4",
			"input_displayport", "input_dvi", "input_vga", "input_ops",
			"set_volume", "volume_up", "volume_down", "mute", "unmute",
			"backlight_on", "backlight_off",
			"reboot",
		},
		Metrics: []string{
			"power_status", "current_input", "signal_present", "backlight",
			"volume", "volume_audio_out", "mute",
			"temperature_c", "temperature_2_c", "operating_hours",
			"model", "firmware_version", "serial_number",
			"response_ms",
		},
		ConfigSchema: []ConfigField{
			{Name: "address", Required: true, Description: "Display IP or hostname. Port 5000 is the SICP default; append :port to override.", Example: "192.168.30.50"},
			{Name: "tags.monitor_id", Required: false, Description: "The display's Monitor ID (1–255), set in its menu. Defaults to 1.", Example: "1"},
			{Name: "tags.mac_address", Required: false, Description: "MAC address for Wake-on-LAN, so power_on works when the display's network sleeps in standby.", Example: "AA:BB:CC:11:22:33"},
		},
		ExampleConfig: `- id: reception-signage
  name: Reception Signage
  type: display
  protocol: philips_sicp
  address: 192.168.30.50
  tags:
    monitor_id: "1"
    mac_address: AA:BB:CC:11:22:33`,
		DocsURL: "https://www.ppds.com/",
	},

	{
		ID:          "nec_projector",
		Name:        "NEC projector",
		Vendor:      "Sharp NEC",
		Kind:        KindVendor,
		Description: "NEC and Sharp NEC projectors, such as the PA-series laser models, over NEC's projector control protocol on TCP port 7142. Power, input, picture and sound mute, volume and lens shutter; power state including warming up and cooling down, input and signal, light-source and filter hours, faults and identity.",
		DeviceTypes: []string{"projector"},
		Power:       PowerCapability{On: true, Off: true},
		Commands: []string{
			"power_on", "power_off",
			"input_hdmi1", "input_hdmi2", "input_displayport", "input_hdbaset", "input_bnc_video", "input_bnc_yc", "input_select",
			"picture_mute", "picture_unmute", "sound_mute", "sound_unmute",
			"set_volume", "volume_up", "volume_down",
			"shutter_close", "shutter_open",
		},
		Metrics: []string{
			"power_status", "operation_status",
			"current_input", "signal_present", "display_content",
			"picture_mute", "sound_mute", "onscreen_mute", "volume",
			"light_source_hours", "light_source_life_pct", "filter_hours",
			"fault_count", "faults",
			"model", "serial_number", "mac_address",
			"response_ms",
		},
		ConfigSchema: []ConfigField{
			{Name: "address", Required: true, Description: "Projector IP or hostname. Port 7142 is the NEC control port default; append :port to override.", Example: "192.168.30.60"},
			{Name: "tags.control_id", Required: false, Description: "The projector's Control ID (1–254), only if Control ID is turned on in its menu.", Example: "1"},
			{Name: "tags.via_rxt_serial", Required: false, Description: "Wired to an Aurora RXT's RS-232 port instead of the network: 1 or 2, the RXT serial port. The address is then the RXT's IP, and the Collector reaches the device through the RXT's serial-over-IP port.", Example: "1"},
			{Name: "tags.via_vpx_serial", Required: false, Description: "Wired to an Aurora VPX's RS-232 port instead of the network: true. The address is then the VPX's IP, and soip_tcp_port is required. The Collector switches on the VPX's serial-over-IP passthrough, and won't take over a port routed to another VPX or in use by another client.", Example: "true"},
			{Name: "tags.soip_tcp_port", Required: false, Description: "With via_rxt_serial: the TCP port the RXT shares the serial port on, default 6900 for port 1 and 6901 for port 2. With via_vpx_serial: the VPX's serial-over-IP passthrough port (required).", Example: "6900"},
			{Name: "tags.serial_settings", Required: false, Description: "With via_rxt_serial or via_vpx_serial: serial settings to apply to the port, as baud, data bits, stop bits, parity (and handshaking on an RXT). Left unchanged when not set.", Example: "38400 8 1 n none"},
		},
		ExampleConfig: `- id: lecture-theatre-projector
  name: Lecture Theatre Projector
  type: projector
  protocol: nec_projector
  address: 192.168.30.60`,
	},

	{
		ID:          "sony_bravia",
		Name:        "Sony Bravia Professional",
		Vendor:      "Sony",
		Kind:        KindVendor,
		Description: "Bravia Professional Displays. JSON-RPC REST with Pre-Shared Key authentication and Wake-on-LAN power-on support.",
		DeviceTypes: []string{"display"},
		Power:       PowerCapability{On: true, Off: true},
		Commands: []string{
			"power_on", "power_off",
			"input_hdmi1", "input_hdmi2", "input_hdmi3", "input_hdmi4",
			"mute", "unmute",
			"volume_up", "volume_down",
		},
		Metrics: []string{
			"power_status", "power_saving_mode",
			"current_input", "input_title", "input_source",
			"volume_speaker", "mute_speaker",
			"firmware_version", "model", "serial_number", "generation", "android_os", "pro_mode",
			"response_ms",
		},
		ConfigSchema: []ConfigField{
			{Name: "address", Required: true, Description: "Display base URL (http:// is fine on the LAN).", Example: "http://192.168.30.40"},
			{Name: "password", Required: true, Description: "Pre-Shared Key configured on the display."},
			{Name: "tags.mac_address", Required: false, Description: "MAC for Wake-on-LAN. Discovered automatically once the display is powered on; set explicitly if power_on must work from a cold start.", Example: "AA:BB:CC:11:22:33"},
		},
		ExampleConfig: `- id: waiting-room-tv
  name: Waiting Room Display
  type: display
  protocol: sony_bravia
  address: http://192.168.30.40
  password: ${BRAVIA_PSK}`,
	},

	{
		ID:              "tesira",
		Name:            "Biamp Tesira",
		Vendor:          "Biamp",
		Kind:            KindVendor,
		Description:     "Tesira DSPs over TTP (Telnet). Subscription-based metrics; commands are TTP strings you define per device.",
		DeviceTypes:     []string{"audio"},
		Power:           PowerCapability{On: false, Off: false},
		DynamicCommands: true,
		Commands:        nil, // user-defined per device
		Metrics:         nil, // user-defined per device via subscriptions
		ConfigSchema: []ConfigField{
			{Name: "address", Required: true, Description: "DSP IP (Telnet port 23 is implied).", Example: "192.168.40.10"},
			{Name: "username", Required: false, Description: "Login username, if login security is enabled on the Tesira."},
			{Name: "password", Required: false, Description: "Login password, if login security is enabled on the Tesira."},
			{Name: "commands", Required: false, Description: "Named TTP command map (<instance tag> <verb> <attribute> <channel> [value]). Each entry becomes a button in the portal; {name} placeholders are prompted for when the button is pressed."},
			{Name: "subscriptions", Required: false, Description: "Push-notification subscriptions. Each becomes a live metric."},
		},
		ExampleConfig: `- id: main-hall-dsp
  name: Main Hall Tesira
  type: audio
  protocol: tesira
  address: 192.168.40.10
  commands:
    mute: master_level set mute 1 true
    unmute: master_level set mute 1 false
    toggle_mute: master_level toggle mute 1
    vol_up: master_level increment level 1 3
    vol_down: master_level decrement level 1 3
    set_level: master_level set level 1 {level}
    recall_preset: DEVICE recallPreset {preset}
  subscriptions:
    - tag: master_level
      attribute: level
      channel: 1
      label: master_level_db
      rate: 500`,
	},

	{
		ID:          "visca_over_ip",
		Name:        "VISCA-over-IP (PTZ cameras)",
		Vendor:      "Sony standard",
		Kind:        KindVendor,
		Description: "Sony VISCA-over-IP on UDP 52381. Cross-vendor: works with Sony BRC/SRG, Panasonic AW-UE, PTZOptics, HuddleCam, Marshall CV, Lumens VC-A61P and other VISCA-compliant PTZ cameras.",
		DeviceTypes: []string{"camera"},
		Power:       PowerCapability{On: true, Off: true},
		Commands: []string{
			"power_on", "power_off",
			"zoom_stop", "zoom_tele", "zoom_wide", "zoom_direct",
			"focus_auto", "focus_manual", "focus_one_push",
			"preset_recall", "preset_set",
			"pan_left", "pan_right", "tilt_up", "tilt_down",
			"pan_tilt_stop", "pan_tilt_home",
		},
		Metrics: []string{"power", "zoom_position", "zoom_percent", "version", "response_ms"},
		ConfigSchema: []ConfigField{
			{Name: "address", Required: true, Description: "Camera IP or host. Port 52381 is the Sony default; append :port to override.", Example: "192.168.50.20"},
			{Name: "poll_rate", Required: false, Description: "How often to inquire power/zoom. Defaults to 30s.", Example: "30s"},
		},
		ExampleConfig: `- id: boardroom-cam
  name: Boardroom PTZ
  type: camera
  protocol: visca_over_ip
  address: 192.168.50.20
  poll_rate: 30s`,
	},

	// ── Generic transports ──────────────────────────────────────────

	{
		ID:          "rest",
		Name:        "Generic REST",
		Kind:        KindTransport,
		Description: "HTTP GET-based polling for devices that expose a plain REST endpoint. Use as a starting point when no vendor adapter fits.",
		DeviceTypes: []string{"display", "conferencing", "audio", "camera", "control", "avoip", "power", "projector", "touch_panel"},
		Power:       PowerCapability{On: false, Off: false},
		ConfigSchema: []ConfigField{
			{Name: "address", Required: true, Description: "Full URL to the endpoint being polled.", Example: "http://192.168.50.10/api/status"},
			{Name: "username", Required: false, Description: "HTTP Basic username if the endpoint requires auth."},
			{Name: "password", Required: false, Description: "HTTP Basic password if the endpoint requires auth."},
		},
		ExampleConfig: `- id: custom-rest-device
  name: Custom REST Device
  type: control
  protocol: rest
  address: http://192.168.50.10/api/status
  poll_rate: 60s`,
	},

	{
		ID:          "websocket",
		Name:        "Generic WebSocket",
		Kind:        KindTransport,
		Description: "Long-lived WebSocket connection with periodic keep-alive probes. Suitable for devices that push state as JSON frames.",
		DeviceTypes: []string{"display", "conferencing", "audio", "camera", "control", "avoip", "power", "projector", "touch_panel"},
		Power:       PowerCapability{On: false, Off: false},
		ConfigSchema: []ConfigField{
			{Name: "address", Required: true, Description: "ws:// or wss:// URL of the endpoint.", Example: "wss://192.168.60.10/socket"},
		},
		ExampleConfig: `- id: custom-ws-device
  name: Custom WebSocket Device
  type: control
  protocol: websocket
  address: wss://192.168.60.10/socket`,
	},

	{
		ID:          "telnet",
		Name:        "Generic Telnet",
		Kind:        KindTransport,
		Description: "Raw line-oriented Telnet transport. Custom command strings sent as configured; useful for legacy AV gear.",
		DeviceTypes: []string{"display", "audio", "camera", "control"},
		Power:       PowerCapability{On: false, Off: false},
		ConfigSchema: []ConfigField{
			{Name: "address", Required: true, Description: "host:port of the Telnet endpoint.", Example: "192.168.70.10:23"},
			{Name: "commands", Required: false, Description: "Named command strings sent on demand from the portal."},
			{Name: "tags.via_rxt_serial", Required: false, Description: "Wired to an Aurora RXT's RS-232 port instead of the network: 1 or 2, the RXT serial port. The address is then the RXT's IP, and the Collector reaches the device through the RXT's serial-over-IP port.", Example: "1"},
			{Name: "tags.via_vpx_serial", Required: false, Description: "Wired to an Aurora VPX's RS-232 port instead of the network: true. The address is then the VPX's IP, and soip_tcp_port is required. The Collector switches on the VPX's serial-over-IP passthrough, and won't take over a port routed to another VPX or in use by another client.", Example: "true"},
			{Name: "tags.soip_tcp_port", Required: false, Description: "With via_rxt_serial: the TCP port the RXT shares the serial port on, default 6900 for port 1 and 6901 for port 2. With via_vpx_serial: the VPX's serial-over-IP passthrough port (required).", Example: "6900"},
			{Name: "tags.serial_settings", Required: false, Description: "With via_rxt_serial or via_vpx_serial: serial settings to apply to the port, as baud, data bits, stop bits, parity (and handshaking on an RXT). Left unchanged when not set.", Example: "38400 8 1 n none"},
		},
		ExampleConfig: `- id: custom-telnet-device
  name: Custom Telnet Device
  type: control
  protocol: telnet
  address: 192.168.70.10:23`,
	},

	{
		ID:          "serial",
		Name:        "Generic Serial (RS-232)",
		Kind:        KindTransport,
		Description: "Direct RS-232 to a device wired to the collector host. Baud rate configurable; commands sent as raw byte strings.",
		DeviceTypes: []string{"display", "audio", "camera", "control"},
		Power:       PowerCapability{On: false, Off: false},
		ConfigSchema: []ConfigField{
			{Name: "address", Required: true, Description: "Serial device path on the host running the collector.", Example: "/dev/ttyUSB0"},
			{Name: "baud_rate", Required: false, Description: "Baud rate. Defaults to 9600.", Example: "115200"},
		},
		ExampleConfig: `- id: projector-rs232
  name: Auditorium Projector
  type: display
  protocol: serial
  address: /dev/ttyUSB0
  baud_rate: 9600`,
	},

	// ── Standalone probes ───────────────────────────────────────────

	{
		ID:          "ping",
		Name:        "ICMP Ping",
		Kind:        KindProbe,
		Description: "Network reachability probe. Sends ICMP echoes and records loss and latency. Use for devices with no vendor API — a switch, an unmanaged panel, an IP camera.",
		DeviceTypes: []string{"display", "conferencing", "audio", "camera", "control", "avoip", "power", "projector", "touch_panel"},
		Power:       PowerCapability{On: false, Off: false},
		Commands:    []string{"ping"},
		Metrics: []string{
			"reachable",
			"packets_sent", "packets_recv", "packet_loss_pct",
			"response_ms", "min_ms", "max_ms",
		},
		ConfigSchema: []ConfigField{
			{Name: "address", Required: true, Description: "IP address or hostname to probe.", Example: "192.168.80.10"},
			{Name: "tags.ping_count", Required: false, Description: "Packets per probe cycle. Defaults to 3.", Example: "5"},
			{Name: "tags.ping_timeout_ms", Required: false, Description: "Per-packet timeout. Defaults to 1000ms.", Example: "2000"},
		},
		ExampleConfig: `- id: floor-2-switch
  name: Floor 2 Access Switch
  type: control
  protocol: ping
  address: 192.168.80.10
  poll_rate: 60s`,
	},

	{
		ID:          "fake",
		Name:        "Fake device (load test)",
		Kind:        KindProbe,
		Description: "Synthetic device for load testing and capacity benchmarking. Does no network I/O — every poll returns generated telemetry with configurable latency, jitter, flap probability, and event rate. Use to spin up hundreds or thousands of devices against a single Collector to measure real throughput. Not intended for production fleets.",
		DeviceTypes: []string{"display", "conferencing", "audio", "camera", "control", "avoip", "power", "projector", "touch_panel"},
		Power:       PowerCapability{On: false, Off: false},
		Commands:    []string{"noop", "set_status"},
		Metrics: []string{
			"fake", "response_ms",
			"metric_1", "metric_2", "metric_3", "metric_4", "metric_5",
		},
		ConfigSchema: []ConfigField{
			{Name: "address", Required: false, Description: "Opaque — the fake adapter does no I/O. Any string is fine; leave blank if unused.", Example: "fake-01"},
			{Name: "poll_rate", Required: false, Description: "How often the hub calls Poll. 30s matches real vendor adapters.", Example: "30s"},
			{Name: "tags.fake_status", Required: false, Description: "Pinned status: online | offline | unknown. Default online.", Example: "online"},
			{Name: "tags.fake_latency_ms", Required: false, Description: "Synthetic per-poll sleep in ms. Simulates a slow WAN link.", Example: "50"},
			{Name: "tags.fake_jitter_ms", Required: false, Description: "Random extra sleep 0..jitter added to latency, in ms.", Example: "20"},
			{Name: "tags.fake_flap_pct", Required: false, Description: "0..100. Chance each poll of flipping status to exercise the alert engine.", Example: "5"},
			{Name: "tags.fake_error_pct", Required: false, Description: "0..100. Chance each poll of returning an error.", Example: "1"},
			{Name: "tags.fake_metrics_count", Required: false, Description: "Number of synthetic metric_N fields to emit. Default 5.", Example: "20"},
			{Name: "tags.fake_events_per_min", Required: false, Description: "Synthetic events per minute. 0 disables events.", Example: "6"},
		},
		ExampleConfig: `- id: fake-01
  name: Fake Device 01
  type: display
  protocol: fake
  poll_rate: 30s
  tags:
    fake_status: online
    fake_latency_ms: "50"
    fake_metrics_count: "10"`,
	},
}
