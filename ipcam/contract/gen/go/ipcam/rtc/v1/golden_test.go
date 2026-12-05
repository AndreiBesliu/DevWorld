package rtcv1_test

import (
	"bytes"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protodelim"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"

	commonv1 "github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/common/v1"
	hubv1 "github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/hub/v1"
	rtcv1 "github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/rtc/v1"
)

var update = flag.Bool("update", false, "rewrite the golden files")

// golden is contract/testdata/rtc/v1, which the TS golden test and the
// hub's bridge test read too (CTR-09).
var golden = filepath.Join("..", "..", "..", "..", "..", "testdata", "rtc", "v1")

// vector is one call's frames in order. The .binpb file holds them
// size-delimited (varint length, then the frame); the .json file holds the
// same frames in protojson, each with the side that sends it.
type vector struct {
	Frames []vectorFrame `json:"frames"`
}

type vectorFrame struct {
	From  string          `json:"from"` // "client" or "hub"
	Frame json.RawMessage `json:"frame"`
}

type sent struct {
	from string
	f    *rtcv1.Frame
}

func msg(t *testing.T, m proto.Message) []byte {
	t.Helper()
	b, err := proto.MarshalOptions{Deterministic: true}.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// vectors are the call shapes of spec 7.6: unary, server-stream,
// client-stream, bidi (the hub.v1 API has none of the last two yet, so
// their messages are opaque bytes), a fragmented message and an error.
func vectors(t *testing.T) map[string][]sent {
	open := func(id uint64, proc string, timeoutMs int64) *rtcv1.Frame {
		o := &rtcv1.CallOpen{Procedure: proc, Metadata: map[string]string{"correlation-id": "0193a4b2-7c11-7d2e-9f00-1a2b3c4d5e6f"}}
		if timeoutMs > 0 {
			o.Timeout = durationpb.New(time.Duration(timeoutMs) * time.Millisecond)
		}
		return &rtcv1.Frame{CallId: id, Body: &rtcv1.Frame_Open{Open: o}}
	}
	data := func(id uint64, b []byte, more bool) *rtcv1.Frame {
		return &rtcv1.Frame{CallId: id, Body: &rtcv1.Frame_Message{Message: b}, Continued: more}
	}
	closeOK := func(id uint64) *rtcv1.Frame {
		return &rtcv1.Frame{CallId: id, Body: &rtcv1.Frame_Close{Close: &rtcv1.CallClose{Status: &commonv1.Status{}}}}
	}
	half := func(id uint64) *rtcv1.Frame { return &rtcv1.Frame{CallId: id, Body: &rtcv1.Frame_HalfClose{HalfClose: &rtcv1.HalfClose{}}} }
	big := bytes.Repeat([]byte{0xa5}, 40)
	return map[string][]sent{
		"unary": {
			{"client", open(1, "/ipcam.hub.v1.HubService/GetSettings", 15000)},
			{"client", data(1, msg(t, &hubv1.GetSettingsRequest{}), false)},
			{"client", half(1)},
			{"hub", data(1, msg(t, &hubv1.GetSettingsResponse{ConfigRevision: 3}), false)},
			{"hub", closeOK(1)},
		},
		"server_stream": {
			{"client", open(2, "/ipcam.hub.v1.LiveService/WatchLiveEvents", 0)},
			{"client", data(2, msg(t, &hubv1.WatchLiveEventsRequest{}), false)},
			{"client", half(2)},
			{"hub", data(2, msg(t, &hubv1.WatchLiveEventsResponse{Event: &hubv1.WatchLiveEventsResponse_SlotBound{SlotBound: &hubv1.SlotBound{
				Slot: 1, CameraId: "0193a4b2-7c11-7d2e-9f00-000000000001", Epoch: 1, FirstRtpTimestamp: 90000, Quality: hubv1.LiveQuality_LIVE_QUALITY_SUB}}}), false)},
			{"hub", data(2, msg(t, &hubv1.WatchLiveEventsResponse{Event: &hubv1.WatchLiveEventsResponse_QualityChanged{QualityChanged: &hubv1.QualityChanged{
				Slot: 0, Quality: hubv1.LiveQuality_LIVE_QUALITY_SUB, Reason: "h265_unsupported"}}}), false)},
			{"client", &rtcv1.Frame{CallId: 2, Body: &rtcv1.Frame_Cancel{Cancel: &rtcv1.Cancel{}}}},
			{"hub", &rtcv1.Frame{CallId: 2, Body: &rtcv1.Frame_Close{Close: &rtcv1.CallClose{Status: &commonv1.Status{Code: 1}}}}},
		},
		"client_stream": {
			{"client", open(3, "/ipcam.test.v1.TestService/Collect", 0)},
			{"client", data(3, []byte{0x0a, 0x01, 'a'}, false)},
			{"client", data(3, []byte{0x0a, 0x01, 'b'}, false)},
			{"client", half(3)},
			{"hub", data(3, []byte{0x0a, 0x02, 'a', 'b'}, false)},
			{"hub", closeOK(3)},
		},
		"bidi": {
			{"client", open(4, "/ipcam.test.v1.TestService/Echo", 0)},
			{"client", data(4, []byte{0x0a, 0x01, 'x'}, false)},
			{"hub", data(4, []byte{0x0a, 0x01, 'x'}, false)},
			{"client", data(4, []byte{0x0a, 0x01, 'y'}, false)},
			{"hub", data(4, []byte{0x0a, 0x01, 'y'}, false)},
			{"client", half(4)},
			{"hub", closeOK(4)},
		},
		"fragmented": {
			{"client", open(5, "/ipcam.test.v1.TestService/Big", 15000)},
			{"client", data(5, nil, false)},
			{"client", half(5)},
			{"hub", data(5, big[:16], true)},
			{"hub", data(5, big[16:32], true)},
			{"hub", data(5, big[32:], false)},
			{"hub", closeOK(5)},
		},
		"error": {
			{"client", open(6, "/ipcam.hub.v1.CameraService/GetCamera", 15000)},
			{"client", data(6, msg(t, &hubv1.GetCameraRequest{CameraId: "0193a4b2-7c11-7d2e-9f00-000000000009"}), false)},
			{"client", half(6)},
			{"hub", &rtcv1.Frame{CallId: 6, Body: &rtcv1.Frame_Close{Close: &rtcv1.CallClose{Status: &commonv1.Status{
				Code: 5, ErrorInfo: &commonv1.ErrorInfo{CorrelationId: "0193a4b2-7c11-7d2e-9f00-1a2b3c4d5e6f", Params: map[string]string{"camera_id": "0193a4b2-7c11-7d2e-9f00-000000000009"}}}}}}},
		},
	}
}

// TestGolden_RTCFrames: each vector's binary and JSON files hold the same
// frames, and the binary file is their deterministic encoding (CTR-09).
func TestGolden_RTCFrames(t *testing.T) {
	for name, frames := range vectors(t) {
		t.Run(name, func(t *testing.T) {
			binPath, jsonPath := filepath.Join(golden, name+".binpb"), filepath.Join(golden, name+".json")
			if *update {
				writeVector(t, binPath, jsonPath, frames)
			}
			bin, err := os.ReadFile(binPath) //nolint:gosec // G304: the golden files
			if err != nil {
				t.Fatal(err)
			}
			js, err := os.ReadFile(jsonPath) //nolint:gosec // G304: the golden files
			if err != nil {
				t.Fatal(err)
			}
			var v vector
			if err := json.Unmarshal(js, &v); err != nil {
				t.Fatal(err)
			}
			r := bytes.NewReader(bin)
			var again bytes.Buffer
			for i, vf := range v.Frames {
				var fromBin, fromJSON rtcv1.Frame
				if err := protodelim.UnmarshalFrom(r, &fromBin); err != nil {
					t.Fatalf("frame %d: %v", i, err)
				}
				if err := protojson.Unmarshal(vf.Frame, &fromJSON); err != nil {
					t.Fatalf("frame %d: %v", i, err)
				}
				if !proto.Equal(&fromBin, &fromJSON) || !proto.Equal(&fromBin, frames[i].f) || vf.From != frames[i].from {
					t.Fatalf("frame %d: binary %v, JSON %s %v, want %s %v", i, &fromBin, vf.From, &fromJSON, frames[i].from, frames[i].f)
				}
				if _, err := (protodelim.MarshalOptions{MarshalOptions: proto.MarshalOptions{Deterministic: true}}).MarshalTo(&again, &fromJSON); err != nil {
					t.Fatal(err)
				}
			}
			if r.Len() != 0 || len(v.Frames) != len(frames) {
				t.Fatalf("%d bytes left, %d frames in JSON, want %d", r.Len(), len(v.Frames), len(frames))
			}
			if !bytes.Equal(again.Bytes(), bin) {
				t.Fatal("re-encoding differs from the golden file")
			}
		})
	}
}

func writeVector(t *testing.T, binPath, jsonPath string, frames []sent) {
	t.Helper()
	var bin bytes.Buffer
	var v vector
	for _, s := range frames {
		if _, err := (protodelim.MarshalOptions{MarshalOptions: proto.MarshalOptions{Deterministic: true}}).MarshalTo(&bin, s.f); err != nil {
			t.Fatal(err)
		}
		j, err := protojson.Marshal(s.f)
		if err != nil {
			t.Fatal(err)
		}
		var compact bytes.Buffer
		if err := json.Compact(&compact, j); err != nil {
			t.Fatal(err)
		}
		v.Frames = append(v.Frames, vectorFrame{From: s.from, Frame: compact.Bytes()})
	}
	js, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(binPath, bin.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(jsonPath, append(js, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
}
