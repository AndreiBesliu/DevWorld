// Package events subscribes to an ONVIF camera's events through a PullPoint
// (HUB-11, §8.2), on the onvif package's Client. The ONVIF module gives types
// only, and only from its event, event/topic, xsd, xsd/iso8601, xsd/onvif and
// device packages (P06).
//
// A camera's address, user and password never enter an error, a log or a
// printed value of this package: onvif.CameraRef redacts them.
package events
