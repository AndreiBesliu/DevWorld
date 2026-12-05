package cameras

import "strings"

// Topic is what a vendor guide fixes (spec §8.2, GetVendorGuide).
type Topic string

// The guides' topics.
const (
	TopicOnvifOff        Topic = "onvif_off"
	TopicRTSPOff         Topic = "rtsp_off"
	TopicCameraAccount   Topic = "camera_account"
	TopicCreateUser      Topic = "create_user"
	TopicSubstreamManual Topic = "substream_manual"
	TopicNTP             Topic = "ntp"
)

// Topics are every topic.
var Topics = []Topic{TopicOnvifOff, TopicRTSPOff, TopicCameraAccount, TopicCreateUser, TopicSubstreamManual, TopicNTP}

// GuideVendors are the brands with guides of their own (MVP, §8.2);
// another brand gets the generic guides.
var GuideVendors = []string{"hikvision", "dahua", "reolink", "uniview", "tapo", "ezviz", "imou"}

// guideVendor maps a vendor, as discovery or GetDeviceInformation names it,
// to its guides' brand.
var guideVendor = map[string]string{
	"hikvision": "hikvision", "hikvision digital technology": "hikvision",
	"dahua": "dahua", "reolink": "reolink", "uniview": "uniview",
	"tp-link": "tapo", "tapo": "tapo", "ezviz": "ezviz", "imou": "imou",
}

// Guide is the id of the guide that fixes topic on a camera of vendor, such
// as "hikvision.onvif_off", or "generic.<topic>" for another vendor. The
// texts are the app's (F1-06).
func Guide(vendor string, topic Topic) string {
	v := strings.ToLower(strings.TrimSpace(vendor))
	brand, ok := guideVendor[v]
	if !ok {
		for name, b := range guideVendor {
			if strings.HasPrefix(v, name) {
				brand, ok = b, true
				break
			}
		}
	}
	if !ok {
		brand = "generic"
	}
	return brand + "." + string(topic)
}
