// Package rules holds the recording rules of the hub's local disk as pure
// functions (§4.3, §9.4, §9.8, F1-04): which streams record, what a
// retention pass deletes and what the emergency cleanup deletes. They take
// the catalog's rows and the clock as arguments and return decisions;
// package recording applies them.
package rules

import (
	"slices"

	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/catalog"
)

// DiskState is what the disk allows.
type DiskState struct {
	// SDCardGate is closed while rec/ is on an SD card whose warning was not
	// acknowledged (T40).
	SDCardGateClosed bool
	// Stopped is a full disk that stopped recording (§13.8).
	Stopped bool
}

// Jobs are the cameras whose main stream records: those enabled, not OFF,
// with a live stream, while the disk allows it. A MOTION camera records
// too: its segments are the 1 h ring (T22). Only the main profile records
// in Phase 1 (§8.4 step 1). The result is sorted.
func Jobs(cams []catalog.CameraRecording, live func(cameraID string) bool, disk DiskState) []string {
	if disk.SDCardGateClosed || disk.Stopped {
		return nil
	}
	var out []string
	for _, c := range cams {
		if !c.Enabled || c.Mode == catalog.ModeOff || !live(c.CameraID) {
			continue
		}
		out = append(out, c.CameraID)
	}
	slices.Sort(out)
	return out
}
