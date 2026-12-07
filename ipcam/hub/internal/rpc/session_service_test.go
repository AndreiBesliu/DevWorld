package rpc

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"database/sql"
	"fmt"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"

	commonv1 "github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/common/v1"
	hubv1 "github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/hub/v1"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/crypto"
)

// TestHello_FirstCall: a call before Hello is unauthenticated, and the
// session closes (CTR-10).
func TestHello_FirstCall(t *testing.T) {
	h := newRTCHub(t, rtcOptions{})
	c := dialHub(t, h, 1)
	st := c.call(t, "/ipcam.hub.v1.HubService/GetHubInfo", &hubv1.GetHubInfoRequest{}, nil)
	if st.GetCode() != uint32(connect.CodeUnauthenticated) || st.GetErrorInfo().GetCorrelationId() == "" {
		t.Fatalf("status %v; want unauthenticated with an ErrorInfo", st)
	}
	waitClosed(t, h, c.sid)
}

// TestHello_OwnerGrant: the owner's Hello gets every permission and HIK's
// signature over the hub's transcript; then calls work, and LanService is
// not served on the channel.
func TestHello_OwnerGrant(t *testing.T) {
	h := newRTCHub(t, rtcOptions{})
	c := dialHub(t, h, 1)
	fc, fh := c.fingerprints(t)
	req := c.helloRequest(t, h.ownerKey, fc, fh)
	res := &hubv1.HelloResponse{}
	if st := c.call(t, helloProcedure, req, res); st.GetCode() != 0 {
		t.Fatalf("Hello: %v", st)
	}
	if len(res.GetGrant().GetPermissions()) != 9 || res.GetHubId() != testHubID || res.GetProtocol().GetApiLevel() != 1 {
		t.Fatalf("HelloResponse %v", res)
	}
	if !ed25519.Verify(h.id.Public(), crypto.HelloTranscript("hub", c.sid, fc, fh, req.GetClientNonce()), res.GetSignature()) {
		t.Fatal("the hub's Hello signature does not verify")
	}
	info := &hubv1.GetHubInfoResponse{}
	if st := c.call(t, "/ipcam.hub.v1.HubService/GetHubInfo", &hubv1.GetHubInfoRequest{}, info); st.GetCode() != 0 || info.GetHubId() != testHubID {
		t.Fatalf("GetHubInfo after Hello: %v, %v", st, info)
	}
	if st := c.call(t, "/ipcam.hub.v1.LanService/GetIdentity", &hubv1.GetIdentityRequest{}, nil); st.GetCode() != uint32(connect.CodeUnimplemented) {
		t.Fatalf("LanService on the channel: %v", st)
	}
	if st := c.call(t, helloProcedure, c.helloRequest(t, h.ownerKey, fc, fh), nil); st.GetCode() != uint32(connect.CodeFailedPrecondition) {
		t.Fatalf("a second Hello: %v", st)
	}
}

// TestHello_UntrustedDevice: a key that is not on the trust list gets
// DEVICE_NOT_TRUSTED and the session closes.
func TestHello_UntrustedDevice(t *testing.T) {
	h := newRTCHub(t, rtcOptions{})
	c := dialHub(t, h, 1)
	stranger, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	fc, fh := c.fingerprints(t)
	st := c.call(t, helloProcedure, c.helloRequest(t, stranger, fc, fh), nil)
	if st.GetCode() != uint32(connect.CodePermissionDenied) || st.GetErrorInfo().GetReason() != commonv1.ErrorReason_ERROR_REASON_DEVICE_NOT_TRUSTED {
		t.Fatalf("status %v; want DEVICE_NOT_TRUSTED", st)
	}
	waitClosed(t, h, c.sid)
}

// TestHello_WrongSignature: a signature by another key than the one sent
// is unauthenticated.
func TestHello_WrongSignature(t *testing.T) {
	h := newRTCHub(t, rtcOptions{})
	c := dialHub(t, h, 1)
	fc, fh := c.fingerprints(t)
	req := c.helloRequest(t, h.ownerKey, fc, fh)
	req.Signature[10] ^= 1
	if st := c.call(t, helloProcedure, req, nil); st.GetCode() != uint32(connect.CodeUnauthenticated) {
		t.Fatalf("status %v; want unauthenticated", st)
	}
	waitClosed(t, h, c.sid)
}

// TestHello_FingerprintMismatch: a signature over another DTLS channel's
// fingerprint fails, so a Hello cannot be replayed on another session.
func TestHello_FingerprintMismatch(t *testing.T) {
	h := newRTCHub(t, rtcOptions{})
	c := dialHub(t, h, 1)
	fc, fh := c.fingerprints(t)
	other := append([]byte(nil), fh...)
	other[0] ^= 1
	if st := c.call(t, helloProcedure, c.helloRequest(t, h.ownerKey, fc, other), nil); st.GetCode() != uint32(connect.CodeUnauthenticated) {
		t.Fatalf("status %v; want unauthenticated", st)
	}
	waitClosed(t, h, c.sid)
}

// TestHello_ProtocolTooOld: a client below the hub's minimum api level
// gets PROTOCOL_TOO_OLD.
func TestHello_ProtocolTooOld(t *testing.T) {
	h := newRTCHub(t, rtcOptions{})
	c := dialHub(t, h, 1)
	fc, fh := c.fingerprints(t)
	req := c.helloRequest(t, h.ownerKey, fc, fh)
	req.Protocol.ApiLevel, req.Protocol.MinPeerApiLevel = 0, 0
	st := c.call(t, helloProcedure, req, nil)
	if st.GetCode() != uint32(connect.CodeFailedPrecondition) || st.GetErrorInfo().GetReason() != commonv1.ErrorReason_ERROR_REASON_PROTOCOL_TOO_OLD {
		t.Fatalf("status %v; want PROTOCOL_TOO_OLD", st)
	}
}

// TestPermissions_EveryProcedureMapped: every ipcam.hub.v1 procedure but
// Hello and LanService's needs a permission, and the table names no
// procedure that does not exist.
func TestPermissions_EveryProcedureMapped(t *testing.T) {
	seen := map[string]bool{}
	protoregistry.GlobalFiles.RangeFilesByPackage("ipcam.hub.v1", func(fd protoreflect.FileDescriptor) bool {
		for i := range fd.Services().Len() {
			sd := fd.Services().Get(i)
			for j := range sd.Methods().Len() {
				proc := "/" + string(sd.FullName()) + "/" + string(sd.Methods().Get(j).Name())
				seen[proc] = true
				if proc == helloProcedure || sd.Name() == "LanService" {
					continue
				}
				if _, ok := RequiredPermission(proc); !ok {
					t.Errorf("%s has no permission", proc)
				}
			}
		}
		return true
	})
	if len(seen) == 0 {
		t.Fatal("no ipcam.hub.v1 service is linked")
	}
	for proc := range permissions {
		if !seen[proc] {
			t.Errorf("the table names %s, which does not exist", proc)
		}
	}
}

// TestHello_Deadline (AM-02): a session that connects but never says Hello
// is closed at the connect timeout; one that said Hello stays.
func TestHello_Deadline(t *testing.T) {
	h := newRTCHub(t, rtcOptions{connectTimeout: 700 * time.Millisecond})
	silent := dialHub(t, h, 1)
	polite := dialHub(t, h, 1)
	polite.hello(t, h)
	waitClosed(t, h, silent.sid)
	time.Sleep(300 * time.Millisecond)
	if _, err := h.m.Session(polite.sid); err != nil {
		t.Fatalf("the session that said Hello was closed: %v", err)
	}
}

// TestSession_RefusedHelloAudited: a bad signature, an untrusted key, a
// fingerprint mismatch and a call before Hello each write session.refused
// with its reason and no key or signature.
func TestSession_RefusedHelloAudited(t *testing.T) {
	h := newRTCHub(t, rtcOptions{})
	stranger, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	var secrets [][]byte
	for _, refuse := range []func(c *rtcClient){
		func(c *rtcClient) { // a bad signature
			fc, fh := c.fingerprints(t)
			req := c.helloRequest(t, h.ownerKey, fc, fh)
			req.Signature[10] ^= 1
			secrets = append(secrets, req.GetSignature(), req.GetDevicePublicKey())
			c.call(t, helloProcedure, req, nil)
		},
		func(c *rtcClient) { // an untrusted key
			fc, fh := c.fingerprints(t)
			req := c.helloRequest(t, stranger, fc, fh)
			secrets = append(secrets, req.GetSignature(), req.GetDevicePublicKey())
			c.call(t, helloProcedure, req, nil)
		},
		func(c *rtcClient) { // another DTLS channel's fingerprint
			fc, fh := c.fingerprints(t)
			fh = append([]byte(nil), fh...)
			fh[0] ^= 1
			req := c.helloRequest(t, h.ownerKey, fc, fh)
			secrets = append(secrets, req.GetSignature())
			c.call(t, helloProcedure, req, nil)
		},
		func(c *rtcClient) { // a call before Hello
			c.call(t, "/ipcam.hub.v1.HubService/GetHubInfo", &hubv1.GetHubInfoRequest{}, nil)
		},
	} {
		c := dialHub(t, h, 1)
		refuse(c)
		waitClosed(t, h, c.sid)
	}
	var reasons []string
	if err := h.db.WithTx(t.Context(), func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(t.Context(), "SELECT details FROM audit_log WHERE action = 'session.refused' ORDER BY seq")
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var details []byte
			if err := rows.Scan(&details); err != nil {
				return err
			}
			for _, s := range secrets {
				if bytes.Contains(details, s) {
					t.Error("a refused row holds a key or a signature")
				}
			}
			r := &hubv1.SessionRefused{}
			if err := proto.Unmarshal(details, r); err != nil {
				return err
			}
			reasons = append(reasons, r.GetReason())
		}
		return rows.Err()
	}); err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(reasons) != "[bad_signature not_trusted bad_signature call_before_hello]" {
		t.Fatalf("reasons %v", reasons)
	}
}
