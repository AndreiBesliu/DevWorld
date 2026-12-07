package rules

import (
	"slices"
	"testing"

	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/catalog"
)

func TestJobs_Modes(t *testing.T) {
	cams := []catalog.CameraRecording{
		{CameraID: "c", Mode: catalog.ModeContinuous, Enabled: true},
		{CameraID: "m", Mode: catalog.ModeMotion, Enabled: true},
		{CameraID: "o", Mode: catalog.ModeOff, Enabled: true},
		{CameraID: "d", Mode: catalog.ModeContinuous},
		{CameraID: "n", Mode: catalog.ModeContinuous, Enabled: true},
	}
	live := func(id string) bool { return id != "n" }
	for _, tc := range []struct {
		name string
		disk DiskState
		want []string
	}{
		{"open", DiskState{}, []string{"c", "m"}},
		{"card not acknowledged", DiskState{SDCardGateClosed: true}, nil},
		{"disk stopped", DiskState{Stopped: true}, nil},
	} {
		if got := Jobs(cams, live, tc.disk); !slices.Equal(got, tc.want) {
			t.Errorf("%s: %v; want %v", tc.name, got, tc.want)
		}
	}
}
