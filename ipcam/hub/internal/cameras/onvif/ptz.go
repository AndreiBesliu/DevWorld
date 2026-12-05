package onvif

import (
	"context"
	"errors"
	"math"
	"strconv"
	"strings"
	"time"
)

// The PTZ service's actions (ONVIF PTZ 2.0).
const (
	actionPTZGetNodes     = nsTPTZ + "/GetNodes"
	actionPTZGetStatus    = nsTPTZ + "/GetStatus"
	actionContinuousMove  = nsTPTZ + "/ContinuousMove"
	actionPTZStop         = nsTPTZ + "/Stop"
	actionPTZGetPresets   = nsTPTZ + "/GetPresets"
	actionPTZSetPreset    = nsTPTZ + "/SetPreset"
	actionPTZGotoPreset   = nsTPTZ + "/GotoPreset"
	actionPTZRemovePreset = nsTPTZ + "/RemovePreset"
)

// PTZNode is a PTZ node as the camera announces it: the continuous axes it
// claims and how many presets it holds. A claim is not proof: the hub's
// PTZ probe checks that the axis really moves.
type PTZNode struct {
	Token         string
	PanTilt, Zoom bool
	MaxPresets    int
}

// PTZStatus is a head's position on the generic spaces, and whether it is
// moving. HasPanTilt and HasZoom say which positions the camera gave.
type PTZStatus struct {
	Pan, Tilt, Zoom     float64
	HasPanTilt, HasZoom bool
	Moving              bool
}

// Velocity is a ContinuousMove's speed on each axis, each in [-1, 1].
type Velocity struct{ Pan, Tilt, Zoom float64 }

// Preset is a saved position.
type Preset struct{ Token, Name string }

// ErrBadVelocity is a velocity outside [-1, 1], or not a number.
var ErrBadVelocity = errors.New("onvif: the velocity is outside [-1, 1]")

// maxPTZItems bounds the nodes and presets that a PTZ call keeps.
const maxPTZItems = 256

// ptz is the camera's PTZ service; ErrNotSupported without one.
func (c *Client) ptz(ctx context.Context) (string, error) {
	s, err := c.connect(ctx)
	if err != nil {
		return "", err
	}
	if s.PTZ == "" {
		return "", errNoPTZService
	}
	return s.PTZ, nil
}

// ptzCall sends a PTZ request with the client's call timeout.
func (c *Client) ptzCall(ctx context.Context, action, body string, out any) error {
	svc, err := c.ptz(ctx)
	if err != nil {
		return err
	}
	ctx, cancel := c.WithTimeout(ctx)
	defer cancel()
	return c.Call(ctx, svc, action, "", body, out)
}

// PTZNodes are the camera's PTZ nodes.
func (c *Client) PTZNodes(ctx context.Context) ([]PTZNode, error) {
	var resp struct {
		Nodes []struct {
			Token  string `xml:"token,attr"`
			Spaces struct {
				PanTilt []struct{} `xml:"ContinuousPanTiltVelocitySpace"`
				Zoom    []struct{} `xml:"ContinuousZoomVelocitySpace"`
			} `xml:"SupportedPTZSpaces"`
			MaxPresets int `xml:"MaximumNumberOfPresets"`
		} `xml:"PTZNode"`
	}
	if err := c.ptzCall(ctx, actionPTZGetNodes, `<tptz:GetNodes/>`, &resp); err != nil {
		return nil, err
	}
	var out []PTZNode
	for _, n := range resp.Nodes[:min(len(resp.Nodes), maxPTZItems)] {
		out = append(out, PTZNode{
			Token: strings.TrimSpace(n.Token), PanTilt: len(n.Spaces.PanTilt) > 0, Zoom: len(n.Spaces.Zoom) > 0,
			MaxPresets: max(n.MaxPresets, 0),
		})
	}
	return out, nil
}

// PTZStatus is the head's status for the profile token.
func (c *Client) PTZStatus(ctx context.Context, profile string) (PTZStatus, error) {
	var resp struct {
		Status struct {
			Position struct {
				PanTilt *struct {
					X float64 `xml:"x,attr"`
					Y float64 `xml:"y,attr"`
				} `xml:"PanTilt"`
				Zoom *struct {
					X float64 `xml:"x,attr"`
				} `xml:"Zoom"`
			} `xml:"Position"`
			Move struct {
				PanTilt string `xml:"PanTilt"`
				Zoom    string `xml:"Zoom"`
			} `xml:"MoveStatus"`
		} `xml:"PTZStatus"`
	}
	body := `<tptz:GetStatus><tptz:ProfileToken>` + escapeText(profile) + `</tptz:ProfileToken></tptz:GetStatus>`
	if err := c.ptzCall(ctx, actionPTZGetStatus, body, &resp); err != nil {
		return PTZStatus{}, err
	}
	st := resp.Status
	var out PTZStatus
	if pt := st.Position.PanTilt; pt != nil {
		out.Pan, out.Tilt, out.HasPanTilt = pt.X, pt.Y, true
	}
	if z := st.Position.Zoom; z != nil {
		out.Zoom, out.HasZoom = z.X, true
	}
	out.Moving = strings.EqualFold(strings.TrimSpace(st.Move.PanTilt), "MOVING") ||
		strings.EqualFold(strings.TrimSpace(st.Move.Zoom), "MOVING")
	return out, nil
}

// ContinuousMove starts the head moving at v for the profile token, for at
// most timeout on a camera that honours it. The caller still sends Stop:
// not every camera ends the move at its timeout.
func (c *Client) ContinuousMove(ctx context.Context, profile string, v Velocity, timeout time.Duration) error {
	for _, x := range []float64{v.Pan, v.Tilt, v.Zoom} {
		if math.IsNaN(x) || x < -1 || x > 1 {
			return ErrBadVelocity
		}
	}
	f := func(x float64) string { return strconv.FormatFloat(x, 'f', -1, 64) }
	var vel strings.Builder
	if v.Pan != 0 || v.Tilt != 0 || v.Zoom == 0 {
		vel.WriteString(`<tt:PanTilt x="` + f(v.Pan) + `" y="` + f(v.Tilt) + `"/>`)
	}
	if v.Zoom != 0 {
		vel.WriteString(`<tt:Zoom x="` + f(v.Zoom) + `"/>`)
	}
	body := `<tptz:ContinuousMove><tptz:ProfileToken>` + escapeText(profile) + `</tptz:ProfileToken><tptz:Velocity>` +
		vel.String() + `</tptz:Velocity>`
	if timeout > 0 {
		body += `<tptz:Timeout>PT` + strconv.FormatFloat(timeout.Seconds(), 'f', -1, 64) + `S</tptz:Timeout>`
	}
	body += `</tptz:ContinuousMove>`
	return c.ptzCall(ctx, actionContinuousMove, body, nil)
}

// Stop stops every axis of the head for the profile token.
func (c *Client) Stop(ctx context.Context, profile string) error {
	body := `<tptz:Stop><tptz:ProfileToken>` + escapeText(profile) + `</tptz:ProfileToken>` +
		`<tptz:PanTilt>true</tptz:PanTilt><tptz:Zoom>true</tptz:Zoom></tptz:Stop>`
	return c.ptzCall(ctx, actionPTZStop, body, nil)
}

// Presets are the head's presets for the profile token.
func (c *Client) Presets(ctx context.Context, profile string) ([]Preset, error) {
	var resp struct {
		Presets []struct {
			Token string `xml:"token,attr"`
			Name  string `xml:"Name"`
		} `xml:"Preset"`
	}
	body := `<tptz:GetPresets><tptz:ProfileToken>` + escapeText(profile) + `</tptz:ProfileToken></tptz:GetPresets>`
	if err := c.ptzCall(ctx, actionPTZGetPresets, body, &resp); err != nil {
		return nil, err
	}
	out := make([]Preset, 0, min(len(resp.Presets), maxPTZItems))
	for _, p := range resp.Presets[:min(len(resp.Presets), maxPTZItems)] {
		out = append(out, Preset{Token: strings.TrimSpace(p.Token), Name: strings.TrimSpace(p.Name)})
	}
	return out, nil
}

// SetPreset saves the head's position as a new preset named name, and
// gives its token.
func (c *Client) SetPreset(ctx context.Context, profile, name string) (string, error) {
	var resp struct {
		Token string `xml:"PresetToken"`
	}
	body := `<tptz:SetPreset><tptz:ProfileToken>` + escapeText(profile) + `</tptz:ProfileToken><tptz:PresetName>` +
		escapeText(name) + `</tptz:PresetName></tptz:SetPreset>`
	if err := c.ptzCall(ctx, actionPTZSetPreset, body, &resp); err != nil {
		return "", err
	}
	return strings.TrimSpace(resp.Token), nil
}

// GotoPreset moves the head to the preset token.
func (c *Client) GotoPreset(ctx context.Context, profile, token string) error {
	body := `<tptz:GotoPreset><tptz:ProfileToken>` + escapeText(profile) + `</tptz:ProfileToken><tptz:PresetToken>` +
		escapeText(token) + `</tptz:PresetToken></tptz:GotoPreset>`
	return c.ptzCall(ctx, actionPTZGotoPreset, body, nil)
}

// RemovePreset removes the preset token.
func (c *Client) RemovePreset(ctx context.Context, profile, token string) error {
	body := `<tptz:RemovePreset><tptz:ProfileToken>` + escapeText(profile) + `</tptz:ProfileToken><tptz:PresetToken>` +
		escapeText(token) + `</tptz:PresetToken></tptz:RemovePreset>`
	return c.ptzCall(ctx, actionPTZRemovePreset, body, nil)
}
