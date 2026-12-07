package rpc

import (
	"context"
	"sync"

	"connectrpc.com/connect"

	hubv1 "github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/hub/v1"
	"github.com/AndreiBesliu/DevWorld/ipcam/contract/gen/go/ipcam/hub/v1/hubv1connect"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/cameras"
	"github.com/AndreiBesliu/DevWorld/ipcam/hub/internal/cameras/discovery"
)

// ScanFunc runs a LAN scan and calls found with each host's state as it
// changes, one call at a time; discovery.Scan with its options.
type ScanFunc func(ctx context.Context, found func(discovery.Found))

// discoveryService serves DiscoveryService: StartScan streams each host the
// scan finds, each time what it knows of the host changes; the client's
// cancel ends the scan.
type discoveryService struct{ scan ScanFunc }

var _ hubv1connect.DiscoveryServiceHandler = discoveryService{}

func (s discoveryService) StartScan(ctx context.Context, _ *connect.Request[hubv1.StartScanRequest],
	stream *connect.ServerStream[hubv1.StartScanResponse],
) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var mu sync.Mutex
	var sendErr error
	s.scan(ctx, func(f discovery.Found) {
		mu.Lock()
		defer mu.Unlock()
		if sendErr != nil {
			return
		}
		if sendErr = stream.Send(foundProto(f)); sendErr != nil {
			cancel() // the client went: the scan stops
		}
	})
	mu.Lock()
	defer mu.Unlock()
	if sendErr != nil {
		return sendErr
	}
	return ctx.Err()
}

// foundProto is f as the contract's StartScanResponse.
func foundProto(f discovery.Found) *hubv1.StartScanResponse {
	state := func(st discovery.State) hubv1.ServiceState {
		switch st {
		case discovery.StateOn:
			return hubv1.ServiceState_SERVICE_STATE_ON
		case discovery.StateOff:
			return hubv1.ServiceState_SERVICE_STATE_OFF
		}
		return hubv1.ServiceState_SERVICE_STATE_UNKNOWN
	}
	ports := make([]uint32, 0, len(f.Ports))
	for _, p := range f.Ports {
		ports = append(ports, uint32(p)) //nolint:gosec // G115: a TCP port
	}
	return &hubv1.StartScanResponse{Host: f.Host.String(), Ports: ports, Vendor: f.Vendor, Model: f.Model, Firmware: f.Firmware,
		Onvif: state(f.Onvif), Rtsp: state(f.RTSP), MacOui: f.OUI, OnvifPort: uint32(f.OnvifPort)} //nolint:gosec // G115: a TCP port
}

// guideTopics maps the contract's topics to the guides'.
var guideTopics = map[hubv1.GuideTopic]cameras.Topic{
	hubv1.GuideTopic_GUIDE_TOPIC_ONVIF_OFF:        cameras.TopicOnvifOff,
	hubv1.GuideTopic_GUIDE_TOPIC_RTSP_OFF:         cameras.TopicRTSPOff,
	hubv1.GuideTopic_GUIDE_TOPIC_CAMERA_ACCOUNT:   cameras.TopicCameraAccount,
	hubv1.GuideTopic_GUIDE_TOPIC_CREATE_USER:      cameras.TopicCreateUser,
	hubv1.GuideTopic_GUIDE_TOPIC_MANUAL_SUBSTREAM: cameras.TopicSubstreamManual,
	hubv1.GuideTopic_GUIDE_TOPIC_NTP:              cameras.TopicNTP,
}

func (s discoveryService) GetVendorGuide(_ context.Context, req *connect.Request[hubv1.GetVendorGuideRequest]) (*connect.Response[hubv1.GetVendorGuideResponse], error) {
	topic, ok := guideTopics[req.Msg.GetTopic()]
	if !ok {
		topic = cameras.TopicOnvifOff // validation refuses an unknown topic first
	}
	return connect.NewResponse(&hubv1.GetVendorGuideResponse{GuideId: cameras.Guide(req.Msg.GetVendor(), topic)}), nil
}
