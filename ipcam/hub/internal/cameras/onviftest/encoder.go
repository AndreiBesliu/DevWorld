package onviftest

import (
	"encoding/xml"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
)

// The simulated camera's two media profiles: the main stream's and the
// substream's.
const (
	MainProfile = "Profile_1"
	SubProfile  = "Profile_2"
)

// Encoder is a profile's video encoder configuration.
type Encoder struct {
	// Codec is the Encoding: "H264" by default.
	Codec string
	// W and H are the resolution.
	W, H int
	// FPS is the frame rate limit, GovLength the frames between two key
	// frames, BitrateKbps the bitrate limit.
	FPS, GovLength, BitrateKbps int
	// Profile is the H.264 profile: "Main" by default.
	Profile string
}

// defaultEncoders are the encoders of a camera whose Config sets none: a
// 1080p main stream at 25 fps, and a 360p substream at 15 fps whose key
// frames are 2 s apart, which the hub's T22 profile corrects.
var defaultEncoders = map[string]Encoder{
	MainProfile: {Codec: "H264", W: 1920, H: 1080, FPS: 25, GovLength: 50, BitrateKbps: 4096, Profile: "Main"},
	SubProfile:  {Codec: "H264", W: 640, H: 360, FPS: 15, GovLength: 30, BitrateKbps: 512, Profile: "Main"},
}

// The encoder options that GetVideoEncoderConfigurationOptions gives, and
// that SetVideoEncoderConfiguration enforces.
var (
	optResolutions = [][2]int{{1920, 1080}, {1280, 720}, {704, 576}, {640, 480}, {640, 360}}
	optProfiles    = []string{"Baseline", "Main", "High"}
)

const (
	optFPSMin, optFPSMax         = 1, 30
	optGovMin, optGovMax         = 1, 150
	optBitrateMin, optBitrateMax = 64, 8192
)

// withDefaults is e with its zero fields taken from def.
func (e Encoder) withDefaults(def Encoder) Encoder {
	if e.Codec == "" {
		e.Codec = def.Codec
	}
	if e.W == 0 || e.H == 0 {
		e.W, e.H = def.W, def.H
	}
	if e.FPS == 0 {
		e.FPS = def.FPS
	}
	if e.GovLength == 0 {
		e.GovLength = def.GovLength
	}
	if e.BitrateKbps == 0 {
		e.BitrateKbps = def.BitrateKbps
	}
	if e.Profile == "" {
		e.Profile = def.Profile
	}
	return e
}

// allowed reports whether e is within the camera's encoder options.
func (e Encoder) allowed() bool {
	return e.Codec == "H264" &&
		slices.Contains(optResolutions, [2]int{e.W, e.H}) &&
		e.FPS >= optFPSMin && e.FPS <= optFPSMax &&
		e.GovLength >= optGovMin && e.GovLength <= optGovMax &&
		e.BitrateKbps >= optBitrateMin && e.BitrateKbps <= optBitrateMax &&
		slices.Contains(optProfiles, e.Profile)
}

// Encoder is the profile's encoder configuration now.
func (s *Sim) Encoder(profile string) Encoder {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.encoders[profile]
}

// EncoderSets is how many SetVideoEncoderConfiguration requests the camera
// received, applied or refused.
func (s *Sim) EncoderSets() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.encoderSets
}

// encoderToken is the token of a profile's encoder configuration.
func encoderToken(profile string) string { return "enc-" + profile }

// profileOfEncoder is the profile of an encoder configuration's token, ""
// for an unknown one.
func profileOfEncoder(token string) string {
	p := strings.TrimPrefix(token, "enc-")
	if p == token || (p != MainProfile && p != SubProfile) {
		return ""
	}
	return p
}

// encoderXML is a VideoEncoderConfiguration element named elem.
func encoderXML(elem, profile string, e Encoder) string {
	return fmt.Sprintf(`<%s token="%s"><tt:Name>%s</tt:Name><tt:UseCount>1</tt:UseCount><tt:Encoding>%s</tt:Encoding>`+
		`<tt:Resolution><tt:Width>%d</tt:Width><tt:Height>%d</tt:Height></tt:Resolution><tt:Quality>4</tt:Quality>`+
		`<tt:RateControl><tt:FrameRateLimit>%d</tt:FrameRateLimit><tt:EncodingInterval>1</tt:EncodingInterval>`+
		`<tt:BitrateLimit>%d</tt:BitrateLimit></tt:RateControl><tt:H264><tt:GovLength>%d</tt:GovLength>`+
		`<tt:H264Profile>%s</tt:H264Profile></tt:H264><tt:Multicast><tt:Address><tt:Type>IPv4</tt:Type>`+
		`<tt:IPv4Address>0.0.0.0</tt:IPv4Address></tt:Address><tt:Port>0</tt:Port><tt:TTL>0</tt:TTL>`+
		`<tt:AutoStart>false</tt:AutoStart></tt:Multicast><tt:SessionTimeout>PT60S</tt:SessionTimeout></%s>`,
		elem, encoderToken(profile), encoderToken(profile), esc(e.Codec), e.W, e.H, e.FPS, e.BitrateKbps, e.GovLength,
		esc(e.Profile), elem)
}

// profilesXML is GetProfiles' response: each profile with its encoder and,
// on a PTZ camera, its PTZ configuration.
func (s *Sim) profilesXML() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var b strings.Builder
	b.WriteString(`<trt:GetProfilesResponse>`)
	for _, p := range []string{MainProfile, SubProfile} {
		b.WriteString(`<trt:Profiles token="` + p + `" fixed="true"><tt:Name>` + p + `</tt:Name>`)
		b.WriteString(encoderXML("tt:VideoEncoderConfiguration", p, s.encoders[p]))
		if s.cfg.PTZ != nil {
			b.WriteString(`<tt:PTZConfiguration token="ptz-1"><tt:Name>ptz-1</tt:Name><tt:UseCount>2</tt:UseCount>` +
				`<tt:NodeToken>` + ptzNodeToken + `</tt:NodeToken></tt:PTZConfiguration>`)
		}
		b.WriteString(`</trt:Profiles>`)
	}
	b.WriteString(`</trt:GetProfilesResponse>`)
	return b.String()
}

// encoderOptions answers GetVideoEncoderConfigurationOptions.
func (s *Sim) encoderOptions(w http.ResponseWriter, body []byte) {
	var req struct {
		Config  string `xml:"ConfigurationToken"`
		Profile string `xml:"ProfileToken"`
	}
	_ = xml.Unmarshal(body, &req)
	if req.Config != "" && profileOfEncoder(req.Config) == "" {
		fault(w, http.StatusBadRequest, "s:Sender", "ter:NoConfig")
		return
	}
	rng := func(lo, hi int) string {
		return `<tt:Min>` + strconv.Itoa(lo) + `</tt:Min><tt:Max>` + strconv.Itoa(hi) + `</tt:Max>`
	}
	var b strings.Builder
	b.WriteString(`<trt:GetVideoEncoderConfigurationOptionsResponse><trt:Options><tt:QualityRange>` + rng(1, 6) +
		`</tt:QualityRange><tt:H264>`)
	for _, r := range optResolutions {
		fmt.Fprintf(&b, `<tt:ResolutionsAvailable><tt:Width>%d</tt:Width><tt:Height>%d</tt:Height></tt:ResolutionsAvailable>`, r[0], r[1])
	}
	b.WriteString(`<tt:GovLengthRange>` + rng(optGovMin, optGovMax) + `</tt:GovLengthRange><tt:FrameRateRange>` +
		rng(optFPSMin, optFPSMax) + `</tt:FrameRateRange><tt:EncodingIntervalRange>` + rng(1, 1) + `</tt:EncodingIntervalRange>`)
	for _, p := range optProfiles {
		b.WriteString(`<tt:H264ProfilesSupported>` + p + `</tt:H264ProfilesSupported>`)
	}
	b.WriteString(`</tt:H264><tt:Extension><tt:H264><tt:BitrateRange>` + rng(optBitrateMin, optBitrateMax) +
		`</tt:BitrateRange></tt:H264></tt:Extension></trt:Options></trt:GetVideoEncoderConfigurationOptionsResponse>`)
	reply(w, b.String())
}

// setEncoderRequest is SetVideoEncoderConfiguration's request.
type setEncoderRequest struct {
	Config struct {
		Token      string `xml:"token,attr"`
		Encoding   string `xml:"Encoding"`
		Resolution struct {
			Width  int `xml:"Width"`
			Height int `xml:"Height"`
		} `xml:"Resolution"`
		RateControl struct {
			FPS     int `xml:"FrameRateLimit"`
			Bitrate int `xml:"BitrateLimit"`
		} `xml:"RateControl"`
		H264 struct {
			GovLength int    `xml:"GovLength"`
			Profile   string `xml:"H264Profile"`
		} `xml:"H264"`
	} `xml:"Configuration"`
}

// setEncoder answers SetVideoEncoderConfiguration: it applies a
// configuration within the options, refuses one outside them, and on a
// ProfileLocked camera refuses every one.
func (s *Sim) setEncoder(w http.ResponseWriter, body []byte) {
	s.mu.Lock()
	s.encoderSets++
	s.mu.Unlock()
	if s.cfg.ProfileLocked {
		fault(w, http.StatusBadRequest, "s:Sender", "ter:ActionNotSupported")
		return
	}
	var req setEncoderRequest
	if xml.Unmarshal(body, &req) != nil {
		fault(w, http.StatusBadRequest, "s:Sender", "ter:InvalidArgVal")
		return
	}
	c := req.Config
	profile := profileOfEncoder(c.Token)
	e := Encoder{
		Codec: strings.TrimSpace(c.Encoding), W: c.Resolution.Width, H: c.Resolution.Height,
		FPS: c.RateControl.FPS, GovLength: c.H264.GovLength, BitrateKbps: c.RateControl.Bitrate,
		Profile: strings.TrimSpace(c.H264.Profile),
	}
	if profile == "" {
		fault(w, http.StatusBadRequest, "s:Sender", "ter:NoConfig")
		return
	}
	if !e.allowed() {
		fault(w, http.StatusBadRequest, "s:Sender", "ter:ConfigModify")
		return
	}
	s.mu.Lock()
	s.encoders[profile] = e
	s.mu.Unlock()
	reply(w, `<trt:SetVideoEncoderConfigurationResponse/>`)
}
