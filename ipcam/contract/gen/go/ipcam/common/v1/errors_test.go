package commonv1_test

import (
	"testing"

	commonv1 "github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/common/v1"
)

// TestErrorReason_NumbersMatchSpec pins every ErrorReason of spec 7.7 to its
// number: a renumbered reason would change what old clients read.
func TestErrorReason_NumbersMatchSpec(t *testing.T) {
	want := map[string]int32{
		"ERROR_REASON_UNSPECIFIED":            0,
		"ERROR_REASON_PROTOCOL_TOO_OLD":       100,
		"ERROR_REASON_DEVICE_NOT_TRUSTED":     101,
		"ERROR_REASON_PERMISSION_NOT_GRANTED": 102,
		"ERROR_REASON_CAMERA_UNREACHABLE":     1000,
		"ERROR_REASON_CAMERA_AUTH_FAILED":     1001,
		"ERROR_REASON_CAMERA_TIME_SKEW":       1002,
		"ERROR_REASON_CAMERA_ONVIF_DISABLED":  1003,
		"ERROR_REASON_CAMERA_SESSION_LIMIT":   1004,
		"ERROR_REASON_PTZ_NOT_SUPPORTED":      1100,
		"ERROR_REASON_DISK_NEARLY_FULL":       2000,
		"ERROR_REASON_PLAYBACK_NOT_FOUND":     2200,
		"ERROR_REASON_NOTHING_RECORDED":       2201,
		"ERROR_REASON_EXPORT_TOO_LARGE":       2202,
		"ERROR_REASON_DISK_FULL":              2203,
		"ERROR_REASON_STORAGE_AUTH_EXPIRED":   2100,
		"ERROR_REASON_STORAGE_QUOTA_FULL":     2101,
		"ERROR_REASON_STORAGE_RATE_LIMITED":   2102,
		"ERROR_REASON_ENCRYPTION_KEY_MISSING": 3000,
		"ERROR_REASON_HUB_OFFLINE":            4000,
		"ERROR_REASON_PAIRING_EXPIRED":        4100,
		"ERROR_REASON_PAIRING_RATE_LIMITED":   4101,
		"ERROR_REASON_CONFIG_CONFLICT":        4200,
		"ERROR_REASON_ENTITLEMENT_LIMIT":      5000,
	}
	if len(commonv1.ErrorReason_value) != len(want) {
		t.Errorf("ErrorReason has %d values; spec 7.7 has %d", len(commonv1.ErrorReason_value), len(want))
	}
	for name, n := range want {
		if got, ok := commonv1.ErrorReason_value[name]; !ok || got != n {
			t.Errorf("%s = %d (present %v); want %d", name, got, ok, n)
		}
	}
}
