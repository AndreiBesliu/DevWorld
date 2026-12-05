package onvif

import (
	"bytes"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// TestReply_OversizedIsCut (Review Focus 6): a 5 MiB reply, and one that
// never ends, are cut at maxResponse with ErrBadReply, within the call's
// 10 s.
func TestReply_OversizedIsCut(t *testing.T) {
	chunk := bytes.Repeat([]byte("<a>x</a>"), 8192)
	for name, handler := range map[string]http.HandlerFunc{
		"5MiB": func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`<s:Envelope xmlns:s="http://www.w3.org/2003/05/soap-envelope"><s:Body>`))
			for written := 0; written < 5<<20; written += len(chunk) {
				_, _ = w.Write(chunk)
			}
		},
		"endless": func(w http.ResponseWriter, r *http.Request) {
			for r.Context().Err() == nil {
				if _, err := w.Write(chunk); err != nil {
					return
				}
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(handler)
			t.Cleanup(srv.Close)
			cam := sentinelCamera()
			cam.XAddr = srv.URL + "/onvif/device_service"
			start := time.Now()
			_, err := NewClient(cam, Options{}).DeviceInfo(t.Context())
			if !errors.Is(err, ErrBadReply) {
				t.Errorf("err = %v; want ErrBadReply", err)
			}
			if d := time.Since(start); d > defaultCallTimeout {
				t.Errorf("took %v; want under %v", d, defaultCallTimeout)
			}
		})
	}
}

// TestReply_SilentCameraTimesOut: a camera that accepts the request and
// never answers gives ErrUnreachable at the call timeout, and the default
// timeout is 10 s.
func TestReply_SilentCameraTimesOut(t *testing.T) {
	if got := (Options{}).withDefaults().CallTimeout; got != 10*time.Second {
		t.Errorf("default CallTimeout = %v; want 10 s", got)
	}
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(func() { close(release); srv.Close() })
	cam := sentinelCamera()
	cam.XAddr = srv.URL + "/onvif/device_service"
	start := time.Now()
	_, err := NewClient(cam, Options{CallTimeout: 300 * time.Millisecond}).Profiles(t.Context())
	if !errors.Is(err, ErrUnreachable) {
		t.Errorf("err = %v; want ErrUnreachable", err)
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Errorf("took %v; want about the call timeout", d)
	}
}

// FuzzParseFault (Review Focus 6): any reply body decodes to a result or a
// typed error, never a panic, whatever the call expected.
func FuzzParseFault(f *testing.F) {
	for _, seed := range []string{
		``,
		`<s:Envelope xmlns:s="http://www.w3.org/2003/05/soap-envelope"><s:Body><s:Fault><s:Code><s:Value>s:Sender</s:Value>` +
			`<s:Subcode><s:Value>ter:ActionNotSupported</s:Value></s:Subcode></s:Code></s:Fault></s:Body></s:Envelope>`,
		`<Envelope><Body><GetProfilesResponse><Profiles token="a"><VideoEncoderConfiguration><Resolution><Width>-1</Width>` +
			`</Resolution></VideoEncoderConfiguration></Profiles></GetProfilesResponse></Body></Envelope>`,
		`<Envelope><Body><GetNodesResponse><PTZNode><MaximumNumberOfPresets>99999999999999999999</MaximumNumberOfPresets>` +
			`</PTZNode></GetNodesResponse></Body></Envelope>`,
		`<Envelope><Body><Fault><faultcode>` + strings.Repeat("<a>", 100) + `</faultcode></Fault></Body></Envelope>`,
		`<?xml version="1.0"?><!DOCTYPE x [<!ENTITY a "aaaa">]><Envelope><Body>&a;</Body></Envelope>`,
	} {
		f.Add(seed, 200)
	}
	f.Fuzz(func(t *testing.T, body string, status int) {
		outs := []any{
			nil, new(profilesXML), new(encoderOptionsXML), new(mediaURIResponse),
			new(struct {
				Status struct {
					Position struct {
						PanTilt *struct {
							X float64 `xml:"x,attr"`
						} `xml:"PanTilt"`
					} `xml:"Position"`
				} `xml:"PTZStatus"`
			}),
		}
		for _, out := range outs {
			res := decodeReply(status, http.Header{}, []byte(body), out)
			if res.err != nil && !errors.Is(res.err, ErrFault) && !errors.Is(res.err, ErrAuth) &&
				!errors.Is(res.err, ErrGone) && !errors.Is(res.err, ErrUnreachable) {
				t.Fatalf("untyped error %v", res.err)
			}
		}
	})
}
