package health

// Tier is the hub's hardware tier of §4.8, which bounds the live sessions
// it serves at once (HUB-26).
type Tier string

// The tiers of §4.8 that are not a Raspberry Pi's (TierH1, TierH1b and
// TierH1c are in pimodel.go).
const (
	TierH2 Tier = "H2"
	TierH3 Tier = "H3"
	TierH4 Tier = "H4"
)

// MaxSessions is how many live sessions the tier serves at once: H1 2,
// H2 4, H3 3, H4 2, H1b 1, H1c 1 (§4.8). An unknown or unsupported tier
// gets 1.
func (t Tier) MaxSessions() int {
	switch t {
	case TierH1:
		return 2
	case TierH2:
		return 4
	case TierH3:
		return 3
	case TierH4:
		return 2
	default: // H1b, H1c, unsupported, unknown
		return 1
	}
}

// DetectTier is the tier of the host: Windows is H3, a Docker container
// H4, a Raspberry Pi its model's row, and any other Linux host H2. goos is
// runtime.GOOS; docker is set by IPCAM_DOCKER.
func DetectTier(r Roots, goos string, docker bool) Tier {
	switch {
	case goos == "windows":
		return TierH3
	case docker:
		return TierH4
	}
	m, _ := ReadPiModel(r.CPUInfo)
	if m.Known {
		return Tier(m.Tier)
	}
	return TierH2
}
