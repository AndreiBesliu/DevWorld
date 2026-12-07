package health

import (
	"os"
	"path/filepath"
	"testing"
)

// TestTier_MaxSessions: §4.8's column of concurrent sessions (HUB-26).
func TestTier_MaxSessions(t *testing.T) {
	for tier, want := range map[Tier]int{TierH1: 2, TierH2: 4, TierH3: 3, TierH4: 2, TierH1b: 1, TierH1c: 1, TierUnsupported: 1, "": 1} {
		if got := tier.MaxSessions(); got != want {
			t.Errorf("%q: %d sessions; want %d", tier, got, want)
		}
	}
}

// TestDetectTier: Windows, Docker, a Pi model and another Linux host.
func TestDetectTier(t *testing.T) {
	dir := t.TempDir()
	cpuinfo := func(model string) Roots {
		p := filepath.Join(dir, model+".txt")
		if err := os.WriteFile(p, []byte("processor\t: 0\nModel\t\t: "+model+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		return Roots{CPUInfo: p}
	}
	none := Roots{CPUInfo: filepath.Join(dir, "missing")}
	for _, c := range []struct {
		name   string
		r      Roots
		goos   string
		docker bool
		want   Tier
	}{
		{"windows", none, "windows", false, TierH3},
		{"docker", cpuinfo("Raspberry Pi 5 Model B Rev 1.0"), "linux", true, TierH4},
		{"pi 5", cpuinfo("Raspberry Pi 5 Model B Rev 1.0"), "linux", false, TierH1},
		{"pi 4", cpuinfo("Raspberry Pi 4 Model B Rev 1.5"), "linux", false, TierH1b},
		{"pi 3", cpuinfo("Raspberry Pi 3 Model B Plus Rev 1.3"), "linux", false, TierH1c},
		{"pc", none, "linux", false, TierH2},
	} {
		if got := DetectTier(c.r, c.goos, c.docker); got != c.want {
			t.Errorf("%s: %q; want %q", c.name, got, c.want)
		}
	}
}
