package adapters

// protocols is every protocol New accepts (one per case in newAdapter's
// switch; TestKnownProtocolsMatchFactory keeps them in step).
var protocols = map[string]bool{
	"rest": true, "websocket": true, "telnet": true, "serial": true,
	"visca_over_ip": true, "tesira": true, "sony_bravia": true,
	"poly_videoos": true, "poly_tc": true, "philips_sicp": true,
	"nec_projector": true, "cisco_roomos": true, "cisco_tc": true,
	"aurora_rxt": true, "aurora_vpx": true, "aurora_dido": true,
	"crestron": true, "aten_pdu": true, "netgear_m4250": true,
	"mtr_windows": true, "ping": true, "fake": true,
}

// KnownProtocol reports whether this Collector has an adapter for p.
func KnownProtocol(p string) bool { return protocols[p] }
