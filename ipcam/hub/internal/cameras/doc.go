// Package cameras is the hub's camera service (F2): the cameras it keeps
// in the catalog with their sealed passwords, the checks of §8.2's table
// (login, clock, streams, substream, events, PTZ, security), the T22
// substream profile applied only with the owner's consent, and PTZ that
// moves only the axes a probe saw move, with an automatic stop.
//
// A camera's password exists in plaintext only in memory, for the length
// of a call (HUB-03, FLW-07).
package cameras
