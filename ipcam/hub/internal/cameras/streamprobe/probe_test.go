package streamprobe

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/cameras/onviftest"
)

// window is the tests' analysis time: 3 s keeps CI fast.
const window = 3 * time.Second

// The simulated camera's account.
const (
	camUser = "admin"
	camPass = "SENT" + "INEL-rtsp"
)

// camera starts a simulated camera whose substream is sub, with rtsp's
// options.
func camera(t *testing.T, sub onviftest.Encoder, rtsp onviftest.RTSP) *onviftest.Sim {
	t.Helper()
	s := onviftest.New(onviftest.Config{User: camUser, Pass: camPass, RTSP: &rtsp,
		Encoders: map[string]onviftest.Encoder{onviftest.SubProfile: sub}})
	t.Cleanup(s.Close)
	return s
}

// analyze analyzes the camera's substream.
func analyze(t *testing.T, s *onviftest.Sim) (Report, error) {
	t.Helper()
	return Analyze(t.Context(), s.RTSPURL(onviftest.SubProfile), camUser, camPass, window)
}

// TestAnalyze_SubstreamGreen (A6): a 12 fps H.264 substream with an IDR
// every 12 frames and no B frames is green.
func TestAnalyze_SubstreamGreen(t *testing.T) {
	r, err := analyze(t, camera(t, onviftest.Encoder{FPS: 12, GovLength: 12}, onviftest.RTSP{}))
	if err != nil {
		t.Fatal(err)
	}
	if r.Codec != CodecH264 || r.Width != 640 || r.Height != 360 || r.FPS != 12 || r.GOPFrames != 12 || r.BFrames ||
		r.Keyframes < 2 || r.BitrateKbps <= 0 {
		t.Errorf("report = %+v", r)
	}
	if ok, problems := SubstreamVerdict(r); !ok {
		t.Errorf("verdict: %v; want green", problems)
	}
	if w := MainStreamWarnings(r); len(w) != 0 {
		t.Errorf("main stream warnings %v", w)
	}
}

// TestAnalyze_GOP2sAt12fpsNotGreen (Review Focus 5): a 12 fps substream
// with a 2 s GOP is "almost right", and not green.
func TestAnalyze_GOP2sAt12fpsNotGreen(t *testing.T) {
	r, err := analyze(t, camera(t, onviftest.Encoder{FPS: 12, GovLength: 24}, onviftest.RTSP{}))
	if err != nil {
		t.Fatal(err)
	}
	if r.GOPFrames != 24 {
		t.Errorf("GOPFrames = %d; want 24", r.GOPFrames)
	}
	ok, problems := SubstreamVerdict(r)
	if ok || !slices.Equal(problems, []Problem{ProblemGOPTooLong}) {
		t.Errorf("verdict = %v %v; want GOP_TOO_LONG", ok, problems)
	}
}

// TestAnalyze_BFramesDetected: B frames are seen, and fail the verdict.
func TestAnalyze_BFramesDetected(t *testing.T) {
	r, err := analyze(t, camera(t, onviftest.Encoder{FPS: 15, GovLength: 15}, onviftest.RTSP{BFrames: true}))
	if err != nil {
		t.Fatal(err)
	}
	if !r.BFrames {
		t.Errorf("report = %+v; want B frames", r)
	}
	if ok, problems := SubstreamVerdict(r); ok || !slices.Contains(problems, ProblemBFrames) {
		t.Errorf("verdict = %v %v; want B_FRAMES", ok, problems)
	}
}

// TestAnalyze_H265Reported: an H.265 stream is reported with its SPS's
// resolution, and is not a green substream.
func TestAnalyze_H265Reported(t *testing.T) {
	r, err := analyze(t, camera(t, onviftest.Encoder{Codec: "H265", FPS: 30, GovLength: 30}, onviftest.RTSP{}))
	if err != nil {
		t.Fatal(err)
	}
	if r.Codec != CodecH265 || r.Width != 1920 || r.Height != 1080 || r.Keyframes < 2 {
		t.Errorf("report = %+v", r)
	}
	if ok, problems := SubstreamVerdict(r); ok || !slices.Contains(problems, ProblemNotH264) {
		t.Errorf("verdict = %v %v; want NOT_H264", ok, problems)
	}
}

// TestAnalyze_AuthAndSessionLimit: a wrong password is ErrAuth, a camera
// at its session limit ErrSessionLimit, a closed port ErrUnreachable, a URL
// with credentials ErrBadURL; no error names the address or a credential.
func TestAnalyze_AuthAndSessionLimit(t *testing.T) {
	s := camera(t, onviftest.Encoder{}, onviftest.RTSP{MaxSessions: 1})
	url := s.RTSPURL(onviftest.SubProfile)
	check := func(name string, err, want error) {
		t.Helper()
		if !errors.Is(err, want) {
			t.Errorf("%s: %v; want %v", name, err, want)
		}
		if err != nil {
			for _, secret := range []string{"127.0.0.1", "rtsp://", camPass, camUser, "SENT" + "INEL"} {
				if strings.Contains(err.Error(), secret) {
					t.Errorf("%s: error %q holds %q", name, err, secret)
				}
			}
		}
	}
	_, err := Analyze(t.Context(), url, camUser, "SENT"+"INEL-wrong", window)
	check("wrong password", err, ErrAuth)

	held := make(chan error, 1)
	go func() {
		_, err := Analyze(t.Context(), url, camUser, camPass, 2*time.Second)
		held <- err
	}()
	time.Sleep(500 * time.Millisecond)
	_, err = Analyze(t.Context(), url, camUser, camPass, time.Second)
	check("second session", err, ErrSessionLimit)
	if err := <-held; err != nil {
		t.Errorf("the first session: %v", err)
	}

	_, err = Analyze(t.Context(), "rtsp://127.0.0.1:1/x", camUser, camPass, time.Second)
	check("closed port", err, ErrUnreachable)
	_, err = Analyze(t.Context(), "rtsp://"+camUser+":"+camPass+"@127.0.0.1:1/x", "", "", time.Second)
	check("credentials in the URL", err, ErrBadURL)
}

// TestAnalyze_NoMediaTimesOut: a camera that takes PLAY and sends nothing
// gives ErrNoMedia within the window.
func TestAnalyze_NoMediaTimesOut(t *testing.T) {
	s := camera(t, onviftest.Encoder{}, onviftest.RTSP{NoMedia: true})
	start := time.Now()
	_, err := analyze(t, s)
	if !errors.Is(err, ErrNoMedia) {
		t.Errorf("err = %v; want ErrNoMedia", err)
	}
	if d := time.Since(start); d > window+time.Second {
		t.Errorf("took %v", d)
	}
}

// TestVerdict_Rules: the verdict's edges, with no stream.
func TestVerdict_Rules(t *testing.T) {
	for _, tc := range []struct {
		r    Report
		want []Problem
	}{
		{Report{Codec: CodecH264, FPS: 12, GOPFrames: 13, Keyframes: 3}, nil},
		{Report{Codec: CodecH264, FPS: 12, GOPFrames: 11, Keyframes: 3}, nil},
		{Report{Codec: CodecH264, FPS: 12, GOPFrames: 14, Keyframes: 3}, []Problem{ProblemGOPTooLong}},
		{Report{Codec: CodecH264, FPS: 12, GOPFrames: 6, Keyframes: 3}, []Problem{ProblemGOPTooShort}},
		{Report{Codec: CodecH264, FPS: 12, Frames: 36}, []Problem{ProblemNoKeyframe}},
		{Report{Codec: CodecH265, FPS: 12, GOPFrames: 12, Keyframes: 3, BFrames: true}, []Problem{ProblemNotH264, ProblemBFrames}},
	} {
		if ok, got := SubstreamVerdict(tc.r); ok != (len(tc.want) == 0) || !slices.Equal(got, tc.want) {
			t.Errorf("SubstreamVerdict(%+v) = %v %v; want %v", tc.r, ok, got, tc.want)
		}
	}
	main := MainStreamWarnings(Report{FPS: 25, GOPFrames: 75, Keyframes: 3, VariableGOP: true})
	if !slices.Equal(main, []Problem{ProblemMainGOPOver2s, ProblemSmartCodec}) {
		t.Errorf("MainStreamWarnings = %v", main)
	}
}

// FuzzParseSPS (Review Focus 6): any SPS of either codec parses or gives
// errBadSPS, and any slice gives a type or none; never a panic.
func FuzzParseSPS(f *testing.F) {
	f.Add([]byte{0x67, 0x4d, 0x00, 0x1f, 0x95, 0xa8, 0x14, 0x01, 0x6e, 0x40})
	f.Add([]byte{0x42, 0x01, 0x01, 0x01, 0x60, 0x00, 0x00, 0x03, 0x00, 0x90, 0x00, 0x00, 0x03, 0x00, 0x00, 0x03, 0x00, 0x78,
		0xa0, 0x03, 0xc0, 0x80, 0x10, 0xe5, 0x96, 0x66, 0x69, 0x24, 0xca, 0xe0, 0x10, 0x00, 0x00, 0x03, 0x00, 0x10, 0x00,
		0x00, 0x03, 0x01, 0xe0, 0x80})
	f.Add([]byte{0x41, 0x9a, 0x00})
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, nalu []byte) {
		for _, codec := range []string{CodecH264, CodecH265, "other"} {
			if info, err := parseSPS(codec, nalu); err == nil && (info.Width <= 0 || info.Height <= 0) {
				t.Fatalf("%s: %+v without an error", codec, info)
			}
		}
		if len(nalu) > 0 {
			_, _ = h264SliceType(nalu)
		}
		_ = kindH264([][]byte{nalu})
		_ = kindH265([][]byte{nalu})
	})
}
