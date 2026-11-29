// Package apiproto is the page↔loomd protocol version (D64).
//
// The Mac shell's one window calls every dev machine's loomd directly, so
// "the page and loomd are one binary" no longer holds. Every loomd reports
// Version in /api/health and in its gateway hello; the page (and the Mac
// shell for it) require at least their minimum and do not connect a host
// below it, showing only "needs an upgrade" with an upgrade button. Version
// goes up by one only on an incompatible change of the page↔loomd HTTP/WS
// protocol; it is separate from the gateway's own `proto`.
package apiproto

// Version is the protocol this loomd speaks.
const Version = 1
