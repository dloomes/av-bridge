package cloudpull

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestCacheRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "devices-cache.bin")
	in := []wireDevice{{
		ID: "display-1", Name: "Display", Type: "display", Protocol: "sony_bravia",
		Address: "10.0.0.5", Password: "s3cret", PollRate: 30,
		Tags: map[string]string{"room": "boardroom"},
	}}
	if err := saveCache(path, "secret-a", in, false, nil); err != nil {
		t.Fatal(err)
	}

	raw, _ := os.ReadFile(path)
	if strings.Contains(string(raw), "s3cret") || strings.Contains(string(raw), "10.0.0.5") {
		t.Fatal("cache must not hold device config in plaintext")
	}

	got, ok, err := LoadCache(path, "secret-a")
	if err != nil || !ok {
		t.Fatalf("load: ok=%v err=%v", ok, err)
	}
	want := in[0].toConfig()
	if len(got) != 1 || !reflect.DeepEqual(got[0], want) {
		t.Fatalf("round trip mismatch:\n got %+v\nwant %+v", got, want)
	}
	if got[0].PollRate != 30*time.Second {
		t.Fatalf("poll rate = %v", got[0].PollRate)
	}
}

func TestCacheFromAnotherSecretIsIgnored(t *testing.T) {
	path := filepath.Join(t.TempDir(), "devices-cache.bin")
	if err := saveCache(path, "old-secret", []wireDevice{{ID: "d"}}, false, nil); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := LoadCache(path, "new-secret"); ok || err == nil {
		t.Fatalf("want unusable cache after secret change, got ok=%v err=%v", ok, err)
	}
}

func TestMissingCache(t *testing.T) {
	_, ok, err := LoadCache(filepath.Join(t.TempDir(), "none"), "s")
	if ok || err != nil {
		t.Fatalf("missing cache: ok=%v err=%v", ok, err)
	}
}

// A warm-standby group member must never start polling from its cache:
// after a restart it waits for the cloud to confirm it holds the lease.
func TestCacheOfGroupMemberIsNotPrimed(t *testing.T) {
	path := filepath.Join(t.TempDir(), "devices-cache.bin")
	if err := saveCache(path, "s", []wireDevice{{ID: "d"}}, true, nil); err != nil {
		t.Fatal(err)
	}
	if devs, ok, err := LoadCache(path, "s"); ok || err != nil || devs != nil {
		t.Fatalf("group member cache: ok=%v err=%v devs=%v, want unused", ok, err, devs)
	}
}

// The cloud's allowed_protocols: absent (an older cloud) and null mean
// "allow all" (nil), an empty list means "allow none" (non-nil, empty).
func TestAllowedProtocolsAbsentVsEmpty(t *testing.T) {
	cases := []struct {
		body    string
		wantNil bool
		wantLen int
	}{
		{`{"devices":[]}`, true, 0},
		{`{"devices":[],"allowed_protocols":null}`, true, 0},
		{`{"devices":[],"allowed_protocols":[]}`, false, 0},
		{`{"devices":[],"allowed_protocols":["fake","ping"]}`, false, 2},
	}
	for _, c := range cases {
		var r getResp
		if err := json.Unmarshal([]byte(c.body), &r); err != nil {
			t.Fatal(err)
		}
		if (r.AllowedProtocols == nil) != c.wantNil {
			t.Errorf("%s: nil = %v, want %v", c.body, r.AllowedProtocols == nil, c.wantNil)
			continue
		}
		if r.AllowedProtocols != nil && len(*r.AllowedProtocols) != c.wantLen {
			t.Errorf("%s: len %d, want %d", c.body, len(*r.AllowedProtocols), c.wantLen)
		}
	}
}

// The cache keeps the adapter library with the devices, keeping absent
// distinct from empty, so a restart without the cloud honours it.
func TestCacheKeepsAllowedProtocols(t *testing.T) {
	dir := t.TempDir()
	devs := []wireDevice{{ID: "d", Protocol: "fake"}}
	for name, allowed := range map[string]*[]string{
		"absent": nil, "empty": {}, "list": {"fake"},
	} {
		path := filepath.Join(dir, name)
		if err := saveCache(path, "s", devs, false, allowed); err != nil {
			t.Fatal(err)
		}
		got, ok, err := LoadCacheWithAllowed(path, "s")
		if err != nil || !ok || len(got.Devices) != 1 {
			t.Fatalf("%s: ok=%v err=%v devices=%d", name, ok, err, len(got.Devices))
		}
		if !reflect.DeepEqual(got.AllowedProtocols, allowed) {
			t.Errorf("%s: allowed %v, want %v", name, got.AllowedProtocols, allowed)
		}
	}
}
