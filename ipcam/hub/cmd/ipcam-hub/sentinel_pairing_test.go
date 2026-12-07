package main

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/crypto"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/pairing"
)

// unsealFile opens a sealed file of a stopped hub's data folder.
func unsealFile(t *testing.T, data, rel, label string) []byte {
	t.Helper()
	s, err := crypto.NewSealer(data)
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := os.ReadFile(filepath.Join(data, rel)) //nolint:gosec // G304: the test's own data folder
	if err != nil {
		t.Fatal(err)
	}
	plain, err := s.Unseal(t.Context(), label, sealed)
	if err != nil {
		t.Fatal(err)
	}
	return plain
}

// forms are the ways a secret could be written: raw, hex, base64.
func forms(secret []byte) [][]byte {
	return [][]byte{secret, []byte(hex.EncodeToString(secret)), []byte(base64.StdEncoding.EncodeToString(secret)),
		[]byte(base64.RawURLEncoding.EncodeToString(secret))}
}

// TestSentinel_PairingSecretAndKeys (§8.1, §11.8): after a pairing and a
// live session, the ticket's secret, HIK's private key and the LAN TLS key
// are in no file of the data folder and in no log line; on Docker the
// ticket reaches the container's log (stderr) once, and still no file.
func TestSentinel_PairingSecretAndKeys(t *testing.T) {
	for _, docker := range []bool{false, true} {
		t.Run(map[bool]string{false: "native", true: "docker"}[docker], func(t *testing.T) {
			if docker {
				t.Setenv("IPCAM_DOCKER", "1")
			}
			data := t.TempDir()
			h := startServe(t, data, recordArgs(t)...)
			tk, err := pairing.ReadTicketFile(filepath.Join(data, "pairing", "ticket.txt"))
			if err != nil {
				t.Fatal(err)
			}
			encoded, err := pairing.EncodeTicket(tk)
			if err != nil {
				t.Fatal(err)
			}
			lan := newLanClient(h.ports.LAN)
			d := newDevice(t)
			if err := d.pair(t, lan, data); err != nil {
				t.Fatalf("PairDevice: %v", err)
			}
			c := d.connect(t, lan, 1)
			c.hello(t, d)
			h.stop()
			if code := h.wait(t); code != exitOK {
				t.Fatalf("exit %d", code)
			}

			seed := unsealFile(t, data, filepath.Join("state", "keys", "hik.sealed"), "hik")
			tlsDER := unsealFile(t, data, filepath.Join("state", "certs", "lan-key.sealed"), "lan-tls")
			k, err := x509.ParsePKCS8PrivateKey(tlsDER)
			if err != nil {
				t.Fatal(err)
			}
			tlsRaw, err := k.(*ecdsa.PrivateKey).Bytes() //nolint:forcetypeassert // lanapi makes ECDSA keys
			if err != nil {
				t.Fatal(err)
			}
			secrets := map[string][][]byte{
				"the pairing secret": append(forms(tk.GetSecret()), []byte(encoded)),
				"HIK":                forms(seed),
				"the TLS key":        append(forms(tlsRaw), tlsDER),
			}
			err = filepath.WalkDir(data, func(path string, de fs.DirEntry, err error) error {
				if err != nil || de.IsDir() {
					return err
				}
				b, err := os.ReadFile(path) //nolint:gosec // G304: the test's own data folder
				if err != nil {
					return err
				}
				rel, _ := filepath.Rel(data, path)
				for name, fs := range secrets {
					for _, f := range fs {
						if bytes.Contains(b, f) {
							t.Errorf("%s holds %s", rel, name)
						}
					}
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			out := h.stderr.String()
			if n := strings.Count(out, encoded); docker && n != 1 || !docker && n != 0 {
				t.Errorf("stderr holds the ticket %d times (docker %v)", n, docker)
			}
			// Outside the Docker owner notice, stderr holds no secret in
			// any form.
			if docker {
				begin := strings.Index(out, "==== ipcam hub pairing")
				end := strings.Index(out, "==== end of pairing ====")
				if begin < 0 || end < begin {
					t.Fatal("stderr has no owner notice")
				}
				out = out[:begin] + out[end:]
			}
			for name, fs := range secrets {
				for _, f := range fs {
					if bytes.Contains([]byte(out), f) {
						t.Errorf("stderr holds %s", name)
					}
				}
			}
		})
	}
}
