package onvif

import (
	"bytes"
	"errors"
	"testing"

	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/cameras/onviftest"
)

// TestMedia_StreamAndSnapshotURI: the media calls pick the sub profile by
// its resolution, and return the camera's URIs as they are.
func TestMedia_StreamAndSnapshotURI(t *testing.T) {
	_, cam := newSim(t, onviftest.Config{
		StreamURIs:  map[string]string{"main": "rtsp://cam/main", "sub": "rtsp://cam/sub"},
		SnapshotURI: "http://cam/snap.jpg",
	})
	for profile, want := range map[string]string{"sub": "rtsp://cam/sub", "main": "rtsp://cam/main"} {
		got, err := StreamURI(t.Context(), cam, profile, fastOptions())
		if err != nil || got != want {
			t.Errorf("StreamURI(%s) = %q, %v; want %q", profile, got, err, want)
		}
	}
	if got, err := SnapshotURI(t.Context(), cam, "sub", fastOptions()); err != nil || got != "http://cam/snap.jpg" {
		t.Errorf("SnapshotURI = %q, %v", got, err)
	}
}

// TestSnapshot_DigestLoginAndJPEG: the snapshot is fetched with the HTTP
// digest login, and a wrong password is ErrAuth.
func TestSnapshot_DigestLoginAndJPEG(t *testing.T) {
	sim, cam := newSim(t, onviftest.Config{})
	got, err := NewClient(cam, fastOptions()).Snapshot(t.Context(), onviftest.MainProfile)
	if err != nil || !bytes.Equal(got, onviftest.SnapshotJPEG) {
		t.Fatalf("Snapshot = %x, %v; want the camera's JPEG", got, err)
	}
	bad := cam
	bad.Pass = "wrong"
	if _, err := NewClient(bad, fastOptions()).Snapshot(t.Context(), onviftest.MainProfile); !errors.Is(err, ErrAuth) {
		t.Fatalf("Snapshot with a wrong password: %v; want ErrAuth", err)
	}
	for _, r := range sim.Requests() {
		if r.Contains(cam.Pass) {
			t.Fatalf("a request (%s) carried the password in clear", r.Op)
		}
	}
}

// TestClient_OnvifOffIsNotOnvif: a camera whose ONVIF is off answers 404,
// which is ErrNotOnvif.
func TestClient_OnvifOffIsNotOnvif(t *testing.T) {
	_, cam := newSim(t, onviftest.Config{OnvifOff: true})
	if _, err := NewClient(cam, fastOptions()).DeviceInfo(t.Context()); !errors.Is(err, ErrNotOnvif) {
		t.Fatalf("DeviceInfo: %v; want ErrNotOnvif", err)
	}
}
