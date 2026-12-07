package hubv1_test

import (
	"regexp"
	"testing"

	"google.golang.org/protobuf/reflect/protoreflect"

	hubv1 "github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/hub/v1"
)

// secretName matches field names that would hold a credential, and fields
// that would hold a whole URL, which may carry user info.
var secretName = regexp.MustCompile(`(?i)password|passwd|secret|token|credential|_url$|_uri$|^url$|^uri$`)

// allowed are the messages that may carry a credential: the client sends it
// to the hub, which seals it (HUB-03). page_token is paging, not a secret.
var allowed = map[protoreflect.FullName]bool{
	"ipcam.hub.v1.AddCameraRequest":    true,
	"ipcam.hub.v1.UpdateCameraRequest": true,
}

var allowedFields = map[protoreflect.FullName]bool{
	"ipcam.common.v1.PageRequest.page_token":             true,
	"ipcam.common.v1.PageResponse.next_page_token":       true,
	"ipcam.hub.v1.UpdateSettingsRequest.idempotency_key": true,
}

// TestNoSecretFields: no message that a hub service returns, nor any
// request but the two that carry a camera's credentials, has a field for a
// credential or a URL (FLW-07, HUB-03).
func TestNoSecretFields(t *testing.T) {
	files := []protoreflect.FileDescriptor{
		hubv1.File_ipcam_hub_v1_camera_proto,
		hubv1.File_ipcam_hub_v1_discovery_proto,
		hubv1.File_ipcam_hub_v1_ptz_proto,
		hubv1.File_ipcam_hub_v1_hub_proto,
		hubv1.File_ipcam_hub_v1_audit_proto,
	}
	seen := map[protoreflect.FullName]bool{}
	var walk func(md protoreflect.MessageDescriptor)
	walk = func(md protoreflect.MessageDescriptor) {
		if seen[md.FullName()] || allowed[md.FullName()] {
			return
		}
		seen[md.FullName()] = true
		fields := md.Fields()
		for i := range fields.Len() {
			f := fields.Get(i)
			// Only text and bytes can carry a secret: has_credentials is a bool.
			text := f.Kind() == protoreflect.StringKind || f.Kind() == protoreflect.BytesKind
			if text && secretName.MatchString(string(f.Name())) && !allowedFields[f.FullName()] {
				t.Errorf("%s: a field named like a credential or a URL", f.FullName())
			}
			if f.Message() != nil {
				walk(f.Message())
			}
		}
	}
	for _, fd := range files {
		services := fd.Services()
		for i := range services.Len() {
			methods := services.Get(i).Methods()
			for j := range methods.Len() {
				walk(methods.Get(j).Input())
				walk(methods.Get(j).Output())
			}
		}
	}
	for _, name := range []protoreflect.FullName{"ipcam.hub.v1.Camera", "ipcam.hub.v1.StartScanResponse", "ipcam.hub.v1.ProbeCameraResponse"} {
		if !seen[name] {
			t.Errorf("%s was not checked", name)
		}
	}
	// The two allowed requests do carry the password: the test would pass
	// for nothing if they were renamed.
	for name := range allowed {
		if hubv1.File_ipcam_hub_v1_camera_proto.Messages().ByName(name.Name()).Fields().ByName("password") == nil {
			t.Errorf("%s has no password field", name)
		}
	}
}
