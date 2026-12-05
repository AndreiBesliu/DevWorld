package streamprobe

import "math"

// Problem is a reason why a stream is not as the hub wants it.
type Problem string

// The problems of SubstreamVerdict and MainStreamWarnings.
const (
	// ProblemNotH264 is a substream in another codec than H.264.
	ProblemNotH264 Problem = "NOT_H264"
	// ProblemGOPTooLong is a substream whose key frames are more than a
	// second (fps + 1 frames) apart.
	ProblemGOPTooLong Problem = "GOP_TOO_LONG"
	// ProblemGOPTooShort is a substream whose key frames are less than a
	// second (fps - 1 frames) apart, which costs bitrate for nothing.
	ProblemGOPTooShort Problem = "GOP_TOO_SHORT"
	// ProblemBFrames is a stream with B frames.
	ProblemBFrames Problem = "B_FRAMES"
	// ProblemNoKeyframe is a stream in which no key frame came.
	ProblemNoKeyframe Problem = "NO_KEYFRAME"
	// ProblemMainGOPOver2s is a main stream whose key frames are more than
	// 2 s apart: a recording's seek waits that long.
	ProblemMainGOPOver2s Problem = "MAIN_GOP_OVER_2S"
	// ProblemSmartCodec is a main stream whose GOP varies, as a "smart"
	// codec's (H.264+, Zipstream) does.
	ProblemSmartCodec Problem = "SMART_CODEC"
)

// SubstreamVerdict says whether r is a substream fit for live view and the
// timeline (A6, FLW-08): H.264, an IDR every second (GOP = fps ± 1 frame)
// and no B frames. ok is true only with no problem.
func SubstreamVerdict(r Report) (ok bool, problems []Problem) {
	if r.Codec != CodecH264 {
		problems = append(problems, ProblemNotH264)
	}
	fps := int(math.Round(r.FPS))
	switch {
	case r.Keyframes == 0:
		problems = append(problems, ProblemNoKeyframe)
	case fps <= 0 || r.GOPFrames > fps+1:
		problems = append(problems, ProblemGOPTooLong)
	case r.GOPFrames < fps-1:
		problems = append(problems, ProblemGOPTooShort)
	}
	if r.BFrames {
		problems = append(problems, ProblemBFrames)
	}
	return len(problems) == 0, problems
}

// MainStreamWarnings are r's problems as a main stream, which the hub
// records but never changes: a GOP over 2 s, a variable ("smart") GOP, no
// key frame.
func MainStreamWarnings(r Report) []Problem {
	var problems []Problem
	if r.Keyframes == 0 {
		return []Problem{ProblemNoKeyframe}
	}
	if r.FPS > 0 && float64(r.GOPFrames)/r.FPS > 2 {
		problems = append(problems, ProblemMainGOPOver2s)
	}
	if r.VariableGOP {
		problems = append(problems, ProblemSmartCodec)
	}
	return problems
}
