package onviftest

import (
	"encoding/xml"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
)

// PTZ is a simulated camera's PTZ head.
type PTZ struct {
	// Pan, Tilt and Zoom are the axes the head has.
	Pan, Tilt, Zoom bool
	// FakeZoom announces a zoom in GetNodes that never moves: GetStatus's
	// zoom stays where it was, as some cameras' does.
	FakeZoom bool
}

// ptzPath is the PTZ service's path.
const ptzPath = "/onvif/ptz_service"

// ptzNodeToken is the PTZ node's token.
const ptzNodeToken = "node-1"

// MaxPresets is how many presets the simulated head holds.
const MaxPresets = 8

// ptzSpeed is how far a full velocity moves an axis in a second, on the
// generic space's [-1, 1].
const ptzSpeed = 0.5

// PTZCall is a ContinuousMove or Stop the camera received: its time and
// its velocity (0 for a Stop).
type PTZCall struct {
	Op              string
	At              time.Time
	Pan, Tilt, Zoom float64
}

// ptzState is the head's position, its velocity since moveStart, and its
// presets.
type ptzState struct {
	pos       [3]float64 // pan, tilt, zoom at moveStart
	vel       [3]float64
	moveStart time.Time
	presets   []preset
	nextID    int
	calls     []PTZCall
}

// preset is a saved position.
type preset struct {
	token, name string
	pos         [3]float64
}

// position is the head's position at t: the velocity integrated since the
// move began, each axis within [-1, 1]. A FakeZoom head's zoom never moves.
func (p *ptzState) position(t time.Time, cfg *PTZ) [3]float64 {
	dt := t.Sub(p.moveStart).Seconds()
	var out [3]float64
	for i := range out {
		out[i] = min(1, max(-1, p.pos[i]+p.vel[i]*ptzSpeed*dt))
	}
	if cfg.FakeZoom || !cfg.Zoom {
		out[2] = p.pos[2]
	}
	if !cfg.Pan {
		out[0] = p.pos[0]
	}
	if !cfg.Tilt {
		out[1] = p.pos[1]
	}
	return out
}

// setVelocity starts a move at v from the position at t.
func (p *ptzState) setVelocity(t time.Time, v [3]float64, cfg *PTZ) {
	p.pos = p.position(t, cfg)
	p.vel = v
	p.moveStart = t
}

// PTZCalls are the ContinuousMove and Stop requests the camera received.
func (s *Sim) PTZCalls() []PTZCall {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.ptz.calls)
}

// PTZPosition is the head's position now: pan, tilt and zoom.
func (s *Sim) PTZPosition() (pan, tilt, zoom float64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.ptz.position(time.Now(), s.cfg.PTZ)
	return p[0], p[1], p[2]
}

// ptzRequest is a PTZ request's fields that the simulator reads.
type ptzRequest struct {
	Profile  string `xml:"ProfileToken"`
	Velocity struct {
		PanTilt *struct {
			X float64 `xml:"x,attr"`
			Y float64 `xml:"y,attr"`
		} `xml:"PanTilt"`
		Zoom *struct {
			X float64 `xml:"x,attr"`
		} `xml:"Zoom"`
	} `xml:"Velocity"`
	PresetName  string `xml:"PresetName"`
	PresetToken string `xml:"PresetToken"`
}

// dispatchPTZ answers a PTZ service request. A camera without a head
// answers ActionNotSupported, as the dispatch does for any unknown op.
func (s *Sim) dispatchPTZ(w http.ResponseWriter, op string, body []byte) bool {
	switch op {
	case "GetNodes", "GetNode", "GetStatus", "ContinuousMove", "Stop", "GetPresets", "SetPreset", "GotoPreset", "RemovePreset":
	default:
		return false
	}
	if s.cfg.PTZ == nil {
		fault(w, http.StatusBadRequest, "s:Sender", "ter:ActionNotSupported")
		return true
	}
	var req ptzRequest
	_ = xml.Unmarshal(body, &req)
	if op != "GetNodes" && op != "GetNode" && req.Profile != MainProfile && req.Profile != SubProfile {
		fault(w, http.StatusBadRequest, "s:Sender", "ter:NoProfile")
		return true
	}
	cfg := s.cfg.PTZ
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	switch op {
	case "GetNodes", "GetNode":
		reply(w, `<tptz:`+op+`Response>`+s.nodeXML()+`</tptz:`+op+`Response>`)
	case "GetStatus":
		p := s.ptz.position(now, cfg)
		moving := func(v ...float64) string {
			for _, x := range v {
				if x != 0 {
					return "MOVING"
				}
			}
			return "IDLE"
		}
		reply(w, fmt.Sprintf(`<tptz:GetStatusResponse><tptz:PTZStatus><tt:Position><tt:PanTilt x="%s" y="%s"/>`+
			`<tt:Zoom x="%s"/></tt:Position><tt:MoveStatus><tt:PanTilt>%s</tt:PanTilt><tt:Zoom>%s</tt:Zoom></tt:MoveStatus>`+
			`<tt:UtcTime>%s</tt:UtcTime></tptz:PTZStatus></tptz:GetStatusResponse>`,
			fmtF(p[0]), fmtF(p[1]), fmtF(p[2]), moving(s.ptz.vel[0], s.ptz.vel[1]), moving(s.ptz.vel[2]),
			s.now().Format(time.RFC3339)))
	case "ContinuousMove":
		var v [3]float64
		if pt := req.Velocity.PanTilt; pt != nil {
			v[0], v[1] = pt.X, pt.Y
		}
		if z := req.Velocity.Zoom; z != nil {
			v[2] = z.X
		}
		if v[0] < -1 || v[0] > 1 || v[1] < -1 || v[1] > 1 || v[2] < -1 || v[2] > 1 {
			fault(w, http.StatusBadRequest, "s:Sender", "ter:InvalidVelocity")
			return true
		}
		// The move's Timeout is ignored, as some cameras do: only a
		// Stop ends it.
		s.ptz.setVelocity(now, v, cfg)
		s.ptz.calls = append(s.ptz.calls, PTZCall{Op: op, At: now, Pan: v[0], Tilt: v[1], Zoom: v[2]})
		reply(w, `<tptz:ContinuousMoveResponse/>`)
	case "Stop":
		s.ptz.setVelocity(now, [3]float64{}, cfg)
		s.ptz.calls = append(s.ptz.calls, PTZCall{Op: op, At: now})
		reply(w, `<tptz:StopResponse/>`)
	case "GetPresets":
		var b strings.Builder
		b.WriteString(`<tptz:GetPresetsResponse>`)
		for _, p := range s.ptz.presets {
			b.WriteString(`<tptz:Preset token="` + esc(p.token) + `"><tt:Name>` + esc(p.name) + `</tt:Name></tptz:Preset>`)
		}
		b.WriteString(`</tptz:GetPresetsResponse>`)
		reply(w, b.String())
	case "SetPreset":
		if len(s.ptz.presets) >= MaxPresets {
			fault(w, http.StatusBadRequest, "s:Receiver", "ter:TooManyPresets")
			return true
		}
		s.ptz.nextID++
		p := preset{token: "preset-" + strconv.Itoa(s.ptz.nextID), name: req.PresetName, pos: s.ptz.position(now, cfg)}
		s.ptz.presets = append(s.ptz.presets, p)
		reply(w, `<tptz:SetPresetResponse><tptz:PresetToken>`+p.token+`</tptz:PresetToken></tptz:SetPresetResponse>`)
	case "GotoPreset", "RemovePreset":
		i := slices.IndexFunc(s.ptz.presets, func(p preset) bool { return p.token == req.PresetToken })
		if i < 0 {
			fault(w, http.StatusBadRequest, "s:Sender", "ter:NoToken")
			return true
		}
		if op == "GotoPreset" {
			s.ptz.pos, s.ptz.vel, s.ptz.moveStart = s.ptz.presets[i].pos, [3]float64{}, now
		} else {
			s.ptz.presets = slices.Delete(s.ptz.presets, i, i+1)
		}
		reply(w, `<tptz:`+op+`Response/>`)
	}
	return true
}

// nodeXML is the head's PTZNode: the continuous velocity spaces of its
// axes (a FakeZoom head announces a zoom), and its presets' limit. s.mu is
// held.
func (s *Sim) nodeXML() string {
	cfg := s.cfg.PTZ
	const elem = "tptz:PTZNode"
	var b strings.Builder
	b.WriteString(`<` + elem + ` token="` + ptzNodeToken + `" FixedHomePosition="false"><tt:Name>head</tt:Name><tt:SupportedPTZSpaces>`)
	rng := `<tt:Min>-1</tt:Min><tt:Max>1</tt:Max>`
	if cfg.Pan || cfg.Tilt {
		b.WriteString(`<tt:ContinuousPanTiltVelocitySpace><tt:URI>http://www.onvif.org/ver10/tptz/PanTiltSpaces/VelocityGenericSpace</tt:URI>` +
			`<tt:XRange>` + rng + `</tt:XRange><tt:YRange>` + rng + `</tt:YRange></tt:ContinuousPanTiltVelocitySpace>`)
	}
	if cfg.Zoom || cfg.FakeZoom {
		b.WriteString(`<tt:ContinuousZoomVelocitySpace><tt:URI>http://www.onvif.org/ver10/tptz/ZoomSpaces/VelocityGenericSpace</tt:URI>` +
			`<tt:XRange>` + rng + `</tt:XRange></tt:ContinuousZoomVelocitySpace>`)
	}
	b.WriteString(`</tt:SupportedPTZSpaces><tt:MaximumNumberOfPresets>` + strconv.Itoa(MaxPresets) +
		`</tt:MaximumNumberOfPresets><tt:HomeSupported>false</tt:HomeSupported></` + elem + `>`)
	return b.String()
}

// fmtF is f for an XML attribute.
func fmtF(f float64) string { return strconv.FormatFloat(f, 'f', -1, 64) }
