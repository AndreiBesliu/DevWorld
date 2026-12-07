// Package rtcbridge carries the hub's Connect API over the session's "rpc"
// data channel (spec §7.6, T04): it decodes each SCTP message as one
// rtc.v1 Frame, turns a call's frames into a Connect request for the
// generated handlers, and the response back into frames.
package rtcbridge

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"

	commonv1 "github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/common/v1"
	rtcv1 "github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/rtc/v1"
)

// The limits of §7.6.
const (
	// MaxFrame is the largest SCTP message: 64 KiB, or less when the
	// channel negotiated less.
	MaxFrame = 64 << 10
	// MaxMessage is the largest message of a call, reassembled.
	MaxMessage = 4 << 20
	// MaxCalls is how many calls may be open at once.
	MaxCalls = 32
	// frameOverhead bounds a message frame's fields other than its
	// payload: call_id (11 bytes), the payload's tag and length (5) and
	// continued (2), with room to spare.
	frameOverhead = 32
)

// errorInfoType is the type URL suffix of the ErrorInfo detail.
var errorInfoType = string((&commonv1.ErrorInfo{}).ProtoReflect().Descriptor().FullName())

// ErrMalformed is an SCTP message that is no Frame, or a frame that breaks
// the protocol: the session must close.
var ErrMalformed = errors.New("rtcbridge: malformed frame")

func decodeFrame(b []byte) (*rtcv1.Frame, error) {
	if len(b) > MaxFrame {
		return nil, ErrMalformed
	}
	f := &rtcv1.Frame{}
	if err := (proto.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(b, f); err != nil {
		return nil, ErrMalformed
	}
	return f, nil
}

func encodeFrame(f *rtcv1.Frame) ([]byte, error) {
	return proto.MarshalOptions{Deterministic: true}.Marshal(f)
}

func messageFrame(id uint64, b []byte, more bool) *rtcv1.Frame {
	return &rtcv1.Frame{CallId: id, Body: &rtcv1.Frame_Message{Message: b}, Continued: more}
}

func closeFrame(id uint64, st *commonv1.Status) *rtcv1.Frame {
	return &rtcv1.Frame{CallId: id, Body: &rtcv1.Frame_Close{Close: &rtcv1.CallClose{Status: st}}}
}

// okStatus is a call's successful end.
func okStatus() *commonv1.Status { return &commonv1.Status{} }

// errStatus is the status of err: its Connect code and the ErrorInfo it
// carries, or a new one with a correlation id (CTR-13). It holds no text.
func errStatus(err error) *commonv1.Status {
	code := connect.CodeOf(err)
	var cerr *connect.Error
	if errors.As(err, &cerr) {
		for _, d := range cerr.Details() {
			if d.Type() != errorInfoType {
				continue
			}
			if m, derr := d.Value(); derr == nil {
				if info, ok := m.(*commonv1.ErrorInfo); ok {
					return &commonv1.Status{Code: uint32(code), ErrorInfo: info} //nolint:gosec // G115: a Connect code is 1..16
				}
			}
		}
	}
	return codeStatus(code)
}

// codeStatus is code with a fresh ErrorInfo.
func codeStatus(code connect.Code) *commonv1.Status {
	id, err := uuid.NewV7()
	if err != nil {
		id = uuid.New()
	}
	return &commonv1.Status{Code: uint32(code), ErrorInfo: &commonv1.ErrorInfo{CorrelationId: id.String()}} //nolint:gosec // G115: a Connect code is 1..16
}

// wireError is the Connect protocol's JSON error: a unary response's body,
// or the "error" of a stream's end message.
type wireError struct {
	Code    string `json:"code"`
	Details []struct {
		Type  string `json:"type"`
		Value string `json:"value"`
	} `json:"details"`
}

// endStream is a Connect stream's last message.
type endStream struct {
	Error *wireError `json:"error"`
}

// statusOfWire is the status of a Connect JSON error; httpStatus names the
// code when the body is no such error.
func statusOfWire(body []byte, httpStatus int) *commonv1.Status {
	var we wireError
	if err := json.Unmarshal(body, &we); err != nil || we.Code == "" {
		return codeStatus(codeOfHTTP(httpStatus))
	}
	return wireStatus(&we)
}

func wireStatus(we *wireError) *commonv1.Status {
	var code connect.Code
	if err := code.UnmarshalText([]byte(we.Code)); err != nil {
		code = connect.CodeUnknown
	}
	for _, d := range we.Details {
		if d.Type != errorInfoType {
			continue
		}
		raw, err := base64.RawStdEncoding.DecodeString(d.Value)
		if err != nil {
			raw, err = base64.StdEncoding.DecodeString(d.Value)
		}
		info := &commonv1.ErrorInfo{}
		if err == nil && proto.Unmarshal(raw, info) == nil {
			return &commonv1.Status{Code: uint32(code), ErrorInfo: info} //nolint:gosec // G115: a Connect code is 1..16
		}
	}
	return codeStatus(code)
}

// codeOfHTTP is the Connect code of an HTTP status without a Connect body.
func codeOfHTTP(status int) connect.Code {
	switch status {
	case http.StatusBadRequest:
		return connect.CodeInvalidArgument
	case http.StatusUnauthorized:
		return connect.CodeUnauthenticated
	case http.StatusForbidden:
		return connect.CodePermissionDenied
	case http.StatusNotFound, http.StatusUnsupportedMediaType, http.StatusMethodNotAllowed:
		return connect.CodeUnimplemented
	case http.StatusTooManyRequests:
		return connect.CodeUnavailable
	case http.StatusRequestEntityTooLarge:
		return connect.CodeResourceExhausted
	default:
		return connect.CodeUnknown
	}
}
