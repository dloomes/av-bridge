package adapters

import (
	"context"
	"strings"
	"testing"

	"github.com/dloomes/av-bridge/internal/device"
)

// An unplugged VISCA-over-IP camera must report offline. UDP has no
// connection to lose, so before this the adapter kept reporting online
// for as long as the Collector ran.
func TestViscaPollReportsOfflineWhenCameraStopsAnswering(t *testing.T) {
	f := newFakeViscaCamera(t, true)
	a := connectFakeVisca(t, f)

	tel, err := a.Poll(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if tel.Status != device.StatusOnline || tel.Metrics["power"] != "on" {
		t.Fatalf("answering camera: status %s metrics %v", tel.Status, tel.Metrics)
	}

	// "Unplug" the camera: nothing answers on its port any more.
	_ = f.conn.Close()

	tel, err = a.Poll(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if tel.Status != device.StatusOffline {
		t.Fatalf("silent camera: status %s, want offline", tel.Status)
	}
	if !strings.Contains(tel.Error, "not responding") {
		t.Errorf("error = %q, want it to say the camera isn't responding", tel.Error)
	}
	if a.Status() != device.StatusOffline {
		t.Errorf("adapter status %s, want offline (so the hub retries Connect)", a.Status())
	}
}

// Reconnecting (the hub does this every heartbeat while offline) must not
// leave the previous socket open.
func TestViscaReconnectClosesPreviousSocket(t *testing.T) {
	f := newFakeViscaCamera(t, true)
	a := connectFakeVisca(t, f)
	old := a.conn
	if err := a.Connect(context.Background()); err != nil {
		t.Fatal(err)
	}
	if a.conn == old {
		t.Fatal("Connect reused the old socket")
	}
	if _, err := old.Write([]byte{0}); err == nil {
		t.Error("previous socket still open after reconnect")
	}
}
