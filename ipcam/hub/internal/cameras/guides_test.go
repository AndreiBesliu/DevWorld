package cameras

import "testing"

func TestGuide_EveryBrandAndTopic(t *testing.T) {
	for _, v := range GuideVendors {
		for _, topic := range Topics {
			if got, want := Guide(v, topic), v+"."+string(topic); got != want {
				t.Errorf("Guide(%s, %s) = %s; want %s", v, topic, got, want)
			}
		}
	}
	for vendor, want := range map[string]string{
		"HIKVISION":                    "hikvision.onvif_off",
		"Hikvision Digital Technology": "hikvision.onvif_off",
		"TP-Link":                      "tapo.onvif_off",
		"Acme Cams":                    "generic.onvif_off",
		"":                             "generic.onvif_off",
	} {
		if got := Guide(vendor, TopicOnvifOff); got != want {
			t.Errorf("Guide(%q) = %s; want %s", vendor, got, want)
		}
	}
}
