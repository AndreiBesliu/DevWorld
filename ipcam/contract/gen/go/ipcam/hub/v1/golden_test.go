package hubv1_test

import (
	"os"
	"path/filepath"
	"testing"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	hubv1 "github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/hub/v1"
)

// golden is contract/testdata/hub/v1, which the TS golden test reads too.
var golden = filepath.Join("..", "..", "..", "..", "..", "testdata", "hub", "v1")

// TestGolden_UpdateSettingsRequest: the binary and the JSON golden files
// hold the same request, so the Go and TS encodings agree (CTR-03).
func TestGolden_UpdateSettingsRequest(t *testing.T) {
	bin, err := os.ReadFile(filepath.Join(golden, "update_settings_request.binpb"))
	if err != nil {
		t.Fatal(err)
	}
	js, err := os.ReadFile(filepath.Join(golden, "update_settings_request.json"))
	if err != nil {
		t.Fatal(err)
	}
	var fromBin, fromJSON hubv1.UpdateSettingsRequest
	if err := proto.Unmarshal(bin, &fromBin); err != nil {
		t.Fatal(err)
	}
	if err := protojson.Unmarshal(js, &fromJSON); err != nil {
		t.Fatal(err)
	}
	if !proto.Equal(&fromBin, &fromJSON) {
		t.Fatalf("binary %v != JSON %v", &fromBin, &fromJSON)
	}
	if fromBin.GetSettings().GetDisplayName() != "Acasă" || fromBin.GetExpectedConfigRevision() != 3 {
		t.Fatalf("decoded %v", &fromBin)
	}
	// The binary file is the deterministic encoding.
	again, err := proto.MarshalOptions{Deterministic: true}.Marshal(&fromJSON)
	if err != nil || string(again) != string(bin) {
		t.Fatalf("re-encoding differs from the golden file (%v)", err)
	}
}
