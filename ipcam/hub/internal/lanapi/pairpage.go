package lanapi

import (
	_ "embed"
	"html/template"
	"net/http"
	"time"

	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/pairing"
)

// pairWindow is how long after start an unowned hub shows /pair (FLW-28).
const pairWindow = 30 * time.Minute

//go:embed pairpage.html
var pairPageHTML string

var pairPage = template.Must(template.New("pair").Parse(pairPageHTML))

// plainHandler is the plain HTTP side of 7443: GET /pair while the hub is
// unowned and within pairWindow of its start, else 404.
func (s *Server) plainHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /pair", s.servePair)
	return mux
}

func (s *Server) servePair(w http.ResponseWriter, r *http.Request) {
	if s.o.Now().Sub(s.o.StartedAt) > pairWindow {
		http.NotFound(w, r)
		return
	}
	owned, err := s.o.Pairing.Owned(r.Context())
	if err != nil || owned {
		http.NotFound(w, r)
		return
	}
	t, err := s.o.Pairing.Current(r.Context())
	if err != nil {
		http.NotFound(w, r)
		return
	}
	enc, err := pairing.EncodeTicket(t)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	qr, err := pairing.TicketQR(enc)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; frame-ancestors 'none'")
	h.Set("Cache-Control", "no-store")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Frame-Options", "DENY")
	_ = pairPage.Execute(w, map[string]string{
		"QR":          qr,
		"Fingerprint": s.o.Identity.Fingerprint(),
		"Expires":     t.GetExpiresAt().AsTime().Local().Format("15:04"),
	})
}
