package pairing

import (
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"google.golang.org/protobuf/proto"
	"rsc.io/qr"

	commonv1 "github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/common/v1"
)

// EncodeTicket is the ticket as the QR carries it in Phases 0-1: its
// deterministic encoding in base64url without padding (T42).
func EncodeTicket(t *commonv1.PairingTicket) (string, error) {
	b, err := proto.MarshalOptions{Deterministic: true}.Marshal(t)
	if err != nil {
		return "", fmt.Errorf("pairing: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// DecodeTicket is EncodeTicket's inverse.
func DecodeTicket(s string) (*commonv1.PairingTicket, error) {
	b, err := base64.RawURLEncoding.DecodeString(strings.TrimSpace(s))
	if err != nil {
		return nil, fmt.Errorf("pairing: ticket: %w", err)
	}
	t := &commonv1.PairingTicket{}
	if err := proto.Unmarshal(b, t); err != nil {
		return nil, fmt.Errorf("pairing: ticket: %w", err)
	}
	return t, nil
}

// TicketQR is the ticket's QR code as text: two modules per character
// with half blocks, light on the outside, readable from a terminal.
func TicketQR(encoded string) (string, error) {
	c, err := qr.Encode(encoded, qr.M)
	if err != nil {
		return "", fmt.Errorf("pairing: qr: %w", err)
	}
	const quiet = 2
	black := func(x, y int) bool {
		x, y = x-quiet, y-quiet
		return x >= 0 && y >= 0 && x < c.Size && y < c.Size && c.Black(x, y)
	}
	var b strings.Builder
	n := c.Size + 2*quiet
	for y := 0; y < n; y += 2 {
		for x := range n {
			top, bottom := black(x, y), black(x, y+1)
			switch {
			case top && bottom:
				b.WriteRune(' ')
			case top:
				b.WriteRune('▄')
			case bottom:
				b.WriteRune('▀')
			default:
				b.WriteRune('█')
			}
		}
		b.WriteByte('\n')
	}
	return b.String(), nil
}

// ticketText is ticket.txt's content (§4.9): the encoded ticket on its
// first line, then the QR and the hub's fingerprint (T24).
func ticketText(t *commonv1.PairingTicket, fingerprint string) (string, error) {
	enc, err := EncodeTicket(t)
	if err != nil {
		return "", err
	}
	code, err := TicketQR(enc)
	if err != nil {
		return "", err
	}
	return enc + "\n\n" + code + "\nHub: " + fingerprint + "\nValid until " +
		t.GetExpiresAt().AsTime().UTC().Format("2006-01-02 15:04 UTC") + "\n", nil
}

// ReadTicketFile reads the ticket from ticket.txt's first line, as the
// Windows app on the same PC does.
func ReadTicketFile(path string) (*commonv1.PairingTicket, error) {
	b, err := os.ReadFile(path) //nolint:gosec // G304: the hub's pairing file
	if err != nil {
		return nil, err
	}
	first, _, _ := strings.Cut(string(b), "\n")
	return DecodeTicket(first)
}

// writeTicketFile replaces path with text: 0600 through a temporary file,
// and on Windows with a protected DACL for SYSTEM, Administrators and the
// file's owner (§8.1 step 3).
func writeTicketFile(path string, text []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("pairing: %w", err)
	}
	tmp := path + ".tmp"
	if err := os.Remove(tmp); err != nil && !errors.Is(err, os.ErrNotExist) { //nolint:gosec // G703: the hub's pairing folder
		return fmt.Errorf("pairing: %w", err)
	}
	f, err := createTicketFile(tmp)
	if err != nil {
		return err
	}
	_, werr := f.Write(text)
	if err := errors.Join(werr, f.Close()); err != nil {
		_ = os.Remove(tmp) //nolint:gosec // G703: the hub's pairing folder
		return fmt.Errorf("pairing: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil { //nolint:gosec // G703: the hub's pairing folder
		return fmt.Errorf("pairing: %w", err)
	}
	return nil
}

func removeTicketFile(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) { //nolint:gosec // G703: the hub's pairing folder
		return fmt.Errorf("pairing: %w", err)
	}
	return nil
}
