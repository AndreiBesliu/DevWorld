package onvif

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// The media service's encoder actions.
const (
	actionGetEncoderOptions = nsTRT + "/GetVideoEncoderConfigurationOptions"
	actionSetEncoder        = nsTRT + "/SetVideoEncoderConfiguration"
)

// errNoPTZService is a PTZ call to a camera without a PTZ service.
var errNoPTZService = fmt.Errorf("%w: no PTZ service", ErrNotSupported)

// Encoder is a profile's video encoder configuration (ONVIF Media 1).
type Encoder struct {
	// Token is the configuration's token, which SetEncoder names.
	Token string
	// Codec is its Encoding: "H264", "JPEG", "MPEG4", or what the camera
	// says (some say "H265").
	Codec string
	// W and H are the resolution.
	W, H int
	// FPS is the frame rate limit, GovLength the frames between two key
	// frames, BitrateKbps the bitrate limit.
	FPS, GovLength, BitrateKbps int
	// Profile is the H.264 profile: "Baseline", "Main", "High".
	Profile string
	// Quality and EncodingInterval are kept as the camera gave them, for
	// SetEncoder to send them back.
	Quality          float64
	EncodingInterval int
}

// Profile is a media profile: its token, its name, its video encoder, and
// whether it has a PTZ configuration.
type Profile struct {
	Token, Name string
	Encoder     Encoder
	PTZ         bool
}

// Resolution is a width and a height.
type Resolution struct{ W, H int }

// EncoderOptions are what a camera takes for an encoder configuration
// (H.264 only): its resolutions, and the ranges of its frame rate, GOP
// length and bitrate (0, 0 when the camera gives none).
type EncoderOptions struct {
	Resolutions            []Resolution
	FPSMin, FPSMax         int
	GovMin, GovMax         int
	BitrateMin, BitrateMax int
	Profiles               []string
}

// Allows reports whether e is within o: an H.264 configuration of one of
// o's resolutions and profiles, its frame rate and GOP length in their
// ranges, and its bitrate in its range when the camera gives one.
func (o EncoderOptions) Allows(e Encoder) bool {
	inRange := func(v, lo, hi int) bool { return (lo == 0 && hi == 0) || (v >= lo && v <= hi) }
	return e.Codec == "H264" &&
		slices.Contains(o.Resolutions, Resolution{e.W, e.H}) &&
		inRange(e.FPS, o.FPSMin, o.FPSMax) &&
		inRange(e.GovLength, o.GovMin, o.GovMax) &&
		inRange(e.BitrateKbps, o.BitrateMin, o.BitrateMax) &&
		(len(o.Profiles) == 0 || e.Profile == "" || slices.Contains(o.Profiles, e.Profile))
}

// encoderXML is a VideoEncoderConfiguration as GetProfiles gives it.
type encoderXML struct {
	Token      string  `xml:"token,attr"`
	Name       string  `xml:"Name"`
	Encoding   string  `xml:"Encoding"`
	Quality    float64 `xml:"Quality"`
	Resolution struct {
		Width  int `xml:"Width"`
		Height int `xml:"Height"`
	} `xml:"Resolution"`
	RateControl struct {
		FPS      int `xml:"FrameRateLimit"`
		Interval int `xml:"EncodingInterval"`
		Bitrate  int `xml:"BitrateLimit"`
	} `xml:"RateControl"`
	H264 struct {
		GovLength int    `xml:"GovLength"`
		Profile   string `xml:"H264Profile"`
	} `xml:"H264"`
}

// profilesXML is GetProfiles' response, with each profile's encoder and
// PTZ configuration.
type profilesXML struct {
	Profiles []struct {
		Token   string      `xml:"token,attr"`
		Name    string      `xml:"Name"`
		Encoder *encoderXML `xml:"VideoEncoderConfiguration"`
		PTZ     *struct{}   `xml:"PTZConfiguration"`
	} `xml:"Profiles"`
}

// maxProfiles bounds the profiles that Profiles returns.
const maxProfiles = 32

// Profiles are the camera's media profiles, in its order.
func (c *Client) Profiles(ctx context.Context) ([]Profile, error) {
	media, err := c.media(ctx)
	if err != nil {
		return nil, err
	}
	ctx, cancel := c.WithTimeout(ctx)
	defer cancel()
	var resp profilesXML
	if err := c.Call(ctx, media, actionGetProfiles, "", `<trt:GetProfiles/>`, &resp); err != nil {
		return nil, err
	}
	out := make([]Profile, 0, min(len(resp.Profiles), maxProfiles))
	for _, p := range resp.Profiles[:min(len(resp.Profiles), maxProfiles)] {
		prof := Profile{Token: strings.TrimSpace(p.Token), Name: strings.TrimSpace(p.Name), PTZ: p.PTZ != nil}
		if e := p.Encoder; e != nil {
			prof.Encoder = Encoder{
				Token: strings.TrimSpace(e.Token), Codec: strings.TrimSpace(e.Encoding),
				W: e.Resolution.Width, H: e.Resolution.Height,
				FPS: e.RateControl.FPS, GovLength: e.H264.GovLength, BitrateKbps: e.RateControl.Bitrate,
				Profile: strings.TrimSpace(e.H264.Profile), Quality: e.Quality, EncodingInterval: e.RateControl.Interval,
			}
		}
		out = append(out, prof)
	}
	return out, nil
}

// StreamURI is the RTSP URI of the profile token, as the camera returns
// it. The caller keeps it in RAM and never logs it.
func (c *Client) StreamURI(ctx context.Context, profile string) (string, error) {
	media, err := c.media(ctx)
	if err != nil {
		return "", err
	}
	return c.c.streamURI(ctx, media, profile)
}

// SnapshotURI is the JPEG snapshot URI of the profile token, as StreamURI's.
func (c *Client) SnapshotURI(ctx context.Context, profile string) (string, error) {
	media, err := c.media(ctx)
	if err != nil {
		return "", err
	}
	return c.c.snapshotURI(ctx, media, profile)
}

// rangeXML is an IntRange.
type rangeXML struct {
	Min int `xml:"Min"`
	Max int `xml:"Max"`
}

// encoderOptionsXML is GetVideoEncoderConfigurationOptions' response.
type encoderOptionsXML struct {
	Options struct {
		H264 *struct {
			Resolutions []struct {
				Width  int `xml:"Width"`
				Height int `xml:"Height"`
			} `xml:"ResolutionsAvailable"`
			Gov      rangeXML `xml:"GovLengthRange"`
			FPS      rangeXML `xml:"FrameRateRange"`
			Profiles []string `xml:"H264ProfilesSupported"`
		} `xml:"H264"`
		Extension struct {
			H264 struct {
				Bitrate rangeXML `xml:"BitrateRange"`
			} `xml:"H264"`
		} `xml:"Extension"`
	} `xml:"Options"`
}

// maxOptionItems bounds the resolutions and profiles that EncoderOptions
// keeps.
const maxOptionItems = 64

// EncoderOptions are the H.264 options of the encoder configuration token.
// A camera without H.264 options gives ErrNotSupported.
func (c *Client) EncoderOptions(ctx context.Context, token string) (EncoderOptions, error) {
	media, err := c.media(ctx)
	if err != nil {
		return EncoderOptions{}, err
	}
	ctx, cancel := c.WithTimeout(ctx)
	defer cancel()
	var resp encoderOptionsXML
	body := `<trt:GetVideoEncoderConfigurationOptions><trt:ConfigurationToken>` + escapeText(token) +
		`</trt:ConfigurationToken></trt:GetVideoEncoderConfigurationOptions>`
	if err := c.Call(ctx, media, actionGetEncoderOptions, "", body, &resp); err != nil {
		return EncoderOptions{}, err
	}
	h := resp.Options.H264
	if h == nil {
		return EncoderOptions{}, fmt.Errorf("%w: no H.264 options", ErrNotSupported)
	}
	o := EncoderOptions{
		FPSMin: h.FPS.Min, FPSMax: h.FPS.Max, GovMin: h.Gov.Min, GovMax: h.Gov.Max,
		BitrateMin: resp.Options.Extension.H264.Bitrate.Min, BitrateMax: resp.Options.Extension.H264.Bitrate.Max,
	}
	for _, r := range h.Resolutions[:min(len(h.Resolutions), maxOptionItems)] {
		o.Resolutions = append(o.Resolutions, Resolution{r.Width, r.Height})
	}
	for _, p := range h.Profiles[:min(len(h.Profiles), maxOptionItems)] {
		o.Profiles = append(o.Profiles, strings.TrimSpace(p))
	}
	return o, nil
}

// errBadEncoder is a SetEncoder configuration without a token or a codec.
var errBadEncoder = errors.New("onvif: the encoder configuration has no token or codec")

// SetEncoder sets the encoder configuration e.Token to e, for as long as
// the camera keeps it (ForcePersistence). A camera that refuses the change
// gives ErrNotSupported or ErrFault.
func (c *Client) SetEncoder(ctx context.Context, e Encoder) error {
	if e.Token == "" || e.Codec == "" {
		return errBadEncoder
	}
	media, err := c.media(ctx)
	if err != nil {
		return err
	}
	ctx, cancel := c.WithTimeout(ctx)
	defer cancel()
	quality, interval := e.Quality, max(e.EncodingInterval, 1)
	if quality <= 0 {
		quality = 4
	}
	itoa := strconv.Itoa
	body := `<trt:SetVideoEncoderConfiguration><trt:Configuration token="` + escapeText(e.Token) + `">` +
		`<tt:Name>` + escapeText(e.Token) + `</tt:Name><tt:UseCount>1</tt:UseCount>` +
		`<tt:Encoding>` + escapeText(e.Codec) + `</tt:Encoding>` +
		`<tt:Resolution><tt:Width>` + itoa(e.W) + `</tt:Width><tt:Height>` + itoa(e.H) + `</tt:Height></tt:Resolution>` +
		`<tt:Quality>` + strconv.FormatFloat(quality, 'f', -1, 64) + `</tt:Quality>` +
		`<tt:RateControl><tt:FrameRateLimit>` + itoa(e.FPS) + `</tt:FrameRateLimit><tt:EncodingInterval>` + itoa(interval) +
		`</tt:EncodingInterval><tt:BitrateLimit>` + itoa(e.BitrateKbps) + `</tt:BitrateLimit></tt:RateControl>` +
		`<tt:H264><tt:GovLength>` + itoa(e.GovLength) + `</tt:GovLength><tt:H264Profile>` + escapeText(e.Profile) +
		`</tt:H264Profile></tt:H264>` +
		`<tt:Multicast><tt:Address><tt:Type>IPv4</tt:Type><tt:IPv4Address>0.0.0.0</tt:IPv4Address></tt:Address>` +
		`<tt:Port>0</tt:Port><tt:TTL>0</tt:TTL><tt:AutoStart>false</tt:AutoStart></tt:Multicast>` +
		`<tt:SessionTimeout>PT60S</tt:SessionTimeout></trt:Configuration>` +
		`<trt:ForcePersistence>true</trt:ForcePersistence></trt:SetVideoEncoderConfiguration>`
	return c.Call(ctx, media, actionSetEncoder, "", body, nil)
}

// media is the camera's media service.
func (c *Client) media(ctx context.Context) (string, error) {
	s, err := c.connect(ctx)
	if err != nil {
		return "", err
	}
	if s.Media == "" {
		return "", errNoMedia
	}
	return s.Media, nil
}
