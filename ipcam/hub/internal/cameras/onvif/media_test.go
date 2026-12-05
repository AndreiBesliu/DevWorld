package onvif

import (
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
