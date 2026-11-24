// Package egress holds no code. Its test pins every place where Dispatch's
// own code opens an outbound network connection. The server's only
// outbound calls are the control-plane link and its own database; the few
// other dialers (standalone sign-in, the in-process bus, the healthcheck
// subcommand, the agent-side client) are named with their reasons. A new
// outbound call anywhere else fails the test.
//
// It reads the source, so it can't see a connection opened by reflection,
// through cgo, by a dialer handed in as an interface value, or inside a
// third-party package (the pin names the call into it, as with go-oidc and
// the database drivers). The deployment's network policy is the backstop
// for those.
package egress
